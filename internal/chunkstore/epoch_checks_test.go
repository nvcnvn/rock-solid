package chunkstore

import (
	"fmt"
	"maps"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const (
	invLateLog       = "no member logs a write tagged with an earlier interval of its PG than its table's"
	invSameInterval  = "no write is refused for its interval while its PG's interval has not changed"
	invForward       = "no node's table epoch or PG interval number goes backwards"
	invActivations   = "no PG's last activated interval goes down, and every activation a table records happened, or every up member persisted its decision"
	invRecordedFirst = "a primary serves an interval only once its table records it active"
	invDiskIDs       = "no disk ID names two log IDs, and no log ID is up under two disk IDs"
	invKeptAfterDrop = "no version peering keeps follows a dropped version of its chunk"
	invActivates     = "once membership stops changing, every PG whose current interval has at least min_live live members on running nodes activates it"
	invAckCopies     = "no write is acknowledged on fewer than min_live disks that list nothing of its chunk, a member in maintenance counting as one"
	invHasSource     = "an activated primary has a source of each chunk it kept, or calls it unfound"
	invLeftGated     = "no running disk keeps a write gated of a PG its table no longer names it in"
	invHeldOrdered   = "once the run settles, no active primary holds a client write"
	invAsks          = "once the run settles, no running primary still leads an interval a failed version or a restart ended"
)

// heldWrites is the first active lead on a running node that holds a client write (property 22, checked once the run settles),
// but for writes to a chunk skip reports, if skip is not nil.
func (c *rcluster) heldWrites(skip func(core.ChunkID) bool) error {
	for n, r := range c.reps {
		if r == nil || !c.s.Node(uint32(n)).Up() {
			continue
		}
		for i := range r.leads {
			l := &r.leads[i]
			held := 0
			for _, h := range l.held {
				var u Update
				if skip == nil || DecodeUpdate(h.msg.Inline(), dataLen(c.s.Node(uint32(n)).Pool(), h.msg.Buf), &u) != nil || !skip(u.Chunk) {
					held++
				}
			}
			if l.active && held > 0 {
				return factsf(c.facts(core.ChunkID{}, nil, c.ids[n]), "%s: disk %d holds %d client writes of %v", invHeldOrdered, c.ids[n], held, l.pg)
			}
		}
	}
	return nil
}

// usage is the first running disk whose usage table counts fewer blocks than its index refers to.
func (c *rcluster) usage() error {
	for n, r := range c.reps {
		if r == nil || !c.s.Node(uint32(n)).Up() {
			continue
		}
		if err := r.st.CheckUsage(); err != nil {
			return fmt.Errorf("disk %d: %w", c.ids[n], err)
		}
	}
	return nil
}

// leftGated is the first running disk whose store keeps gated a write of a PG the cluster's table names it in no
// interval of since the last activated, but one whose writes there are still unresolved.
func (c *rcluster) leftGated() error {
	for n, rep := range c.reps {
		if rep == nil || !c.s.Node(uint32(n)).Up() || !rep.st.Serving() {
			continue
		}
		for _, ch := range rep.st.Unsettled(nil) {
			p := c.table.pool(ch.Pool)
			if p == nil {
				continue
			}
			i := core.PGIndexOf(ch.Chunk.Hash(), uint32(len(p.PGs)))
			if !unresolved(rep.st, ch) && !p.PGs[i].Names(c.ids[n]) {
				return factsf(c.facts(core.ChunkID{}, nil, c.ids[n]), "%s: disk %d keeps %v of PG %d gated", invLeftGated, c.ids[n], ch, i)
			}
		}
	}
	return nil
}

// unresolved reports whether a write or punch of chunk c in st waits to be ordered or has records neither durable nor failed.
func unresolved(st *Store, c PoolChunk) bool {
	ci, ok := st.chunkOf[c]
	if !ok {
		return false
	}
	cs := &st.chunks[ci]
	return len(cs.waiting) > 0 || slices.ContainsFunc(cs.pending, func(oi int32) bool { return st.ops[oi].left > 0 })
}

// inactive is the first PG of c's table with min_live live members whose primary runs but has not activated its current interval.
func (c *rcluster) inactive() error {
	for pi := range c.table.Pools {
		p := &c.table.Pools[pi]
		for i := range p.PGs {
			e := &p.PGs[i]
			d, ok := e.primary()
			n := c.node(d)
			if !ok || e.live() < int(p.MinLive) || n < 0 || !c.s.Node(uint32(n)).Up() || !c.reps[n].Store().Serving() {
				continue
			}
			r := c.reps[n]
			if j := r.lead(core.PGID{Pool: p.ID, Index: uint32(i)}); j < 0 || r.leads[j].interval != e.Interval || !r.leads[j].active {
				return factsf(c.facts(core.ChunkID{}, nil, memberDisks(e.Members)...), "%s: PG %d of pool %d has not activated interval %d on disk %d", invActivates, i, p.ID, e.Interval, d)
			}
		}
	}
	return nil
}

// askOpen reports whether a running primary asked for the interval after one its table still has, or a restarted member asks for it.
func (c *rcluster) askOpen() bool { return c.askOpenOf(func(core.PGID) bool { return true }) }

// askOpenOf is askOpen of the PGs of.
func (c *rcluster) askOpenOf(of func(core.PGID) bool) bool {
	for n, r := range c.reps {
		if !c.s.Node(uint32(n)).Up() {
			continue
		}
		for _, a := range r.asks {
			if _, e := c.table.entry(a.PG); of(a.PG) && e != nil && e.Interval == a.Interval {
				return true
			}
		}
		for _, l := range r.leads {
			if _, e := c.table.entry(l.pg); of(l.pg) && l.asking && l.asked && e != nil && e.Interval == l.interval {
				return true
			}
		}
	}
	return false
}

// stillAsking is the first running primary of c's table still leading the interval of a PG a failed version ended: it never asked
// for the next, or its ask was never answered.
func (c *rcluster) stillAsking() error {
	for n, r := range c.reps {
		if !c.s.Node(uint32(n)).Up() {
			continue
		}
		for _, l := range r.leads {
			if _, e := c.table.entry(l.pg); l.asking && e != nil && e.Interval == l.interval {
				return factsf(c.facts(core.ChunkID{}, nil, c.ids[n]), "%s: disk %d still leads interval %d of PG %d, asked %v", invAsks, c.ids[n], l.interval, l.pg.Index, l.asked)
			}
		}
	}
	return nil
}

// epochInvariants are the checks epochChecks finds broken as replicas take events.
var epochInvariants = []string{invLateLog, invSameInterval, invForward, invKeptAfterDrop, invAckCopies, invWaitsForADisk, invRecordedFirst}

// epochChecks holds a cluster to the epoch change model's properties 3, 5, 7, 9 and 17 and to the disk record's identities, after every step.
type epochChecks struct {
	c   *rcluster
	rec *DiskRecord
	// seen is the member update each replica is taking, with its state for the update's PG before.
	seen []memberSeen
	// epochs and intervals are the newest table epoch and PG interval numbers each node held; activated the last activated interval of each PG the cluster's tables recorded; logs each disk ID's log ID.
	epochs    []uint64
	intervals map[nodePG]uint32
	activated map[core.PGID]uint32
	logs      map[uint32]uint64
	// decisions is each activated interval's kept version of each chunk, by PG; past every interval a table a node held names, as the table that records one active drops those before it.
	decisions map[core.PGID]map[uint32][]keptChunk
	past      map[pgInterval]PastInterval
	errs      map[string]error
	// writes is the chunk of each client write or punch a primary took, updates of each member update a node took; held the disks that acknowledged each version, which a disk restarting cannot show by its index.
	writes  map[core.RequestID]PoolChunk
	updates map[updateAt]PoolChunk
	held    map[heldAt]bool
	// persisted is the version of each chunk a disk held whole, listing nothing of it, as it persisted an interval's decision: the copy an activation counts from the disk's answer, whatever its store does after it.
	persisted map[persistedAt]uint64
	// recovering is the recovery writes the store of the replica taking an event had under way before it, which name the
	// pool of a recovered chunk that its trace note leaves out.
	recovering []storeReq
	// acked is the newest version of each chunk acknowledged to a client; clean the newest each disk held, mapped or gated, listing nothing of the chunk as it was acknowledged or as a recovery brought it; unread the newest each disk acknowledged as a member while its store, not serving, could not show it clean.
	acked  map[PoolChunk]uint64
	clean  map[diskChunk]uint64
	unread map[diskChunk]uint64
	// mapped is the version of each acknowledged chunk each disk's index last mapped, with the log position a checkpoint must reach to hold it.
	mapped map[diskChunk]mappedAt
	// listedSource is each version a decision kept while it listed an up member whose store could serve it, as the epoch model's lw.
	listedSource map[keptAt]bool
	// readable is each version a decision kept that its primary could serve.
	readable map[keptAt]bool
	// sourced is, for each version, the intervals whose decision kept it from a copy a reply held whole: each may have served it, once a table recorded it active.
	sourced map[keptAt][]uint32
	// recorded is the intervals some table a node held records as its PG's last activated one.
	recorded map[pgInterval]bool
	// rcvs is the version and interval of each disk's last recovery of an acknowledged chunk, the epoch model's rcv.
	rcvs map[diskChunk]rcvAt
	// prims is the primary disk of each PG interval the cluster's table recorded.
	prims map[pgInterval]uint32
	// ran is the node each disk ID last ran on; gone is when the source check last found a disk running on no node,
	// formatted again under another disk ID, while that node could not hear its primary's recovery read.
	ran  map[uint32]int
	gone map[uint32]core.Tick
	// tears is set for a run whose crashes leave versions in part, where every copy can be torn and property 19 is not claimed.
	tears bool
	// claim, if set, is the acknowledged version of a chunk property 19 claims a source of when an interval activates
	// keeping kept of it unfound, given a, the newest acknowledged, 0 for none: one lost on every copy it does not claim.
	claim func(ch core.ChunkID, a, kept uint64, interval uint32) uint64
}

type rcvAt struct {
	version  uint64
	interval uint32
}

type keptAt struct {
	chunk PoolChunk
	kept  uint64
}

type mappedAt struct {
	version, lsn uint64
}

type diskChunk struct {
	disk  uint32
	chunk PoolChunk
}

type nodePG struct {
	node int
	pg   core.PGID
}

type updateAt struct {
	node int
	id   core.RequestID
}

type heldAt struct {
	chunk   PoolChunk
	version uint64
	node    int
}

type persistedAt struct {
	at       diskChunk
	interval uint32
}

type memberSeen struct {
	u        Update
	ok       bool
	interval uint32
	up       bool
	failed   bool
	newest   uint64
	next     uint64
	logging  bool
}

// watchEpochs registers the checks with c's invariants, those of rec's identities if rec is set.
func watchEpochs(c *rcluster, rec *DiskRecord) *epochChecks {
	x := &epochChecks{c: c, rec: rec, seen: make([]memberSeen, len(c.reps)), epochs: make([]uint64, len(c.reps)),
		intervals: map[nodePG]uint32{}, activated: map[core.PGID]uint32{}, logs: map[uint32]uint64{},
		decisions: map[core.PGID]map[uint32][]keptChunk{}, past: map[pgInterval]PastInterval{}, errs: map[string]error{},
		writes: map[core.RequestID]PoolChunk{}, updates: map[updateAt]PoolChunk{}, held: map[heldAt]bool{}, sourced: map[keptAt][]uint32{}, recorded: map[pgInterval]bool{}, persisted: map[persistedAt]uint64{}, acked: map[PoolChunk]uint64{}, clean: map[diskChunk]uint64{}, unread: map[diskChunk]uint64{}, mapped: map[diskChunk]mappedAt{}, listedSource: map[keptAt]bool{}, readable: map[keptAt]bool{}, rcvs: map[diskChunk]rcvAt{}, prims: map[pgInterval]uint32{}, ran: map[uint32]int{}, gone: map[uint32]core.Tick{}}
	for _, inv := range epochInvariants {
		c.inv.Register(inv, func() error { return x.errs[inv] })
	}
	c.inv.Register(invActivations, x.activations)
	c.inv.Register(invHasSource, x.sources)
	if rec != nil {
		c.inv.Register(invDiskIDs, x.identities)
	}
	c.onEvent, c.onCall = x.event, x.passed
	return x
}

func (x *epochChecks) fail(inv string, err error) {
	if x.errs[inv] == nil {
		x.errs[inv] = fmt.Errorf("%s: %w", inv, err)
	}
}

// logging reports whether replica r has a store request for member update u under way.
func logging(r *Replica, u *Update) bool {
	return slices.ContainsFunc(r.reqs, func(q storeReq) bool {
		return q.kind == reqMember && q.pg.Pool == u.PG.PG.Pool && q.chunk == u.Chunk && q.version == u.Version && !q.recover
	})
}

// event notes a replicated write or punch before replica d takes it and judges what it did with it after, and checks the replica's table and decisions after every event.
func (x *epochChecks) event(d int, ev *core.Event, done bool) {
	r := x.c.reps[d]
	if !done {
		x.seen[d] = memberSeen{}
		x.recovering = slices.DeleteFunc(append(x.recovering[:0], r.reqs...), func(q storeReq) bool { return !q.recover && q.kind != reqRecover })
		if ev.Kind != core.EvNetRecv || ev.Msg.Len < headSize {
			return
		}
		k := Kind(ev.Msg.Body[1])
		member := k == KindReplicaWrite || k == KindReplicaPunch
		if !member && k != KindWrite && k != KindPunch {
			return
		}
		var u Update
		data := 0
		if ev.Msg.Buf != core.NoBuf {
			data = len(x.c.s.Node(uint32(d)).Pool().Bytes(ev.Msg.Buf))
		}
		if DecodeUpdate(ev.Msg.Inline(), data, &u) != nil {
			return
		}
		ch := PoolChunk{u.PG.PG.Pool, u.Chunk}
		if !member {
			x.writes[u.ID] = ch
			return
		}
		x.updates[updateAt{d, u.ID}] = ch
		s := memberSeen{u: u, ok: true, newest: r.st.Newest(ch.Pool, u.Chunk), next: r.nextID, logging: logging(r, &u)}
		if _, e := r.table.entry(u.PG.PG); e != nil {
			s.interval = e.Interval
			s.up = slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == r.cfg.Disk && m.Mark == MarkUp })
		}
		s.failed = slices.ContainsFunc(r.failed, func(f failedVer) bool {
			return f.pg.Pool == ch.Pool && f.chunk == u.Chunk && uint32(f.version>>32) == u.PG.Interval && f.version <= u.Version
		})
		x.seen[d] = s
		return
	}
	if s := x.seen[d]; s.ok {
		x.judge(d, &s)
	}
	x.passed(d)
}

// passed checks what node d's last pass left: on an event, or on a call, as a table that lets it answer.
func (x *epochChecks) passed(d int) {
	r := x.c.reps[d]
	x.forward(d)
	x.decided(r)
	x.persists(d)
	x.answers(d)
	x.recovered(d)
	x.served(d)
}

// served notes as clean on node d's disk, once its store serves, each version it acknowledged while it did not, as its index or its replay's gated versions hold it whole while the index lists nothing of the chunk; and lowers each clean credit of the disk to the newest version its store, serving, holds whole, its writes in flight included, so a version it dropped or settled away credits it no longer while it does not serve.
func (x *epochChecks) served(d int) {
	o := x.c.reps[d]
	if !o.Store().Serving() {
		return
	}
	st := o.Store()
	for ch := range x.acked {
		k := diskChunk{o.cfg.Disk, ch}
		c, _ := st.Index().Chunk(ch.Pool, ch.Chunk)
		if c.Whole != x.mapped[k].version {
			x.mapped[k] = mappedAt{c.Whole, st.replayPoint()}
		}
		if c.Whole < x.clean[k] {
			whole := c.Whole
			if ci, ok := st.chunkOf[ch]; ok {
				whole, _ = st.gatedHeld(&st.chunks[ci], whole, 0)
			}
			x.clean[k] = min(x.clean[k], whole)
		}
	}
	for k, v := range x.unread {
		if k.disk != o.cfg.Disk {
			continue
		}
		delete(x.unread, k)
		if c, _ := o.Store().Index().Chunk(k.chunk.Pool, k.chunk.Chunk); c.ListedIn == 0 && max(c.Whole, gatedWhole(o.Store(), k.chunk)) >= v {
			x.clean[k] = max(x.clean[k], v)
		}
	}
}

// recovered notes each acknowledged chunk node d's last pass recovered, and as clean on d's disk at the version the recovery brought while its index lists nothing of it.
func (x *epochChecks) recovered(d int) {
	o := x.c.reps[d]
	for _, n := range x.c.notes[d] {
		if n.Name != trace.OutRecovered || !o.Store().Serving() {
			continue
		}
		for ch := range x.acked {
			if ch.Chunk.Hash() != n.Fields[0] || !slices.ContainsFunc(x.recovering, func(q storeReq) bool {
				return PoolChunk{q.pg.Pool, q.chunk} == ch && q.source == uint32(n.Fields[2]) && q.interval == uint32(n.Fields[3])
			}) {
				continue
			}
			k := diskChunk{o.cfg.Disk, ch}
			x.rcvs[k] = rcvAt{n.Fields[1], uint32(n.Fields[3])}
			if c, _ := o.Store().Index().Chunk(ch.Pool, ch.Chunk); c.ListedIn == 0 && c.Whole >= n.Fields[1] {
				x.clean[k] = max(x.clean[k], n.Fields[1])
			}
		}
	}
}

// persists notes what node d's disk holds clean of each written chunk of a PG whose decision its last pass persisted.
func (x *epochChecks) persists(d int) {
	r := x.c.reps[d]
	for _, n := range x.c.notes[d] {
		if n.Name != trace.OutPersisted || r.Store().Index() == nil {
			continue
		}
		for _, ch := range x.writes {
			if p, ok := r.pgOf(ch); !ok || pgField(p) != n.Fields[0] {
				continue
			}
			if c, _ := r.Store().Index().Chunk(ch.Pool, ch.Chunk); c.ListedIn == 0 {
				x.persisted[persistedAt{diskChunk{r.cfg.Disk, ch}, uint32(n.Fields[1])}] = c.Whole
			}
		}
	}
}

// answers notes the versions node d acknowledged as a member in its last pass, and checks the disks holding each version it acknowledged to a client.
func (x *epochChecks) answers(d int) {
	passes := x.c.passes[d]
	if len(passes) == 0 {
		return
	}
	for _, a := range passes[len(passes)-1] {
		if a.Kind != core.ActNetSend || a.Msg.Len < headSize {
			continue
		}
		var rp Response
		k := Kind(a.Msg.Body[1])
		if k != KindAck && k != KindReply || DecodeResponse(a.Msg.Inline(), 0, &rp) != nil || rp.Status != StatusOK || rp.Version == 0 {
			continue
		}
		if ch, ok := x.updates[updateAt{d, rp.ID}]; ok && k == KindAck {
			x.held[heldAt{ch, rp.Version, d}] = true
		}
		if ch, ok := x.writes[rp.ID]; ok && k == KindReply {
			x.acked[ch] = max(x.acked[ch], rp.Version)
			x.copies(d, ch, rp.Version)
		}
	}
}

// copies checks that version v of ch, which node d acknowledged, is on min_live disks: d's, whose store may have stopped since it logged v, those that acknowledged it or whose index holds it, or held it as they persisted the decision of the interval answering v if their store stopped or their node formatted them since, each only while its index lists nothing of the chunk or it persisted the decision of a later interval than the one answering v (as AckIv has it: v's own once every up member of it logged v, the one d's lead activated in otherwise), and those in maintenance in its interval or d's. The min_live is the lower of those two intervals', for a version acknowledged late across a change of it.
func (x *epochChecks) copies(d int, ch PoolChunk, v uint64) {
	r := x.c.reps[d]
	p, ok := r.pgOf(ch)
	if !ok {
		return
	}
	pool, e := r.table.entry(p)
	if e == nil {
		return
	}
	need := int(pool.MinLive)
	disks := map[uint32]bool{}
	maint := func(ms []Member) {
		for _, m := range ms {
			if m.Mark == MarkMaint {
				disks[m.Disk] = true
			}
		}
	}
	maint(e.Members)
	own, logged := e.Members, e.Interval == intervalOf(v)
	if q, ok := x.past[pgInterval{p, intervalOf(v)}]; ok && !logged {
		need = min(need, int(q.MinLive))
		maint(q.Members)
		own, logged = q.Members, true
	}
	acked := map[uint32]bool{r.cfg.Disk: true}
	for n, o := range x.c.reps {
		if o != nil && x.held[heldAt{ch, v, n}] {
			acked[o.cfg.Disk] = true
		}
	}
	for _, m := range own {
		logged = logged && (m.Mark != MarkUp || acked[m.Disk])
	}
	answer := intervalOf(v)
	if l := r.lead(p); l >= 0 && r.leads[l].active && !logged {
		answer = max(answer, r.leads[l].interval)
	}
	for n, o := range x.c.reps {
		if o == nil {
			continue
		}
		holds := x.held[heldAt{ch, v, n}] || n == d
		if o.Store().Serving() {
			c, _ := o.Store().Index().Chunk(ch.Pool, ch.Chunk)
			clean := c.ListedIn == 0 && (holds || max(c.Whole, gatedWhole(o.Store(), ch)) >= v)
			holds = (holds || c.Whole >= v) && (c.ListedIn == 0 || o.Store().Index().Decided(p.Pool, p.Index, uint32(len(pool.PGs))) > answer)
			if k := (diskChunk{o.cfg.Disk, ch}); clean {
				x.clean[k] = max(x.clean[k], v)
			}
		} else if k := (diskChunk{o.cfg.Disk, ch}); n != d {
			holds = holds || x.persisted[persistedAt{k, answer}] >= v
			if holds {
				x.unread[k] = max(x.unread[k], v)
			}
		}
		if holds {
			disks[o.cfg.Disk] = true
		}
	}
	for _, m := range e.Members {
		if m.Mark == MarkUp && x.c.node(m.Disk) < 0 && x.persisted[persistedAt{diskChunk{m.Disk, ch}, answer}] >= v {
			disks[m.Disk] = true
		}
	}
	if len(disks) < need {
		x.fail(invAckCopies, factsf(x.c.facts(ch.Chunk, []uint64{v}, memberDisks(e.Members)...), "disk %d acknowledged %#x of %v on disks %v, min_live %d", r.cfg.Disk, v, ch, slices.Sorted(maps.Keys(disks)), need))
	}
}

// judge checks what replica d did with the member update it took: it logs none tagged with an interval below its table's, and refuses none before its store sees it while its table holds the update's interval, it is up in it, no earlier version of the chunk failed there and its session is not fenced.
func (x *epochChecks) judge(d int, s *memberSeen) {
	r, u := x.c.reps[d], &s.u
	if !s.logging && logging(r, u) && u.PG.Interval < s.interval {
		x.fail(invLateLog, factsf(x.c.facts(u.Chunk, []uint64{u.Version}, r.cfg.Disk), "disk %d logs %#x of %v tagged with interval %d, its table at %d", r.cfg.Disk, u.Version, u.Chunk, u.PG.Interval, s.interval))
	}
	if u.PG.Interval != s.interval || !s.up || s.failed || u.Version <= s.newest || !r.mayJoin(u.PG.PG, u.PG.Interval) || r.nextID != s.next || r.st.Sessions().Fenced(u.Session) {
		return
	}
	passes := x.c.passes[d]
	if len(passes) == 0 {
		return
	}
	for _, a := range passes[len(passes)-1] {
		var rp Response
		if a.Kind != core.ActNetSend || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindAck || DecodeResponse(a.Msg.Inline(), 0, &rp) != nil {
			continue
		}
		if rp.ID == u.ID && rp.Status != StatusOK && rp.Status != StatusNoSpace {
			x.fail(invSameInterval, factsf(x.c.facts(u.Chunk, []uint64{u.Version}, r.cfg.Disk), "disk %d refused %#x of %v sent under epoch %d in interval %d, its table at epoch %d holding that interval", r.cfg.Disk, u.Version, u.Chunk, u.PG.Epoch, u.PG.Interval, r.table.Epoch))
		}
	}
}

// forward checks that node d's table epoch and PG interval numbers never went down, across its restarts too.
func (x *epochChecks) forward(d int) {
	t := &x.c.reps[d].table
	if t.Epoch < x.epochs[d] {
		x.fail(invForward, factsf(x.c.facts(core.ChunkID{}, nil, x.c.reps[d].cfg.Disk), "node %d holds table epoch %d after %d", d, t.Epoch, x.epochs[d]))
	}
	newer := t.Epoch > x.epochs[d]
	x.epochs[d] = max(x.epochs[d], t.Epoch)
	for _, p := range t.Pools {
		for i, e := range p.PGs {
			k := nodePG{d, core.PGID{Pool: p.ID, Index: uint32(i)}}
			if newer {
				x.recorded[pgInterval{k.pg, e.Activated}] = true
				for _, q := range append(slices.Clone(e.Past), PastInterval{Interval: e.Interval, MinLive: p.MinLive, Members: e.Members}) {
					x.past[pgInterval{k.pg, q.Interval}] = q
				}
			}
			if e.Interval < x.intervals[k] {
				x.fail(invForward, factsf(x.c.facts(core.ChunkID{}, nil, x.c.reps[d].cfg.Disk), "node %d holds %v at interval %d after %d", d, k.pg, e.Interval, x.intervals[k]))
			}
			x.intervals[k] = max(x.intervals[k], e.Interval)
		}
	}
}

// decided notes each decision r's leads activated and checks it against every earlier one: a version below an earlier activated interval that the earlier decision dropped is never kept.
func (x *epochChecks) decided(r *Replica) {
	for i := range r.leads {
		l := &r.leads[i]
		x.listed(l)
		x.waitsForADisk(r, l)
		if !l.active {
			continue
		}
		byPG := x.decisions[l.pg]
		if byPG == nil {
			byPG = map[uint32][]keptChunk{}
			x.decisions[l.pg] = byPG
		}
		if _, e := r.table.entry(l.pg); e.Activated < l.interval {
			x.fail(invRecordedFirst, factsf(x.c.facts(core.ChunkID{}, nil, r.cfg.Disk), "disk %d serves interval %d of %v, and its table records %d", r.cfg.Disk, l.interval, l.pg, e.Activated))
		}
		if _, ok := byPG[l.interval]; ok {
			continue
		}
		byPG[l.interval] = slices.Clone(l.kept)
		x.uncopied(l)
		for _, k := range slices.Sorted(maps.Keys(byPG)) {
			earlier := byPG[k]
			if k >= l.interval {
				continue
			}
			for _, kc := range l.kept {
				j := slices.IndexFunc(earlier, func(e keptChunk) bool { return e.chunk == kc.chunk })
				if intervalOf(kc.kept) < k && (j < 0 && kc.kept != 0 || j >= 0 && kc.kept > earlier[j].kept) {
					x.fail(invKeptAfterDrop, factsf(x.c.facts(kc.chunk, []uint64{kc.kept}, r.cfg.Disk), "interval %d of %v keeps %#x of %v, which interval %d dropped", l.interval, l.pg, kc.kept, kc.chunk, k))
				}
			}
		}
	}
}

// listed notes each version lead l's decision keeps while it lists a member that could serve it: by its reply the member
// lists nothing and holds the version whole, or does once its store drops what it never mapped above it.
func (x *epochChecks) listed(l *lead) {
	if l.peer == nil || !l.peer.decided {
		return
	}
	for i := range l.peer.replies {
		rp := &l.peer.replies[i]
		for _, cv := range rp.list {
			if slices.ContainsFunc(rp.chunks, func(c ChunkPeer) bool {
				return c.Chunk == cv.Chunk && (leftOff(&c, cv.Version) || !c.Listed && slices.Contains(rp.images, cv))
			}) {
				x.listedSource[keptAt{PoolChunk{l.pg.Pool, cv.Chunk}, cv.Version}] = true
			}
		}
	}
}

// uncopied takes back the clean credit of each disk whose recovery of a chunk activated lead l's
// decision drops, keeping a version below the recovery's in a later interval: the versions of
// intervals before the recovery's go with it, as the epoch model's Uncopied has them.
func (x *epochChecks) uncopied(l *lead) {
	for _, kc := range l.kept {
		for k, rc := range x.rcvs {
			if k.chunk == (PoolChunk{l.pg.Pool, kc.chunk}) && l.interval > rc.interval && kc.kept < rc.version && intervalOf(x.clean[k]) < rc.interval {
				x.clean[k] = 0
			}
		}
	}
}

// note records each decision the replicas' leads activated and the primary of each PG interval the cluster's table names,
// for every check that reads them, whichever of them runs.
func (x *epochChecks) note() {
	for n, d := range x.c.ids {
		x.ran[d] = n
	}
	for _, r := range x.c.reps {
		x.decided(r)
	}
	for _, p := range x.c.table.Pools {
		for i, e := range p.PGs {
			if d, ok := e.primary(); ok {
				x.prims[pgInterval{core.PGID{Pool: p.ID, Index: uint32(i)}, e.Interval}] = d
			}
		}
	}
}

// activations checks the cluster's table: no PG's last activated interval went down, and each is one a primary activated or every up member persisted.
func (x *epochChecks) activations() error {
	x.note()
	for _, p := range x.c.table.Pools {
		for i, e := range p.PGs {
			pg := core.PGID{Pool: p.ID, Index: uint32(i)}
			if e.Activated < x.activated[pg] {
				return factsf(x.c.facts(core.ChunkID{}, nil, memberDisks(e.Members)...), "%s: %v last activated %d after %d", invActivations, pg, e.Activated, x.activated[pg])
			}
			ms := membersIn(&e, e.Activated)
			persisted := len(ms) > 0 && !slices.ContainsFunc(ms, func(m Member) bool {
				return m.Mark == MarkUp && !slices.Contains(x.c.persisted[pgInterval{pg, e.Activated}], m.Disk)
			})
			if _, ok := x.decisions[pg][e.Activated]; e.Activated > x.activated[pg] && !ok && !persisted && !x.c.activated[pgInterval{pg, e.Activated}] {
				return factsf(x.c.facts(core.ChunkID{}, nil, memberDisks(e.Members)...), "%s: %v records interval %d activated, which no primary activated", invActivations, pg, e.Activated)
			}
			x.activated[pg] = e.Activated
		}
	}
	return nil
}

// sources checks each activated lead of its table's interval: a chunk it kept that it lacks, and does not call unfound, has an up member listing nothing, a member down for a full log holding it clean as its peering report counts it, a former of the lead that has not answered without it and holds it clean, or one not running to say; while the disk record has lost no disk, an unfound one with an acknowledged write has such a former or a member of any mark that held the newest clean when it was acknowledged (as its store next served, if it did not then) or since a recovery and lists nothing, or only a version above it that it lacks as that version's primary, or one not running to say (property 19).
func (x *epochChecks) sources() error {
	x.note()
	claimed := !x.tears && x.rec != nil && !slices.ContainsFunc(x.rec.Disks(), func(d RecordedDisk) bool { return d.Gone })
	for n, r := range x.c.reps {
		if r == nil {
			continue
		}
		for i := range r.leads {
			l := &r.leads[i]
			_, e := r.table.entry(l.pg)
			if !l.active || e == nil || e.Interval != l.interval {
				continue
			}
			for _, k := range l.kept {
				if !k.unfound && !k.unserved {
					x.readable[keptAt{PoolChunk{l.pg.Pool, k.chunk}, k.kept}] = true
				}
				if k.kept != 0 && k.lacking && !k.unfound && !slices.ContainsFunc(e.Members, func(m Member) bool {
					return x.canSource(m, l.pg, k.chunk, 0) || x.fullSource(n, l, slices.Index(e.Members, m), m, k.chunk, k.kept)
				}) && !x.formerSource(l, k.chunk, k.kept) && !x.formerUnderGated(l, k.chunk, k.kept) {
					return factsf(x.c.facts(k.chunk, []uint64{k.kept}, memberDisks(e.Members)...), "%s: disk %d keeps %#x of %v, every up member lists it", invHasSource, r.cfg.Disk, k.kept, k.chunk)
				}
				a := x.acked[PoolChunk{l.pg.Pool, k.chunk}]
				if x.claim != nil && k.unfound {
					a = x.claim(k.chunk, a, k.kept, l.interval)
				}
				if k.unfound && claimed && a != 0 && !slices.ContainsFunc(e.Members, func(m Member) bool { return x.canSource(m, l.pg, k.chunk, a) }) && !x.formerSource(l, k.chunk, k.kept) {
					f := x.c.facts(k.chunk, x.c.versions(k.chunk, a, ^uint64(0)), memberDisks(e.Members)...)
					f.From = x.c.intervalAt(l.pg)
					return factsf(f, "%s: disk %d calls %v unfound with every disk kept, no member holding its acknowledged %#x", invHasSource, r.cfg.Disk, k.chunk, a)
				}
			}
		}
	}
	return nil
}

// canSource reports whether member m can serve chunk ch of PG pg: if acked is 0, an up member that lists nothing of it or runs no store to say; otherwise one of any mark that held version acked clean when it was acknowledged (as its store next served, if it did not then) or since a recovery a later decision kept, and still held whole when its store last served, holds it whole if running, in its index or in the durable versions its replay gated, as its peering report counts them, and lists nothing, lists it only as its copy is ahead of a kept version no older, which its next restart brings back (aheadSource), lists only a version above it that it holds at most in part (in doubt or with its last record lost, as the model's log lacks it) though it was that version's primary, or runs no store to say.
func (x *epochChecks) canSource(m Member, pg core.PGID, ch core.ChunkID, acked uint64) bool {
	if m.Mark != MarkUp && acked == 0 {
		return false
	}
	held := x.clean[diskChunk{m.Disk, PoolChunk{pg.Pool, ch}}] >= acked
	n := x.c.node(m.Disk)
	if n < 0 || x.c.reps[n] == nil || !x.c.reps[n].Store().Serving() {
		return held
	}
	o := x.c.reps[n]
	c, _ := o.Store().Index().Chunk(pg.Pool, ch)
	if acked == 0 {
		return c.ListedIn == 0
	}
	whole := max(c.Whole, gatedWhole(o.Store(), PoolChunk{pg.Pool, ch}))
	return held && whole >= acked && (c.ListedIn == 0 || c.Ahead && c.Listed >= acked && x.aheadSource(o, PoolChunk{pg.Pool, ch}, c) || c.Listed > acked && whole < c.Listed && x.prims[pgInterval{pg, intervalOf(c.Listed)}] == m.Disk)
}

// aheadSource reports whether the next restart of o's store gives back the version its index lists chunk ch for, by entry
// c, under a later one it maps, and no decision that kept that version listed a member that could serve it. A checkpoint
// that holds the later version ends it, as only records past the newest one are replayed: the epoch model has no such
// checkpoint, so there this is stricter than PrimarySource.
func (x *epochChecks) aheadSource(o *Replica, ch PoolChunk, c Chunk) bool {
	m := x.mapped[diskChunk{o.cfg.Disk, ch}]
	return c.Whole > c.Listed && m.version == c.Whole && o.Store().log.NewestReplay() < m.lsn && !x.listedSource[keptAt{ch, c.Listed}]
}

// fullSource reports whether the member at place s of the interval, not up, is a source of chunk ch's kept version v
// as lead l counts one: l's decision took its reply saying full and holding v clean, and now it holds v as its newest
// whole, in its index or in the durable versions its replay gated, as its peering report counts them, and lists
// nothing, or runs no store to say, the reply having shown v clean, acknowledged or not: the reply waited for every
// write of the PG to resolve and the index holds only durable versions, so no crash loses v. Whether its store says
// full now does not matter: a restart clears that until the store refuses again, while the reply is what the decision
// counted. A disk running on no node was formatted again and holds nothing; it stays the source until its node has
// been able to hear primary node p's recovery read for fullGoneBound, by when the refusal must have taken it out. A
// gated v can leave no source in fact: the primary learns so from its first recovery read, or the new interval the
// restarted member asks for ends l.
func (x *epochChecks) fullSource(p int, l *lead, s int, m Member, ch core.ChunkID, v uint64) bool {
	j, ok := slices.BinarySearchFunc(l.todo, ch, func(t recoverChunk, c core.ChunkID) int { return compareChunk(t.chunk, c) })
	if m.Mark == MarkUp || s >= maxMembers || !ok || l.todo[j].full&(1<<s) == 0 {
		return false
	}
	n := x.c.node(m.Disk)
	if n < 0 {
		q, ran := x.ran[m.Disk]
		if _, ok := x.gone[m.Disk]; !ok || !ran || !x.reads(p, q) {
			x.gone[m.Disk] = x.c.s.Time()
		}
		return x.c.s.Time()-x.gone[m.Disk] < fullGoneBound
	}
	if x.c.reps[n] == nil || !x.c.reps[n].Store().Serving() {
		return true
	}
	st := x.c.reps[n].Store()
	c, _ := st.Index().Chunk(l.pg.Pool, ch)
	return c.ListedIn == 0 && max(c.Whole, gatedWhole(st, PoolChunk{l.pg.Pool, ch})) == v && c.Version <= v
}

// formerSource reports whether lead l reads chunk ch's kept version v from one of its formers that has not answered
// without it: the disk holds v as its newest whole and lists nothing, or runs no store to say.
func (x *epochChecks) formerSource(l *lead, ch core.ChunkID, v uint64) bool {
	j, ok := slices.BinarySearchFunc(l.todo, ch, func(t recoverChunk, c core.ChunkID) int { return compareChunk(t.chunk, c) })
	for f, d := range l.formers {
		if !ok || l.todo[j].formerLacks&(1<<f) != 0 {
			continue
		}
		n := x.c.node(d)
		if n < 0 || x.c.reps[n] == nil || !x.c.reps[n].Store().Serving() {
			return true
		}
		st := x.c.reps[n].Store()
		if c, _ := st.Index().Chunk(l.pg.Pool, ch); c.ListedIn == 0 && max(c.Whole, gatedWhole(st, PoolChunk{l.pg.Pool, ch})) == v && c.Version <= v {
			return true
		}
	}
	return false
}

// formerUnderGated reports whether a former of lead l that has not answered without chunk ch's kept version v maps exactly
// v, listing nothing, under a later version it holds gated: its store serves v (FormerServes in the epoch model).
func (x *epochChecks) formerUnderGated(l *lead, ch core.ChunkID, v uint64) bool {
	j, ok := slices.BinarySearchFunc(l.todo, ch, func(t recoverChunk, c core.ChunkID) int { return compareChunk(t.chunk, c) })
	pc := PoolChunk{l.pg.Pool, ch}
	for f, d := range l.formers {
		n := x.c.node(d)
		if !ok || l.todo[j].formerLacks&(1<<f) != 0 || n < 0 || x.c.reps[n] == nil || !x.c.reps[n].Store().Serving() {
			continue
		}
		st := x.c.reps[n].Store()
		if c, _ := st.Index().Chunk(pc.Pool, ch); c.ListedIn == 0 && c.Whole == v && c.Version == v && gatedWhole(st, pc) > v {
			return true
		}
	}
	return false
}

// reads reports whether primary node p can have a recovery read answered by node q: both run unpaused, no partition
// cuts them, and a recovery slot is free or reading from q.
func (x *epochChecks) reads(p, q int) bool {
	np, nq := x.c.s.Node(uint32(p)), x.c.s.Node(uint32(q))
	if !np.Up() || np.Paused() || !nq.Up() || nq.Paused() || x.c.s.Cut(uint32(p), uint32(q)) || x.c.s.Cut(uint32(q), uint32(p)) {
		return false
	}
	recs := x.c.reps[p].recs
	return len(recs) < maxRecoveries || slices.ContainsFunc(recs, func(rc recovery) bool { return rc.source.Node == uint32(q) })
}

// identities checks the disk record and the disks the nodes run: each disk ID keeps the log ID it was first given, and no log ID is up under two disk IDs.
func (x *epochChecks) identities() error {
	up := map[uint64]uint32{}
	for _, d := range x.rec.Disks() {
		if l, ok := x.logs[d.ID]; ok && l != d.Log {
			return factsf(x.c.facts(core.ChunkID{}, nil, d.ID), "%s: disk %d names log %#x and %#x", invDiskIDs, d.ID, l, d.Log)
		}
		x.logs[d.ID] = d.Log
		if d.Gone || !d.Up {
			continue
		}
		if o, ok := up[d.Log]; ok {
			return factsf(x.c.facts(core.ChunkID{}, nil, o, d.ID), "%s: log %#x is up under disks %d and %d", invDiskIDs, d.Log, o, d.ID)
		}
		up[d.Log] = d.ID
	}
	ran := map[uint64]uint32{}
	for n, r := range x.c.reps {
		if r == nil || !x.c.s.Node(uint32(n)).Up() {
			continue
		}
		if l, ok := x.logs[r.cfg.Disk]; ok && l != r.cfg.Log {
			return factsf(x.c.facts(core.ChunkID{}, nil, r.cfg.Disk), "%s: disk %d runs log %#x, named %#x", invDiskIDs, r.cfg.Disk, r.cfg.Log, l)
		}
		x.logs[r.cfg.Disk] = r.cfg.Log
		if o, ok := ran[r.cfg.Log]; ok {
			return factsf(x.c.facts(core.ChunkID{}, nil, o, r.cfg.Disk), "%s: log %#x runs under disks %d and %d", invDiskIDs, r.cfg.Log, o, r.cfg.Disk)
		}
		ran[r.cfg.Log] = r.cfg.Disk
	}
	return nil
}

// gatedWhole is the newest version of ch that store s holds whole among its gated writes and
// punches, as its peering report would count them, of those whose records are durable, 0 for none.
func gatedWhole(s *Store, ch PoolChunk) uint64 {
	ci, ok := s.chunkOf[ch]
	if !ok {
		return 0
	}
	cs := s.chunks[ci]
	if i := slices.IndexFunc(cs.pending, func(oi int32) bool { o := &s.ops[oi]; return !o.dropped && o.left > 0 }); i >= 0 {
		cs.pending = cs.pending[:i]
	}
	return s.peerGated(nil, 0, &cs)[0].Whole
}

// fullGoneBound is how long the source check counts a member down for a full log whose disk runs on no node, formatted
// again, as the source its decision took: the primary's next recovery read reaches it within a retry, after one in
// flight to it times out, and its refusal takes it out.
const fullGoneBound = recoverReadTimeout + 2*RetryAfter
