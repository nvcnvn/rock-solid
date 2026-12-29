package disklog

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// ErrNotCleanable reports a segment the cleaner may not free: open, not used, still counting live
// blocks, holding a piece something needs, or a record past the replay points of a manifest
// recovery may load.
var ErrNotCleanable = errors.New("segment not cleanable")

// VictimsPerPass is how many victims a cleaner pass takes, which the reserve holds room for.
const VictimsPerPass = victimsPerPass

// Age is how many data blocks of ordinary records became durable since the newest record of
// segment did, at most a disk's worth: a segment from before the log was opened counts as old
// as that cap.
func (l *Log) Age(segment uint32) uint64 {
	return min(l.written-l.writtenAt[segment], l.sb.DiskBlocks())
}

// noteWritten counts the data blocks of an ordinary round as written, and dates the round's
// segment by its youngest block: a copied block keeps the date of the segment it was copied
// from, as the original log-structured file system keeps a moved block's write time, so copies
// of old data look old.
func (l *Log) noteWritten(r *round) {
	if r.ordinary+r.rewritten > 0 {
		l.written += r.bytes/core.BlockSize - uint64(r.headerBlocks)
	}
	t := l.written
	if len(r.entries) > 0 && r.entries[0].Kind == EntryCopy {
		t = 0
		for i := range r.entries {
			t = max(t, l.writtenAt[uint64(r.entries[i].Source)/uint64(l.sb.SegmentBlocks)])
		}
	}
	if r.opened != 0 {
		l.writtenAt[r.segment] = t
		return
	}
	l.writtenAt[r.segment] = max(l.writtenAt[r.segment], t)
}

// CopiesStalled reports cleaner copies waiting with no segment free at all, the reserve included,
// so that a pass cannot finish until something else frees one.
func (l *Log) CopiesStalled() bool {
	if l.lanes[laneClean].q.len() == 0 {
		return false
	}
	_, p := l.place(laneClean)
	return p == placeNoRoom
}

// CleanerRoom is the blocks the cleaner's copies can reach: what its lane's open segment has left
// and every free segment, the reserve included, past its segment header.
func (l *Log) CleanerRoom() uint64 {
	room := uint64(l.freeCount()) * uint64(l.sb.SegmentBlocks-1)
	if c := l.lanes[laneClean].asm; c.segment != 0 {
		room += uint64(l.sb.SegmentBlocks - c.next)
	}
	return room
}

// WriteRoom is the blocks hot writes can reach: what the hot lane's open segment has left and every
// free segment outside the reserve, past its segment header.
func (l *Log) WriteRoom() uint64 {
	room := uint64(max(l.FreeOutsideReserve(), 0)) * uint64(l.sb.SegmentBlocks-1)
	if c := l.lanes[laneHot].asm; c.segment != 0 {
		room += uint64(l.sb.SegmentBlocks - c.next)
	}
	return room
}

// Writes counts the blocks the log has written since it opened: Data those of ordinary items,
// a chunk slot's whole chunk included, and Disk every block it asked the disk to write.
type Writes struct {
	Data, Disk uint64
}

// Writes is what the log has written since it opened; Disk over Data across a window is the
// disk's write amplification over it, the metric drive wear is projected from.
func (l *Log) Writes() Writes { return l.writes }

// NamedLSN is the LSN of the newest manifest a durable segment header names, the one recovery would load.
func (l *Log) NamedLSN() uint64 { return l.namedLSN }

// FreeOutsideReserve is how many segments are free beyond the reserve, or below zero by how many the reserve lacks.
func (l *Log) FreeOutsideReserve() int { return int(l.freeCount()) - int(l.reserve) }

// BackgroundBlocks is the blocks the cleaner's copies, checkpoints and merges have taken since the
// log opened, segment headers and the tails their lanes left at a segment's end included.
func (l *Log) BackgroundBlocks() uint64 { return l.background }

// MaxCopyBlocks is the most blocks one copy item holds.
func (l *Log) MaxCopyBlocks() uint16 { return maxCopyBlocks(l.maxItemRec) }

func maxCopyBlocks(maxItemRec uint32) uint16 {
	return uint16(min(maxDataBlocks(maxItemRec, copyEntrySize), core.BlocksPerChunk))
}

// CopyCost is what copying blocks live blocks costs the log in blocks at most: records of
// one-block copy entries in records of the largest size, header blocks rounded up per record, the
// header of one more record, since copies rolling into a new segment split their records between
// two, and the tail they leave behind in the segment they roll out of, which a record never spans:
// up to a block short of the largest copy among them and its header. In 1 MiB records, 253 data
// blocks and 3 header blocks each, and a copy of up to 254 blocks under 1.
func (l *Log) CopyCost(blocks uint64) uint64 { return copyCost(l.maxWrite, blocks) }

func copyCost(maxWrite uint32, blocks uint64) uint64 {
	if blocks == 0 {
		return 0
	}
	per, header := copiesPerRecord(maxWrite)
	largest := min(blocks, uint64(maxCopyBlocks(maxWrite-1)))
	tail := largest + headerBlocksOf(preludeSize+copyEntrySize+largest*core.CRC32CSize) - 1
	return blocks + header*((blocks+per-1)/per+1) + tail
}

// LiveBlocks is the disk's fill: the live blocks the usage table counts over every segment, with
// each slot segment charged at its whole size. A slot segment is never a cleaner's victim, and its
// live slots' blocks are counted in the segments of their records, so it adds the rest.
func (l *Log) LiveBlocks() uint64 {
	var n uint64
	for i := range l.usage {
		if u := &l.usage[i]; u.State == SegmentSlot {
			n += uint64(l.sb.SegmentBlocks) - uint64(bits.OnesCount32(u.Live))*core.BlocksPerChunk
		} else {
			n += uint64(u.Live)
		}
	}
	return n
}

// SegmentCounts is a log's segments by state, the superblock's aside and the reserve among the
// free, and its used ones by live share: LiveTenths[i] counts
// those whose live blocks are at least i tenths of a segment's blocks past its header, the last
// tenth holding the full ones too. Streams are the used segments of each stream, by Stream, and
// their live blocks; RaftBlocks the live blocks of Raft blobs, which the chunk streams' count;
// SlotsInUse the chunk slots in use, of SlotsPer a slot segment holds.
type SegmentCounts struct {
	Free, Used, Quarantined, Slot uint32
	LiveTenths                    [10]uint32
	Streams                       [3]StreamCount
	RaftBlocks                    uint64
	SlotsInUse                    uint32
	SlotsPer                      uint16
}

// StreamCount is a stream's used segments and their live blocks.
type StreamCount struct {
	Used uint32
	Live uint64
}

// Segments is the log's SegmentCounts.
func (l *Log) Segments() SegmentCounts {
	c := SegmentCounts{Free: l.freeCount(), RaftBlocks: l.raft.blocks(), SlotsPer: l.slots.per}
	data := uint64(l.sb.SegmentBlocks - 1)
	for i := range l.usage {
		switch u := &l.usage[i]; u.State {
		case SegmentUsed:
			c.Used++
			c.LiveTenths[min(9, uint64(u.Live)*10/data)]++
			c.Streams[l.streams[i]].Used++
			c.Streams[l.streams[i]].Live += uint64(u.Live)
		case SegmentQuarantined:
			c.Quarantined++
		case SegmentSlot:
			c.Slot++
			c.SlotsInUse += uint32(bits.OnesCount32(u.Live))
		}
	}
	return c
}

// Room is the live blocks a log of geometry g under cfg holds outside its reserve while its
// cleaner can still free a segment, for an owner whose net-gain guard charges each moved block
// extra bytes beside its copy: with ordinary items held at the reserve, every segment but the
// superblock's, the reserve and each lane's open one is in use, and while they hold no more than
// this, one of them holds no more live blocks than a victim the guard passes. Not ok for settings
// a log refuses.
func Room(cfg Config, g Geometry, extra uint64) (uint64, bool) {
	sb := Superblock{Geometry: g}
	reserve, err := cfg.reserve(&sb)
	workers, _ := MergeWorkers(cfg.MergeWorkers)
	maxWrite := itemRecordBlocks(cfg, sb) + 1
	if err != nil || maxWrite < 3 {
		return 0, false
	}
	used := int64(g.SegmentCount) - 1 - int64(reserve) - int64(laneMeta+1+workers)
	passes := func(live uint64) bool {
		return copyCost(maxWrite, live)+(live*extra+core.BlockSize-1)/core.BlockSize+1 < uint64(g.SegmentBlocks)
	}
	lo, hi := uint64(0), uint64(g.SegmentBlocks)
	for lo < hi {
		if mid := hi - (hi-lo)/2; passes(mid) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return uint64(max(used, 0)) * lo, true
}

// RunCost is one run of an index's tree as the cleaner weighs it: its live pieces, whether a
// merge holds it, and the steps and most extra bytes per step that rewriting it takes.
type RunCost struct {
	Pieces []BlobRef
	Held   bool
	Steps  int
	Extra  uint64
}

// RewriteIn appends to pieces those of every run in costs with a live piece in segment, which a
// rewrite of each writes again, adds the steps of those no merge holds to steps and raises extra to
// theirs, and reports whether a merge holds any such run.
func RewriteIn(costs []RunCost, segment uint32, pieces []BlobRef, steps int, extra uint64) (_ []BlobRef, held bool, _ int, _ uint64) {
	for _, c := range costs {
		if !slices.ContainsFunc(c.Pieces, func(p BlobRef) bool { return p.Segment == segment }) {
			continue
		}
		if c.Held {
			held = true
			continue
		}
		pieces, steps, extra = append(pieces, c.Pieces...), steps+c.Steps, max(extra, c.Extra)
	}
	return pieces, held, steps, extra
}

// RewriteCost is what writing pieces again in steps steps costs the log in blocks at most: the
// records holding them as they lie now, header blocks included, and the tail that the largest
// leaves behind in a segment too short for it, since a record never spans two segments; and for
// each step a record header more for its blocks, extra bytes of blobs beside them, its filter
// partition and root, and a manifest as large as a snapshot listing every segment, its run and
// its bound. A piece the log does not hold counts as a record of the largest size.
func (l *Log) RewriteCost(pieces []BlobRef, steps int, extra uint64) uint64 {
	var cost, largest uint64
	for k, ref := range pieces {
		if slices.ContainsFunc(pieces[:k], func(p BlobRef) bool { return p.LSN == ref.LSN }) {
			continue
		}
		blocks := uint64(l.maxWrite)
		if i, ok := l.pieces.at[ref.LSN]; ok && l.pieces.recs[i].segment == ref.Segment {
			var end uint32
			for _, sp := range l.pieces.recs[i].spans {
				end = max(end, sp.hi)
			}
			blocks = uint64(end - ref.Block)
		}
		cost += blocks
		largest = max(largest, blocks)
	}
	if largest > 0 {
		cost += largest - 1
	}
	if steps > 0 {
		manifest := uint64(manifestFixedSize + SegmentUsageSize*int(l.sb.SegmentCount) + BlobRefSize + mergeBoundSize)
		for i := range l.state {
			manifest += uint64(manifestIndexSize + BlobRefSize*len(l.state[i].Runs) + boundsSize(l.state[i].Bounds))
		}
		cost += uint64(steps) * (l.blobBlocks(0) + l.blobBlocks(extra) + l.blobBlocks(manifest))
	}
	return cost
}

// blobBlocks is the blocks n bytes of blobs take in pieces of at most the largest a record holds,
// each in a record of its own, or a record header alone for none.
func (l *Log) blobBlocks(n uint64) uint64 {
	var blocks uint64
	for {
		k := min(n, l.maxBlob)
		var acc layoutAcc
		e := BlobEntry(BlobRun, 0, k)
		if err := acc.add(&e); err != nil {
			panic(fmt.Sprintf("disklog: a blob of the largest size does not lay out: %v", err))
		}
		lay, err := acc.layout()
		if err != nil {
			panic(fmt.Sprintf("disklog: a blob of the largest size does not lay out: %v", err))
		}
		if n -= k; n == 0 {
			if k == 0 {
				return blocks + uint64(lay.HeaderBlocks)
			}
			return blocks + lay.Blocks()
		}
		blocks += lay.Blocks()
	}
}

func copiesPerRecord(recordBlocks uint32) (per, header uint64) {
	for d := uint64(recordBlocks); d > 0; d-- {
		h := headerBlocksOf(preludeSize + d*(copyEntrySize+core.CRC32CSize))
		if d+h <= uint64(recordBlocks) {
			return d, h
		}
	}
	return 1, 1
}

// Cleanable reports whether the cleaner may take segment: used or quarantined, not the open segment of any lane nor one a round in flight writes to, with no chunk slot taken,
// and holding no record past the replay points of the oldest manifest recovery may still load,
// which replay reads before it applies anything. Before a segment header names a manifest,
// nothing is.
func (l *Log) Cleanable(segment uint32) bool {
	if st := l.usage[segment].State; segment == 0 || segment >= l.sb.SegmentCount || st != SegmentUsed && st != SegmentQuarantined || len(l.live) == 0 {
		return false
	}
	for i := range l.lanes {
		if l.lanes[i].asm.segment == segment {
			return false
		}
	}
	for i := range l.count {
		if l.round(i).segment == segment {
			return false
		}
	}
	if l.Held(segment) || int(segment) < len(l.slots.taken) && l.slots.taken[segment] != 0 {
		return false
	}
	return l.usage[segment].Newest <= l.ReplayFloor() || l.cfg.Plants.CleanableIgnoresReplay
}

// markHold keeps a segment holding a record marked in doubt, or the hole of a lost record, from the
// cleaner until the replay floor reaches until, the first LSN of the log recovery resumed: only a
// checkpoint taken since holds the doubt or the loss in the store's index, so until then a replay
// must find the mark or the hole again.
type markHold struct {
	segment uint32
	until   uint64
	// outranked is the LSN of the outranked record it is for, in a segment with no record of the log, else 0.
	outranked uint64
}

// usageRows is the segment usage table as of the durable LSN, of a manifest that replays from floor: every segment that is not free. It has
// the next edit take each segment an outranked record holds, whose row turns free with the floor.
func (l *Log) usageRows(floor uint64) []SegmentUsage {
	var rows []SegmentUsage
	for _, h := range l.marks.holds {
		if h.outranked != 0 {
			l.changed[h.segment/64] |= 1 << (h.segment % 64)
		}
	}
	for s := range l.usage {
		if u := l.usageRow(uint32(s), floor); u.State != SegmentFree {
			rows = append(rows, u)
		}
	}
	return rows
}

// usageRow is segment s's row in the table of a manifest that replays from floor. A segment that outranked records alone hold is free once floor has passed
// them, though none may open it yet: listed as used, a later start would replay its lane from there, past what was written in the segment before while
// one misread its header.
func (l *Log) usageRow(s uint32, floor uint64) SegmentUsage {
	u, last := l.usage[s], uint64(0)
	for _, h := range l.marks.holds {
		if h.segment == s && u.Newest < h.until {
			last = max(last, h.outranked)
		}
	}
	if last != 0 && last <= floor {
		u = SegmentUsage{}
	}
	u.Segment = s
	return u
}

// markState is what recovery leaves the log of the doubt marks and lost records' holes it found: their holds, and
// the newest LSN a mark names durable when neither the manifest nor a record the log keeps names it, 0 otherwise.
// Until a manifest proves that LSN the mark may be the only proof of a lost record, which rot in the mark would drop
// silently, as it reads as a torn header; so a checkpoint is due till then.
type markState struct {
	holds   []markHold
	durable uint64
}

// Held reports whether a lost record's hole or a doubt mark keeps segment from the cleaner and from slot writes until a checkpoint since the restart is named.
func (l *Log) Held(segment uint32) bool {
	return slices.ContainsFunc(l.marks.holds, func(h markHold) bool { return h.segment == segment && l.ReplayFloor() < h.until })
}

// ReplayFloor is the LSN the oldest manifest recovery may still load replays after, 0 before a
// segment header names one: a restart may replay any record past it.
func (l *Log) ReplayFloor() uint64 {
	if l.cfg.Plants.FreedByNewest {
		return l.NewestReplay()
	}
	if len(l.live) == 0 || l.live[0].pos.LSN > l.namedLSN {
		return 0
	}
	return l.live[0].replay
}

// DurableBytes is the size of the records made durable since the log opened, replay's left out.
func (l *Log) DurableBytes() uint64 { return l.durableBytes }

// NewestReplay is the newest durable manifest's oldest replay LSN, 0 before one is durable.
func (l *Log) NewestReplay() uint64 {
	if len(l.live) == 0 {
		return 0
	}
	return l.live[len(l.live)-1].replay
}

// Free frees segment once the cleaner has moved everything live out of it: it must be cleanable,
// count no live block and hold no piece. Its row turns free for the next checkpoint's edit, and
// it may be opened again at once, by the rounds waiting for room that it starts; its header stays
// until it is. A quarantined one stays closed until a named manifest, a snapshot, lists it free.
func (l *Log) Free(ctx *core.Context, segment uint32, out *Output) error {
	if !l.Cleanable(segment) || l.usage[segment].Live != 0 || l.HoldsPiece(segment) || l.HoldsManifestPiece(segment) {
		return ErrNotCleanable
	}
	quarantined := l.usage[segment].State == SegmentQuarantined
	l.usage[segment] = SegmentUsage{}
	l.changed[segment/64] |= 1 << (segment % 64)
	if quarantined {
		// Opened before then, a recovery from the manifest listing it quarantined would not read
		// the segment, here or on the previous release, which also refuses an edit turning it free.
		l.RequestSnapshot()
		l.trims.closed = append(l.trims.closed, segment)
		l.trims.waiting = append(l.trims.waiting, segment)
	} else {
		l.free[segment/64] |= 1 << (segment % 64)
		l.noteFreed(segment)
	}
	l.now, l.stood = ctx.Now, ctx.Stood
	l.startRounds(ctx, out)
	return nil
}

// RequestSnapshot makes the next checkpoint to choose its manifest write a snapshot, whatever Pebble's rule says.
func (l *Log) RequestSnapshot() { l.wantSnap = true }

// Quarantine marks a used segment quarantined, as the cleaner does with a victim holding a block
// whose checksum fails: never opened again, and reported for repair. Free, once the cleaner has
// moved everything live out of it after a repair, is all that frees it.
func (l *Log) Quarantine(segment uint32) error {
	if segment == 0 || segment >= l.sb.SegmentCount || l.usage[segment].State != SegmentUsed {
		return ErrMalformed
	}
	l.usage[segment].State = SegmentQuarantined
	l.changed[segment/64] |= 1 << (segment % 64)
	return nil
}

// replayFloor is the oldest LSN a manifest of the indexes replays from: its oldest replay LSN, or
// its base without one.
func replayFloor(m *Manifest) uint64 {
	if len(m.Indexes) == 0 {
		return m.BaseLSN
	}
	lsn := m.Indexes[0].ReplayLSN
	for _, ix := range m.Indexes[1:] {
		lsn = min(lsn, ix.ReplayLSN)
	}
	return lsn
}
