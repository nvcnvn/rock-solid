package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// parkFor is how long a message waits for a table before the replica refuses it, if a client's, or
// drops it: an epoch no table reaches, which no legal client names, would hold its pool buffer for
// good. It outlasts a control-plane election by several seconds, so a late table rarely costs one.
const parkFor = 8 * RetryAfter

// maxTableWaits is how many messages wait for a placement table newer than the replica's before it
// refuses or drops more; past parkShare of the loop's pool in the buffers every parked message holds,
// it refuses or drops one more that holds a buffer. A write carries up to a chunk, 4 MiB, so the count
// alone would let 16 forged writes fill a device loop's 64 MiB pool. The client writes every lead
// holds take at most parkShare of the pool too, past which a write that would be held is refused.
const (
	maxTableWaits = 64
	parkShare     = 4
)

// SettleTimer is the timer on which a primary refuses a client's read that waited settleFor for older writes of its chunk.
const SettleTimer core.TimerID = 0x73746c65

// settleFor is how long settleFirst has a read wait: 50 ms. Its client counts the read's bytes against its link's room until an
// answer, so reads that waited as long as a write of a silent member would keep those of healthy PGs from the node.
const settleFor = core.Tick(50_000)

// parkedMsg is a message waiting for a table: epoch is the placement table's it waits for, kind and
// id the request's, at when it first waited, or ask the FetchSessions it first waited on for a session
// table; chunk and version name a member's write, whose resend replaces its copy.
type parkedMsg struct {
	epoch   uint64
	kind    Kind
	id      core.RequestID
	at      core.Tick
	ask     uint64
	chunk   PoolChunk
	version uint64
	peer    core.NodeID
	msg     core.Msg
}

// park keeps a message tagged with a newer table than the replica holds until it has one at least as new as the
// sender's; a retry of a request parked from the same peer replaces its copy, so retries hold one buffer, and
// keeps its wait's start. Past the bounds of maxTableWaits, or once the message waited parkFor, it reports false for the
// caller to refuse a client's write or read, and drops any other as the network may: its sender sends it again.
func (r *Replica) park(ctx *core.Context, ev *core.Event, epoch uint64, out *ReplicaOutput) bool {
	frame, _ := Frame(ctx.Pool, &ev.Msg)
	p := parkedMsg{epoch: epoch, kind: Kind(frame[1]), id: core.RequestID(le.Uint64(frame[2:])), at: ctx.Now, peer: ev.Peer, msg: ev.Msg}
	i := slices.IndexFunc(r.parked, func(q parkedMsg) bool { return q.ask == 0 && q.peer == p.peer && q.kind == p.kind && q.id == p.id })
	switch {
	case r.expiring || i < 0 && (r.tableWaits() >= maxTableWaits || ev.Msg.Buf != core.NoBuf && r.parkedBytes(ctx)+len(ctx.Pool.Bytes(ev.Msg.Buf)) > ctx.Pool.Size()/parkShare):
		if p.kind == KindWrite || p.kind == KindPunch || p.kind == KindRead {
			return false
		}
		freeBuf(ctx, ev.Msg.Buf)
		return true
	case i >= 0:
		p.at = r.parked[i].at
		freeBuf(ctx, r.parked[i].msg.Buf)
		r.parked[i] = p
	default:
		r.parked = append(r.parked, p)
	}
	r.fetch(epoch, false, out)
	return true
}

// expire takes again each message that has waited parkFor for a table, for park to refuse or drop it.
func (r *Replica) expire(ctx *core.Context, out *ReplicaOutput) {
	parked := r.parked
	r.parked = nil
	r.expiring = true
	for _, p := range parked {
		if p.ask != 0 || p.epoch <= r.table.Epoch || ctx.Now-p.at < parkFor {
			r.parked = append(r.parked, p)
			continue
		}
		ev := core.Event{Kind: core.EvNetRecv, Peer: p.peer, Msg: p.msg}
		r.recv(ctx, &ev, out)
	}
	r.expiring = false
}

func (r *Replica) tableWaits() int {
	n := 0
	for _, p := range r.parked {
		if p.ask == 0 {
			n++
		}
	}
	return n
}

// parkedBytes is the pool bytes the parked messages' buffers hold.
func (r *Replica) parkedBytes(ctx *core.Context) int {
	n := 0
	for _, p := range r.parked {
		if p.msg.Buf != core.NoBuf {
			n += len(ctx.Pool.Bytes(p.msg.Buf))
		}
	}
	return n
}

// heldBytes is the pool bytes the client writes every lead holds take.
func (r *Replica) heldBytes(ctx *core.Context) int {
	n := 0
	for i := range r.leads {
		for _, h := range r.leads[i].held {
			if h.msg.Buf != core.NoBuf {
				n += len(ctx.Pool.Bytes(h.msg.Buf))
			}
		}
	}
	return n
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
// again replaces the one waiting. A read that waited settleFor is refused, which it reports as parked too: its client asks again.
func (r *Replica) settleFirst(ctx *core.Context, ev *core.Event, rd *Read, out *ReplicaOutput) bool {
	if rd.Floor == 0 || r.plant.readUnsettled || !r.orderedBelow(PoolChunk{rd.PG.PG.Pool, rd.Chunk}, rd.Floor) {
		return false
	}
	p := parkedMsg{kind: KindRead, id: rd.ID, at: ctx.Now, peer: ev.Peer, msg: ev.Msg}
	if r.retaken != nil {
		p.at = r.retaken.at
	}
	if ctx.Now-p.at >= settleFor {
		freeBuf(ctx, ev.Msg.Buf)
		rp := r.refusal(rd.PG.PG)
		rp.Kind = KindReadReply
		r.answer(ctx, ev.Peer, rd.ID, &rp, core.NoBuf, out)
		return true
	}
	if i := slices.IndexFunc(r.settling, func(q parkedMsg) bool { return q.peer == p.peer && q.id == p.id }); i >= 0 {
		freeBuf(ctx, r.settling[i].msg.Buf)
		p.at = r.settling[i].at
		r.settling[i] = p
	} else {
		r.settling = append(r.settling, p)
	}
	if r.settleAt == 0 {
		r.settleAt = p.at + settleFor
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: SettleTimer, At: r.settleAt})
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
	for i := range waiting {
		r.retaken = &waiting[i]
		ev := core.Event{Kind: core.EvNetRecv, Peer: r.retaken.peer, Msg: r.retaken.msg}
		r.recv(ctx, &ev, out)
	}
	r.retaken = nil
	return len(r.settling) < len(waiting)
}
