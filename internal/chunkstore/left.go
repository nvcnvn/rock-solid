package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// dropLeft drops the store's gated versions of each PG the table no longer names this disk in, as a decision keeping none of them would: peering and recovery reach only disks it names (PGEntry.Names), so no decision of the PG comes here again, and gated they would hold the replay point and their segments for good. A chunk whose records are not yet resolved, or a store still replaying, waits for a later drain.
func (r *Replica) dropLeft(ctx *core.Context) {
	r.leftDue = !r.st.Serving()
	if r.leftDue || r.plant.leftNeverSettles {
		return
	}
	r.pending = r.st.Unsettled(r.pending[:0])
	for _, c := range r.pending {
		if pg, ok := r.pgOf(c); !ok || r.names(pg) {
			continue
		}
		if err := r.st.DropLeft(ctx, c.Pool, c.Chunk, &r.sout); err != nil {
			r.leftDue = true
		} else {
			r.leftDropped++
			if !r.plant.silentAnswer {
				r.pager.answerNo++
			}
		}
	}
}

// names reports whether the table names this disk in PG pg (PGEntry.Names); a PG it lacks counts as naming it.
func (r *Replica) names(pg core.PGID) bool {
	_, e := r.table.entry(pg)
	if e == nil {
		return true
	}
	return slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == r.cfg.Disk }) ||
		!r.plant.settleLeftEarly && slices.Contains(r.leftBy(e), r.cfg.Disk)
}

// leftBy returns the disks e names that are no member: those its PG left since it last recovered, and in its past intervals.
func (r *Replica) leftBy(e *PGEntry) []uint32 {
	left := e.Left
	if r.plant.forgetLeftAtActivation {
		left = nil
	}
	for _, p := range e.Past {
		left = leftSince(left, p.Members, e.Members)
	}
	return left
}
