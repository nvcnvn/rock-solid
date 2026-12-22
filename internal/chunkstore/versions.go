package chunkstore

import (
	"cmp"
	"math"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// intervalVersion is the version after newest in a PG's interval: interval.1 above an earlier interval's version, else newest plus one, unless the counter is spent or newest is from a later interval.
func intervalVersion(newest uint64, interval uint32) (uint64, bool) {
	switch k := uint32(newest >> 32); {
	case k < interval:
		return MakeVersion(interval, 1), true
	case k > interval || uint32(newest) == math.MaxUint32:
		return 0, false
	}
	return newest + 1, true
}

func (s *Store) nextVersion(newest uint64) uint64 {
	interval, counter := uint32(newest>>32), uint32(newest)
	if interval < s.interval {
		return MakeVersion(s.interval, 1)
	}
	if counter == math.MaxUint32 {
		s.interval = interval + 1
		return MakeVersion(s.interval, 1)
	}
	s.interval = interval
	return newest + 1
}

func (o *op) holdsVersion() bool {
	for j := range o.items {
		if it := &o.items[j]; it.state == itemDurable && it.entry.Kind != disklog.EntryFreeze && it.entry.Kind != disklog.EntryWriter && it.entry.Kind != disklog.EntryResend {
			return true
		}
	}
	return false
}

// giveBack returns failed op o's unheld number: to the chunk when it is still the newest, else to
// the op after it, which then skips it, so a number a later op holds is never taken again.
func (s *Store) giveBack(cs *chunkState, o *op) {
	if cs.version == o.version {
		cs.version = o.prevVer
	}
	for _, pi := range cs.pending {
		if p := &s.ops[pi]; p.prevVer == o.version {
			p.prevVer = o.prevVer
		}
	}
}

// memberFailed notes that op o failed if it is a member's, so the chunk's later versions of its interval are refused from then on.
func (s *Store) memberFailed(o *op) {
	if cs := &s.chunks[o.chunk]; o.req.Version != 0 && (cs.failed == 0 || o.req.Version < cs.failed) {
		cs.failed = o.req.Version
	}
}

// Newest is chunk c of pool's newest ordered version, counting the versions a member was handed and has yet to order and a primary's versions whose records failed, whose numbers are never given again: not the newest version the disk holds whole.
func (s *Store) Newest(pool core.PoolID, c core.ChunkID) uint64 {
	pool = cmp.Or(s.plant.heldPool, pool)
	if ci, ok := s.chunkOf[PoolChunk{pool, c}]; ok {
		cs := &s.chunks[ci]
		v := cs.version
		for _, oi := range cs.waiting {
			v = max(v, s.ops[oi].req.Version)
		}
		return v
	}
	if s.unavailable() != nil {
		return 0
	}
	ch, _ := s.ix.Chunk(pool, c)
	return ch.Version
}

// Whole is the newest version of chunk c of pool the disk holds whole, mapped or gated: none for a chunk logged after a lost record while its PG is lost, which peering reports whole at no version, and none while the store does not serve.
func (s *Store) Whole(pool core.PoolID, c core.ChunkID) uint64 {
	pool = cmp.Or(s.plant.heldPool, pool)
	if s.unavailable() != nil || s.lostAfter(pool, c) {
		return 0
	}
	ch, _ := s.ix.Chunk(pool, c)
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	if !ok {
		return ch.Whole
	}
	whole, _ := s.gatedHeld(&s.chunks[ci], ch.Whole, ch.Version)
	return whole
}

func (s *Store) lostAfter(pool core.PoolID, c core.ChunkID) bool {
	const finest = 1 << 31
	if len(s.lost.after) == 0 || !s.LostPG(pool, core.PGIndexOf(c.Hash(), finest), finest) {
		return false
	}
	for i := range s.lost.after {
		if e := &s.lost.after[i]; e.Pool == pool && e.Chunk == c {
			return true
		}
	}
	return false
}
