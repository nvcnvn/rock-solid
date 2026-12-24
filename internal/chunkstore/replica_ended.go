package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// endedDrop is the peering for whose answer this disk last dropped the PG's ended punches (Store.DropEnded), and the version of the session table that named them.
type endedDrop struct {
	peeringID
	pg       core.PGID
	sessions uint64
}

// dropEnded drops the PG's ended punches before a page of the answer to ask a is given, and reports whether there were any. It looks once an answer, and again only
// when a newer session table came between two pages: the store orders no punch its table has ended, so no other comes to be. What it drops an earlier page
// may have named, so the answer is numbered anew. The store has just given a page, so every record of the PG is resolved.
func (r *Replica) dropEnded(ctx *core.Context, a *peerAsk, pgs uint32) bool {
	d := endedDrop{peeringID{a.peer, a.id}, a.pg, r.st.fence.Version}
	i, ok := slices.BinarySearchFunc(r.pager.ended, a.pg, func(e endedDrop, pg core.PGID) int { return comparePG(e.pg, pg) })
	switch {
	case !ok:
		r.pager.ended = slices.Insert(r.pager.ended, i, d)
	case r.pager.ended[i] == d:
		return false
	default:
		r.pager.ended[i] = d
	}
	if !r.st.DropEnded(ctx, a.pg.Pool, a.pg.Index, pgs, &r.sout) {
		return false
	}
	if !r.plant.silentAnswer {
		r.pager.answerNo++
	}
	return true
}
