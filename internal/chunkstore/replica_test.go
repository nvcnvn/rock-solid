package chunkstore

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop/looptest"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// rcluster is replicas on simulated nodes, disk d on node d − 1, a client on the last node, and the test as the control plane: it publishes tables and ends peering.
type rcluster struct {
	t *testing.T
	// sizes cut each replica's peering messages: by default one or two chunks each, as the seed draws (drawPeerSizes).
	sizes peerSizes
	// paged is the answers wholePages checked.
	paged map[pagedAnswer]bool
	// filled is set once a store refused a write for want of a free segment or past write_limit, or failed to log a decision for room.
	filled bool
	s      *sim.Scheduler
	reps   []*Replica
	// pages are each disk's store's page slabs; a store that restarts closes the last, which must give every one back.
	pages []*looptest.Pages
	loops []core.NodeID
	table Table
	// sessions is the newest session table, which a replica's store holds from its start.
	sessions SessionTable
	client   core.NodeID
	// client2, when set, is a second client node's.
	client2 core.NodeID
	cl      *rclient
	nextID  core.RequestID
	// fetch is the newest table epoch each replica asked for, and whole whether it asked for the whole table.
	fetch   []uint64
	whole   []bool
	fetches []int
	// sessionAsks is the newest FetchSessions each replica sent.
	sessionAsks []uint64
	asks        []PGFields
	// activations is every activation a primary reported, which next records in its table, and
	// recovered every recovered interval.
	activations []PGReport
	// recorded counts the activations step has looked at: it records each of a PG's current interval in a table of its own, unless
	// unrecorded leaves that to the test or to its authority.
	recorded   int
	recordBy   core.Tick
	unrecorded bool
	// activated is each interval a primary said it activated, of one too that a table ended in the same pass.
	activated map[pgInterval]bool
	// persisted is the disks that said they persisted each interval's list.
	persisted map[pgInterval][]uint32
	recovered []PGReport
	inv       sim.Invariants
	// sentVer is the newest version of each chunk a primary sent each member on its current connection, boots counting each node's starts and lost the connections each lost; orderErr is the first send out of order.
	sentVer map[sendKey]uint64
	boots   []int
	// merges counts the merge steps the stores installed, merged the disk that installed the latest.
	merges, merged int
	lost           map[[2]core.NodeID]int
	// conforming is set once the run records a conformance trace, noted once its first table was recorded.
	conforming, noted bool
	// traced is the length of the trace conformWrite keeps, or 0 for all of it.
	traced int
	// declared is the disks declared lost, which no longer count as able to serve.
	declared map[uint32]bool
	orderErr error
	// zeroErr is the first send a replica made to the zero address, which no loop holds.
	zeroErr error
	// passes is each pass of each replica's loop: the actions it emitted.
	passes [][][]core.Action
	// notes is the trace records of each replica's last pass.
	notes [][]trace.Record
	// counting adds the heap allocations each replica's OnEvent makes to mallocs.
	counting bool
	mallocs  uint64
	// onPass, when set, sees the actions of each pass of each replica's loop, and drop, when set, removes those it reports.
	onPass func(d int, acts []core.Action)
	drop   func(d int, a *core.Action) bool
	// onEvent, when set, sees each event before each replica takes it, and again after with done.
	onEvent func(d int, ev *core.Event, done bool)
	// onCall, when set, sees each replica after a call.
	onCall func(d int)
	// ids is the disk ID of node d's disk and logs its log ID; reformat has node d's next start format its disk with the log ID in logs, and onFormat, when set, then gives its disk ID.
	ids      []uint32
	logs     []uint64
	reformat []bool
	onFormat func(d int) uint32
	// storePlants and replicaPlants are planted in every store and replica the cluster starts.
	storePlants   plants
	replicaPlants replicaPlants
	// planted has step note the first broken invariant in found rather than fail the test.
	planted bool
	found   error
	// tight has links hold tightRoom bytes rather than LinkRoom.
	tight bool
	// auth, once reporting is set, is the authority every replica heartbeats, from each start;
	// forward, when set, sends it the asks, activations and recovered reports of a replica's output.
	auth      core.NodeID
	reporting bool
	forward   func(d int, out *ReplicaOutput)
	// intake, when set, takes an event in place of disk d's replica, which it reports.
	intake func(ctx *core.Context, d int, ev *core.Event) bool
	// hist, once set, records every client write, punch and read.
	hist *chunkHist
	// updated is the chunk of each write and punch the client sent.
	updated map[core.RequestID]core.ChunkID
	// tape, once set, records the run for the steps a failure names: orders is the chunk of each
	// write a primary ordered, tabled when the last table was published, rounds each base fetch
	// under way.
	tape   *sim.Tape
	orders map[core.RequestID]uint64
	tabled core.Tick
	rounds map[fetchKey]*fetchRound
}

type sendKey struct {
	from, to   core.NodeID
	boot, conn int
	pool       core.PoolID
	chunk      core.ChunkID
}

const invSendOrder = "a primary sends a chunk's writes to each member in version order, again after a reconnect"

const invOneHeldCopy = "a primary holds one copy of a client's write, however often it arrives"

// oneHeldCopy reports a write a running primary holds twice, each copy keeping a pool buffer.
func (c *rcluster) oneHeldCopy() error {
	for n, r := range c.reps {
		if r == nil || !c.s.Node(uint32(n)).Up() {
			continue
		}
		for _, l := range r.leads {
			for i, h := range l.held {
				if slices.ContainsFunc(l.held[:i], func(g heldMsg) bool { return g.peer == h.peer && g.id == h.id }) {
					f := c.requestFacts(h.id)
					f.Nodes = []int{n}
					return factsf(f, "disk %d holds write %d from %v twice in PG %v", n, h.id, h.peer, l.pg)
				}
			}
		}
	}
	return nil
}

const invNoZeroSend = "no replica sends to the zero address, which names no loop"

// ReplicaLoop is the loop of node's replica in the replica runs. Production numbers nodes from 1,
// so the zero address a replica answers for a member whose loop it does not know reaches no loop:
// node 0 runs its replica as loop 1, behind an idle loop 0.
func ReplicaLoop(node uint32) core.NodeID {
	if node == 0 {
		return core.NodeID{Loop: 1}
	}
	return core.NodeID{Node: node}
}

type rclient struct {
	replies map[core.RequestID]Response
	data    map[core.RequestID][]byte
	sent    map[core.RequestID]core.IOBuf
	// lost, when set, sees each peer whose connection broke.
	lost func(peer core.NodeID)
	// detach, when set, lets the client free a request's buffer while an earlier send of it may
	// still be on its way, and has it take a later answer to a request it holds a final answer
	// to: a write its writer sends again under its request ID. once and stale hold the first
	// write it heard answered OK under two versions and the first answered Stale before it
	// heard a final answer.
	detach      func(core.IOBuf)
	once, stale error
	// route, when set, takes each event first, but a reply the client does not report taking,
	// which it takes once it has checked it.
	route func(ctx *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool)
	// heard, when set, sees each write's answer OK that the client takes, its first final one.
	heard func(id core.RequestID, version uint64)
	// dups takes a second answer to a request, as a duplicated request or answer brings, when
	// either answer is a refusal or both are the same final answer.
	dups bool
	// facts, when set, is what a failure about request id answered at versions vs names.
	facts func(id core.RequestID, vs ...uint64) sim.Facts
}

// failedf is fmt.Errorf's error about request id answered at versions vs, naming its facts when
// c has them.
func (c *rclient) failedf(id core.RequestID, vs []uint64, format string, a ...any) error {
	if c.facts == nil {
		return fmt.Errorf(format, a...)
	}
	return factsf(c.facts(id, vs...), format, a...)
}

func (c *rclient) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	if ev.Kind == core.EvPeerLost && c.lost != nil {
		c.lost(ev.Peer)
	}
	if ev.Kind != core.EvNetRecv {
		if c.route != nil {
			out, _ = c.route(ctx, ev, out)
		}
		return out
	}
	frame, data := Frame(ctx.Pool, &ev.Msg)
	var rp Response
	if err := DecodeResponse(frame, data, &rp); err != nil {
		panic(err)
	}
	old, dup := c.replies[rp.ID]
	switch {
	case dup && c.detach == nil && !(c.dups && (!final(old.Status) || !final(rp.Status) || rp.Kind == old.Kind && rp.Status == old.Status && rp.Version == old.Version)):
		panic(fmt.Sprintf("a request answered twice: %+v then %+v at %d", old, rp, ctx.Now))
	case rp.Kind == KindReply && rp.Status == StatusStale && (!dup || !final(old.Status)) && c.stale == nil:
		c.stale = c.failedf(rp.ID, []uint64{old.Version, rp.Version}, "%s: request %d answered stale, its client holding %+v", invStaleOnlyHeard, rp.ID, old)
	case dup && rp.Kind == KindReply && old.Status == StatusOK && rp.Status == StatusOK && old.Version != rp.Version && c.once == nil:
		c.once = c.failedf(rp.ID, []uint64{old.Version, rp.Version}, "%s: request %d answered OK as %#x and as %#x", invAppliedOnce, rp.ID, old.Version, rp.Version)
	}
	if !dup || !final(old.Status) {
		c.replies[rp.ID] = rp
		if c.heard != nil && rp.Kind == KindReply && rp.Status == StatusOK {
			c.heard(rp.ID, rp.Version)
		}
	}
	if c.route != nil {
		if out, ok := c.route(ctx, ev, out); ok {
			return out
		}
	}
	if ev.Msg.Buf != core.NoBuf {
		c.data[rp.ID] = slices.Clone(ctx.Pool.Bytes(ev.Msg.Buf))
		ctx.Pool.Free(ev.Msg.Buf)
	}
	if b, ok := c.sent[rp.ID]; ok {
		if c.detach != nil {
			c.detach(b)
		}
		ctx.Pool.Free(b)
		delete(c.sent, rp.ID)
	}
	return out
}

// rtable is one pool of pgs rep3 PGs over disks 1 to 3, PG i led by disk i mod 3 + 1, all in interval 1.
func rtable(pgs uint32, minLive uint8) Table {
	p := PoolTable{ID: testPool, Replicas: 3, MinLive: minLive}
	for i := range pgs {
		var ms []Member
		for k := range uint32(3) {
			ms = append(ms, Member{Disk: (i+k)%3 + 1})
		}
		p.PGs = append(p.PGs, PGEntry{Members: ms, Interval: 1})
	}
	return Table{Epoch: 1, Pools: []PoolTable{p}}
}

func newRCluster(t *testing.T, tbl Table) *rcluster {
	return newRClusterOn(t, tbl, sim.New(1, sim.DefaultSettings()))
}

// newRClusterOn is newRCluster on scheduler s.
func newRClusterOn(t *testing.T, tbl Table, s *sim.Scheduler) *rcluster {
	return newRClusterWith(t, tbl, s, nil)
}

// newRClusterWith is newRClusterOn with each store's settings edited by edit, if set, and a node for each disk up to the highest the table names.
func newRClusterWith(t *testing.T, tbl Table, s *sim.Scheduler, edit func(*Config)) *rcluster {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	return newRClusterOnDisks(t, tbl, s, edit, geo)
}

// newRClusterOnDisks is newRClusterWith on disks cut as geos, disk d as geos[d] and those past it as the last.
func newRClusterOnDisks(t *testing.T, tbl Table, s *sim.Scheduler, edit func(*Config), geos ...disklog.Geometry) *rcluster {
	c := &rcluster{t: t, s: s, table: tbl, cl: &rclient{replies: map[core.RequestID]Response{}, data: map[core.RequestID][]byte{}, sent: map[core.RequestID]core.IOBuf{}},
		sentVer: map[sendKey]uint64{}, lost: map[[2]core.NodeID]int{}, sessions: SessionTable{Next: 2, Live: []uint64{1}}}
	c.inv.Register(invSendOrder, func() error { return c.orderErr })
	c.inv.Register(invNoZeroSend, func() error { return c.zeroErr })
	c.inv.Register(invOneHeldCopy, c.oneHeldCopy)
	c.sizes, c.paged = drawPeerSizes(s.Seed()), map[pagedAnswer]bool{}
	c.inv.Register(invWholePages, c.wholePages)
	s.PoolAtLeast(storePoolBytes)
	s.PoolCleaningAtLeast(CleaningReserve(testConfig()))
	disks := 0
	for _, p := range tbl.Pools {
		for _, e := range p.PGs {
			for _, m := range e.Members {
				disks = max(disks, int(m.Disk))
			}
		}
	}
	c.reps, c.loops, c.fetch, c.whole, c.passes = make([]*Replica, disks), make([]core.NodeID, disks), make([]uint64, disks), make([]bool, disks), make([][][]core.Action, disks)
	c.notes = make([][]trace.Record, disks)
	c.fetches = make([]int, disks)
	c.sessionAsks = make([]uint64, disks)
	c.pages = make([]*looptest.Pages, disks)
	for d := range c.pages {
		c.pages[d] = &looptest.Pages{}
	}
	c.ids, c.logs, c.reformat, c.boots = make([]uint32, disks), make([]uint64, disks), make([]bool, disks), make([]int, disks)
	for d := range disks {
		c.ids[d], c.logs[d], c.loops[d] = uint32(d+1), 0x5eed+uint64(d), ReplicaLoop(uint32(d))
	}
	for d := range disks {
		geo := geos[min(d, len(geos)-1)]
		c.s.AddNode(sim.DefaultClock, []sim.DiskSpec{{Blocks: geo.DiskBlocks(), Settings: sim.DefaultDiskSettings()}}, func(n *sim.Node) {
			if d == 0 {
				n.Start(sim.MachineFunc(func(_ *core.Context, _ *core.Event, acts []core.Action) []core.Action { return acts }), nil)
			}
			out := ReplicaOutput{Trace: make([]trace.Record, 0, 256)}
			m := sim.MachineFunc(func(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
				out.Reset()
				if ev.Kind == core.EvPeerLost {
					c.lost[[2]core.NodeID{c.loops[d], ev.Peer}]++
				}
				if c.intake != nil && c.intake(ctx, d, ev) {
					return acts
				}
				if c.onEvent != nil {
					c.onEvent(d, ev, false)
					defer c.onEvent(d, ev, true)
				}
				if c.counting {
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					c.reps[d].OnEvent(ctx, ev, &out)
					runtime.ReadMemStats(&after)
					c.mallocs += after.Mallocs - before.Mallocs
				} else {
					c.reps[d].OnEvent(ctx, ev, &out)
				}
				c.work(ctx, d, &out)
				return c.took(d, &out, acts)
			})
			c.loops[d] = n.Start(m, n.Disk(0))
			seed := n.Fork().Uint64()
			n.Call(c.loops[d], func(ctx *core.Context, acts []core.Action) []core.Action {
				var sout Output
				cfg := testConfig()
				cfg.MergeCache = DefaultMergeCache
				if edit != nil {
					edit(&cfg)
				}
				cfg.Pages = c.pages[d]
				c.boots[d]++
				first := c.reps[d] == nil
				if !first {
					closeStore(t, c.reps[d].Store(), c.pages[d])
				}
				fresh := first || c.reformat[d]
				var st *Store
				var err error
				if c.reformat[d] {
					n.Disk(0).ClearStart(disklog.StartBytes / core.BlockSize)
				}
				if fresh {
					st, err = Format(ctx, cfg, disklog.Superblock{LogID: c.logs[d], Geometry: geo}, &sout)
				} else {
					st, err = Open(ctx, cfg, geo.DiskBlocks(), &sout)
				}
				if err != nil {
					t.Fatal(err)
				}
				if c.reformat[d] && c.onFormat != nil {
					c.ids[d] = c.onFormat(d)
					if c.conforming {
						n.Output(c.loops[d], trace.Record{Name: trace.OutFormat, Fields: [trace.MaxFields]uint64{uint64(c.ids[d])}})
					}
				}
				c.reformat[d] = false
				st.plant = c.storePlants
				st.SetSessions(c.sessions)
				c.reps[d] = NewReplica(ReplicaConfig{Disk: c.ids[d], Seed: seed, Start: lease.Now(ctx), Log: c.logs[d], Restarted: !fresh}, st)
				c.reps[d].plant, c.reps[d].pager.peerSizes = c.replicaPlants, c.sizes
				if c.tight {
					c.reps[d].room = tightRoom
				}
				if c.intake == nil {
					// No leader's answer hands this replica grants: it copies against none.
					c.reps[d].grantsAsOf = math.MaxUint64
				}
				c.sessionAsks[d] = 0
				c.address(c.reps[d])
				acts = append(acts, sout.Actions...)
				if first && !c.reporting {
					return acts
				}
				var out ReplicaOutput
				if c.reporting {
					c.reps[d].SetAuthority(ctx, c.auth, &out)
				}
				if !first {
					c.reps[d].SetTable(ctx, c.table, &out)
				}
				return c.took(d, &out, acts)
			})
		})
	}
	c.s.AddNode(sim.DefaultClock, nil, func(n *sim.Node) { c.client = n.Start(c.cl, nil) })
	c.settle()
	c.table = Table{}
	c.publish(tbl, false)
	c.runFor(lease.DefaultConfig.Lease + 500_000)
	c.untilActive()
	return c
}

// storePoolBytes is the pool of each node of a replica cluster: recovery refuses one under
// disklog.RecoveryBytes, 6.5 MiB at the default settings, and what peers send takes more beside it.
const storePoolBytes = 16 << 20

// work runs each merge step and cleaner job disk d's store has due, merges first as node.Device.Due
// hands them out, and hands it back, as the daemon's workers do off its loop.
func (c *rcluster) work(ctx *core.Context, d int, out *ReplicaOutput) {
	for {
		st := c.reps[d].Store()
		if m := st.MergeDue(); m != nil {
			m.Run()
			if c.reps[d].InstallMerge(ctx, m, out) == nil {
				c.merges++
				c.merged = d
			}
			continue
		}
		j := st.CleanDue()
		if j == nil {
			return
		}
		j.Run(ctx.Pool)
		c.reps[d].InstallClean(ctx, j, out)
	}
}

func (c *rcluster) took(d int, out *ReplicaOutput, acts []core.Action) []core.Action {
	if c.drop != nil {
		out.Actions = slices.DeleteFunc(out.Actions, func(a core.Action) bool { return c.drop(d, &a) })
	}
	c.fetch[d] = max(c.fetch[d], out.Fetch)
	c.whole[d] = c.whole[d] || out.Whole
	if out.Fetch != 0 {
		c.fetches[d]++
	}
	c.sessionAsks[d] = max(c.sessionAsks[d], out.FetchSessions)
	c.asks = append(c.asks, out.Asks...)
	c.activations = append(c.activations, out.Activations...)
	c.recovered = append(c.recovered, out.Recovered...)
	if c.forward != nil {
		c.forward(d, out)
	}
	for i := 0; c.conforming && i < len(out.Trace); i++ {
		c.s.Node(uint32(d)).Output(c.loops[d], out.Trace[i])
	}
	c.passes[d] = append(c.passes[d], slices.Clone(out.Actions))
	c.notes[d] = out.Trace
	c.noteSteps(d, out.Trace)
	if st := c.reps[d].Store(); st.full || st.cl.refused != "" || st.log != nil && st.log.Stalled() {
		c.filled = true
	}
	if c.onPass != nil {
		c.onPass(d, out.Actions)
	}
	if c.hist != nil {
		c.hist.ordered(c.reps[d])
	}
	for i := range out.Actions {
		a := &out.Actions[i]
		if a.Kind == core.ActNetSend && a.Peer == (core.NodeID{}) && c.zeroErr == nil {
			c.zeroErr = factsf(c.facts(core.ChunkID{}, nil, c.reps[d].cfg.Disk), "disk %d sent kind %d to the zero address", d+1, a.Msg.Body[1])
		}
		var u Update
		if k := Kind(a.Msg.Body[1]); a.Kind != core.ActNetSend || a.Msg.Len < headSize || k != KindReplicaWrite && k != KindReplicaPunch {
			continue
		}
		var data int
		if a.Msg.Buf != core.NoBuf {
			data = len(c.s.Node(uint32(d)).Pool().Bytes(a.Msg.Buf))
		}
		if DecodeUpdate(a.Msg.Inline(), data, &u) != nil || u.Version == 0 {
			continue
		}
		k := sendKey{from: c.loops[d], to: a.Peer, boot: c.boots[d], conn: c.lost[[2]core.NodeID{c.loops[d], a.Peer}], pool: u.PG.PG.Pool, chunk: u.Chunk}
		if u.Version <= c.sentVer[k] && c.orderErr == nil {
			c.orderErr = factsf(c.facts(u.Chunk, []uint64{u.Version, c.sentVer[k]}, c.reps[d].cfg.Disk), "disk %d sent %#x of %v to %v after %#x on one connection", d+1, u.Version, u.Chunk, a.Peer, c.sentVer[k])
		}
		c.sentVer[k] = u.Version
	}
	return append(acts, out.Actions...)
}

// call runs f on disk d's loop as one pass.
func (c *rcluster) call(d int, f func(ctx *core.Context, r *Replica, out *ReplicaOutput)) {
	c.s.Node(uint32(d)).Call(c.loops[d], func(ctx *core.Context, acts []core.Action) []core.Action {
		var out ReplicaOutput
		f(ctx, c.reps[d], &out)
		return c.took(d, &out, acts)
	})
	if c.onCall != nil {
		c.onCall(d)
	}
}

// join has every replica take part in PG pg's interval as if it had persisted the interval's list, for a test that activates it by hand.
func (c *rcluster) join(pg core.PGID, interval uint32) {
	for _, r := range c.reps {
		r.join(pg, interval)
	}
}

// publish hands every replica t and, with activate, runs the cluster until every PG a running replica leads has peered.
// The table is newer than the last, and keeps what that one recorded of an interval active, if a test wrote t before it.
func (c *rcluster) publish(t Table, activate bool) {
	if !c.unrecorded {
		t = c.after(t)
	}
	c.noteTable(&t)
	c.table = t
	for d := range c.reps {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, t, out) })
	}
	if activate {
		c.untilActive()
	}
}

// after is t made a table that follows the cluster's.
func (c *rcluster) after(t Table) Table {
	if t.Epoch <= c.table.Epoch {
		t.Epoch = c.table.Epoch + 1
	}
	for pi := range t.Pools {
		p, was := &t.Pools[pi], c.table.pool(t.Pools[pi].ID)
		if was == nil || len(was.PGs) != len(p.PGs) {
			continue
		}
		for i := range p.PGs {
			if e, a := &p.PGs[i], was.PGs[i].Activated; e.Activated < a && a <= e.Interval {
				t = cloneTable(t)
				t.Pools[pi].PGs[i].Activated = a
				p = &t.Pools[pi]
			}
		}
	}
	return t
}

// untilActive steps the cluster until every PG that a running replica leads in the cluster's table, with min_live members live, is active in its interval.
func (c *rcluster) untilActive() {
	c.t.Helper()
	for range 1_000_000 {
		if c.active() {
			return
		}
		if !c.step() {
			break
		}
	}
	c.t.Fatal("peering did not end")
}

func (c *rcluster) active() bool {
	for pi := range c.table.Pools {
		for i := range c.table.Pools[pi].PGs {
			if !c.pgActive(&c.table.Pools[pi], i) {
				return false
			}
		}
	}
	return true
}

// pgActive reports whether PG i of pool p is active or asking on its primary, or has no primary up
// with enough live members to be.
func (c *rcluster) pgActive(p *PoolTable, i int) bool {
	e := &p.PGs[i]
	d, ok := e.primary()
	n := c.node(d)
	if !ok || e.live() < int(p.MinLive) || n < 0 || !c.s.Node(uint32(n)).Up() {
		return true
	}
	r := c.reps[n]
	j := r.lead(core.PGID{Pool: p.ID, Index: uint32(i)})
	return j >= 0 && r.leads[j].interval == e.Interval && (r.leads[j].active || r.leads[j].asking)
}

// settle steps the cluster until nothing but the replicas' periodic timers is pending.
func (c *rcluster) settle() {
	c.t.Helper()
	for range 1_000_000 {
		if c.quiet() || !c.step() {
			return
		}
	}
	c.t.Fatal("the cluster did not settle")
}

// quiet reports whether every step pending is a periodic timer: a replica asking the control plane again, or a disk that left peering unanswered.
func (c *rcluster) quiet() bool {
	again := c.peersAgain()
	return c.s.Idle(func(id core.TimerID) bool {
		return id == PeerTimer && again || id == RetryTimer || id == LeaseTimer || id == ReportTimer || id == DetectTimer || id == ControlTimer || id == ScrubTimer
	})
}

// peersAgain reports whether each PeerTimer armed only asks a disk again for what it left unanswered before.
func (c *rcluster) peersAgain() bool {
	for n, r := range c.reps {
		if r == nil || r.peerAt == 0 || !c.s.Node(uint32(n)).Up() {
			continue
		}
		asks := func(out, late bool, since core.Tick) bool { return out && late && since+RetryAfter == r.peerAt }
		if len(r.pager.asks) > 0 || len(r.pager.lists) > 0 || !slices.ContainsFunc(r.leads, func(l lead) bool {
			return l.peer != nil && (slices.ContainsFunc(l.peer.gathers, func(g gather) bool { return asks(g.out, g.late, g.since) }) ||
				slices.ContainsFunc(l.peer.replies, func(rp peerReply) bool { return asks(rp.out, rp.late, rp.since) }))
		}) {
			return false
		}
	}
	return true
}

func (c *rcluster) step() bool {
	c.t.Helper()
	defer c.dumpOnPanic()
	more := c.s.Step()
	c.formatUnformatted()
	more = c.recordActive() || more
	if err := c.inv.Check(); err != nil {
		if !c.planted {
			c.t.Fatal(c.sliced(err))
		}
		if c.found == nil {
			c.found = c.sliced(err)
		}
	}
	if err := c.s.DriverContract(); err != nil {
		c.t.Fatal(err)
	}
	return more
}

// recordActive publishes a table for the intervals reported active and not recorded, and reports whether it did: one for every PG,
// so it waits for those still peering, for as long as the control plane takes at most between two tables.
func (c *rcluster) recordActive() bool {
	if c.unrecorded || len(c.activations) == c.recorded {
		return false
	}
	due := slices.ContainsFunc(c.activations, func(a PGReport) bool {
		_, e := c.table.entry(a.PG)
		return e != nil && a.Interval == e.Interval && a.Interval > e.Activated
	})
	if due && c.recordBy == 0 {
		c.recordBy = c.s.Time() + 100_000
	}
	if due && c.s.Time() < c.recordBy && !c.reported() {
		return false
	}
	c.recorded, c.recordBy = len(c.activations), 0
	if due {
		t := cloneTable(c.table)
		t.Epoch++
		c.recordIn(&t)
		was := c.table.Epoch
		c.noteTable(&t)
		c.table = t
		for d, r := range c.reps {
			// One that lacks the last table is cut off from the control plane.
			if r != nil && c.s.Node(uint32(d)).Up() && r.table.Epoch == was {
				c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, t, out) })
			}
		}
	}
	return due
}

// reported reports whether every PG with a primary to peer is active or has an activation no table records yet.
func (c *rcluster) reported() bool {
	for pi := range c.table.Pools {
		p := &c.table.Pools[pi]
		for i := range p.PGs {
			at := PGFields{PG: core.PGID{Pool: p.ID, Index: uint32(i)}, Interval: p.PGs[i].Interval}
			if !c.pgActive(p, i) && !slices.ContainsFunc(c.activations, func(a PGReport) bool { return a.PG == at.PG && a.Interval == at.Interval }) {
				return false
			}
		}
	}
	return true
}

// recordIn records in t each activation reported that is newer than the last t records of its PG.
func (c *rcluster) recordIn(t *Table) {
	for _, a := range c.activations {
		if _, e := t.entry(a.PG); e != nil && a.Interval > e.Activated && a.Interval <= e.Interval {
			e.Activated = a.Interval
			e.Past = slices.DeleteFunc(e.Past, func(p PastInterval) bool { return p.Interval < a.Interval })
		}
	}
}

// formatUnformatted restarts each node whose disk opened with no superblock, a crash having cut its
// format short, to format it again under a new log ID, as a node does with an unformatted disk.
func (c *rcluster) formatUnformatted() {
	for d, r := range c.reps {
		if r != nil && !c.reformat[d] && c.s.Node(uint32(d)).Up() && errors.Is(r.Store().Err(), disklog.ErrNotFormatted) {
			c.logs[d], c.reformat[d] = c.logs[d]+0x10000, true
			c.s.CrashRandom(uint32(d))
		}
	}
}

// runFor steps the cluster until simulated time d has passed or nothing is pending.
func (c *rcluster) runFor(d core.Tick) {
	c.t.Helper()
	end := c.s.Time() + d
	for {
		if next := c.s.Next(); next == 0 || next > end {
			c.s.Advance(max(end, c.s.Time()))
			return
		}
		c.step()
	}
}

func chunkIn(pg core.PGID, count uint32, n uint32) core.ChunkID {
	for i := uint32(0); ; i++ {
		ch := core.ChunkID{Volume: 1, Inode: 7, Index: i}
		if core.PGIndexOf(ch.Hash(), count) == pg.Index {
			if n == 0 {
				return ch
			}
			n--
		}
	}
}

func (c *rcluster) pgFields(pg core.PGID) PGFields {
	_, e := c.table.entry(pg)
	return PGFields{Epoch: c.table.Epoch, PG: pg, Interval: e.Interval}
}

// primary is the node of pg's primary.
func (c *rcluster) primary(pg core.PGID) int {
	_, e := c.table.entry(pg)
	d, _ := e.primary()
	return c.node(d)
}

// node is the node whose disk is disk.
func (c *rcluster) node(disk uint32) int {
	return slices.Index(c.ids, disk)
}

// sendOnceOldest is the oldest outstanding request ID a client that never sends a write again names with request id: it takes every ID more than RequestWindow below id as final.
func sendOnceOldest(id core.RequestID) uint64 { return uint64(id) - min(uint64(id), RequestWindow) }

// update sends a client's write (data set) or punch of chunk ch to the PG's primary, tagged as pgf.
func (c *rcluster) update(pgf PGFields, ch core.ChunkID, off uint32, data []byte, n uint32, edit func(*Update)) core.RequestID {
	c.nextID++
	id := c.nextID
	if c.updated == nil {
		c.updated = map[core.RequestID]core.ChunkID{}
	}
	c.updated[id] = ch
	_, e := c.table.entry(pgf.PG)
	lead, _ := e.primary()
	u := Update{Kind: KindPunch, ID: id, PG: pgf, Session: 1, Incarnation: 1, Chunk: ch, Off: off, Len: n}
	if data != nil {
		u.Kind, u.Len = KindWrite, uint32(len(data))
	}
	if edit != nil {
		edit(&u)
	}
	id = u.ID
	u.Oldest = max(u.Oldest, sendOnceOldest(id))
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.node(lead))}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
		if u.Kind == KindWrite {
			buf, err := ctx.Pool.AllocZeroed(dataBytes(u.Off, u.Len))
			if err != nil {
				c.t.Fatal(err)
			}
			copy(ctx.Pool.Bytes(buf)[u.Off%core.BlockSize:], data)
			a.Msg.Buf = buf
			c.cl.sent[id] = buf
		}
		c.hist.invoke(ctx, 0, &a)
		c.noteSends([]core.Action{a})
		return append(acts, a)
	})
	return id
}

func (c *rcluster) write(pg core.PGID, ch core.ChunkID, off uint32, data []byte) core.RequestID {
	return c.update(c.pgFields(pg), ch, off, data, 0, nil)
}

// resend sends client write id again under its request ID, forgetting any answer the client heard.
func (c *rcluster) resend(id core.RequestID, pg core.PGID, ch core.ChunkID, off uint32, data []byte) {
	delete(c.cl.replies, id)
	c.update(c.pgFields(pg), ch, off, data, 0, func(u *Update) { u.ID = id })
}

func (c *rcluster) read(pg core.PGID, ch core.ChunkID, off, n uint32, to int) core.RequestID {
	c.nextID++
	id := c.nextID
	rd := Read{ID: id, PG: c.pgFields(pg), Chunk: ch, Off: off, Len: n}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(to)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
		c.hist.invoke(ctx, 0, &a)
		return append(acts, a)
	})
	return id
}

func (c *rcluster) reply(id core.RequestID) Response {
	c.t.Helper()
	rp, ok := c.cl.replies[id]
	if !ok {
		c.t.Fatalf("request %d not answered", id)
	}
	return rp
}

// readNow reads through disk to's replica and returns the bytes.
func (c *rcluster) readNow(pg core.PGID, ch core.ChunkID, off, n uint32) []byte {
	c.t.Helper()
	id := c.read(pg, ch, off, n, c.primary(pg))
	c.until(id)
	rp := c.reply(id)
	if rp.Status != StatusOK {
		c.t.Fatalf("read answered %+v", rp)
	}
	return c.cl.data[id][off%core.BlockSize:][:n]
}

func (c *rcluster) newest(d int, ch core.ChunkID) uint64 {
	return c.reps[d].Store().Newest(testPool, ch)
}

// until steps the cluster until request id is answered.
func (c *rcluster) until(id core.RequestID) {
	c.t.Helper()
	for range 1_000_000 {
		if _, ok := c.cl.replies[id]; ok || !c.step() {
			return
		}
	}
	c.t.Fatalf("request %d not answered", id)
}

var pg0 = core.PGID{Pool: testPool, Index: 0}

func TestAWriteCommitsOnEveryMemberAndIsAcknowledged(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	w := c.write(pg0, ch, 100, []byte("hello"))
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK || rp.Version != MakeVersion(1, 1) {
		t.Fatalf("answered %+v, want 1.1", rp)
	}
	for d := range 3 {
		if v := c.newest(d, ch); v != MakeVersion(1, 1) {
			t.Fatalf("disk %d holds %#x", d+1, v)
		}
	}
	if got := c.readNow(pg0, ch, 99, 7); !bytes.Equal(got, []byte("\x00hello\x00")) {
		t.Fatalf("read % x", got)
	}
	w = c.write(pg0, ch, 102, []byte("LL"))
	c.settle()
	if rp := c.reply(w); rp.Version != MakeVersion(1, 2) {
		t.Fatalf("second write answered %+v", rp)
	}
	if got := c.readNow(pg0, ch, 100, 5); string(got) != "heLLo" {
		t.Fatalf("merged read %q", got)
	}
}

// unsized is the size the tests give a disk whose size a replica has not learned: no write or copy
// reaches it, as if the disk had no limit.
const unsized = uint64(1) << 48

// address hands rep every disk's loop and, for each disk whose size it has not learned, unsized,
// since a replica copies nothing to a disk of unknown size.
func (c *rcluster) address(rep *Replica) {
	for k, id := range c.ids {
		rep.SetAddr(id, c.loops[k])
		if rep.disk(id).blocks == 0 {
			rep.SetDisk(id, unsized, 0)
		}
	}
}

// A purger's punch sent by a Client carries its shard and term; though its session is above any
// the session table names, the primary neither parks it for a newer table nor refuses it as
// fenced, and once a newer term's punch was ordered an older term's is refused.
func TestAPurgersPunchFromItsClientIsFencedByItsTerm(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{1}, 2*core.BlockSize))
	c.settle()
	punch := func(term uint64) Response {
		t.Helper()
		cl := NewClient(ClientConfig{Session: PurgerSession(7), Incarnation: term, IDBase: core.RequestID(term) << 40})
		var out ClientOutput
		var id core.RequestID
		c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
			for k, d := range c.ids {
				cl.SetAddr(d, c.loops[k])
			}
			cl.SetTable(ctx, c.table, &out)
			if err := cl.Punch(ctx, 1, File{Pool: pg0.Pool, Volume: ch.Volume, Inode: ch.Inode}, uint64(ch.Index)*core.ChunkSize, core.BlockSize, &out); err != nil {
				t.Fatal(err)
			}
			for _, a := range out.Actions {
				var u Update
				if a.Kind != core.ActNetSend || Kind(a.Msg.Body[1]) != KindPunch {
					continue
				}
				if err := DecodeUpdate(a.Msg.Inline(), 0, &u); err != nil || u.Shard != 7 || u.Term != term {
					t.Fatalf("the client sent %+v, %v", u, err)
				}
				id = u.ID
				if c.updated == nil {
					c.updated = map[core.RequestID]core.ChunkID{}
				}
				c.updated[id] = ch
				c.hist.invoke(ctx, 0, &a)
				c.noteSends([]core.Action{a})
				acts = append(acts, a)
			}
			return acts
		})
		c.until(id)
		return c.reply(id)
	}
	if rp := punch(4); rp.Status != StatusOK {
		t.Fatalf("term 4's punch answered %+v", rp)
	}
	if rp := punch(3); rp.Status == StatusOK {
		t.Fatalf("term 3's punch after term 4's answered %+v", rp)
	}
}

// isClient reports whether id is a client node's.
func (c *rcluster) isClient(id core.NodeID) bool {
	return id == c.client || c.client2 != (core.NodeID{}) && id == c.client2
}

// at is the address of node k's replica, or of no loop for an index no replica has.
func (c *rcluster) at(k int) core.NodeID {
	if k < 0 || k >= len(c.loops) {
		return core.NodeID{Node: uint32(k)}
	}
	return c.loops[k]
}

// mallocsIn is the heap allocations the replicas' events make over phase, warm and with the collector
// off: the least of up to three runs of setup, uncounted, then phase. The counter is the whole
// process's, so an allocation of another goroutine landing inside an event (one such, in a loaded
// full package run) shows in one run, and one of the replicas' own shows in each.
func (c *rcluster) mallocsIn(setup, phase func()) uint64 {
	runtime.GC()
	runtime.GC()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	least := uint64(math.MaxUint64)
	for try := 0; try < 3 && least != 0; try++ {
		setup()
		c.mallocs, c.counting = 0, true
		phase()
		c.counting = false
		least = min(least, c.mallocs)
	}
	return least
}
