package chunkstore

import (
	"cmp"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

const (
	// stuckNum / stuckDen of the clients' share of the pool is the most the writes that wait on one other node may hold.
	stuckNum, stuckDen = 7, 8
	// idleShare is the part of that share the messages kept for a table, an interval or a recovery may hold.
	idleShare = 2
)

// TurnTimer is the timer on which a primary gives back the buffers of writes that waited turnData for their turn.
const TurnTimer core.TimerID = 0x7475726e

const (
	// maxTurns is how many client writes wait for their turn before one more is refused at once.
	maxTurns = 256
	// turnData is how long one keeps its data while it waits, longer than a well member takes for the writes before it.
	// Once the first of those that wait on a node lost its data so, the node is slow and the others' go too.
	turnData = ClientRetryAfter
	// turnFor is how long a place is kept for a client that does not send its write again while its link stays up, a stopped one:
	// longer than a live one takes, which sends again ClientResendAfter later, or up to ClientRetryMax after a refusal, on a link that may go unread for 8 s.
	turnFor = core.PeerTimeout + ClientRetryMax
)

// turn is a client write of n bytes to pg that waits behind those that wait on node, last sent at at. Its data is in msg for
// turnData; after that only its place is kept, and once there is room it is called: refused, so its client sends it again.
type turn struct {
	peer   core.NodeID
	id     core.RequestID
	pg     core.PGID
	node   uint32
	n      int
	at     core.Tick
	msg    core.Msg
	called bool
}

// waitsTurn takes client write u to PG entry e, whose data ev holds, unless there is room to order it now: with the writes that
// wait for one node with a member of e, and those ahead of it that do, it would hold too much of the share clients' writes
// have of the pool, and the writes of PGs without that node, which come over the same links, would find none.
func (r *Replica) waitsTurn(ctx *core.Context, ev *core.Event, u *Update, e *PGEntry, out *ReplicaOutput) bool {
	if ev.Msg.Buf == core.NoBuf || r.plant.noCrowd || len(r.turns) == 0 && ctx.Pool.Shared() <= r.mostStuck(ctx) {
		return false
	}
	t := turn{peer: ev.Peer, id: u.ID, pg: u.PG.PG, n: len(ctx.Pool.Bytes(ev.Msg.Buf)), at: ctx.Now, msg: ev.Msg}
	i := slices.IndexFunc(r.turns, func(o turn) bool { return o.peer == t.peer && o.id == t.id })
	ahead := r.turns
	if i >= 0 {
		ahead = r.turns[:i]
	}
	full := false
	t.node, full = r.stuckOn(ctx, e, t.n, ahead)
	switch {
	case !full:
		if i >= 0 {
			r.endTurn(ctx, i)
		}
		return false
	case i >= 0:
		freeBuf(ctx, r.turns[i].msg.Buf)
		r.turns[i] = t
	case len(r.turns) < maxTurns:
		r.turns = append(r.turns, t)
	default:
		freeBuf(ctx, ev.Msg.Buf)
		r.reply(ctx, ev.Peer, u.ID, r.refusal(u.PG.PG), out)
		return true
	}
	r.armTurns(ctx.Now+turnData, out)
	return true
}

// behind reports whether one of the turns ahead waits on node and is not yet called, with bare one that gave its data back.
func behind(ahead []turn, node uint32, bare bool) bool {
	return slices.ContainsFunc(ahead, func(o turn) bool { return !o.called && o.node == node && !(bare && o.msg.Buf != core.NoBuf) })
}

// share is the bytes clients' writes may hold of the pool.
func (r *Replica) share(ctx *core.Context) int {
	return cmp.Or(r.plant.share, ctx.Pool.Size()/clientShare)
}

func (r *Replica) mostStuck(ctx *core.Context) int { return r.share(ctx) * stuckNum / stuckDen }

func (r *Replica) armTurns(at core.Tick, out *ReplicaOutput) {
	if r.turnAt == 0 {
		r.turnAt = at
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: TurnTimer, At: at})
	}
}

func (r *Replica) endTurn(ctx *core.Context, i int) {
	freeBuf(ctx, r.turns[i].msg.Buf)
	r.turns = slices.Delete(r.turns, i, i+1)
}

// stuckOn is the node whose waiting writes leave no room for n bytes more to e behind the turns ahead, if one does; the only write to wait for a node always has room.
// A node counts and not a PG or a disk, since what makes one slow is mostly its disk or its link, and a disk that leads many
// PGs has the node in most of them. A node in every PG this disk leads has no other to leave room for.
// ponytail: a scan of the pending versions a write, once the share is near full; a count per node if small writes ever fill it.
func (r *Replica) stuckOn(ctx *core.Context, e *PGEntry, n int, ahead []turn) (uint32, bool) {
	still := r.parkedBytes(ctx) + r.heldBytes(ctx)
	for _, m := range e.Members {
		node := r.addr(m.Disk).Node
		if m.Mark != MarkUp || !r.leadsWithout(node) {
			continue
		}
		on := still
		for i := range r.vers {
			if v := &r.vers[i]; r.waitsOn(v, node) {
				on += v.held()
			}
		}
		for _, t := range ahead {
			if t.node == node {
				on += t.n
			}
		}
		if on > still && on+n > r.mostStuck(ctx) {
			return node, true
		}
	}
	return 0, false
}

// takeTurns orders or calls, first come first, the writes there is room for now, and gives back the data of those that waited
// turnData. It reports whether it took one again.
func (r *Replica) takeTurns(ctx *core.Context, out *ReplicaOutput) bool {
	took, due := false, core.Tick(0)
	if r.turnAt != 0 && r.turnAt <= ctx.Now {
		r.turnAt = 0
	}
	for i := 0; i < len(r.turns); {
		t := &r.turns[i]
		if t.msg.Buf != core.NoBuf && (ctx.Now-t.at >= turnData || behind(r.turns[:i], t.node, true)) {
			freeBuf(ctx, t.msg.Buf)
			t.msg.Buf = core.NoBuf
		}
		_, e := r.table.entry(t.pg)
		l := r.lead(t.pg)
		gone := e == nil || l < 0 || !r.leads[l].active
		ready := gone
		if !gone && !t.called && !behind(r.turns[:i], t.node, false) {
			node, full := r.stuckOn(ctx, e, t.n, r.turns[:i])
			if ready = !full; full {
				t.node = node
			}
		}
		switch {
		case t.called && gone || ctx.Now-t.at > turnFor:
			if !t.called {
				r.reply(ctx, t.peer, t.id, r.refusal(t.pg), out)
			}
			r.endTurn(ctx, i)
		case ready && t.msg.Buf != core.NoBuf:
			// It keeps its place while it is taken again, which ends its turn unless it still has to wait.
			ev, id := core.Event{Kind: core.EvNetRecv, Peer: t.peer, Msg: t.msg}, t.id
			t.msg.Buf = core.NoBuf
			r.recv(ctx, &ev, out)
			took = true
			if i < len(r.turns) && r.turns[i].peer == ev.Peer && r.turns[i].id == id {
				if r.turns[i].msg.Buf != core.NoBuf {
					i++
				} else {
					r.endTurn(ctx, i)
				}
			}
		case ready:
			r.reply(ctx, t.peer, t.id, r.refusal(t.pg), out)
			if gone {
				r.endTurn(ctx, i)
				continue
			}
			t.called = true
			i++
		default:
			if t.msg.Buf != core.NoBuf {
				due = cmp.Or(min(due, t.at+turnData), t.at+turnData)
			}
			i++
		}
	}
	if due != 0 {
		r.armTurns(due, out)
	}
	return took
}

// roomToKeep reports whether a client's write with data in buf may be kept until a table, an interval or a recovery comes: all kept so, with
// the writes that wait for a member, leave the disk's other PGs half of the share clients' writes have of the pool. One alone always may.
func (r *Replica) roomToKeep(ctx *core.Context, buf core.IOBuf) bool {
	if buf == core.NoBuf || r.plant.noCrowd {
		return true
	}
	still := r.parkedBytes(ctx) + r.heldBytes(ctx)
	for i := range r.vers {
		if v := &r.vers[i]; v.acked != 1<<v.n-1 {
			still += v.held()
		}
	}
	return still == 0 || still+len(ctx.Pool.Bytes(buf)) <= r.share(ctx)/idleShare
}

// leadsWithout reports whether this disk leads a PG with no up member on node.
func (r *Replica) leadsWithout(node uint32) bool {
	return r.plant.share != 0 || slices.ContainsFunc(r.leads, func(l lead) bool {
		_, e := r.table.entry(l.pg)
		return e != nil && !slices.ContainsFunc(e.Members, func(m Member) bool { return m.Mark == MarkUp && r.addr(m.Disk).Node == node })
	})
}

// waitsOn reports whether v waits for the acknowledgment of a member on node.
func (r *Replica) waitsOn(v *version, node uint32) bool {
	for k := range v.n {
		if v.acked&(1<<k) == 0 && r.addr(v.members[k]).Node == node {
			return true
		}
	}
	return false
}

// held is the bytes of the pool's share v's data holds until v ends.
func (v *version) held() int {
	if v.done || v.recover || v.u.Kind != KindWrite {
		return 0
	}
	return dataBytes(v.u.Off, v.u.Len)
}
