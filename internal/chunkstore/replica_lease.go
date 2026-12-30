package chunkstore

import (
	"cmp"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// noteGrantors lists the loops this disk needs leases from: the other up members of each PG it leads
// whose loops it knows, and the loops SetLeasePeers named. A member whose loop it does not know
// grants nothing, so the PG serves no reads.
func (r *Replica) noteGrantors() {
	r.grantors = r.grantors[:0]
	for _, l := range r.leads {
		_, e := r.table.entry(l.pg)
		for _, m := range e.Members {
			if m.Mark == MarkUp && m.Disk != r.cfg.Disk && r.reachable(m.Disk) {
				r.noteGrantor(r.addr(m.Disk))
			}
		}
	}
	for _, a := range r.shared {
		r.noteGrantor(a)
	}
}

func (r *Replica) noteGrantor(a core.NodeID) {
	if i, ok := slices.BinarySearchFunc(r.grantors, a, compareNode); !ok {
		r.grantors = slices.Insert(r.grantors, i, a)
	}
}

// SetLeasePeers names the loops the other shards on the replica's loop need its leases from, which
// it renews from then on beside its PGs' members.
func (r *Replica) SetLeasePeers(ctx *core.Context, peers []core.NodeID, out *ReplicaOutput) {
	r.shared = append(r.shared[:0], peers...)
	r.noteGrantors()
	r.armLease(ctx, out)
}

func compareNode(a, b core.NodeID) int {
	return cmp.Or(cmp.Compare(a.Node, b.Node), cmp.Compare(a.Loop, b.Loop))
}

// readable reports whether this disk, primary of the PG in e, may serve its reads now: the interval has min_live live members, maintenance counting, and the disk holds a lease from every other up member.
func (r *Replica) readable(ctx *core.Context, p *PoolTable, e *PGEntry) bool {
	if e.live() < int(p.MinLive) && !r.plant.readBelowMinLive {
		return false
	}
	if r.plant.noLeaseCheck {
		return true
	}
	t := lease.Now(ctx)
	for _, m := range e.Members {
		if m.Mark == MarkUp && m.Disk != r.cfg.Disk && (!r.reachable(m.Disk) || !r.holder.Valid(r.addr(m.Disk), t)) {
			return false
		}
	}
	return true
}

// ReadLease is the time left of pg's read lease, while this disk serves its reads as primary, on
// the clock that ends it first; 0 while it serves none or serves them on no other member's lease.
func (r *Replica) ReadLease(ctx *core.Context, pg core.PGID) (left core.Tick) {
	i := r.lead(pg)
	p, e := r.table.entry(pg)
	if i < 0 || e == nil || !r.leads[i].serving || !r.readable(ctx, p, e) {
		return 0
	}
	t, leased := lease.Now(ctx), false
	for _, m := range e.Members {
		if m.Mark != MarkUp || m.Disk == r.cfg.Disk {
			continue
		}
		if l := r.holder.Left(r.addr(m.Disk), t); !leased || l < left {
			left, leased = l, true
		}
	}
	return left
}

// PlantFreshGrantNoCheck plants neg-fresh-grant-no-table-check, for the runs of other packages that read a disk's facts.
func (r *Replica) PlantFreshGrantNoCheck() { r.plant.freshGrantNoCheck = true }

// PlantCommitOnOwnLog plants a version committed once the primary's own log holds it, for the runs of other packages.
func (r *Replica) PlantCommitOnOwnLog() { r.plant.commitOnOwnLog = true }

// PlantActivateEarly plants a primary active before every member persisted what peering decided, for the runs of other packages.
func (r *Replica) PlantActivateEarly() { r.plant.activateEarly = true }

// PlantNoRecovery plants a primary that recovers nothing, for the runs of other packages.
func (r *Replica) PlantNoRecovery() { r.plant.noRecovery = true }

// leaseRequest answers a holder's request as a grantor: a grant, renewing the pair's support epoch while the last grant runs, if the holder reported a table at least as new and the restart wait is over, else a refusal naming this disk's table epoch.
func (r *Replica) leaseRequest(ctx *core.Context, peer core.NodeID, lr *LeaseRequest, out *ReplicaOutput) {
	seen := r.see(peer, lr.Epoch)
	t := lease.Now(ctx)
	g := Grant{ID: lr.ID, Status: StatusRefused, Epoch: r.table.Epoch, Run: r.grantor.Run(), Raw: ctx.Raw}
	reported := lr.Epoch
	if r.plant.freshGrantNoCheck && !r.grantor.Live(peer, t) {
		reported = max(reported, r.table.Epoch)
	}
	if sup, ok := r.grantor.Grant(peer, reported, r.table.Epoch, t); ok {
		g.Status, g.Epoch, g.Support = StatusOK, 0, sup
		// An earlier run of the holder may have named a newer table than this lease's.
		seen.epoch = lr.Epoch
		if r.beatAt == 0 {
			r.beatAt = ctx.Now + r.lcfg.Heartbeat
		}
	}
	if lr.Epoch > r.table.Epoch {
		r.fetch(lr.Epoch, false, out)
	}
	r.frame = AppendGrant(r.frame[:0], &g)
	r.sendFrame(peer, out)
	r.armLease(ctx, out)
}

// grant takes a grantor's answer: a grant feeds the holder's window and lease, a refusal naming a newer table fetches it.
func (r *Replica) grant(ctx *core.Context, peer core.NodeID, g *Grant, out *ReplicaOutput) {
	if g.Status != StatusOK {
		if g.Epoch > r.table.Epoch {
			r.fetch(g.Epoch, false, out)
		}
		return
	}
	r.holder.OnGrant(peer, lease.Grant{ID: g.ID, Run: g.Run, Raw: g.Raw, Support: g.Support}, lease.Now(ctx))
	r.armLease(ctx, out)
}

// tellMembers heartbeats the disks peering asks in each PG this disk led since the last activated interval and leads no more: they
// answer once they hear this disk adopted the PG's interval, and a disk that leads no PG with them asks them for no lease that
// would say so.
func (r *Replica) tellMembers(ctx *core.Context, out *ReplicaOutput) {
	r.holders = r.holders[:0]
	for pi := range r.table.Pools {
		for i := range r.table.Pools[pi].PGs {
			e := &r.table.Pools[pi].PGs[i]
			if !r.deposed(e) {
				continue
			}
			r.peerDisks = r.peerDisksOf(e, r.peerDisks[:0])
			for _, d := range r.peerDisks {
				if d != r.cfg.Disk && r.reachable(d) && !slices.Contains(r.holders, r.addr(d)) {
					r.holders = append(r.holders, r.addr(d))
				}
			}
		}
	}
	r.beat(ctx, out)
	r.armLease(ctx, out)
}

// deposed reports whether this disk led an interval since e's last activated one and leads e's no more.
func (r *Replica) deposed(e *PGEntry) bool {
	if d, ok := e.primary(); ok && d == r.cfg.Disk {
		return false
	}
	return slices.ContainsFunc(e.Past, func(p PastInterval) bool {
		x := PGEntry{Members: p.Members}
		d, ok := x.primary()
		return ok && d == r.cfg.Disk && p.Interval >= e.Activated
	})
}

// beat heartbeats each of r.holders.
func (r *Replica) beat(ctx *core.Context, out *ReplicaOutput) {
	for _, h := range r.holders {
		r.frame = AppendHeartbeat(r.frame[:0], &Heartbeat{Epoch: r.table.Epoch, Run: r.grantor.Run(), Raw: ctx.Raw})
		r.sendFrame(h, out)
	}
}

// heartbeat takes a peer's heartbeat: the table it holds, the holder's step check, and a new run's or a lower raw reading's end of the lease.
func (r *Replica) heartbeat(ctx *core.Context, peer core.NodeID, hb *Heartbeat, out *ReplicaOutput) {
	r.see(peer, hb.Epoch)
	r.holder.OnHeartbeat(peer, hb.Run, hb.Raw, lease.Now(ctx))
	if hb.Epoch > r.table.Epoch {
		r.fetch(hb.Epoch, false, out)
	}
	r.armLease(ctx, out)
}

// resumed ends every lease this disk holds and draws a new run ID for its grants, which stand.
func (r *Replica) resumed(ctx *core.Context, out *ReplicaOutput) {
	r.holder.Resumed()
	r.grantor.Resumed(r.rng.Uint64())
	r.armLease(ctx, out)
}

// leaseTick asks each grantor due a request, none during the restart wait, and, once a heartbeat is due, heartbeats every holder whose grant runs; a stale firing does nothing.
func (r *Replica) leaseTick(ctx *core.Context, out *ReplicaOutput) {
	if r.leaseAt == 0 || ctx.Now < r.leaseAt {
		return
	}
	r.leaseAt = 0
	t := lease.Now(ctx)
	for _, g := range r.grantors {
		if r.grantor.Waiting(t) || !r.holder.Due(g, t) {
			continue
		}
		r.leaseID++
		id := core.RequestID(r.leaseID)
		r.holder.Ask(g, id, t)
		r.frame = AppendLeaseRequest(r.frame[:0], &LeaseRequest{ID: id, Epoch: r.table.Epoch})
		r.sendFrame(g, out)
		r.linkTo(g).add(linkSend{id: id})
	}
	if r.beatAt != 0 && ctx.Now >= r.beatAt {
		r.holders = r.grantor.Granting(r.holders[:0], t)
		r.beatAt = 0
		if len(r.holders) > 0 {
			r.beatAt = ctx.Now + r.lcfg.Heartbeat
		}
		r.beat(ctx, out)
	}
	r.armLease(ctx, out)
}

// armLease arms LeaseTimer for the earliest of the grantors' next asks, no earlier than the end of the restart wait, and the next heartbeat, unless it is armed sooner.
func (r *Replica) armLease(ctx *core.Context, out *ReplicaOutput) {
	t := lease.Now(ctx)
	at := r.beatAt
	for _, g := range r.grantors {
		n := r.holder.Next(g, t)
		if r.grantor.Waiting(t) {
			n = max(n, r.grantor.WaitEnd(t))
		}
		if at == 0 || n < at {
			at = n
		}
	}
	if at == 0 || r.leaseAt != 0 && r.leaseAt <= at {
		return
	}
	r.leaseAt = at
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: LeaseTimer, At: at})
}

func (r *Replica) sendFrame(peer core.NodeID, out *ReplicaOutput) {
	a := core.Action{Kind: core.ActNetSend, Peer: peer}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], r.frame))
	out.Actions = append(out.Actions, a)
}
