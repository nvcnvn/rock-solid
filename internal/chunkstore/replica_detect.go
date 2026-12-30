package chunkstore

import (
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// MemberTimeoutAfter is member_timeout: how long a disk's oldest unfinished I/O, or a primary's wait for a member's acknowledgment, may last before the disk counts as stalled.
const MemberTimeoutAfter = core.Tick(1_000_000)

// ReportTimer is the timer on which a replica sends the authority its heartbeat.
const ReportTimer core.TimerID = 0x72707274

// WaitTimer is the timer on which a primary looks for members that kept it waiting past member_timeout.
const WaitTimer core.TimerID = 0x77616974

// SetAuthority has the replica heartbeat the control plane at addr every RetryAfter, from now on, with its disk's state and, as a primary, its members' acknowledgment latencies, and report to it every member that keeps it waiting past member_timeout.
func (r *Replica) SetAuthority(ctx *core.Context, addr core.NodeID, out *ReplicaOutput) {
	r.auth, r.reporting = addr, true
	r.tellAgain(out)
	r.report(ctx, out)
}

// diskState is what the owner loop holds in memory of its disk.
func (r *Replica) diskState(ctx *core.Context) DiskState {
	fill := r.fill(ctx)
	// ponytail: a disk holding more than MaxDiskPools pools' data reports the lowest-numbered ones, and the leader counts the
	// rest as other pools' data: their capacity and balanced figures come out low, as does their held data, so CannotReprotect
	// may stay clear when it should be raised and Unbalanced be raised falsely. Carry more pools if a disk ever holds that many.
	r.st.checkCopyRoom(ctx.Now)
	pools := r.poolLive[:min(len(r.poolLive), MaxDiskPools)]
	return DiskState{Log: r.cfg.Log, Fill: fill, Oldest: r.st.Oldest(ctx.Now, ctx.Stood), Failed: r.st.Err() != nil, Full: r.st.Full(), Pools: pools}
}

// storeHealth notes the store turning Full, and refuses what the primary holds once the store failed.
func (r *Replica) storeHealth(ctx *core.Context, out *ReplicaOutput) {
	if full := r.st.Full(); full != r.stFull {
		r.stFull = full
		if full {
			var decides uint64
			if !r.st.full {
				decides = 1
			}
			out.note(trace.OutFull, decides, 0, 0, 0, 0)
		}
	}
	if r.st.Err() != nil {
		r.storeFailed(ctx, out)
	}
}

// ownFailed fails version i, whose record its own store failed to log.
func (r *Replica) ownFailed(ctx *core.Context, i int, out *ReplicaOutput) {
	// The spec's OwnFail is of a client write; a recovery version has no client and its own recovery lines.
	if v := &r.vers[i]; !v.recover {
		out.note(trace.OutOwnFail, v.u.Chunk.Hash(), v.u.Version, 0, 0, 0)
	}
	r.fail(ctx, i, Response{}, out)
}

// Fill is the disk's live blocks as admission or the last heartbeat summed them.
func (r *Replica) Fill() uint64 { return r.live }

// Reported is the replica's last heartbeat, which the next one overwrites.
func (r *Replica) Reported() *Report { return &r.rep }

// Lead is the replica's state now as pg's primary in interval, chunks left out; false if it leads no such interval.
func (r *Replica) Lead(pg core.PGID, interval uint32) (LeadState, bool) {
	if l := r.leadIn(pg, interval); l != nil {
		return r.leadState(l), true
	}
	return LeadState{}, false
}

// UnfoundChunks appends to dst up to MaxReportUnfound chunks its peering of pg in interval left unfound.
func (r *Replica) UnfoundChunks(pg core.PGID, interval uint32, dst []core.ChunkID) []core.ChunkID {
	if l := r.leadIn(pg, interval); l != nil {
		return l.unfoundChunks(dst)
	}
	return dst
}

// UnfoundKept appends to dst up to MaxReportUnfound chunks the primary's last decision for pg left unfound, each with
// the version it kept: while the primary peers again, the decision it served the interval before from.
func (r *Replica) UnfoundKept(pg core.PGID, dst []ChunkVersion) []ChunkVersion {
	i := r.lead(pg)
	if i < 0 {
		return dst
	}
	n := len(dst)
	for _, k := range r.leads[i].kept {
		if k.unfound && len(dst) < n+MaxReportUnfound {
			dst = append(dst, ChunkVersion{Chunk: k.chunk, Version: k.kept})
		}
	}
	return dst
}

func (r *Replica) leadIn(pg core.PGID, interval uint32) *lead {
	if i := r.lead(pg); i >= 0 && r.leads[i].interval == interval {
		return &r.leads[i]
	}
	return nil
}

// Run is the run ID the replica's loop grants its leases under.
func (r *Replica) Run() uint64 { return r.grantor.Run() }

// Disk is the disk the replica runs as.
func (r *Replica) Disk() uint32 { return r.cfg.Disk }

// leadStates appends what the replica reports of each PG it leads.
func (r *Replica) leadStates(dst []LeadState) []LeadState {
	for i := range r.leads {
		l := &r.leads[i]
		s := r.leadState(l)
		s.Chunks = l.unfoundChunks(nil)
		dst = append(dst, s)
	}
	return dst
}

// leadState is what the replica reports of lead l, its unfound chunks left out.
func (r *Replica) leadState(l *lead) LeadState {
	p, _ := r.table.entry(l.pg)
	s := LeadState{PG: l.pg, PGCount: uint32(len(p.PGs)), Interval: l.interval, Active: l.active, Lost: r.speechless(l)}
	if l.active {
		// ponytail: counts the lead's decisions on every heartbeat; count once per decision if it shows in a profile.
		s.Unfound, _ = r.Unfound(l.pg)
		for p, n := range l.listed {
			s.Lacking += uint32(n)
			if n > 0 {
				s.Short |= 1 << p
			}
		}
	}
	return s
}

// Lacks appends to dst the chunk copies each member of pg's interval lacks, by its place in the
// interval's members, as pg's active primary in interval; none for another PG or while none lacks any.
func (r *Replica) Lacks(pg core.PGID, interval uint32, dst []uint32) []uint32 {
	l := r.leadIn(pg, interval)
	if l == nil || !l.active || l.listed == [maxMembers]int{} {
		return dst
	}
	_, e := r.table.entry(pg)
	for p := range min(len(e.Members), maxMembers) {
		dst = append(dst, uint32(l.listed[p]))
	}
	return dst
}

// unfoundChunks appends to dst the chunks l's last peering left unfound, up to MaxReportUnfound.
func (l *lead) unfoundChunks(dst []core.ChunkID) []core.ChunkID {
	if !l.active {
		return dst
	}
	n := len(dst)
	for _, k := range l.kept {
		if k.unfound && len(dst) < n+MaxReportUnfound {
			dst = append(dst, k.chunk)
		}
	}
	return dst
}

// report sends the authority a heartbeat and arms the next.
func (r *Replica) report(ctx *core.Context, out *ReplicaOutput) {
	rp := &r.rep
	r.reportID++
	rp.ID, rp.Disks, rp.Latencies = core.RequestID(r.reportID), append(rp.Disks[:0], r.diskState(ctx)), rp.Latencies[:0]
	rp.Leads = r.leadStates(rp.Leads[:0])
	for id := range r.disks {
		if m := &r.disks[id].lat; m.N > 0 {
			rp.Latencies = append(rp.Latencies, Latency{Disk: uint32(id), Latency: m.P99()})
			*m = core.LatHist{}
		}
	}
	r.frame = AppendReport(r.frame[:0], rp)
	r.sendLong(ctx, r.auth, out)
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: ReportTimer, At: ctx.Now + RetryAfter})
}

// probe answers the authority's probe from memory, never waiting on the disk.
func (r *Replica) probe(ctx *core.Context, peer core.NodeID, p *Probe, out *ReplicaOutput) {
	s := r.diskState(ctx)
	r.frame = AppendProbeReply(r.frame[:0], &ProbeReply{ID: p.ID, Log: s.Log, Oldest: s.Oldest, Failed: s.Failed})
	a := core.Action{Kind: core.ActNetSend, Peer: peer}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], r.frame))
	out.Actions = append(out.Actions, a)
}

// noteAck records how long a member disk took to acknowledge a version.
func (r *Replica) noteAck(disk uint32, took core.Tick) {
	if r.reporting {
		r.disk(disk).lat.Add(took)
	}
}

// armWait arms WaitTimer for when a version just sent would keep its primary waiting past member_timeout, unless it is armed.
func (r *Replica) armWait(ctx *core.Context, out *ReplicaOutput) {
	if r.reporting && r.waitAt == 0 {
		r.waitAt = ctx.Now + MemberTimeoutAfter
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: WaitTimer, At: r.waitAt})
	}
}

// waited reports to the authority each member disk that has kept a version waiting for its acknowledgment past member_timeout, once per member_timeout for as long as it does, and arms WaitTimer for the next such deadline.
func (r *Replica) waited(ctx *core.Context, out *ReplicaOutput) {
	if r.waitAt == 0 || ctx.Now < r.waitAt {
		return
	}
	r.waitAt = 0
	next := core.Tick(0)
	for i := range r.vers {
		v := &r.vers[i]
		if v.done || v.sentAt == 0 {
			continue
		}
		for k := range v.n {
			if v.acked&(1<<k) != 0 {
				continue
			}
			due := v.sentAt + MemberTimeoutAfter
			if due <= ctx.Now {
				r.timedOut(ctx, v, v.members[k], out)
				due = r.disk(v.members[k]).waited + MemberTimeoutAfter
			}
			if next == 0 || due < next {
				next = due
			}
		}
	}
	if next != 0 {
		r.waitAt = next
		out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: WaitTimer, At: next})
	}
}

func (r *Replica) timedOut(ctx *core.Context, v *version, disk uint32, out *ReplicaOutput) {
	di := r.disk(disk)
	if di.waited != 0 && ctx.Now-di.waited < MemberTimeoutAfter {
		return
	}
	di.waited = ctx.Now
	r.reportID++
	mt := MemberTimeout{ID: core.RequestID(r.reportID), PG: PGFields{Epoch: r.table.Epoch, PG: v.u.PG.PG, Interval: v.interval}, Disk: disk}
	r.frame = AppendMemberTimeout(r.frame[:0], &mt)
	a := core.Action{Kind: core.ActNetSend, Peer: r.auth}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], r.frame))
	out.Actions = append(out.Actions, a)
}

// Writes reports the client writes and punches pg's primary here took and has not answered, those
// it holds until the PG peers, a chunk recovers or a new interval among them, when it took the
// oldest and whether it holds that one, and appends to dst the disks the oldest waits on once fanned
// out: the members it was sent to that have not acknowledged it, and this disk until its own log
// holds it.
func (r *Replica) Writes(pg core.PGID, dst []uint32) (n uint32, oldest core.Tick, held bool, waits []uint32) {
	var o *version
	for i := range r.vers {
		if v := &r.vers[i]; !v.done && !v.recover && v.u.PG.PG == pg {
			n++
			if o == nil || v.at < o.at {
				o = v
			}
		}
	}
	if o != nil {
		oldest = o.at
	}
	if l := r.lead(pg); l >= 0 {
		for _, h := range r.leads[l].held {
			if n == 0 || h.at < oldest {
				oldest, held = h.at, true
			}
			n++
		}
	}
	if held || o == nil || o.sentAt == 0 {
		return n, oldest, held, dst
	}
	if !o.logged {
		dst = append(dst, r.cfg.Disk)
	}
	for k := range o.n {
		if o.acked&(1<<k) == 0 {
			dst = append(dst, o.members[k])
		}
	}
	return n, oldest, false, dst
}

// recoverReadTimeout is how long a recovery read of a down member goes unanswered before it fails as a lost one: a
// source whose process stopped while its kernel still acknowledges the connection is never lost as a peer, and one
// already down starts no new interval.
const recoverReadTimeout = core.PeerTimeout

// recoverOverdue fails, as lost, the recovery reads of down members and former ones unanswered for recoverReadTimeout on either clock,
// since failing one early costs only a read: its late reply matches no read, and the chunk is read again.
func (r *Replica) recoverOverdue(ctx *core.Context, out *ReplicaOutput) {
	t := lease.Now(ctx)
	for k := len(r.recs) - 1; k >= 0; k-- {
		rc, i := r.recs[k], r.lead(r.recs[k].pg)
		_, e := r.table.entry(rc.pg)
		if rc.rid == 0 || i < 0 || e == nil || rc.src < len(e.Members) && e.Members[rc.src].Mark == MarkUp || t.Boot-rc.sent.Boot < recoverReadTimeout && t.Raw-rc.sent.Raw < recoverReadTimeout {
			continue
		}
		r.leads[i].overdue |= 1 << rc.src
		r.recoveryRead(ctx, k, core.NoBuf, 0, false, false, out)
	}
}
