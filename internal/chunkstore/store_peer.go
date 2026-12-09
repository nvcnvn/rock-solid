package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// PeerState appends to dst what a member reports to peering of PG pg of pool's pgs PGs: each
// chunk of the PG it logged or lists, and the newest interval whose decision it persisted for the
// PG, 0 for none. A primary's gated writes and punches that wait for peering's decision, and a
// member's write behind versions its replay gated, count as logged, and as held whole up to the
// first whose records failed; its own recovery copy counts once it maps. Until every write and
// punch of the PG's chunks has its records durable or failed, and every missing list being
// persisted is resolved, it returns ErrUnresolved, since what it reports would change after.
func (s *Store) PeerState(pool core.PoolID, pg, pgs uint32, dst []ChunkPeer) ([]ChunkPeer, uint32, error) {
	if err := s.unavailable(); err != nil {
		return dst, 0, err
	}
	if core.CheckPGCount(pgs) != nil || pg >= pgs || Reserved(pool) {
		return dst, 0, ErrRange
	}
	gated := false
	for i := range s.chunks {
		cs := &s.chunks[i]
		if !cs.live || cs.pool != pool || core.PGIndexOf(cs.id.Hash(), pgs) != pg {
			continue
		}
		if len(cs.waiting) > 0 || slices.ContainsFunc(cs.pending, func(oi int32) bool { return s.ops[oi].left > 0 }) {
			return dst, 0, ErrUnresolved
		}
		gated = gated || len(cs.pending) > 0
	}
	if len(s.persists) > 0 {
		return dst, 0, ErrUnresolved
	}
	n := len(dst)
	dst = s.ix.PGChunks(dst, pool, pg, pgs)
	for i := range s.chunks {
		if cs := &s.chunks[i]; gated && cs.live && cs.pool == pool && len(cs.pending) > 0 && core.PGIndexOf(cs.id.Hash(), pgs) == pg {
			dst = s.peerGated(dst, n, cs)
		}
	}
	return s.peerDoubt(dst, n, pool, pg, pgs), s.ix.Decided(pool, pg, pgs), nil
}

// peerGated folds chunk cs's gated writes and punches into its report among dst[from:], adding
// one for a chunk the index does not hold.
func (s *Store) peerGated(dst []ChunkPeer, from int, cs *chunkState) []ChunkPeer {
	j := slices.IndexFunc(dst[from:], func(c ChunkPeer) bool { return c.Chunk == cs.id })
	if j < 0 {
		dst = append(dst, ChunkPeer{Chunk: cs.id})
		j = len(dst) - 1
	} else {
		j += from
	}
	c := &dst[j]
	c.Whole, c.Logged = s.gatedHeld(cs, c.Whole, c.Logged)
	return dst
}

// gatedHeld folds chunk cs's gated writes and punches into whole and logged, the newest version the disk holds whole
// and the newest it logged any of: whole up to the first whose records failed or a crash tore.
func (s *Store) gatedHeld(cs *chunkState, whole, logged uint64) (uint64, uint64) {
	all := true
	for _, oi := range cs.pending {
		o := &s.ops[oi]
		if o.dropped {
			continue
		}
		all = all && o.err == nil && !o.torn
		if o.req.Recover {
			// A primary's own recovery copy changes nothing it reports until it maps: the chunk stays listed until then.
			continue
		}
		if all {
			whole = max(whole, o.version)
		}
		if o.holdsVersion() {
			logged = max(logged, o.version)
		}
	}
	return whole, logged
}

// LoggedAbove reports whether the disk logged any of a version of chunk c of pool above the one its index maps, gated,
// folded in as peering reports it: its mapped image is then not the newest it holds.
func (s *Store) LoggedAbove(pool core.PoolID, c core.ChunkID) bool {
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	if !ok {
		return false
	}
	ch, _ := s.ix.Chunk(pool, c)
	_, logged := s.gatedHeld(&s.chunks[ci], 0, ch.Version)
	return logged > ch.Version
}

// Settled is the version a member settles chunk c of pool at once it persisted a decision: its newest ordered if the
// decision lists the chunk, whose persist dropped every version above the listed one, else its newest whole, as it
// reported it to peering, so that it drops the part of a later version a crash or a failed write left.
func (s *Store) Settled(pool core.PoolID, c core.ChunkID) uint64 {
	ch, _ := s.ix.Chunk(pool, c)
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	if !ok || ch.ListedIn != 0 || s.plant.settleTorn {
		return s.Newest(pool, c)
	}
	whole, _ := s.gatedHeld(&s.chunks[ci], ch.Whole, 0)
	return whole
}

// wholeHeld is the newest version of a chunk's held items run, in log order, that the run holds whole, with every one
// before it: a crash tore the version after. With settleTorn it is the newest of any.
func wholeHeld(run []item, settleTorn bool) uint64 {
	var keep uint64
	whole := true
	for k := 0; k < len(run); {
		v, last := run[k].entry.Version, false
		for ; k < len(run) && run[k].entry.Version == v; k++ {
			last = last || run[k].entry.Last
		}
		if whole = whole && (last || settleTorn); whole {
			keep = max(keep, v)
		}
	}
	return keep
}

// gateFailed keeps the records of failed ungated op o gated and torn, as replay keeps a crash's, for the next decision
// to settle, when some are durable and replay would hold them, and answers its client: mapped, they would leave the
// disk holding no version whole while it reports the one below as whole.
func (s *Store) gateFailed(o *op, out *Output) {
	if o.req.Gated || o.req.Recover || s.rec != nil || !o.holdsVersion() || !s.gates(&o.items[len(o.items)-1].entry) {
		return
	}
	out.Replies = append(out.Replies, Reply{ID: o.req.ID, Version: o.version, Err: o.err})
	o.req.Gated, o.torn, o.answered, o.err = true, true, true, nil
	for j := range o.items {
		if it := &o.items[j]; it.state == itemDurable {
			s.unmappedLive(it, -1)
			// A slot write is its op's last item, so only a failed log leaves one durable in a failed op.
			s.pinSlot(it)
		}
	}
}

// gates reports whether replay holds entry e back: a write, punch or writer of an interval at or past the
// newest decision the disk persisted for a PG holding its chunk, at any PG count.
func (s *Store) gates(e *disklog.Entry) bool {
	if !heldKind(e.Kind) || s.plant.mapOnReplay {
		return false
	}
	// ponytail: up to 32 index lookups per replayed entry; cache per PG if replay time matters.
	const finest = 1 << 31
	d := s.ix.Decided(e.Pool, core.PGIndexOf(e.Chunk.Hash(), finest), finest)
	return d != 0 && intervalOf(e.Version) >= d
}

// doubted keeps the chunk writes replay dropped as a torn tail, as items of their versions, but for those of an
// interval before the newest decision the disk persisted for their PG: written after that marker, such a write is a
// recovery's copy of a version the decision settled, and the chunk stays listed for it.
func (s *Store) doubted(es []disklog.Entry) []item {
	d := s.doubt[:0]
	const finest = 1 << 31
	for _, e := range es {
		if intervalOf(e.Version) >= s.ix.Decided(e.Pool, core.PGIndexOf(e.Chunk.Hash(), finest), finest) {
			d = append(d, item{entry: e})
		}
	}
	return d
}

// undoubt forgets the versions in doubt of the PG whose decision marker e the disk persisted: the
// decision kept such a version and lists the chunk for it, or dropped it.
func (s *Store) undoubt(e *disklog.Entry) {
	if e.Kind != disklog.EntryDecision {
		return
	}
	s.doubt = slices.DeleteFunc(s.doubt, func(it item) bool {
		return it.entry.Pool == e.Pool && core.PGIndexOf(it.entry.Chunk.Hash(), uint32(e.Length)) == e.Owner
	})
}

// peerDoubt folds the versions in doubt of PG pg into its report among dst[from:], adding one for a
// chunk the report does not name.
func (s *Store) peerDoubt(dst []ChunkPeer, from int, pool core.PoolID, pg, pgs uint32) []ChunkPeer {
	for i := range s.doubt {
		e := &s.doubt[i].entry
		if e.Pool != pool || core.PGIndexOf(e.Chunk.Hash(), pgs) != pg {
			continue
		}
		j := slices.IndexFunc(dst[from:], func(c ChunkPeer) bool { return c.Chunk == e.Chunk })
		if j < 0 {
			dst = append(dst, ChunkPeer{Chunk: e.Chunk})
			j = len(dst) - 1 - from
		}
		dst[from+j].Doubt = max(dst[from+j].Doubt, e.Version)
	}
	return dst
}
