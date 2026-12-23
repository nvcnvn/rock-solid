package node

import (
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// checkDecided checks invSwarmDecided every 200 us, over the PGs that became active since: a primary active earlier serves
// what a crash of it makes the next peering decide otherwise.
func (w *swarmRun) checkDecided() {
	if w.s.Time() < w.checkAt || w.decidedErr != nil {
		return
	}
	w.checkAt = w.s.Time() + 200
	w.running(func(r *chunkstore.Replica) {
		pt := r.Table().Pools
		if len(pt) == 0 {
			return
		}
		for i := range pt[0].PGs {
			e, at := &pt[0].PGs[i], [2]uint32{r.Disk(), uint32(i)}
			if w.activeIn[at] == e.Interval {
				continue
			}
			if ld, ok := r.Lead(core.PGID{Pool: runPool, Index: uint32(i)}, e.Interval); !ok || !ld.Active {
				continue
			}
			w.activeIn[at] = e.Interval
			w.running(func(m *chunkstore.Replica) {
				up := slices.ContainsFunc(e.Members, func(x chunkstore.Member) bool { return x.Disk == m.Disk() && x.Mark == chunkstore.MarkUp })
				if n := m.Store().Decided(runPool, uint32(i), uint32(len(pt[0].PGs))); up && n != 0 && n < e.Interval {
					w.decidedErr = fmt.Errorf("at %d disk %d has PG %d active in interval %d, and disk %d holds the decision of %d", w.s.Time(), r.Disk(), i, e.Interval, m.Disk(), n)
				}
			})
		}
	})
}

// running calls f with each replica of a node that is up.
func (w *swarmRun) running(f func(r *chunkstore.Replica)) {
	for _, sr := range w.ns {
		if !w.s.Node(sr.id).Up() {
			continue
		}
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Replica() != nil {
				f(d.Replica())
			}
		}
	}
}
