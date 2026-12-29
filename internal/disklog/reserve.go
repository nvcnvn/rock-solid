package disklog

import (
	"errors"
	"fmt"
	"math"
	"math/bits"

	"github.com/nvcnvn/rock-solid/internal/core"
)

const (
	victimsPerPass = 4
	// lentSegments is the reserve segments ordinary lanes may open while none is free outside it,
	// to name the newest manifest, as the replay floor passes only once a header names it, or, the
	// first lentDecisions of them, for a PG's decision, which lets the floor pass the gated writes
	// replay held.
	lentSegments  = 2
	lentDecisions = 1
	minReserve    = 8
)

// ReserveSegments is the reserve for segments of segmentBlocks blocks: a checkpoint at its largest, a step per merge worker, a cleaner pass and the segments lent to ordinary lanes, and at least 8.
func ReserveSegments(maxReplayBytes, stepBytes uint64, mergeWorkers int, segmentBlocks uint32) uint32 {
	seg := uint64(segmentBlocks) * core.BlockSize
	hi, steps := bits.Mul64(uint64(mergeWorkers), stepBytes)
	held, c1 := bits.Add64(maxReplayBytes, maxReplayBytes, 0)
	held, c2 := bits.Add64(held, steps, 0)
	held, c3 := bits.Add64(held, seg-1, 0)
	if hi|c1|c2|c3 != 0 {
		return math.MaxUint32
	}
	return uint32(min(max(held/seg+victimsPerPass+lentSegments, minReserve), math.MaxUint32))
}

// RoomSegments is the segments outside the reserve a log with segments of segmentBlocks may fill
// with nothing a cleaner can free: two replay windows, which ordinary items fill past the newest
// manifest before they wait, and each ordinary lane's open segment.
func RoomSegments(maxReplayBytes uint64, segmentBlocks uint32) uint64 {
	seg := uint64(segmentBlocks) * core.BlockSize
	return (2*min(maxReplayBytes, math.MaxUint64/4)+seg-1)/seg + laneCold + 1
}

// ScaledTo is c with its replay window and merge step cut to a sixteenth of a disk of diskBytes,
// as the defaults are of a 1 GiB disk, so a small disk keeps room outside its reserve; neither
// grows past c's own, nor shrinks under a record.
func (c Config) ScaledTo(diskBytes uint64) Config {
	limit := max(diskBytes/16&^(core.BlockSize-1), c.MaxRecordBytes)
	c.MaxReplayBytes = min(c.MaxReplayBytes, limit)
	if c.CompactionStepBytes != 0 {
		c.CompactionStepBytes = min(c.CompactionStepBytes, limit)
	}
	return c
}

// settled reports whether the merge workers are in range and the reserve settings name one
// reserve, before any disk's geometry is known.
func (c *Config) settled() bool {
	if _, ok := MergeWorkers(c.MergeWorkers); !ok {
		return false
	}
	switch {
	case c.NoReserve:
		return c.Reserve == 0
	case c.Reserve != 0:
		return true
	default:
		return c.CompactionStepBytes > 0
	}
}

// reserve is the free segments only checkpoints may open on a disk of sb's geometry, sized for a
// checkpoint, the merge steps and a cleaner pass, which must leave a segment for everything else.
func (c *Config) reserve(sb *Superblock) (uint32, error) {
	var n uint32
	switch {
	case !c.settled():
		return 0, ErrBadConfig
	case c.NoReserve:
	case c.Reserve != 0:
		n = c.Reserve
	default:
		workers, _ := MergeWorkers(c.MergeWorkers)
		n = ReserveSegments(c.MaxReplayBytes, c.CompactionStepBytes, workers, sb.SegmentBlocks)
	}
	if n >= sb.SegmentCount-1 {
		return 0, ErrBadConfig
	}
	return n, nil
}

// isDecisionKind reports an entry of a PG's decision: its missing list, its marker, a chunk dropped, or what its next decisions must heed.
func isDecisionKind(e *Entry) bool {
	return e.Kind == EntryMissing || e.Kind == EntryAhead || e.Kind == EntryImage || e.Kind == EntryDecision || e.Kind == EntryDropped || e.Kind == EntryStood
}

// DecisionRoom reports whether a PG's decision may open a segment: one is free outside the
// reserve, or the reserve still has the segment lent to decisions.
func (l *Log) DecisionRoom() bool {
	return l.freeCount() > l.reserve || l.lent < lentDecisions && l.freeCount() > 0
}

// relend charges what the reserve is short of at open to the segments lent to ordinary lanes,
// whatever took them: the process that lent them kept the count in memory only, and a shortfall a
// checkpoint in flight at the crash left only stops lending until the cleaner frees its pieces.
func (l *Log) relend() {
	if f := l.freeCount(); f < l.reserve {
		l.lent = min(lentSegments, l.reserve-f)
	}
}

// namingRolled reports an ordinary lane whose open segment's header names the manifest NameNewest wants named.
func (l *Log) namingRolled() bool {
	for i := laneHot; i <= laneCold; i++ {
		if l.lanes[i].asm.segment != 0 && l.lanes[i].names >= l.naming {
			return true
		}
	}
	return false
}

// namingOnItsWay reports a header naming the manifest NameNewest wants named written but not yet durable.
func (l *Log) namingOnItsWay() bool { return l.namedLSN < l.naming && l.namingRolled() }

// ErrPoolTooSmall reports a buffer pool smaller than RecoveryBytes of the log's settings.
var ErrPoolTooSmall = errors.New("buffer pool smaller than the log's recovery takes")

// RecoveryBytes is what recovering a log with settings cfg holds of its pool at once at most,
// recoveryBytes of the lanes cfg names.
func RecoveryBytes(cfg Config) uint64 {
	workers, _ := MergeWorkers(cfg.MergeWorkers)
	return recoveryBytes(cfg, laneMeta+1+workers)
}

// recoveryBytes is what recovering a log of the given lanes holds of its pool at once at most: a
// two-block header read per ReadDepth, a replay window of a record per lane and one as large as
// a chunk, if larger, to check slot writes, each with a block to read it again a block at a time.
// Recovery takes no buffer past these, and frees none before it ends, so a pool of this size
// never refuses one for want of a contiguous run.
func recoveryBytes(cfg Config, lanes int) uint64 {
	window := min(cfg.MaxRecordBytes, MaxSegmentBytes) &^ (core.BlockSize - 1)
	return uint64(cfg.ReadDepth)*2*core.BlockSize + uint64(lanes)*(window+core.BlockSize) + max(window, core.ChunkSize) + core.BlockSize
}

// poolFits refuses a pool smaller than need bytes, naming both sizes, so that recovery fails at
// once rather than partway through, and never for a shortage a wait would not end.
func poolFits(pool core.BufPool, need uint64) error {
	p, ok := pool.(interface {
		Used() int
		Available() int
	})
	if !ok {
		return nil
	}
	if have := uint64(p.Used() + p.Available()); have < need {
		return fmt.Errorf("%w: the pool holds %d KiB, recovery takes %d KiB", ErrPoolTooSmall, have>>10, need>>10)
	}
	return nil
}
