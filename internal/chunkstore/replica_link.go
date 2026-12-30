package chunkstore

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// memberLink is the copies and lease requests a primary has on their way to a member's loop, full once a copy found no room
// there, which every later one waits behind.
type memberLink struct {
	peer core.NodeID
	linkSends
	full bool
}

func (r *Replica) linkTo(peer core.NodeID) *memberLink {
	i := slices.IndexFunc(r.links, func(l memberLink) bool { return l.peer == peer })
	if i < 0 {
		i = len(r.links)
		r.links = append(r.links, memberLink{peer: peer, linkSends: linkSends{room: r.room}})
	}
	return &r.links[i]
}

// arrived takes a member's answer to a copy, or to a lease request as probe, and once half its link's room is free sends it the copies
// that wait. A member may leave copies unanswered, as those it parks for a newer table, but answers each lease request at once.
func (r *Replica) arrived(ctx *core.Context, peer core.NodeID, id core.RequestID, probe bool, out *ReplicaOutput) {
	l := r.linkTo(peer)
	for _, s := range l.linkSends.arrived(id, probe) {
		r.landed(ctx, s)
	}
	if l.full && l.bytes <= l.room/2 && !slices.Contains(r.lost, peer) {
		l.full = false
		r.sendWaiting(ctx, out)
	}
}

// landed takes the end of send s, which arrived, answered or not, or was lost with its link.
func (r *Replica) landed(ctx *core.Context, s linkSend) {
	if i := r.sentIn(s); i >= 0 {
		r.vers[i].landed |= 1 << s.k
		r.release(ctx, i)
	}
}

// sentIn is the version that send s carries a copy of, or -1.
func (r *Replica) sentIn(s linkSend) int {
	if s.n == 0 {
		return -1
	}
	return r.versionOf(uint64(s.id & (1<<sendShift - 1)))
}

// release drops a finished version once every member's send of its buffer was answered, arrived or was lost.
func (r *Replica) release(ctx *core.Context, i int) {
	v := &r.vers[i]
	if !v.done {
		return
	}
	if v.out&^v.landed != 0 {
		r.kept = true
		return
	}
	if v.ordered && !v.recover && !v.logged {
		r.unlogged = append(r.unlogged, [2]uint64{v.req, v.u.Chunk.Hash()})
	}
	freeBuf(ctx, v.buf)
	r.vers = slices.Delete(r.vers, i, i+1)
}

// askArrived asks each member that a finished version's copy may still be on its way to for an answer at once, which shows that the
// copy arrived: a member whose replica had yet to start dropped it, one whose disk hangs keeps it, and neither answers. A lease
// request at epoch 0 is refused.
func (r *Replica) askArrived(out *ReplicaOutput) {
	r.kept = false
	for i := range r.links {
		l := &r.links[i]
		if !slices.ContainsFunc(l.sends[l.head:], func(s linkSend) bool { i := r.sentIn(s); return i >= 0 && r.vers[i].done }) {
			continue
		}
		r.kept = true
		r.leaseID++
		r.frame = AppendLeaseRequest(r.frame[:0], &LeaseRequest{ID: core.RequestID(r.leaseID)})
		r.sendFrame(l.peer, out)
		l.add(linkSend{id: core.RequestID(r.leaseID)})
	}
}

// sendShift places a send's number in the ID of the update it carries, above the version's store request, so an answer to a send a lost connection left behind is told from the answer to the send after it, whose buffer is still in the network.
// The 8-bit number wraps after 256 sends of one version to one member, which ResendAfter spaces over at least 2.56 s: an answer that late waits on a member write stalled past member_timeout (1 s), whose disk failure detection marks down, ending the interval and its resends.
const sendShift = 56

// send sends version v to its member k, or holds it back while the member's link has no room (LinkRoom): it goes, before any later one,
// once there is some.
func (r *Replica) send(ctx *core.Context, v *version, k int, out *ReplicaOutput) bool {
	n, l := 0, r.linkTo(r.addr(v.members[k]))
	if v.buf != core.NoBuf {
		n = len(ctx.Pool.Bytes(v.buf))
	}
	if l.full = l.full || !l.fits(n); l.full {
		return false
	}
	v.sends[k]++
	u := v.u
	if !v.recover {
		u.Request = uint64(v.msgID)
	}
	u.ID, u.HasExpect, u.Expect, u.Granted = core.RequestID(v.req)|core.RequestID(v.sends[k])<<sendShift, false, 0, false
	u.PG.Epoch, u.PG.Interval = v.epoch, v.interval
	switch u.Kind {
	case KindWrite:
		first, last := spanOf(u.Off, u.Len)
		u.Kind, u.Off, u.Len = KindReplicaWrite, uint32(first)*core.BlockSize, uint32(last-first+1)*core.BlockSize
	case KindPunch:
		u.Kind = KindReplicaPunch
	}
	r.frame = AppendUpdate(r.frame[:0], &u)
	a := core.Action{Kind: core.ActNetSend, Peer: r.addr(v.members[k]), Reserve: v.recover}
	a.Msg.Len, a.Msg.Buf = uint16(copy(a.Msg.Body[:], r.frame)), v.buf
	out.Actions = append(out.Actions, a)
	v.out |= 1 << k
	v.landed |= 1 << k
	if n > 0 {
		v.landed &^= 1 << k
		l.add(linkSend{u.ID, n, k})
	}
	return true
}

// peerLost ends every send to the peer and has the writes it left unacknowledged sent again after ResendAfter, new writes to it waiting behind them; a base asked of it is asked of the next member.
func (r *Replica) peerLost(ctx *core.Context, peer core.NodeID, out *ReplicaOutput) {
	if i := slices.IndexFunc(r.links, func(l memberLink) bool { return l.peer == peer }); i >= 0 {
		l := r.links[i].linkSends
		r.links = slices.Delete(r.links, i, i+1)
		for _, s := range l.sends[l.head:] {
			r.landed(ctx, s)
		}
	}
	r.recoverLost(ctx, peer, out)
	for i := len(r.bases) - 1; i >= 0; i-- {
		if r.bases[i].asked == peer {
			r.bases[i].unsure = true
			r.askBase(ctx, i, out)
		}
	}
	lost := false
	for i := len(r.vers) - 1; i >= 0; i-- {
		v := &r.vers[i]
		for k := range v.n {
			if r.addr(v.members[k]) == peer {
				v.out &^= 1 << k
				lost = lost || v.acked&(1<<k) == 0 && !v.done
			}
		}
		r.release(ctx, i)
	}
	if lost && !slices.Contains(r.lost, peer) {
		r.lost = append(r.lost, peer)
	}
	if lost && !r.armed {
		r.armed = true
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: ResendTimer, At: ctx.Now + ResendAfter})
	}
}

// imagesFrom is how many images are asked of peer and not answered.
func (r *Replica) imagesFrom(peer core.NodeID) int {
	n := 0
	for _, rc := range r.recs {
		if rc.rid != 0 && rc.source == peer {
			n++
		}
	}
	return n
}

// imageAnswered takes peer's answer to an ask for an image: the chunks that waited for it are asked for, several at once again if an
// image came, and one at a time still if none did, so that a chunk peer can't serve holds up no other.
func (r *Replica) imageAnswered(peer core.NodeID, came bool) {
	i := slices.Index(r.single, peer)
	if i < 0 {
		return
	}
	if came {
		r.single = slices.Delete(r.single, i, i+1)
	}
	r.readAgain()
}

// recoverLost fails the recovery reads asked of a peer whose connection broke. With several it may have broken because their images,
// of up to core.MaxMsgData each, were together more than a link holds, as they would be again.
func (r *Replica) recoverLost(ctx *core.Context, peer core.NodeID, out *ReplicaOutput) {
	if r.imagesFrom(peer) > 1 && !slices.Contains(r.single, peer) {
		r.single = append(r.single, peer)
	}
	for k := len(r.recs) - 1; k >= 0; k-- {
		if rc := r.recs[k]; rc.rid != 0 && rc.source == peer {
			r.recoveryRead(ctx, k, core.NoBuf, 0, false, false, out)
		}
	}
}

// resend sends each member, in the order they were ordered, so a chunk's in version order, the writes of the PGs' current intervals it has neither acknowledged nor has a send of outstanding; a write of an interval that ended is left to the next interval's peering.
// What a member's link has no room for waits for the next one.
func (r *Replica) resend(ctx *core.Context, out *ReplicaOutput) {
	r.armed, r.lost = false, r.lost[:0]
	for i := range r.links {
		r.links[i].full = false
	}
	r.sendWaiting(ctx, out)
}

func (r *Replica) sendWaiting(ctx *core.Context, out *ReplicaOutput) {
	for n := range r.vers {
		i := n
		if r.plant.resendNewestFirst {
			i = len(r.vers) - 1 - n
		}
		v := &r.vers[i]
		_, e := r.table.named(PGFields{Epoch: v.epoch, PG: v.u.PG.PG, Interval: v.interval})
		if v.done || !v.ordered || e == nil || v.interval != e.Interval {
			continue
		}
		for k := range v.n {
			if v.acked&(1<<k) == 0 && v.out&(1<<k) == 0 && r.reachable(v.members[k]) && !slices.Contains(r.lost, r.addr(v.members[k])) {
				r.send(ctx, v, k, out)
			}
		}
	}
}
