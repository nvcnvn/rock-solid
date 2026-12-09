package chunkstore

import (
	"bytes"
	"encoding/binary"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// ScrubTimer is the timer on which a store's scrub takes its share of reads.
const ScrubTimer core.TimerID = 0x73637262

// DefaultScrubPeriod is scrub_period: every live block is read once a week, Ceph's deep-scrub interval.
const DefaultScrubPeriod = core.Tick(7 * 24 * 3600 * 1_000_000)

// scrubTick is how often the scrub earns its reads.
const scrubTick = core.Tick(1_000_000)

// ScrubStats is the scrub's progress: whole passes since the store opened, blocks read in the
// current pass, and when the last whole pass ended, 0 before one.
type ScrubStats struct {
	Passes    uint32
	Blocks    uint64
	PassEnded core.Tick
}

// scrub reads every chunk's live map in key order from start, at, the chunk key it reads next,
// wrapping once past the last; one chunk at a time, op while busy. credit is in block-ticks: a
// tick earns the live blocks times the tick, a chunk read costs its blocks times the period.
type scrub struct {
	armed, started, wrapped, busy bool
	start, at                     []byte
	op                            int32
	credit                        int64
	exts                          []Extent
	stats                         ScrubStats
}

// ScrubStats is the scrub's progress.
func (s *Store) ScrubStats() ScrubStats { return s.scrub.stats }

// armScrub arms ScrubTimer unless it is armed, first choosing where the scrub starts at random by
// the log ID and the time, so a store restarted more often than the period still reads every
// chunk as often.
func (s *Store) armScrub(ctx *core.Context) {
	sc := &s.scrub
	if s.cfg.ScrubPeriod == 0 || sc.armed {
		return
	}
	if !sc.started {
		h := (s.sb.LogID ^ uint64(ctx.Now)) * 0x9e3779b97f4a7c15
		h ^= h >> 31
		pools := s.ix.PoolsLive(nil)
		var pool core.PoolID
		if len(pools) > 0 {
			pool = pools[h%uint64(len(pools))].Pool
		}
		sc.start = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(sc.start[:0], uint32(pool)), h)
		sc.at, sc.started = append(sc.at[:0], sc.start...), true
	}
	sc.armed = true
	s.lout.Actions = append(s.lout.Actions, core.Action{Kind: core.ActSetTimer, Timer: ScrubTimer, At: ctx.Now + scrubTick})
}

// scrubTick earns a tick's reads, holding at most one tick's unspent, and reads.
func (s *Store) scrubTick(ctx *core.Context, out *Output) {
	sc := &s.scrub
	sc.armed = false
	if s.phase != serving {
		return
	}
	earned := int64(s.log.LiveBlocks()) * int64(scrubTick)
	sc.credit = min(sc.credit+earned, earned)
	s.scrubStep(ctx, out)
}

// scrubStep reads the next chunks while credit is left, none while the cleaner is short of room.
func (s *Store) scrubStep(ctx *core.Context, out *Output) {
	sc := &s.scrub
	for budget := 64; budget > 0 && !sc.busy && sc.credit > 0 && s.phase == serving && !s.roomShort(); budget-- {
		c, ok := s.nextScrubChunk(ctx)
		if !ok {
			return
		}
		if !s.startScrub(ctx, c) {
			return
		}
	}
}

// nextScrubChunk is the chunk the scrub reads next, moving past it, and ends a pass on reaching
// the start again; false for none.
func (s *Store) nextScrubChunk(ctx *core.Context) (PoolChunk, bool) {
	sc, x := &s.scrub, s.ix
	for range 2 {
		x.tree.Iter(&x.it)
		for x.it.SeekGE(sc.at) {
			k := x.it.Key()
			pool := core.PoolID(binary.BigEndian.Uint32(k))
			if Reserved(pool) || len(k) < chunkKeySize {
				sc.at = binary.BigEndian.AppendUint32(sc.at[:0], uint32(pool)+1)
				if uint32(pool)+1 == 0 {
					break
				}
				continue
			}
			if sc.wrapped && bytes.Compare(k[:chunkKeySize], sc.start) >= 0 {
				s.passEnded(ctx)
			}
			sc.at = append(sc.at[:0], k[:chunkKeySize]...)
			increment(sc.at)
			return PoolChunk{pool, core.ChunkIDFromBytes([core.ChunkIDSize]byte(k[12:chunkKeySize]))}, true
		}
		if sc.wrapped {
			s.passEnded(ctx)
		}
		sc.at, sc.wrapped = sc.at[:0], true
	}
	return PoolChunk{}, false
}

func (s *Store) passEnded(ctx *core.Context) {
	sc := &s.scrub
	sc.wrapped = false
	sc.stats.Passes++
	sc.stats.Blocks, sc.stats.PassEnded = 0, ctx.Now
}

// startScrub reads chunk c's live map, reporting whether the scrub may go on to the next chunk
// now: it read nothing, the chunk being listed or holding no block on the disk.
func (s *Store) startScrub(ctx *core.Context, c PoolChunk) bool {
	sc := &s.scrub
	if ch, _ := s.ix.Chunk(c.Pool, c.Chunk); ch.ListedIn != 0 {
		return true
	}
	sc.exts = s.ix.overlapping(sc.exts[:0], c.Pool, c.Chunk, 0, 0, core.BlocksPerChunk)
	first, end, blocks := core.BlocksPerChunk, 0, 0
	for _, e := range sc.exts {
		if e.LBA != 0 {
			first, end, blocks = min(first, int(e.First)), max(end, e.end()), blocks+int(e.Count)
		}
	}
	if blocks == 0 {
		return true
	}
	buf, err := ctx.Pool.Alloc((end - first) * core.BlockSize)
	if err != nil {
		return false
	}
	oi := s.newOp(opRead, Request{Pool: c.Pool, Chunk: c.Chunk, Off: uint32(first) * core.BlockSize, Len: uint32(end-first) * core.BlockSize})
	s.ops[oi].buf = buf
	sc.op, sc.busy = oi, true
	sc.credit -= int64(blocks) * int64(s.cfg.ScrubPeriod)
	sc.stats.Blocks += uint64(blocks)
	for _, e := range sc.exts {
		if e.LBA == 0 {
			continue
		}
		if err := s.startFetch(ctx, oi, e.First, e.Count, e); err != nil {
			s.ops[oi].err = err
			break
		}
	}
	if s.ops[oi].reads == 0 {
		ctx.Pool.Free(buf)
		s.freeOp(oi)
		sc.busy = false
	}
	return false
}

// scrubbed ends the scrub's chunk read and goes on.
func (s *Store) scrubbed(ctx *core.Context, out *Output) {
	sc := &s.scrub
	ctx.Pool.Free(s.ops[sc.op].buf)
	s.freeOp(sc.op)
	sc.busy = false
	s.scrubStep(ctx, out)
}
