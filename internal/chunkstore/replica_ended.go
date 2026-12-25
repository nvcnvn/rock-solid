package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// endedDrop is the newest peering of a PG this disk answered: the version of the session table whose ended punches it last dropped for it (Store.DropEnded),
// whether it gave the last page, and whether it dropped something since, which that whole answer may have named.
type endedDrop struct {
	peeringID
	pg        core.PGID
	sessions  uint64
	whole     bool
	takenBack bool
}

func (r *Replica) endedOf(pg core.PGID) (int, bool) {
	return slices.BinarySearchFunc(r.pager.ended, pg, func(e endedDrop, pg core.PGID) int { return comparePG(e.pg, pg) })
}

// dropEnded drops the PG's ended punches before a page of the answer to ask a is given, and reports whether there were any. It looks once an answer, and again only
// when a newer session table came between two pages: the store orders no punch its table has ended, so no other comes to be. What it drops an earlier page
// may have named, so the answer is numbered anew. The store has just given a page, so every record of the PG is resolved.
func (r *Replica) dropEnded(ctx *core.Context, a *peerAsk, pgs uint32) bool {
	i, ok := r.endedOf(a.pg)
	if !ok {
		r.pager.ended = slices.Insert(r.pager.ended, i, endedDrop{pg: a.pg})
	}
	d := &r.pager.ended[i]
	if q := (peeringID{a.peer, a.id}); d.peeringID != q {
		*d = endedDrop{peeringID: q, pg: a.pg}
	} else if d.sessions == r.st.fence.Version {
		return false
	}
	d.sessions = r.st.fence.Version
	if !r.st.DropEnded(ctx, a.pg.Pool, a.pg.Index, pgs, &r.sout) {
		return false
	}
	d.takenBack = d.takenBack || d.whole
	if !r.plant.silentAnswer {
		r.pager.answerNo++
	}
	return true
}

// tookBack reports whether this disk dropped something after it gave peering q its whole answer, as a primary asks again for a page that was slow to come: the
// list q makes from that answer counts on what is no longer here.
func (r *Replica) tookBack(pg core.PGID, q peeringID) bool {
	i, ok := r.endedOf(pg)
	return ok && r.pager.ended[i].peeringID == q && r.pager.ended[i].takenBack && !r.plant.listTakenBack
}
