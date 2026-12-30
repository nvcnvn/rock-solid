package node

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// grow extends s by one element, keeping the arrays of the one a reset left in that slot, so a
// part filled again allocates nothing.
func grow[T any](s []T) ([]T, *T) {
	if len(s) < cap(s) {
		s = s[:len(s)+1]
	} else {
		var zero T
		s = append(s, zero)
	}
	return s, &s[len(s)-1]
}

// Facts copies the node machine's part of the node's facts into f: the node, its cluster map and session.
func (n *Node) Facts(ctx *core.Context, f *ops.Facts) {
	f.Node.ID, f.Node.Release, f.Node.Build, f.Node.BootUs, f.Node.RawUs = n.cfg.Node, n.cfg.Release, n.cfg.Build, ctx.Now, ctx.Raw
	switch {
	case n.cfg.Client:
		f.Node.Roles = append(f.Node.Roles, "client")
	case n.cfg.MetaOnly:
		f.Node.Roles = append(f.Node.Roles, "meta")
	default:
		f.Node.Roles = append(f.Node.Roles, "storage")
	}
	if n.cfg.Session && !n.cfg.Client {
		f.Node.Roles = append(f.Node.Roles, "mount")
	}
	f.Map = ops.Map{Epoch: n.epoch, Sessions: n.table.Version, ShardMap: n.mapV, Format: n.format, ReportsTo: n.Ctl().Node, SessionsMalformed: n.badSessions,
		Memberships: n.members}
	if len(n.cfg.Ctls) > 1 {
		f.Map.MovesInUs = meta.MoveAfter - min(meta.MoveAfter, max(ctx.Now-n.served.Boot, ctx.Raw-n.served.Raw))
	}
	if n.members > 0 {
		f.Map.MembershipAgeUs = ctx.Now - n.memberAt
	}
	f.Loops = ops.AppendLoop(f.Loops, 0, ctx.Pool)
	if n.sess != nil {
		inc, left, age := n.sess.Held(lease.Now(ctx))
		f.Session = ops.Session{ID: n.sess.Session(), Incarnation: inc, LeaseLeftUs: left, RenewalAgeUs: age, Grants: f.Session.Grants[:0]}
		n.held = n.grants.Held(n.held[:0])
		for _, g := range n.held {
			f.Session.Grants = append(f.Session.Grants, ops.Grant{Pool: uint32(g.Pool), Grant: g.Grant, Buffered: g.Buffered, Flushed: g.Flushed})
		}
	}
}

var phases = [...]string{recovering: "recovering", formatting: "formatting", opened: "open", failed: "failed"}

// Facts copies the device's part of the node's facts into f: its disk, PG members and MetaStore replicas.
func (d *Device) Facts(ctx *core.Context, f *ops.Facts) {
	var k *ops.Disk
	f.Disks, k = grow(f.Disks)
	*k = ops.Disk{Loop: d.cfg.Loop, Device: d.cfg.Device, State: phases[d.phase], Log: disklog.LogDigest(d.opened.Log), Blocks: d.opened.Blocks,
		Room: d.opened.Blocks - d.opened.Reserve, Epoch: d.epoch, Sessions: d.held, MemberAckUs: k.MemberAckUs[:0]}
	if f.Loops = ops.AppendLoop(f.Loops, d.cfg.Loop, ctx.Pool); len(f.Loops) > 0 && f.Loops[len(f.Loops)-1].Loop == d.cfg.Loop {
		f.Loops[len(f.Loops)-1].RecoveryBytes = disklog.RecoveryBytes(d.cfg.Store.Log)
	}
	if d.startErr != nil {
		k.Error, k.HeldData = d.startErr.Error(), d.heldData
	}
	if d.st != nil {
		if l := d.st.Log(); l != nil {
			sc, w := l.Segments(), l.Writes()
			k.Reserve, k.Writes = l.ReserveBlocks(), ops.LogWrites{Data: w.Data, Disk: w.Disk}
			k.Segments = ops.Segments{Free: sc.Free, Used: sc.Used, Quarantined: sc.Quarantined, Slot: sc.Slot, LiveTenths: sc.LiveTenths,
				RaftBlobBlocks: sc.RaftBlocks, SlotsInUse: sc.SlotsInUse, SlotsPerSegment: uint32(sc.SlotsPer), SlotsReleasing: uint32(d.st.SlotsReleasing())}
			for i, name := range [...]string{disklog.Hot: "hot", disklog.Cold: "cold", disklog.Meta: "meta"} {
				k.Segments.Streams[i] = ops.StreamUse{Stream: name, Used: sc.Streams[i].Used, Live: sc.Streams[i].Live}
			}
		}
		k.OldestIOUs = d.st.Oldest(ctx.Now, ctx.Stood)
		switch d.phase {
		case recovering:
			k.StartUs, k.StartIdleUs = ctx.Now-min(d.start.Boot, ctx.Now), k.OldestIOUs
		case formatting:
			k.StartUs, k.StartIdleUs = ctx.Now-min(d.start.Boot, ctx.Now), d.st.Log().FormatIdle(ctx.Now, ctx.Stood)
		}
		if err := d.st.Err(); err != nil {
			k.Error = err.Error()
		}
		if d.phase != formatting {
			k.Store = d.st.Phase()
		}
		k.CleanerWaiting = uint32(d.st.CleanWaiting())
		k.HeaderCache, k.Headerless = uint32(d.st.HeaderCache()), d.st.Headerless()
		if x := d.st.Index(); x != nil {
			k.IndexRuns = uint32(x.Tree().Runs())
		}
		limit, over := d.st.IndexOver(ctx.Now)
		k.IndexRunLimit, k.IndexOverUs, k.OldestJobUs = uint32(limit), over, d.oldestJob(ctx)
		k.ReadPerSec, k.WrittenPerSec = d.st.Throughput(ctx.Now)
		k.Health.RecoveryRate, k.Health.LastRebuildRate = d.st.Recovered(ctx.Now)
		k.Space = ops.SpaceOf(d.st)
		if s := d.stall; k.Space.Stalled && s.since != 0 && s.at == k.Space.DurableLSN {
			k.Space.StalledUs = ctx.Now - min(s.since, ctx.Now)
		}
		if a, ok := d.st.Admission(); ok {
			k.Admission = ops.Admission{Charging: a.Charging, Measured: a.Measured, SharePercent: uint32(a.Share * 100), RatePerSec: uint64(a.PerSec),
				Tokens: a.Tokens, Carry: a.Carry, Held: uint32(a.Held), WindowFreed: a.Freed, WindowSpent: a.Spent, WindowAgeUs: ctx.Now - min(a.WindowAt, ctx.Now)}
		}
		fv := d.st.FillView()
		k.LogFill = ops.LogFill{UsedBlocks: fv.UsedBlocks, Victim: fv.Victim, NoVictim: fv.NoVictim, NoVictimSegments: uint32(fv.NoVictimSegments),
			FloorIndex: fv.FloorIndex, FloorIndexLSN: fv.FloorIndexLSN, Refused: fv.Refused}
		if fv.Victim != 0 {
			k.LogFill.VictimAgeUs = ctx.Now - min(fv.VictimAt, ctx.Now)
		}
		if fv.Refused != "" {
			k.LogFill.RefusedAgeUs = ctx.Now - min(fv.RefusedAt, ctx.Now)
		}
		if n := fv.Checkpoints; n.Count > 0 {
			k.LogFill.FailedCheckpoints, k.LogFill.CheckpointFailedAgeUs = n.Count, ctx.Now-min(n.At, ctx.Now)
		}
		fl := d.st.ReplayFloor()
		k.Floor = ops.ReplayFloor{Held: fl.Held, Gated: fl.Gated, Unreadable: fl.Unreadable, Pool: uint32(fl.Pool), LagBytes: fl.LagBytes,
			Segments: uint32(fl.Segments), Slots: uint32(fl.Slots), CleanerShort: fl.Short, WindowBytes: fl.WindowBytes}
		if k.Floor.Lost = d.st.LostLSN(); d.rep != nil {
			k.Floor.LostPGs = lostPGs(d.st, d.rep.Table(), d.rep.Disk())
		}
		if fl.Held {
			k.Floor.AgeUs = ctx.Now - min(fl.At, ctx.Now)
			if d.rep != nil {
				for _, p := range d.rep.Table().Pools {
					if p.ID == fl.Pool && len(p.PGs) > 0 {
						k.Floor.PG = core.PGIndexOf(fl.Chunk.Hash(), uint32(len(p.PGs)))
					}
				}
			}
		}
		io, sum := d.st.Errors()
		k.Health.IOErrors, k.Health.ChecksumErrors = io.N, sum.N
		if io.N > 0 {
			k.Health.IOErrorAgeUs = ctx.Now - min(io.Last, ctx.Now)
		}
		if sum.N > 0 {
			k.Health.ChecksumErrorAgeUs = ctx.Now - min(sum.Last, ctx.Now)
		}
		rs, sc := d.st.RepairStats(), d.st.ScrubStats()
		k.Health.Repaired, k.Health.Unrepaired, k.Health.ScrubPasses, k.Health.ScrubBlocks = rs.Repaired, rs.Unrepaired, sc.Passes, sc.Blocks
		for _, u := range d.st.Unrepaired() {
			c := ops.Chunk{Volume: uint32(u.Chunk.Volume), Inode: uint64(u.Chunk.Inode), Index: u.Chunk.Index}
			if len(k.Health.UnrepairedChunks) < ops.MaxUnrepairedChunks && !slices.Contains(k.Health.UnrepairedChunks, c) {
				k.Health.UnrepairedChunks = append(k.Health.UnrepairedChunks, c)
			}
		}
		if sc.PassEnded != 0 {
			k.Health.ScrubAgeUs = ctx.Now - min(sc.PassEnded, ctx.Now)
		}
	}
	if r := d.rep; r != nil {
		k.SweepLeft = d.sweepLeft(ctx.Now)
		f.Dropped = ops.AppendDropped(f.Dropped, d.cfg.Loop, r.Undecoded())
		k.Disk, k.Fill, k.Run, k.LogFill.LimitBlocks = r.Disk(), r.Fill(), r.Run(), r.LimitBlocks()
		for _, l := range r.Reported().Latencies {
			k.MemberAckUs = append(k.MemberAckUs, ops.Latency{Disk: l.Disk, Us: l.Latency})
		}
		f.Members = members(ctx, r, &d.reads, f.Members, func(core.PGID) bool { return true })
		if t := r.Table(); t.Epoch != d.tableFacts.Epoch {
			copyTable(&d.tableFacts, t)
		}
		f.Table = d.tableFacts
	}
	for i, a := range d.metas {
		if a != nil && !errors.Is(a.Err(), meta.ErrRemoved) && (a.Err() != nil || a.Shard() == nil && a.NamingRetries() > 0) {
			var r *ops.Replica
			f.Replicas, r = grow(f.Replicas)
			*r = ops.Replica{Group: a.Group(), ID: a.ReplicaID(), Loop: d.cfg.Loop, Checks: true, Followers: r.Followers[:0], Voters: r.Voters[:0], Incoming: r.Incoming[:0], Outgoing: r.Outgoing[:0]}
			if err := a.Err(); err != nil {
				r.Error = err.Error()
			} else {
				r.NamingRetries = a.NamingRetries()
			}
			continue
		}
		if sh := d.running(i); sh != nil {
			f.Replicas = replicaFacts(ctx, sh, d.cfg.Loop, d.halts, f.Replicas)
			f.Dropped = droppedRaft(f.Dropped, sh, d.cfg.Loop)
			r := &f.Replicas[len(f.Replicas)-1]
			r.NamingRetries = a.NamingRetries()
			if d.closed(i) {
				r.Closed, r.Leader, r.Lease = true, 0, false
				r.Followers, r.Incoming, r.Outgoing = r.Followers[:0], r.Incoming[:0], r.Outgoing[:0]
			}
			if lg := d.cfg.Rounds.Log(); lg != nil {
				r.SlowestRoundUs = lg.SlowestRound(ctx.Now, ctx.Stood)
			}
			if r.Leader == r.ID {
				p := ops.PurgeFacts{HasTable: d.rep != nil && d.rep.Table().Epoch != 0}
				if !p.HasTable {
					p.NoTableUs = ctx.Now - min(d.start.Boot, ctx.Now)
				}
				p.Running, p.Pending, p.StalledUs = d.sv.PurgerState(ctx, r.Group)
				p.PassSlots, p.PassUs = d.sv.PurgerPass(r.Group)
				if w, ok := d.sv.LongestDrain(ctx, sh); ok {
					p.Pending = max(p.Pending, 1)
					p.Drain = &ops.DrainWait{Session: w.Session, Node: w.Node, Volume: w.Volume, Inode: w.Inode, ForUs: w.For, Fenced: w.Fenced, Flushing: w.Flushing}
					if n := d.pgs(w.Pool); n > 0 {
						c := core.ChunkID{Volume: core.VolumeID(w.Volume), Inode: core.InodeID(w.Inode), Index: w.Chunk}
						p.Drain.PG = &ops.PGName{Pool: uint32(w.Pool), PG: core.PGIndexOf(c.Hash(), n)}
					}
				}
				if w, ok := d.sv.OldestLeft(ctx, r.Group); ok {
					p.Pending = max(p.Pending, uint32(w.Files))
					p.Left = &ops.PurgeLeft{Volume: w.Volume, Inode: w.Inode, Chunk: w.Chunk, ForUs: w.For, Unfound: w.Why == meta.LeftUnfound, Refused: w.Why == meta.LeftRefused, Files: uint32(w.Files)}
					if n := d.pgs(w.Pool); n > 0 {
						c := core.ChunkID{Volume: core.VolumeID(w.Volume), Inode: core.InodeID(w.Inode), Index: w.Chunk}
						p.Left.PG = &ops.PGName{Pool: uint32(w.Pool), PG: core.PGIndexOf(c.Hash(), n)}
					}
				}
				if w, ok := d.sv.OldestUnread(ctx, r.Group); ok {
					p.Pending = max(p.Pending, uint32(w.Files))
					p.Unread = &ops.PurgeUnread{Volume: w.Volume, Inode: w.Inode, ForUs: w.For, Files: uint32(w.Files)}
				}
				if len(d.purges) < len(d.metas) {
					d.purges = make([]ops.PurgeFacts, len(d.metas))
				}
				d.purges[i] = p
				r.Purge = &d.purges[i]
			}
		}
	}
	for _, b := range d.sv.Behind(nil) {
		for i := range f.Replicas {
			if r := &f.Replicas[i]; r.Group == b.Group && r.Leader == r.ID {
				r.SessionsWant, r.SessionsWaitUs = b.Want, ctx.Now-min(b.Since, ctx.Now)
			}
		}
	}
	for _, a := range d.sv.EvictAsks() {
		e := ops.EvictAsk{Session: a.Session, Group: a.Group, Reason: "not re-registered with a new owner within a lease", AgeUs: ctx.Now - min(a.At, ctx.Now)}
		if a.Inode != 0 {
			e.Reason, e.Volume, e.Inode = "did not answer a purge's drain within recall_timeout", a.Volume, a.Inode
		}
		f.Evicted = append(f.Evicted, e)
	}
	f.Pairs = ops.AppendPairs(f.Pairs, d.cfg.Loop, d.cfg.Meta.Shard.Raft.Holder, d.cfg.Meta.Shard.Raft.Grantor, lease.Now(ctx))
}

// pgs is the number of PGs of pool id in the table the device holds, 0 for none.
func (d *Device) pgs(id core.PoolID) uint32 {
	if d.rep == nil {
		return 0
	}
	for _, p := range d.rep.Table().Pools {
		if p.ID == id {
			return uint32(len(p.PGs))
		}
	}
	return 0
}

// PGFacts copies into p the device's member of PG p.Pool.p.PG, false when its table holds no such PG.
func (d *Device) PGFacts(ctx *core.Context, p *ops.PGFacts) bool {
	r := d.rep
	if r == nil {
		return false
	}
	pg := core.PGID{Pool: core.PoolID(p.Pool), Index: p.PG}
	p.Members = members(ctx, r, &d.reads, p.Members, func(x core.PGID) bool { return x == pg })
	for _, m := range p.Members {
		for _, c := range r.UnfoundChunks(pg, m.Interval, nil) {
			p.Unfound = append(p.Unfound, ops.Chunk{Volume: uint32(c.Volume), Inode: uint64(c.Inode), Index: c.Index})
		}
	}
	for _, t := range r.Table().Pools {
		if t.ID == pg.Pool {
			return int(pg.Index) < len(t.PGs)
		}
	}
	return false
}

// members appends the PG members r's table names its disk in, of the PGs want takes, each with
// what r holds of it as primary, its recovery reads gathered in reads.
func members(ctx *core.Context, r *chunkstore.Replica, reads *[]chunkstore.SourceReads, dst []ops.Member, want func(core.PGID) bool) []ops.Member {
	disk := r.Disk()
	for _, p := range r.Table().Pools {
		pgs := uint32(len(p.PGs))
		var gated []uint32
		for i := range p.PGs {
			pg := core.PGID{Pool: p.ID, Index: uint32(i)}
			if !want(pg) {
				continue
			}
			e := &p.PGs[i]
			for _, m := range e.Members {
				if m.Disk != disk {
					continue
				}
				if gated == nil {
					gated = r.Store().Gated(p.ID, pgs)
				}
				var mf *ops.Member
				dst, mf = grow(dst)
				*mf = ops.Member{Disk: disk, Pool: uint32(p.ID), PG: uint32(i), Interval: e.Interval, Role: "member",
					InFlight: gated[i], Decided: r.Store().Decided(p.ID, uint32(i), pgs), Activated: e.Activated,
					PeerWaits: mf.PeerWaits[:0], Lacks: mf.Lacks[:0], OldestWriteWaits: mf.OldestWriteWaits[:0], RecoveryReads: mf.RecoveryReads[:0], UnfoundKept: mf.UnfoundKept[:0]}
				if m.Leaving {
					mf.Role = "leaving"
				}
				mf.ReadLease = r.ReadLease(ctx, pg)
				if l, ok := r.Lead(pg, e.Interval); ok {
					mf.Role, mf.Active, mf.Unfound, mf.Lacking, mf.Short, mf.State = "primary", l.Active, l.Unfound, l.Lacking, l.Short, "peering"
					mf.PeerWaits, mf.PeerAsked, mf.PeerPersist = r.PeeringWaits(pg, e.Interval, mf.PeerWaits)
					mf.PeerGivenUp = !l.Active && r.HearsDisksLeft(pg)
					mf.PeerLost, mf.PeerHeld = r.PeeringLost(pg, e.Interval), r.PeeringHeld(pg, e.Interval)
					mf.DownReplied, mf.FullGone = r.FullSources(pg, e.Interval)
					mf.Lacks = r.Lacks(pg, e.Interval, mf.Lacks)
					for _, c := range r.UnfoundKept(pg, nil) {
						mf.UnfoundKept = append(mf.UnfoundKept, ops.Listed{Pool: uint32(p.ID), PG: uint32(i), Kept: c.Version,
							Chunk: ops.Chunk{Volume: uint32(c.Chunk.Volume), Inode: uint64(c.Chunk.Inode), Index: c.Chunk.Index}})
					}
					*reads = r.RecoveryReads(pg, e.Interval, (*reads)[:0])
					for _, s := range *reads {
						mf.RecoveryReads = append(mf.RecoveryReads, ops.SourceReads{Disk: s.Disk, Reads: s.Reads, OldestAgeUs: ctx.Now - min(max(s.Oldest.Boot, ctx.Stood), ctx.Now)})
					}
					var at core.Tick
					if mf.Writes, at, mf.OldestWriteHeld, mf.OldestWriteWaits = r.Writes(pg, mf.OldestWriteWaits); mf.Writes > 0 {
						mf.OldestWriteAgeUs = ctx.Now - min(max(at, ctx.Stood), ctx.Now)
					}
					switch {
					case l.Active && e.Recovered:
						mf.State = "recovered"
					case l.Active:
						mf.State = "active"
					}
				}
			}
		}
	}
	return dst
}

var marks = [...]string{chunkstore.MarkUp: "up", chunkstore.MarkDown: "down", chunkstore.MarkMaint: "maintenance"}

// copyTable copies t into dst with every member's mark, reusing dst's arrays.
func copyTable(dst *ops.Table, t *chunkstore.Table) {
	dst.Epoch, dst.Pools = t.Epoch, dst.Pools[:0]
	for _, p := range t.Pools {
		var q *ops.PoolTable
		dst.Pools, q = grow(dst.Pools)
		q.Pool, q.Replicas, q.MinLive, q.PGs = uint32(p.ID), p.Replicas, p.MinLive, q.PGs[:0]
		for i := range p.PGs {
			e := &p.PGs[i]
			var g *ops.PG
			q.PGs, g = grow(q.PGs)
			g.Interval, g.Activated, g.Recovered, g.Members = e.Interval, e.Activated, e.Recovered, g.Members[:0]
			for _, m := range e.Members {
				g.Members = append(g.Members, ops.TableMember{Disk: m.Disk, Mark: marks[m.Mark], Leaving: m.Leaving})
			}
		}
	}
}

// replicaFacts appends replica sh's facts, hosted on loop, its halt's age from halts.
func replicaFacts(ctx *core.Context, sh *meta.Shard, loop uint32, halts []meta.Halt, dst []ops.Replica) []ops.Replica {
	var r *ops.Replica
	dst, r = grow(dst)
	group, id := sh.Name()
	st := sh.Raft().Status()
	*r = ops.Replica{Group: group, ID: id, Loop: loop, Term: st.Term, Leader: st.Lead, Commit: st.Commit, Applied: sh.State().Applied(),
		Lease: sh.Raft().LeaseRead(ctx), HandingTo: st.LeadTransferee, HaltIndex: sh.Halted(), HaltCause: sh.HaltCause().String(), Followers: r.Followers[:0], Voters: r.Voters[:0], Incoming: r.Incoming[:0], Outgoing: r.Outgoing[:0],
		LeaderChanges: r.LeaderChanges[:0]}
	k := sh.Raft().Check()
	r.Checks, r.CheckIndex, r.CheckHash, r.CheckReplayed = true, k.Index, k.Hash, sh.Replayed()
	if on, idle := sh.Restoring(ctx.Now); on {
		r.Restoring, r.RestoreIdleUs = true, idle
	}
	for _, c := range sh.LeaderChanges() {
		if c.Term != 0 {
			r.LeaderChanges = append(r.LeaderChanges, ops.LeaderChange{Term: c.Term, Leader: c.Leader, AgeUs: ctx.Now - min(c.At, ctx.Now)})
		}
	}
	for _, h := range halts {
		if h.Group == group && h.ID == id && h.Index == r.HaltIndex {
			r.HaltAgeUs = ctx.Now - min(h.Since, ctx.Now)
		}
	}
	sh.Raft().Matches(ctx, func(id, match uint64, live, learner bool) {
		r.Followers = append(r.Followers, ops.Follower{ID: id, Match: match, Live: live, Learner: learner})
	})
	r.RoundUs, r.HungAfterUs = sh.Raft().RoundWait()
	_, cs := sh.Raft().Applied()
	r.Voters = append(r.Voters[:0], cs.Voters...)
	if st.Lead == id && len(cs.VotersOutgoing) > 0 {
		r.Incoming, r.Outgoing = append(r.Incoming, cs.Voters...), append(r.Outgoing, cs.VotersOutgoing...)
	}
	return dst
}

// droppedRaft appends the messages to replica sh, hosted on loop, that it dropped because they did not decode.
func droppedRaft(dst []ops.DroppedFrames, sh *meta.Shard, loop uint32) []ops.DroppedFrames {
	if n := sh.Raft().Stats().Undecodable; n > 0 {
		group, _ := sh.Name()
		dst = append(dst, ops.DroppedFrames{Loop: loop, Kind: fmt.Sprintf("raft of group %d", group), Frames: n})
	}
	return dst
}

// CtlReport copies a control-plane voter's facts, keeping its copy of the cluster map between
// answers: a follower decodes its applied ctl/ state again only once its applied index moves, and
// either reads its audit log again only once auditAt, the audit sequence its copy was read at, moves.
type CtlReport struct {
	auditAt uint64
	ctl     ops.Ctl
	leader  ops.Leader
	gaps    []meta.DiskGap
	staged  []meta.Replica
	disks   []chunkstore.Disk
	stalls  []chunkstore.StallScratch
	cut     ops.CutOff
	applied uint64
	held    bool
}

// Facts copies a control-plane voter's facts into f: its replica, the committed ctl/ state it
// applied and, while it leads, the leader's soft state.
func (r *CtlReport) Facts(ctx *core.Context, h *meta.CtlHost, node, release uint32, f *ops.Facts) {
	f.Node.ID, f.Node.Release, f.Node.BootUs, f.Node.RawUs = node, release, ctx.Now, ctx.Raw
	f.Node.Roles = append(f.Node.Roles, "control-plane")
	f.Loops = ops.AppendLoop(f.Loops, 0, ctx.Pool)
	if h == nil {
		return
	}
	sh := h.Shard()
	if sh == nil {
		return
	}
	f.Replicas = replicaFacts(ctx, sh, 0, nil, f.Replicas)
	f.Replicas[len(f.Replicas)-1].SlowestRoundUs = h.SlowestRound(ctx.Now, ctx.Stood)
	f.Dropped = droppedRaft(ops.AppendDropped(f.Dropped, 0, h.Undecoded()), sh, 0)
	hl, gr := h.Leases()
	f.Pairs = ops.AppendPairs(f.Pairs, 0, hl, gr, lease.Now(ctx))
	applied := f.Replicas[len(f.Replicas)-1].Applied
	lead := h.Control()
	switch {
	case lead != nil:
		committed(lead, sh.State(), &r.ctl, &r.auditAt)
		r.held = false
	case !r.held || r.applied != applied:
		c, err := meta.NewControl(sh.State(), 0)
		if err != nil {
			return
		}
		committed(c, sh.State(), &r.ctl, &r.auditAt)
		r.held, r.applied = true, applied
	}
	k := &r.ctl
	f.Map = ops.Map{Epoch: k.Table.Epoch, Sessions: k.Sessions.Version, ShardMap: k.MapV, Format: k.Format}
	f.Ctl = k
	if lead != nil {
		r.soft(lease.Now(ctx), lead)
		f.Map.ReportsTo, f.Leader = node, &r.leader
		if det := lead.Detector(); det != nil {
			f.Dropped = ops.AppendDropped(f.Dropped, 0, det.Undecoded())
		}
	}
}

// committed copies c's committed state into k, reusing k's arrays, with the newest audit entries of state, which c leads or was loaded from,
// read again only once the next audit sequence moves from *auditAt, a failed read included.
func committed(c *meta.Control, state *meta.State, k *ops.Ctl, auditAt *uint64) {
	k.Format, k.MapV, k.Pools, k.Disks = c.Format(), c.ShardMapVersion(), k.Pools[:0], k.Disks[:0]
	for _, p := range c.Pools() {
		k.Pools = append(k.Pools, ops.Pool{Pool: uint32(p.ID), Replicas: uint32(p.Pool.Replicas), MinLive: uint32(p.Pool.MinLive), Data: uint32(p.Pool.Data),
			Parity: uint32(p.Pool.Parity), MaxPerDomain: uint32(p.Pool.MaxPerDomain), FailureDomain: p.Pool.FailureDomain, DiskClass: p.Pool.DiskClass, PGCount: p.Pool.PGCount})
	}
	copyTable(&k.Table, c.Table())
	c.EachDisk(func(d meta.DiskEntry) {
		k.Disks = append(k.Disks, ops.RecordedDisk{Disk: d.ID, Log: disklog.LogDigest(d.Log), Node: d.Node, Device: d.Device, Up: d.Up, Gone: d.Gone, Class: d.Class, DownAgeUs: d.Age, Drain: d.Drain,
			Maintenance: d.Maint, MaintenanceLeftUs: d.MaintLeft, Hold: d.Hold, HoldLeftUs: d.HoldLeft})
	})
	k.OutOfService = append(k.OutOfService[:0], c.OutOfServiceNodes()...)
	k.VotersFenced, k.VotersDeleted, k.VoterAddrs = c.Fenced(k.VotersFenced[:0]), c.Deleted(k.VotersDeleted[:0]), k.VoterAddrs[:0]
	c.EachVoterAddr(func(node uint32, addr string) {
		k.VoterAddrs = append(k.VoterAddrs, ops.Host{Node: node, Addr: addr, Ctl: true})
	})
	e := c.Export()
	k.Export = ops.Export{At: e.At, Verified: e.Verified, LastVerified: e.LastVerified, Every: e.Every}
	if *auditAt != c.AuditNext() {
		*auditAt, k.AuditLog = c.AuditNext(), k.AuditLog[:0]
		audits, _ := c.AuditTail(state, ops.MaxAuditLog, nil)
		for _, a := range audits {
			k.AuditLog = append(k.AuditLog, ops.AuditRecord{Seq: a.Seq, At: a.At, Command: a.Command, Args: a.Args, Operator: a.Operator, Note: a.Note})
		}
	}
	st := c.SessionTable()
	k.Sessions = ops.SessionTable{Version: st.Version, Acked: st.Acked, Next: st.Next, Sessions: k.Sessions.Sessions[:0]}
	for _, e := range st.Sessions {
		k.Sessions.Sessions = append(k.Sessions.Sessions, ops.SessionEntry{ID: e.ID, Node: e.Node, Incarnation: e.Incarnation, Fenced: e.Fenced})
	}
	k.Groups = k.Groups[:0]
	for _, g := range c.ShardMap().Groups {
		var og *ops.Group
		k.Groups, og = grow(k.Groups)
		og.Group, og.Voters = g.ID, og.Voters[:0]
		for _, v := range g.Voters {
			og.Voters = append(og.Voters, ops.Voter{ID: v.ID, Node: v.Node, Disk: v.Disk})
		}
	}
}

func downCause(st chunkstore.DownState) string {
	switch {
	case st.Full:
		return "full"
	case st.Failed:
		return "failed"
	case st.Stalled:
		return "stalled"
	}
	return "silent"
}

// soft copies leader c's soft state at t into r.leader, reusing its arrays.
func (r *CtlReport) soft(t lease.Time, c *meta.Control) {
	now, l := t.Boot, &r.leader
	l.Evictions, l.Nodes, l.Disks, l.PGs = l.Evictions[:0], l.Nodes[:0], l.Disks[:0], l.PGs[:0]
	c.Evicting(t, func(id uint64, by uint32, since, left core.Tick) {
		e := ops.Eviction{Session: id, FenceInUs: left, AskedBy: by, AgeUs: now - min(since, now)}
		if i := slices.IndexFunc(c.SessionTable().Sessions, func(s meta.SessionEntry) bool { return s.ID == id }); i >= 0 {
			e.Node = c.SessionTable().Sessions[i].Node
		}
		l.Evictions = append(l.Evictions, e)
	})
	l.Refused = l.Refused[:0]
	c.Refused(now, func(id uint64, by uint32, at core.Tick, waits bool) {
		l.Refused = append(l.Refused, ops.RefusedEviction{Session: id, AskedBy: by, AgeUs: now - min(at, now), Waits: waits})
	})
	c.EachHeard(func(node, release uint32, heard core.Tick) {
		l.Nodes = append(l.Nodes, ops.LeaderNode{Node: node, Release: release, HeardAgeUs: now - min(heard, now)})
	})
	l.RemovedVoters = l.RemovedVoters[:0]
	c.EachRemovedVoter(func(node uint32, id uint64, heard core.Tick, told bool) {
		v := ops.RemovedVoter{Node: node, Replica: id, NotHeard: heard == 0, Told: told}
		if heard != 0 {
			v.HeardAgeUs = now - min(heard, now)
		}
		l.RemovedVoters = append(l.RemovedVoters, v)
	})
	slices.SortFunc(l.RemovedVoters, func(a, b ops.RemovedVoter) int { return cmp.Compare(a.Node, b.Node) })
	r.staged, l.StagedAddr, _ = c.StagedReplacement(r.staged[:0])
	l.StagedCtl = l.StagedCtl[:0]
	for _, v := range r.staged {
		l.StagedCtl = append(l.StagedCtl, ops.Voter{ID: v.ID, Node: v.Node, Disk: v.Disk})
	}
	l.VoterMarks = l.VoterMarks[:0]
	c.EachVoterMark(func(node uint32, until core.Tick) {
		l.VoterMarks = append(l.VoterMarks, ops.VoterMark{Node: node, LeftUs: until - min(now, until)})
	})
	l.CutOff = nil
	if co, ok := c.CutOff(t); ok {
		r.cut = ops.CutOff{AgeUs: co.Ago, LeftUs: co.Left, AgainUs: co.Again}
		l.CutOff = &r.cut
	}
	if det := c.Detector(); det != nil {
		disks := false
		c.EachDisk(func(d meta.DiskEntry) {
			heard, flaps, ok := det.Heard(d.ID)
			if !ok {
				return
			}
			mark, since := det.Mark(d.ID)
			ld := ops.LeaderDisk{Disk: d.ID, Mark: marks[mark], HeardAgeUs: now - min(heard, now), NotHeard: !det.Known(d.ID), Flaps: uint32(flaps)}
			if mark == chunkstore.MarkDown {
				ld.DownAgeUs = now - min(since, now)
				if !disks {
					r.disks, disks = c.AppendDisks(r.disks[:0]), true
				}
				if pg, none := c.NoDestination(d.ID, r.disks); none {
					ld.Nowhere = &ops.PGName{Pool: uint32(pg.Pool), PG: pg.Index}
				}
				if st, ok := det.Down(d.ID); ok {
					ld.Cause, ld.Damped, ld.Normal = downCause(st), st.Damped, st.Normal
					if st.Normal {
						ld.NormalAgeUs = now - min(st.NormalFrom, now)
					}
					stopped, unrefilled := det.Held(d.ID, now)
					ld.Needed, ld.Refilled = stopped, stopped && !unrefilled
				}
			}
			st := det.Stalls(d.ID, now)
			ld.Stalled, ld.Slow, ld.Failed = st.Stalled, st.Slow, st.Failed
			if st.At != 0 {
				ld.StallAgeUs, ld.StallIOUs = now-min(st.At, now), st.IO
			}
			ld.SlowKept, ld.Doubted = slices.Contains(det.Slow(), d.ID), det.Doubted(d.ID, now)
			fl := det.Flicker(d.ID, now)
			ld.Flicker = ops.Flicker{Count: uint32(fl.Count), Limit: uint32(fl.Limit), WindowUs: fl.Window, Out: fl.Out, Kept: fl.Kept}
			if fl.Out {
				ld.Flicker.OutAgeUs = now - fl.OutSince
			}
			if fl.Count >= chunkstore.WarnFlickers || fl.Out {
				if !disks {
					r.disks, disks = c.AppendDisks(r.disks[:0]), true
				}
				_, ld.Flicker.Nowhere = c.NoDestination(d.ID, r.disks)
			}
			l.Disks = append(l.Disks, ld)
		})
	}
	for _, p := range c.Table().Pools {
		for i := range p.PGs {
			if s := c.Lead(core.PGID{Pool: p.ID, Index: uint32(i)}); s != nil {
				l.PGs = append(l.PGs, ops.LeadPG{Pool: uint32(p.ID), PG: uint32(i), Interval: s.Interval, Active: s.Active, Unfound: s.Unfound, Lacking: s.Lacking, Short: s.Short})
			}
		}
	}
	l.Pools = l.Pools[:0]
	for i, p := range c.Pools() {
		var ps *ops.PoolState
		l.Pools, ps = grow(l.Pools)
		if fig, cond, ok := c.Capacity(p.ID); ok {
			ops.PoolFigures(ps, uint32(p.ID), fig, cond)
			r.gaps, ps.GrantLimit = c.Gaps(p.ID, r.gaps[:0])
			for _, g := range r.gaps {
				if i := slices.IndexFunc(ps.Disks, func(d ops.PoolDisk) bool { return d.Disk == g.Disk }); i >= 0 {
					ps.Disks[i].Gap, ps.Disks[i].Reserve = g.Gap, g.Reserve
				}
			}
		} else {
			*ps = ops.PoolState{Pool: uint32(p.ID), Stuck: ps.Stuck[:0], Blocked: ps.Blocked[:0], Unsized: ps.Unsized[:0], Disks: ps.Disks[:0], Domains: ps.Domains[:0], UnheardFrom: ps.UnheardFrom}
		}
		mounts, blocks := c.Unheard(p.ID)
		ps.UnheardMounts, ps.Unheard, ps.WritesWait = uint32(mounts), blocks, c.WritesWait(p.ID)
		if ps.UnheardFrom = ps.UnheardFrom[:0]; mounts > 0 {
			c.EachUnheard(p.ID, func(s *meta.SessionEntry, renewed core.Tick) {
				if len(ps.UnheardFrom) == ops.MaxMountLines {
					return
				}
				u := ops.UnheardMount{Session: s.ID, Node: s.Node}
				if renewed != 0 {
					u.RenewedAgeUs = max(now-min(renewed, now), 1)
				}
				ps.UnheardFrom = append(ps.UnheardFrom, u)
			})
		}
		var since core.Tick
		var ok bool
		if since, ps.Unsized, ok = c.Unready(p.ID, ps.Unsized); ok && !ps.Ready {
			ps.NotReadyUs = now - min(since, now)
		}
		if i == len(r.stalls) {
			r.stalls = append(r.stalls, chunkstore.StallScratch{})
		}
		ps.Stalls = c.Stalls(p.ID, now, &r.stalls[i])
	}
}

// lostPGs names the PGs of t that have disk among their members and whose peering st answers as lost.
func lostPGs(st *chunkstore.Store, t *chunkstore.Table, disk uint32) []ops.PGName {
	var out []ops.PGName
	for _, p := range t.Pools {
		for i, e := range p.PGs {
			if slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk == disk }) && st.LostPG(p.ID, uint32(i), uint32(len(p.PGs))) {
				out = append(out, ops.PGName{Pool: uint32(p.ID), PG: uint32(i)})
			}
		}
	}
	return out
}
