package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// dropRecoveries drops the recoveries, lists and covers of the PGs whose interval this disk no
// longer leads in, as a table changes, and the covers of gone, the leads of pools that split: the
// next interval peers and lists again. The store maps this disk's own copies of them (LandCopy). It follows dropWaiting, whose store calls may order a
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
	r.recs = slices.DeleteFunc(r.recs, func(rc recovery) bool {
		if i := r.lead(rc.pg); i >= 0 && r.leads[i].interval == rc.interval {
			return false
		}
		if q, ok := r.reqIndex(rc.req); ok && rc.req != 0 && !r.plant.lateCopyListed {
			r.st.LandCopy(ctx, rc.pg.Pool, r.reqs[q].chunk, rc.req, &r.sout)
		}
		return true
	})
}

// LandCopy maps this disk's own copy of chunk c, recovery write id, once its records are durable, for a primary whose
// interval ended first: whatever later intervals decide, a restart's replay maps it. One logged under a version of its own
// interval stays gated, as a decision may drop that version and the copied blocks with it.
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
