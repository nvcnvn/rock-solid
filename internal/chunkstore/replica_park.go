package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// park keeps a message tagged with a newer table than the replica holds until it has one at least as new as the
// sender's; a retry of a request parked from the same peer replaces its copy, so retries hold one buffer.
func (r *Replica) park(ctx *core.Context, ev *core.Event, epoch uint64, out *ReplicaOutput) {
	frame, _ := Frame(ctx.Pool, &ev.Msg)
	p := parkedMsg{epoch: epoch, kind: Kind(frame[1]), id: core.RequestID(le.Uint64(frame[2:])), peer: ev.Peer, msg: ev.Msg}
	if i := slices.IndexFunc(r.parked, func(q parkedMsg) bool { return q.ask == 0 && q.peer == p.peer && q.kind == p.kind && q.id == p.id }); i >= 0 {
		freeBuf(ctx, r.parked[i].msg.Buf)
		r.parked[i] = p
	} else {
		r.parked = append(r.parked, p)
	}
	r.fetch(epoch, false, out)
}

// unpark takes again each parked message the replica's tables are now new enough for; one that
// waited on the session table and still does parks again.
func (r *Replica) unpark(ctx *core.Context, out *ReplicaOutput) {
	parked := r.parked
	r.parked = nil
	for _, p := range parked {
		if p.epoch > r.table.Epoch {
			r.parked = append(r.parked, p)
			continue
		}
		ev := core.Event{Kind: core.EvNetRecv, Peer: p.peer, Msg: p.msg}
		r.unparked = p.ask
		r.recv(ctx, &ev, out)
	}
	r.unparked = 0
}

// parkSessions keeps ev, a write to chunk k at version from a session newer than the store's session
// table, a client's write or read whose floor is above that table, or a recovery read at a store
// holding none, until the replica holds a table that knows it, a member's resent write replacing its
// copy. It reports false, for the caller to refuse ev, once a table read since it first waited has
// answered, or when maxSessionWaits messages already wait.
func (r *Replica) parkSessions(ctx *core.Context, ev *core.Event, k PoolChunk, version uint64, out *ReplicaOutput) bool {
	if r.unparked != 0 && r.unparked <= r.answered {
		return false
	}
	i := -1
	if version != 0 {
		i = slices.IndexFunc(r.parked, func(p parkedMsg) bool { return p.ask != 0 && p.chunk == k && p.version == version })
	}
	p := parkedMsg{ask: r.unparked, chunk: k, version: version, peer: ev.Peer, msg: ev.Msg}
	switch {
	case i >= 0:
		p.ask = r.parked[i].ask
		freeBuf(ctx, r.parked[i].msg.Buf)
		r.parked[i] = p
	case r.sessionWaits() >= maxSessionWaits:
		return false
	default:
		if p.ask == 0 {
			r.sessionAsk++
			p.ask = r.sessionAsk
		}
		r.parked = append(r.parked, p)
	}
	r.wantSessions, out.FetchSessions = true, r.sessionAsk
	return true
}

// settleFirst parks rd, a client's read at a primary, while a version of its chunk that the store ordered
// on a session table older than rd's floor has neither committed nor failed: such a version may be a fenced
// lock holder's write, which commits after the lock's next holder would have read around it. A copy sent
// again replaces the one waiting.
func (r *Replica) settleFirst(ctx *core.Context, ev *core.Event, rd *Read) bool {
	if rd.Floor == 0 || r.plant.readUnsettled || !r.orderedBelow(PoolChunk{rd.PG.PG.Pool, rd.Chunk}, rd.Floor) {
		return false
	}
	p := parkedMsg{kind: KindRead, id: rd.ID, peer: ev.Peer, msg: ev.Msg}
	if i := slices.IndexFunc(r.settling, func(q parkedMsg) bool { return q.peer == p.peer && q.id == p.id }); i >= 0 {
		freeBuf(ctx, r.settling[i].msg.Buf)
		r.settling[i] = p
	} else {
		r.settling = append(r.settling, p)
	}
	return true
}

func (r *Replica) orderedBelow(k PoolChunk, floor uint64) bool {
	for i := range r.vers {
		if v := &r.vers[i]; v.u.PG.PG.Pool == k.Pool && v.u.Chunk == k.Chunk && v.ordered && !v.done && v.sessions < floor {
			return true
		}
	}
	return false
}

// retakeSettled takes again each read settleFirst parked, and reports whether one of them no longer waits.
func (r *Replica) retakeSettled(ctx *core.Context, out *ReplicaOutput) bool {
	waiting := r.settling
	r.settling = nil
	for _, p := range waiting {
		ev := core.Event{Kind: core.EvNetRecv, Peer: p.peer, Msg: p.msg}
		r.recv(ctx, &ev, out)
	}
	return len(r.settling) < len(waiting)
}
