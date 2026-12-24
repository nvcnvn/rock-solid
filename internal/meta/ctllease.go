package meta

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// voterLeases are the loop-pair leases a voter's loop renews with the loop of every other replica
// of its group's configuration, by the frames and rules a storage replica renews its loop's with
// (chunkstore.Replica), so its replica fortifies a leader and leads under a lease. Voters hold no
// placement table, so an ask reports table epoch 0 and the grantor's table check always passes.
type voterLeases struct {
	holder   *lease.Holder
	grantors []core.NodeID
	holders  []core.NodeID
	// at is when chunkstore.LeaseTimer is armed for, 0 when it is not; beatAt when the next
	// heartbeat to the holders of the loop's grants is due.
	at, beatAt core.Tick
	id         uint64
	frame      []byte
	undecoded  chunkstore.Undecoded
}

// Undecoded counts the lease frames the voter dropped because they did not decode.
func (h *CtlHost) Undecoded() *chunkstore.Undecoded { return &h.leases.undecoded }

// isLease reports whether a message is a lease frame: an ask, a grant or a heartbeat.
func isLease(ctx *core.Context, m *core.Msg) bool {
	frame, _ := chunkstore.Frame(ctx.Pool, m)
	k, err := chunkstore.Peek(frame)
	return err == nil && (k == chunkstore.KindLeaseRequest || k == chunkstore.KindGrant || k == chunkstore.KindHeartbeat)
}

// noteGrantors lists the loops of the other replicas of the applied configuration, learners and
// outgoing voters included.
func (h *CtlHost) noteGrantors() {
	l := &h.leases
	l.grantors = l.grantors[:0]
	_, cs := h.shard.Raft().Applied()
	for _, ids := range [...][]uint64{cs.Voters, cs.VotersOutgoing, cs.Learners} {
		for _, id := range ids {
			if at, ok := h.shard.Raft().Node(id); ok && id != h.id && !slices.Contains(l.grantors, at) {
				l.grantors = append(l.grantors, at)
			}
		}
	}
}

// leaseMsg takes a lease frame: an ask is granted once the restart wait is over and refused
// before, a grant feeds the holder, a heartbeat runs the holder's step check.
func (h *CtlHost) leaseMsg(ctx *core.Context, ev *core.Event, out *CtlHostOutput) {
	defer free(ctx, &ev.Msg)
	h.beatFrom(ctx, ev.Peer)
	l, t := &h.leases, lease.Now(ctx)
	frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
	switch k, _ := chunkstore.Peek(frame); k {
	case chunkstore.KindLeaseRequest:
		var lr chunkstore.LeaseRequest
		if !l.undecoded.OK(k, chunkstore.DecodeLeaseRequest(frame, data, &lr)) {
			return
		}
		g := chunkstore.Grant{ID: lr.ID, Status: chunkstore.StatusRefused, Run: h.grantor.Run(), Raw: ctx.Raw}
		if sup, ok := h.grantor.Grant(ev.Peer, lr.Epoch, 0, t); ok {
			g.Status, g.Support = chunkstore.StatusOK, sup
			if l.beatAt == 0 {
				l.beatAt = ctx.Now + lease.DefaultConfig.Heartbeat
			}
		}
		l.frame = chunkstore.AppendGrant(l.frame[:0], &g)
		h.sendLease(ev.Peer, out)
	case chunkstore.KindGrant:
		var g chunkstore.Grant
		if l.undecoded.OK(k, chunkstore.DecodeGrant(frame, data, &g)) && g.Status == chunkstore.StatusOK {
			l.holder.OnGrant(ev.Peer, lease.Grant{ID: g.ID, Run: g.Run, Raw: g.Raw, Support: g.Support}, t)
		}
	case chunkstore.KindHeartbeat:
		var hb chunkstore.Heartbeat
		if l.undecoded.OK(k, chunkstore.DecodeHeartbeat(frame, data, &hb)) {
			l.holder.OnHeartbeat(ev.Peer, hb.Run, hb.Raw, t)
		}
	}
	h.armLeases(ctx, out)
}

// leaseTick asks each grantor due a request, none during the restart wait, and once a heartbeat is
// due heartbeats every holder whose grant runs; a stale firing does nothing.
func (h *CtlHost) leaseTick(ctx *core.Context, out *CtlHostOutput) {
	l := &h.leases
	if l.at == 0 || ctx.Now < l.at {
		return
	}
	l.at = 0
	t := lease.Now(ctx)
	h.noteGrantors()
	for _, g := range l.grantors {
		if h.grantor.Waiting(t) || !l.holder.Due(g, t) {
			continue
		}
		l.id++
		id := core.RequestID(l.id)
		l.holder.Ask(g, id, t)
		l.frame = chunkstore.AppendLeaseRequest(l.frame[:0], &chunkstore.LeaseRequest{ID: id})
		h.sendLease(g, out)
	}
	if l.beatAt != 0 && ctx.Now >= l.beatAt {
		l.holders = h.grantor.Granting(l.holders[:0], t)
		l.beatAt = 0
		if len(l.holders) > 0 {
			l.beatAt = ctx.Now + lease.DefaultConfig.Heartbeat
		}
		for _, p := range l.holders {
			l.frame = chunkstore.AppendHeartbeat(l.frame[:0], &chunkstore.Heartbeat{Run: h.grantor.Run(), Raw: ctx.Raw})
			h.sendLease(p, out)
		}
	}
	h.armLeases(ctx, out)
}

// leasesResumed ends every lease the loop holds and draws a new run ID for its grants, which stand.
func (h *CtlHost) leasesResumed(ctx *core.Context, out *CtlHostOutput) {
	h.leases.holder.Resumed()
	h.grantor.Resumed(h.rng.Uint64())
	h.armLeases(ctx, out)
}

// armLeases arms chunkstore.LeaseTimer for the earliest of the grantors' next asks, no earlier
// than the end of the restart wait, and the next heartbeat, unless it is armed sooner.
func (h *CtlHost) armLeases(ctx *core.Context, out *CtlHostOutput) {
	l, t := &h.leases, lease.Now(ctx)
	h.noteGrantors()
	at := l.beatAt
	for _, g := range l.grantors {
		n := l.holder.Next(g, t)
		if h.grantor.Waiting(t) {
			n = max(n, h.grantor.WaitEnd(t))
		}
		if at == 0 || n < at {
			at = n
		}
	}
	if at == 0 || l.at != 0 && l.at <= at {
		return
	}
	l.at = at
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: chunkstore.LeaseTimer, At: at})
}

func (h *CtlHost) sendLease(peer core.NodeID, out *CtlHostOutput) {
	a := core.Action{Kind: core.ActNetSend, Peer: peer}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], h.leases.frame))
	out.Actions = append(out.Actions, a)
}
