package chunkstore

import (
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// PeerTimer is the timer on which a member answers the peering it waited on: the end of its restart wait or of a grant to a primary the interval moves away from.
const PeerTimer core.TimerID = 0x70656572

// persistBit marks the store requests that persist a missing list, numbered apart from the others.
const persistBit = 1 << 63

// peering is a primary's peering of its lead's interval: the request ID its messages carry, the times it sent its requests, or once it decided its lists, the answers it has some pages of, the replies it reached, and once it decided, each chunk's kept version, in chunk order, and the up members that persisted their lists.
type peering struct {
	id      core.RequestID
	asked   uint32
	gathers []gather
	replies []peerReply
	// heard is set while peering has every answer it decides from, by the replica's table (judge).
	heard   bool
	decided bool
	kept    []keptChunk
	acked   []uint32
	on      bool
	all     []replyChunk
	// told is set once the control plane was told that every up member persisted its list.
	told bool
}

// peerAsk is a peering request a member has yet to answer: from a primary's loop, or from this disk's own lead when local, for page page, behind chunk after.
type peerAsk struct {
	peer     core.NodeID
	id       core.RequestID
	epoch    uint64
	pg       core.PGID
	interval uint32
	local    bool
	disk     uint32
	page     uint32
	after    core.ChunkID
}

// persistReq is a missing list the store is persisting, for a primary's loop or, when local, this disk's own lead.
type persistReq struct {
	id       uint64
	peer     core.NodeID
	msgID    core.RequestID
	pg       core.PGID
	interval uint32
	local    bool
	run      uint64
}

// seenEpoch is the newest table epoch a holder reported in its lease requests and heartbeats.
type seenEpoch struct {
	peer  core.NodeID
	epoch uint64
}

// see records the table epoch holder peer reported, and returns the record.
func (r *Replica) see(peer core.NodeID, epoch uint64) *seenEpoch {
	i, ok := slices.BinarySearchFunc(r.seen, peer, func(s seenEpoch, p core.NodeID) int { return compareNode(s.peer, p) })
	if !ok {
		r.seen = slices.Insert(r.seen, i, seenEpoch{peer: peer})
	}
	r.seen[i].epoch = max(r.seen[i].epoch, epoch)
	return &r.seen[i]
}

func (r *Replica) seenEpoch(peer core.NodeID) uint64 {
	if i, ok := slices.BinarySearchFunc(r.seen, peer, func(s seenEpoch, p core.NodeID) int { return compareNode(s.peer, p) }); ok {
		return r.seen[i].epoch
	}
	return 0
}

// peerWork moves peering on after any event: the members' answers it waited to give and each lead's peering, started, decided or activated.
func (r *Replica) peerWork(ctx *core.Context, out *ReplicaOutput) {
	for i := range r.leads {
		l := &r.leads[i]
		p, e := r.table.entry(l.pg)
		if l.active || l.asking || e.live() < int(p.MinLive) {
			continue
		}
		if l.peer == nil {
			r.peerID++
			l.peer = &peering{id: core.RequestID(r.peerID)}
			r.askPeers(i)
		}
	}
	for i := range r.leads {
		if l := &r.leads[i]; !l.active && l.peer != nil && l.peer.decided {
			r.tryActivate(ctx, i, out)
		}
	}
	for i := range r.leads {
		if pr := r.leads[i].peer; pr != nil && pr.heard && !pr.decided && r.step(ctx, out) {
			r.decide(ctx, i, out)
		}
	}
	r.peerSend(ctx, out)
	r.persistWhole(ctx, out)
	r.answerPeers(ctx, out)
	r.peerSend(ctx, out)
}

// askPeers has peering ask every up member of the lead's interval and of the past intervals since its last activated one, its own disk locally, and the interval's down members, which it does not wait for, but none that answered.
func (r *Replica) askPeers(i int) {
	r.pager.due = true
	pr := r.leads[i].peer
	pr.asked++
	_, e := r.table.entry(r.leads[i].pg)
	ask := func(disk uint32) {
		if !slices.ContainsFunc(pr.gathers, func(g gather) bool { return g.disk == disk }) && !slices.ContainsFunc(pr.replies, func(p peerReply) bool { return p.disk == disk }) {
			pr.gathers = append(pr.gathers, gather{disk: disk})
		}
	}
	r.peerDisks = r.peerDisksOf(e, r.peerDisks[:0])
	for _, d := range r.peerDisks {
		ask(d)
	}
	for _, m := range e.Members {
		if m.Mark == MarkDown && !slices.Contains(r.peerDisks, m.Disk) {
			ask(m.Disk)
		}
	}
}

// peerDisksOf appends the disks peering of e's interval asks: the up members of the interval and of its past intervals since the last activated one, and those a give-up left to hear, whatever their marks.
func (r *Replica) peerDisksOf(e *PGEntry, dst []uint32) []uint32 {
	add := func(ms []Member) {
		for _, m := range ms {
			if m.Mark == MarkUp && !slices.Contains(dst, m.Disk) {
				dst = append(dst, m.Disk)
			}
		}
	}
	add(e.Members)
	for _, p := range e.Past {
		if r.peers(e, p.Interval) {
			add(p.Members)
		}
	}
	for _, d := range r.mustHear(e) {
		if !slices.Contains(dst, d) {
			dst = append(dst, d)
		}
	}
	return dst
}

func (r *Replica) mustHear(e *PGEntry) []uint32 {
	if r.plant.giveUpSkipsSilent {
		return nil
	}
	return e.mustHear()
}

// heardLeft reports whether replies hold an answer, lost or not, of every disk a give-up left to hear, or a vouching one that persisted a decision made after the give-up, which heard them itself. The later decision of one answering lost does not count, as the keep rule takes no list from it.
func (r *Replica) heardLeft(e *PGEntry, replies []peerReply) bool {
	hear := r.mustHear(e)
	return !slices.ContainsFunc(hear, func(d uint32) bool {
		return !slices.ContainsFunc(replies, func(p peerReply) bool { return p.disk == d })
	}) || slices.ContainsFunc(replies, func(p peerReply) bool { return vouches(&p, r.plant) && p.decided > e.givenUp() })
}

// peers reports whether peering of e's interval reaches past interval k (peersFrom).
func (r *Replica) peers(e *PGEntry, k uint32) bool {
	from := e.peersFrom()
	if r.plant.skipPastFound {
		from = max(from, e.givenUp()+1)
	}
	return k >= from && k < e.Interval && (!r.plant.stopPreviousOnly || k+1 == e.Interval) && (!r.plant.lastActivatedOnly || k == e.Activated) &&
		(!r.plant.skipPastGiveUp || e.givenUp() == 0)
}

func (r *Replica) queueAsk(a peerAsk) {
	for i := range r.pager.asks {
		if q := &r.pager.asks[i]; q.peer == a.peer && q.local == a.local && q.pg == a.pg {
			*q = a
			return
		}
	}
	r.pager.asks = append(r.pager.asks, a)
}

// peerAsked takes a primary's peering request: one for another disk, which this loop's disk replaced, is ignored, one tagged with a newer table than the replica's waits for that table, one for an older interval is ignored, as the primary learns of the newer table from the control plane, and one of a peering older than the newest heard is.
func (r *Replica) peerAsked(ctx *core.Context, ev *core.Event, p *Peering, out *ReplicaOutput) bool {
	_, e := r.table.named(p.PG)
	switch {
	case p.Disk != r.cfg.Disk && !r.plant.answerForOldDisk, !r.hears(ev.Peer, p):
	case p.PG.Epoch > r.table.Epoch:
		r.park(ctx, ev, p.PG.Epoch, out)
		return true
	case e != nil && p.PG.Interval == e.Interval:
		r.queueAsk(peerAsk{peer: ev.Peer, id: p.ID, epoch: p.PG.Epoch, pg: p.PG.PG, interval: p.PG.Interval, disk: p.Disk, page: p.Page, after: p.After})
	}
	return false
}

// answerPeers answers the first peering request it may, if the pass's step is left (step): in the PG's current interval, once the restart wait is over and every chunk of the PG a give-up drops is dropped, no grant to a primary the interval moves away from runs, and the store has resolved every write of the PG and every list it persists.
func (r *Replica) answerPeers(ctx *core.Context, out *ReplicaOutput) {
	if !r.standsLogged(ctx) {
		return
	}
	for i := 0; i < len(r.pager.asks); {
		if r.pager.stepAt == ctx.Now {
			r.armPeer(ctx, ctx.Now+1, out)
			return
		}
		a := r.pager.asks[i]
		p, e := r.table.named(PGFields{Epoch: a.epoch, PG: a.pg, Interval: a.interval})
		if e == nil || e.Interval != a.interval {
			r.pager.asks = slices.Delete(r.pager.asks, i, i+1)
			continue
		}
		if r.dropping(a.pg) || !r.mayPeer(ctx, e, out) {
			i++
			continue
		}
		var after *core.ChunkID
		if a.page > 0 {
			after = &a.after
		}
		chunks, decided, more, err := r.st.PeerPage(a.pg.Pool, a.pg.Index, uint32(len(p.PGs)), after, r.pager.page, r.peerChunks[:0])
		if err == nil && r.dropEnded(ctx, &a, uint32(len(p.PGs))) {
			chunks, decided, more, err = r.st.PeerPage(a.pg.Pool, a.pg.Index, uint32(len(p.PGs)), after, r.pager.page, chunks[:0])
		}
		r.peerChunks = chunks
		if err != nil {
			i++
			continue
		}
		if r.st.Full() {
			for j := range chunks {
				chunks[j].Full = true
			}
		}
		if j, ok := r.endedOf(a.pg); ok && !more {
			r.pager.ended[j].whole = true
		}
		r.pager.asks = slices.Delete(r.pager.asks, i, i+1)
		r.pager.stepAt = ctx.Now
		r.peerImages = r.st.Images(a.pg.Pool, a.pg.Index, uint32(len(p.PGs)), chunks, r.peerImages[:0])
		if r.st.withholds(a.pg.Pool, a.pg.Index, uint32(len(p.PGs)), decided) {
			r.peerImages = withholdEnded(chunks, r.peerImages)
		}
		r.noteMapped(a.pg.Pool, a.interval, chunks, out)
		m := &Peering{Kind: KindPeerReply, ID: a.id, PG: PGFields{Epoch: r.table.Epoch, PG: a.pg, Interval: a.interval}, Disk: a.disk, Decided: decided, Run: r.run, Answer: r.answerOf(a.pg), Page: a.page, After: a.after,
			Lost: r.st.LostPG(a.pg.Pool, a.pg.Index, uint32(len(p.PGs))), Stood: r.stood(a.pg, uint32(len(p.PGs)), decided), Last: !more, Chunks: chunks, Images: r.peerImages}
		if a.local {
			r.takePage(ctx, r.cfg.Disk, m, out)
			r.armPeer(ctx, ctx.Now+1, out)
			continue
		}
		r.frame = AppendPeering(r.frame[:0], m)
		r.sendLong(ctx, a.peer, out)
	}
}

// noteMapped records, for each of chunks the disk holds later versions of than its index maps, which its index maps.
func (r *Replica) noteMapped(pool core.PoolID, interval uint32, chunks []ChunkPeer, out *ReplicaOutput) {
	for i := range chunks {
		c := &chunks[i]
		if x, _ := r.st.Index().Chunk(pool, c.Chunk); x.Version != c.Logged {
			out.note(trace.OutMapped, uint64(r.cfg.Disk), c.Chunk.Hash(), uint64(interval), x.Version, 0)
		}
	}
}

// mayPeer reports whether this disk may join peering of e's interval now: its restart wait is over, and each primary of an interval since the last activated one that e moves the primary away from holds no grant from it that still runs, unless it reported a table at least as new as this disk's, and so adopted the interval. Otherwise it arms PeerTimer for the wait's end.
func (r *Replica) mayPeer(ctx *core.Context, e *PGEntry, out *ReplicaOutput) bool {
	t := lease.Now(ctx)
	if r.grantor.Waiting(t) {
		r.armPeer(ctx, r.grantor.WaitEnd(t), out)
		return false
	}
	self, next := r.addr(r.cfg.Disk), core.NodeID{}
	if d, ok := e.primary(); ok {
		next = r.addr(d)
	}
	for _, p := range e.Past {
		if p.Interval < e.Activated || p.Interval >= e.Interval {
			continue
		}
		past := PGEntry{Members: p.Members}
		d, ok := past.primary()
		if !ok {
			continue
		}
		if x := r.addr(d); r.reachable(d) && x != self && x != next && r.grantor.Live(x, t) && r.seenEpoch(x) < r.table.Epoch {
			r.armPeer(ctx, r.grantor.Until(x, t), out)
			return false
		}
	}
	return true
}

// armPeer arms PeerTimer for at unless it is armed sooner.
func (r *Replica) armPeer(ctx *core.Context, at core.Tick, out *ReplicaOutput) {
	if r.peerAt != 0 && r.peerAt <= at {
		return
	}
	r.peerAt = max(at, ctx.Now)
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: PeerTimer, At: r.peerAt})
}

// peerTick takes PeerTimer; a stale firing does nothing.
func (r *Replica) peerTick(ctx *core.Context) {
	if r.peerAt != 0 && ctx.Now >= r.peerAt {
		r.peerAt, r.pager.due = 0, true
	}
}

// sendLong sends the frame in r.frame, in a pool buffer the driver frees once sent if it is too long to go inline.
func (r *Replica) sendLong(ctx *core.Context, peer core.NodeID, out *ReplicaOutput) {
	a := core.Action{Kind: core.ActNetSend, Peer: peer}
	if err := Attach(ctx.Pool, &a.Msg, r.frame, core.NoBuf); err != nil {
		return
	}
	a.Reply = a.Msg.Buf != core.NoBuf
	out.Actions = append(out.Actions, a)
}

// peerReplied takes a member's answer to peering, from the loop that owns the disk it names.
func (r *Replica) peerReplied(ctx *core.Context, peer core.NodeID, p *Peering, out *ReplicaOutput) {
	i := r.lead(p.PG.PG)
	if i < 0 || r.leads[i].peer == nil || p.Disk == r.cfg.Disk || !r.reachable(p.Disk) || r.addr(p.Disk) != peer {
		return
	}
	_, e := r.table.named(p.PG)
	if e == nil {
		return
	}
	if r.peerDisks = r.peerDisksOf(e, r.peerDisks[:0]); slices.Contains(r.peerDisks, p.Disk) || downIn(e, p.Disk) {
		r.takePage(ctx, p.Disk, p, out)
	}
}

// peerReply records a member's whole answer to the lead's peering.
func (r *Replica) peerReply(i int, rp peerReply, out *ReplicaOutput) {
	l := &r.leads[i]
	pr := l.peer
	noteReply(l.pg, l.interval, rp.disk, rp.decided, rp.saidLost, rp.chunks, out)
	if _, e := r.table.entry(l.pg); r.plant.judgedOnArrival {
		rp.saidLost = rp.saidLost || missesDecision(e, &rp)
	}
	if j := slices.IndexFunc(pr.replies, func(p peerReply) bool { return p.disk == rp.disk }); j >= 0 {
		pr.replies[j] = rp
	} else {
		pr.replies = append(pr.replies, rp)
	}
	r.judge(l)
}

// judge has the replica's table say which of the lead's answers vouch and whether peering may decide from them, at each answer and, until it
// decides, at each new table: one may record active an interval whose decision a disk that answered before has lost. Peering may decide once every up
// member of the interval answered and a member up in each past interval that could have taken writes did, not answering lost: those since the last
// activated one with min_live live members and one up. After a give-up of a stopped PG it waits for the disks left too (heardLeft), and after a metadata restore a disk's node stood still through for the members that
// say which of its punches anyone was answered (held).
func (r *Replica) judge(l *lead) {
	pr := l.peer
	pl, e := r.table.entry(l.pg)
	r.peerDisks = r.peerDisksOf(e, r.peerDisks[:0])
	pr.replies = slices.DeleteFunc(pr.replies, func(p peerReply) bool { return !slices.Contains(r.peerDisks, p.disk) && !downIn(e, p.disk) })
	for j := range pr.replies {
		rp := &pr.replies[j]
		rp.lost = rp.saidLost || missesDecision(e, rp) && !r.plant.gapVouches && !r.plant.judgedOnArrival
	}
	answered := func(ms []Member, all bool) bool {
		for _, m := range ms {
			got := m.Mark == MarkUp && slices.ContainsFunc(pr.replies, func(p peerReply) bool { return p.disk == m.Disk && (all || vouches(&p, r.plant)) })
			if all && m.Mark == MarkUp && !got {
				return false
			}
			if !all && got {
				return true
			}
		}
		return all
	}
	pr.heard = answered(e.Members, true) && r.heardLeft(e, pr.replies) && !slices.ContainsFunc(e.Past, func(past PastInterval) bool {
		x := PGEntry{Members: past.Members}
		if r.plant.currentMinLive {
			past.MinLive = pl.MinLive
		}
		_, up := x.primary()
		return r.peers(e, past.Interval) && up && x.live() >= int(past.MinLive) && !answered(past.Members, false)
	}) && len(r.held(e, pr.replies, r.peerDisks[:0])) == 0
}

// setLeads makes kept the replica's leads by its new table, which judges the answers each peering among them holds, and returns those before.
func (r *Replica) setLeads(kept []lead) []lead {
	old := r.leads
	r.leads = kept
	for i := range r.leads {
		if l := &r.leads[i]; l.peer != nil && !l.peer.decided {
			r.judge(l)
		}
	}
	return old
}

func noteReply(pg core.PGID, interval, disk, decided uint32, lost bool, chunks []ChunkPeer, out *ReplicaOutput) {
	var l uint64
	if lost {
		l = 1
	}
	out.note(trace.OutReply, pgField(pg), uint64(interval), uint64(disk), uint64(decided), l)
	for j := range chunks {
		c := &chunks[j]
		var list uint64
		if c.Listed {
			list = c.Kept + 1
		}
		out.note(trace.OutReplyChunk, uint64(disk), c.Chunk.Hash(), c.Whole, c.Logged, list)
		if c.Doubt != 0 {
			out.note(trace.OutReplyDoubt, uint64(disk), c.Chunk.Hash(), c.Doubt, 0, 0)
		}
	}
}

// decide applies the keep rule to the replies; every up member of the interval then persists its missing list, this disk's own included (sendParts).
func (r *Replica) decide(ctx *core.Context, i int, out *ReplicaOutput) {
	l := &r.leads[i]
	r.pager.due = true
	pr := l.peer
	_, e := r.table.entry(l.pg)
	pr.all, pr.kept = keep(e, pr.replies, pr.all, pr.kept[:0], r.plant)
	pr.decided, pr.asked, pr.gathers = true, 1, nil
	out.note(trace.OutDecide, pgField(l.pg), uint64(l.interval), 0, 0, 0)
	for j := range pr.kept {
		out.note(trace.OutKept, pr.kept[j].chunk.Hash(), pr.kept[j].kept, 0, 0, 0)
	}
	for j := range pr.replies {
		if rp := &pr.replies[j]; upIn(e, rp.disk, e.Interval) {
			for _, cv := range rp.list {
				out.note(trace.OutListed, uint64(rp.disk), cv.Chunk.Hash(), cv.Version, 0, 0)
			}
		}
	}
	if r.plant.reportDecided {
		out.Activations = append(out.Activations, r.reportOf(l.pg, l.interval))
	}
}

// lacks reports whether the primary's index may differ from the version k keeps of a chunk of pool: it maps another, or holds that one only in part.
func (r *Replica) lacks(pool core.PoolID, k keptChunk) bool {
	x, _ := r.st.Index().Chunk(pool, k.chunk)
	return (x.Version != k.kept || x.Whole != k.kept) && !(r.plant.mergeOnDropped && x.Version > k.kept)
}

// persist has the store persist a missing list for q and an image entry for each chunk of image.
func (r *Replica) persist(ctx *core.Context, q persistReq, pgs uint32, list, image []ChunkVersion) {
	r.peerID++
	q.id, q.run = persistBit|r.peerID, r.run
	r.persists = append(r.persists, q)
	d := disklog.DecisionEntry(q.pg.Pool, q.pg.Index, pgs, q.interval)
	_, e := r.table.entry(q.pg)
	d.Last = e != nil && e.decisionGivenUp()
	r.st.persist(ctx, q.id, d, list, image, &r.sout)
}

// pgInterval is an interval of a PG.
type pgInterval struct {
	pg       core.PGID
	interval uint32
}

// mayJoin reports whether this disk takes the writes and recoveries of the PG's current interval: it persisted the
// interval's list in this run of its store. One that restarted since may have lost a version the primary counts as logged
// here, so the next it took would sit above a gap; it asks for a new interval as it starts or refuses one, and until then holds what it
// replayed.
func (r *Replica) mayJoin(pg core.PGID, interval uint32) bool {
	i, ok := slices.BinarySearchFunc(r.joined, pg, joinedPG)
	return r.plant.writePastRestart || ok && r.joined[i].interval == interval
}

// joined is the newest interval of a PG whose list this run of the store persisted, how many of its lists, one more for each
// a primary that peers in it again has it persist, as each changes what this disk says of the PG, and the peering that made the last one a primary sent.
type joined struct {
	pgInterval
	lists uint64
	last  peeringID
}

func joinedPG(j joined, pg core.PGID) int { return comparePG(j.pg, pg) }

// answerOf numbers what this disk says of the PG: anew once that changed without a new run or interval.
func (r *Replica) answerOf(pg core.PGID) uint64 {
	if i, ok := slices.BinarySearchFunc(r.joined, pg, joinedPG); ok && !r.plant.silentList {
		return r.pager.answerNo + r.joined[i].lists
	}
	return r.pager.answerNo
}

// join notes that this run of the store persisted the list of the PG's interval.
func (r *Replica) join(pg core.PGID, interval uint32) *joined {
	i, ok := slices.BinarySearchFunc(r.joined, pg, joinedPG)
	if !ok {
		r.joined = slices.Insert(r.joined, i, joined{pgInterval: pgInterval{pg: pg}})
	}
	r.joined[i].interval = max(r.joined[i].interval, interval)
	r.joined[i].lists++
	return &r.joined[i]
}

// endJoined forgets the intervals the table has ended, and the parts of their lists.
func (r *Replica) endJoined() {
	r.joined = slices.DeleteFunc(r.joined, func(j joined) bool {
		_, e := r.table.entry(j.pg)
		return e == nil || e.Interval != j.interval
	})
	ended := func(l listParts) bool {
		_, e := r.table.named(PGFields{Epoch: l.epoch, PG: l.pg})
		return e == nil || e.Interval != l.interval
	}
	r.pager.parts, r.pager.lists = slices.DeleteFunc(r.pager.parts, ended), slices.DeleteFunc(r.pager.lists, ended)
	r.pager.ended = slices.DeleteFunc(r.pager.ended, func(d endedDrop) bool {
		_, e := r.table.entry(d.pg)
		return e == nil
	})
	r.endHeard()
}

// unready is a member refusal's trace field: 1 while the store is not serving, as while it replays its log after a
// restart, rebuilds its index or is stopped by a disk fault.
func (r *Replica) unready() uint64 {
	if r.st.Serving() {
		return 0
	}
	return 1
}

// membersAsk asks for the next interval of every PG this disk is a member of but does not lead, as a restart does: its store rebuilt its index, and what it replayed waits for a decision.
func (r *Replica) membersAsk(out *ReplicaOutput) {
	for pi := range r.table.Pools {
		p := &r.table.Pools[pi]
		for i := range p.PGs {
			e := &p.PGs[i]
			if d, ok := e.primary(); (!ok || d != r.cfg.Disk) && slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == r.cfg.Disk }) {
				r.memberAsk(core.PGID{Pool: p.ID, Index: uint32(i)}, e.Interval, out)
			}
		}
	}
}

// memberAsk asks, once, for the interval after interval of a PG this disk is a member of, whose lists and writes its store's run takes no more.
func (r *Replica) memberAsk(pg core.PGID, interval uint32, out *ReplicaOutput) {
	a := PGFields{Epoch: r.table.Epoch, PG: pg, Interval: interval}
	if r.plant.memberNoAsk || slices.ContainsFunc(r.asks, func(b PGFields) bool { return b.PG == pg && b.Interval == interval }) {
		return
	}
	r.asks = append(r.asks, a)
	out.note(trace.OutAsk, pgField(pg), uint64(interval), 0, 0, 0)
	out.Asks = append(out.Asks, a)
}

// persistAsked takes a primary's missing list for the PG's current interval, persisting it; one for another disk is ignored, one tagged with a newer table waits for that table, and one for an older interval is refused. So is one made from what an earlier run of the store answered, whose replay may have lost what the answer claimed, or from an answer this disk has taken something back of (tookBack): the interval then waits for the next, which the member asks for. One of a peering this disk has heard a newer one after is ignored, and a copy of the last one it persisted only acknowledged (heardPeerings).
func (r *Replica) persistAsked(ctx *core.Context, ev *core.Event, p *Peering, out *ReplicaOutput) bool {
	_, e := r.table.named(p.PG)
	switch {
	case p.Disk != r.cfg.Disk:
	case p.PG.Epoch > r.table.Epoch:
		r.park(ctx, ev, p.PG.Epoch, out)
		return true
	case e == nil || p.PG.Interval != e.Interval || p.Run != r.run && !r.plant.listPastRestart, r.tookBack(p.PG.PG, peeringID{ev.Peer, p.ID}):
		if e != nil && p.PG.Interval == e.Interval {
			r.memberAsk(p.PG.PG, e.Interval, out)
		}
		r.persistAnswer(ctx, ev.Peer, p.ID, p.PG.PG, 0, out)
	case !r.newestHeard(p.PG.PG, p.PG.Interval, peeringID{ev.Peer, p.ID}),
		slices.ContainsFunc(r.persists, func(q persistReq) bool { return q.peer == ev.Peer && q.msgID == p.ID && q.pg == p.PG.PG }),
		slices.ContainsFunc(r.pager.lists, func(l listParts) bool { return l.peer == ev.Peer && l.id == p.ID && l.pg == p.PG.PG }):
	case r.persistedBefore(p.PG.PG, p.PG.Interval, peeringID{ev.Peer, p.ID}):
		r.persistAnswer(ctx, ev.Peer, p.ID, p.PG.PG, p.PG.Interval, out)
	default:
		if missing, images, whole := r.takePart(ctx, ev.Peer, p, out); whole {
			r.pager.lists = append(r.pager.lists, listParts{peer: ev.Peer, id: p.ID, epoch: p.PG.Epoch, pg: p.PG.PG, interval: p.PG.Interval, missing: missing, images: images})
		}
	}
	return false
}

// persisted takes the store's answer to a missing list it persisted: acknowledged to the primary that sent it, or counted toward this disk's own lead's activation. A member maps the gated versions of the PG the store kept, which a restart's replay or a lost lead left it.
func (r *Replica) persisted(ctx *core.Context, rp Reply, out *ReplicaOutput) {
	if rp.ID == r.standing.id {
		r.standLogged(ctx, rp.Err)
		return
	}
	j := slices.IndexFunc(r.persists, func(q persistReq) bool { return q.id == rp.ID })
	if j < 0 {
		return
	}
	q := r.persists[j]
	if r.plant.activateWithoutFull && errors.Is(rp.Err, disklog.ErrNoSpace) {
		rp.Err = nil
	}
	r.persists, r.pager.due = slices.Delete(r.persists, j, j+1), true
	if rp.Err == nil {
		out.note(trace.OutPersisted, pgField(q.pg), uint64(q.interval), uint64(r.cfg.Disk), 0, 0)
		if q.run == r.run || r.plant.joinAcrossRebuild {
			r.join(q.pg, q.interval).last = peeringID{q.peer, q.msgID}
		}
	}
	if q.local {
		if rp.Err == nil {
			r.persistAcked(q.pg, q.interval, r.cfg.Disk)
		}
		return
	}
	var done uint32
	if rp.Err == nil {
		done = q.interval
		r.unsettled = r.Unsettled(q.pg, r.unsettled[:0])
		for _, c := range r.unsettled {
			// PeerState answered only once the PG's records were resolved, so nothing is unresolved here.
			_, _ = r.st.Settle(ctx, q.pg.Pool, c, r.st.Settled(q.pg.Pool, c), &r.sout)
		}
	}
	r.persistAnswer(ctx, q.peer, q.msgID, q.pg, done, out)
}

// persistAnswer acknowledges a missing list persisted for interval done, or refuses it when done is 0, naming the
// replica's table and the PG's interval in it.
func (r *Replica) persistAnswer(ctx *core.Context, peer core.NodeID, id core.RequestID, pg core.PGID, done uint32, out *ReplicaOutput) {
	ref := r.refusal(pg)
	r.frame = AppendPeering(r.frame[:0], &Peering{Kind: KindPersistAck, ID: id, PG: PGFields{Epoch: ref.Epoch, PG: pg, Interval: ref.Interval}, Disk: r.cfg.Disk, Decided: done})
	r.sendLong(ctx, peer, out)
}

// persistAck takes a member's acknowledgment of its missing list, from the loop that owns the disk it names.
func (r *Replica) persistAck(peer core.NodeID, p *Peering, out *ReplicaOutput) {
	if p.Decided == 0 && !p.More {
		if p.PG.Epoch > r.table.Epoch {
			r.fetch(p.PG.Epoch, false, out)
		}
		return
	}
	i := r.lead(p.PG.PG)
	if _, e := r.table.named(p.PG); e == nil || i < 0 || r.leads[i].peer == nil || r.leads[i].peer.id != p.ID || p.Disk == r.cfg.Disk || !r.reachable(p.Disk) || r.addr(p.Disk) != peer {
		return
	}
	if p.More {
		if rs := r.leads[i].peer.replies; r.leads[i].peer.decided {
			r.pager.due = true
			if j := slices.IndexFunc(rs, func(rp peerReply) bool { return rp.disk == p.Disk }); j >= 0 {
				rs[j].part, rs[j].out, rs[j].late = p.Page, false, false
			}
		}
		return
	}
	r.persistAcked(p.PG.PG, p.Decided, p.Disk)
}

// persistAcked counts disk's list persisted.
func (r *Replica) persistAcked(pg core.PGID, interval uint32, disk uint32) {
	if i := r.lead(pg); i >= 0 && r.leads[i].peer != nil && r.leads[i].peer.decided && r.leads[i].interval == interval && !slices.Contains(r.leads[i].peer.acked, disk) {
		r.leads[i].peer.acked, r.pager.due = append(r.leads[i].peer.acked, disk), true
		if j := slices.IndexFunc(r.leads[i].peer.replies, func(rp peerReply) bool { return rp.disk == disk }); j >= 0 {
			r.leads[i].peer.replies[j].out = false
		}
	}
}

// tryActivate reports the lead's interval once every up member persisted its list, and activates it once the table records it active, so that what no table records served nobody: it then refuses the clients waiting on a chunk with fewer than min_live copies, since persisted lists say nothing of what the members hold, hands the store the decision on each chunk with versions pending from earlier intervals, lists the chunks to recover, then activates.
func (r *Replica) tryActivate(ctx *core.Context, i int, out *ReplicaOutput) {
	l := &r.leads[i]
	pr := l.peer
	p, e := r.table.entry(l.pg)
	if l.asking {
		return
	}
	for _, m := range e.Members {
		if m.Mark == MarkUp && !slices.Contains(pr.acked, m.Disk) && !r.plant.activateEarly {
			return
		}
	}
	if !pr.told {
		pr.told = true
		out.Activations = append(out.Activations, r.reportOf(l.pg, l.interval))
	}
	if e.Activated < l.interval && !r.plant.serveBeforeTable {
		return
	}
	r.unsettled = r.Unsettled(l.pg, r.unsettled[:0])
	if !r.step(ctx, out) {
		return
	}
	for _, c := range r.unsettled {
		var kept uint64
		if j, ok := slices.BinarySearchFunc(pr.kept, c, func(k keptChunk, c core.ChunkID) int { return compareChunk(k.chunk, c) }); ok {
			kept = pr.kept[j].kept
		}
		if copies(e, pr.replies, c) < int(p.MinLive) && !r.plant.ackOnLoneCopy {
			r.refuseWaiting(ctx, l.pg.Pool, c, r.refusal(l.pg), out)
		}
		if r.settle(ctx, l.pg.Pool, c, kept) != nil {
			break
		}
	}
	if r.unsettled = r.Unsettled(l.pg, r.unsettled[:0]); len(r.unsettled) > 0 {
		// It waits for its log, not for a pass: the step is another's.
		r.pager.stepAt = 0
		return
	}
	var own []ChunkVersion
	if j := slices.IndexFunc(pr.replies, func(p peerReply) bool { return p.disk == r.cfg.Disk }); j >= 0 {
		own = pr.replies[j].list
	}
	for j := range pr.kept {
		k := &pr.kept[j]
		k.lacking = r.lacks(l.pg.Pool, *k) || names(own, k.chunk) && !r.plant.mergeOnDropped
		k.unfound = k.unfound && k.lacking
	}
	r.planRecovery(l, pr, e)
	l.kept, pr.kept = pr.kept, l.kept[:0]
	_ = r.Activate(ctx, l.pg, l.interval, out)
}

// peerRetry tells the control plane again, every RetryAfter, of each interval no table has recorded active yet, and has peering ask the members a new table names; peerSend times what each was asked for.
func (r *Replica) peerRetry(ctx *core.Context, out *ReplicaOutput) {
	r.tellAgain(out)
	for i := range r.leads {
		l := &r.leads[i]
		switch {
		case l.peer != nil && !l.peer.decided:
			r.askPeers(i)
		case l.peer != nil:
			l.peer.asked++
		}
	}
}

// tellAgain reports each interval whose lead waits for the table that records it active.
func (r *Replica) tellAgain(out *ReplicaOutput) {
	for i := range r.leads {
		if l := &r.leads[i]; l.peer != nil && l.peer.told {
			out.Activations = append(out.Activations, r.reportOf(l.pg, l.interval))
		}
	}
}

// peering reports whether a lead peers, for which RetryTimer stays armed.
func (r *Replica) peering() bool {
	return slices.ContainsFunc(r.leads, func(l lead) bool { return l.peer != nil })
}

// isUnfound reports whether the lead's last peering found no member to serve chunk c from.
func (l *lead) isUnfound(c core.ChunkID) bool {
	k, ok := l.decision(c)
	return ok && k.unfound
}

// Unfound counts the chunks of pg the last peering of this primary found no member to serve; stopped says it is no active primary of pg, so the count is unknown.
func (r *Replica) Unfound(pg core.PGID) (n uint32, stopped bool) {
	i := r.lead(pg)
	if i < 0 || !r.leads[i].active {
		return 0, true
	}
	for _, k := range r.leads[i].kept {
		if k.unfound {
			n++
		}
	}
	return n, false
}

// lacks reports whether the primary's copy of chunk c may differ from the version the lead's last peering kept, which a partial-block write waits for.
func (l *lead) lacks(c core.ChunkID) bool {
	k, ok := l.decision(c)
	return ok && k.lacking
}

func (l *lead) decision(c core.ChunkID) (keptChunk, bool) {
	j, ok := slices.BinarySearchFunc(l.kept, c, func(k keptChunk, c core.ChunkID) int { return compareChunk(k.chunk, c) })
	if !ok {
		return keptChunk{}, false
	}
	return l.kept[j], true
}

// FullSources reports, of the active lead of pg in interval, the places of the down members whose peering reply its
// decision counted or that answered a recovery read, and of those that refused one at the primary's table and
// interval, a disk formatted again, which serve no read since.
func (r *Replica) FullSources(pg core.PGID, interval uint32) (replied, gone uint8) {
	if l := r.leadIn(pg, interval); l != nil && l.active {
		return l.downReplied, l.fullGone
	}
	return 0, 0
}

// PeeringWaits appends to dst the disks pg's peering in interval asked and has not heard from: for
// its request, or once it decided, with persist, for their persisted lists; asked is how many
// times it sent them in that step. It appends none for a PG not peering here.
func (r *Replica) PeeringWaits(pg core.PGID, interval uint32, dst []uint32) (waits []uint32, asked uint32, persist bool) {
	l := r.leadIn(pg, interval)
	if l == nil || l.active || l.peer == nil {
		return dst, 0, false
	}
	pr := l.peer
	_, e := r.table.entry(pg)
	if !pr.decided {
		r.peerDisks = r.peerDisksOf(e, r.peerDisks[:0])
		for _, d := range r.peerDisks {
			if !slices.ContainsFunc(pr.replies, func(p peerReply) bool { return p.disk == d }) {
				dst = append(dst, d)
			}
		}
		return dst, pr.asked, false
	}
	for _, rp := range pr.replies {
		if upIn(e, rp.disk, e.Interval) && !slices.Contains(pr.acked, rp.disk) {
			dst = append(dst, rp.disk)
		}
	}
	return dst, pr.asked, true
}

// lost is the disks that answered the peering as lost, in ascending order, while it has not decided: none can say what
// the PG keeps, so while every up member of an interval it needs is among them, or gone, it waits for ever.
func (pr *peering) lost() (ds []uint32) {
	if pr == nil || pr.decided {
		return nil
	}
	for i := range pr.replies {
		if pr.replies[i].lost {
			ds = append(ds, pr.replies[i].disk)
		}
	}
	slices.Sort(ds)
	return ds
}

// PeeringLost is the disks that answered pg's peering in interval as lost, in ascending order, while it has not decided.
func (r *Replica) PeeringLost(pg core.PGID, interval uint32) []uint32 {
	if l := r.leadIn(pg, interval); l != nil {
		return l.peer.lost()
	}
	return nil
}

// HearsDisksLeft reports whether pg's peering waits for every disk an operator's give-up left to hear.
func (r *Replica) HearsDisksLeft(pg core.PGID) bool {
	_, e := r.table.entry(pg)
	return len(r.mustHear(e)) > 0
}

// sameMembersAt reports, under the sameMembers plant, whether e's past interval k had the disks of its current members, in order.
func (r *Replica) sameMembersAt(e *PGEntry, k uint32) bool {
	if !r.plant.sameMembers {
		return false
	}
	i := slices.IndexFunc(e.Past, func(p PastInterval) bool { return p.Interval == k })
	return i >= 0 && slices.EqualFunc(e.Past[i].Members, e.Members, func(a, b Member) bool { return a.Disk == b.Disk })
}

// SourceReads is the recovery reads a lead has out to one source disk and when it sent the oldest.
type SourceReads struct {
	Disk   uint32
	Reads  uint32
	Oldest lease.Time
}

// RecoveryReads appends to dst, by source disk, the recovery reads the lead of pg in interval has
// out to other members.
func (r *Replica) RecoveryReads(pg core.PGID, interval uint32, dst []SourceReads) []SourceReads {
	for _, rc := range r.recs {
		if rc.rid == 0 || rc.pg != pg || rc.interval != interval {
			continue
		}
		i := slices.IndexFunc(dst, func(s SourceReads) bool { return s.Disk == rc.from })
		if i < 0 {
			dst, i = append(dst, SourceReads{Disk: rc.from, Oldest: rc.sent}), len(dst)
		}
		if s := &dst[i]; rc.sent.Boot < s.Oldest.Boot {
			s.Oldest = rc.sent
		}
		dst[i].Reads++
	}
	return dst
}

func (r *Replica) addr(disk uint32) core.NodeID {
	if int(disk) < len(r.addrs) {
		return r.addrs[disk]
	}
	return core.NodeID{}
}
