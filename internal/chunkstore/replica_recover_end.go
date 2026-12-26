package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// dropRecoveries drops the recoveries, lists and covers of the PGs whose interval this disk no
// longer leads in, as a table changes, and the covers of gone, the leads of pools that split: the
// next interval peers and lists again. It follows dropWaiting, whose store calls may order a
// recovery write the store held, which must find its chunk's cover.
func (r *Replica) dropRecoveries(ctx *core.Context, old, gone []lead) {
	uncover := func(l lead) {
		for _, t := range l.todo {
			if t.targets != 0 {
				r.st.Uncover(l.pg.Pool, t.chunk)
			}
		}
	}
	for _, l := range old {
		if i := r.lead(l.pg); i < 0 || r.leads[i].interval != l.interval {
			uncover(l)
		}
	}
	for _, l := range gone {
		uncover(l)
	}
	ended := func(pg core.PGID, interval uint32) bool {
		i := r.lead(pg)
		return i < 0 || r.leads[i].interval != interval
	}
	r.recs = slices.DeleteFunc(r.recs, func(rc recovery) bool { return ended(rc.pg, rc.interval) })
	r.landCopies(ctx, func(q *storeReq) bool {
		return ended(q.pg, q.interval) || slices.ContainsFunc(gone, func(l lead) bool { return l.pg.Pool == q.pg.Pool })
	})
}

// landCopies has the store map this disk's own copies whose interval ended. It goes by the store's requests, not by r.recs: a member
// that refused its copy ended the recovery earlier, while this disk's copy stayed gated in the store.
func (r *Replica) landCopies(ctx *core.Context, ended func(q *storeReq) bool) {
	if r.plant.lateCopyListed {
		return
	}
	for i := range r.reqs {
		if q := &r.reqs[i]; q.kind == reqRecover && ended(q) {
			r.st.LandCopy(ctx, q.pg.Pool, q.chunk, q.id, &r.sout)
		}
	}
}

// LandCopy maps this disk's own copy of chunk c, recovery write id, once its records are durable, for a primary whose
// interval ended first: whatever later intervals decide, a restart's replay maps it. Only the plants that let a lister order
// writes log one under a version of its own interval, which a decision may drop. No test holds the checks of id and version: a
// chunk has one recovery write at a time.
func (s *Store) LandCopy(ctx *core.Context, pool core.PoolID, c core.ChunkID, id uint64, out *Output) {
	ci, ok := s.chunkOf[PoolChunk{pool, c}]
	if !ok {
		return
	}
	for _, oi := range s.chunks[ci].pending {
		if o := &s.ops[oi]; o.req.ID == id && o.req.Recover && !o.req.Relay && intervalOf(o.version) < o.req.Interval {
			o.committed = true
		}
	}
	s.mapResolved(ctx, ci, out)
}
