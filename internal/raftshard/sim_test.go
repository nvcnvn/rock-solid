package raftshard

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/quorum"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const (
	simNodes  = 3
	crashAt   = 20
	simRunFor = core.Tick(30_000_000)
)

// simCluster is one Raft group of three shards on the simulator, each flushing its rounds as an
// fsync on its node's disk and reading its node's node-pair leases, which the test's lease frames
// renew while the node runs, as a node does whatever its shards do. Leaders propose a numbered
// value per tick, the first leader to apply crashAt values crashes, and the run is done once a
// value proposed after the crash is applied.
type simCluster struct {
	s       *sim.Scheduler
	rng     *core.Rand
	plant   plants
	inv     sim.Invariants
	storage []*Storage
	reps    []*simReplica
	// rep is the voter replacement the run makes, if any, and quietAt when run stopped the faults.
	rep     *replacement
	quietAt core.Tick
	// crashes is whether the first leader to apply crashAt values crashes; afterCrash whether a value proposed after that crash, if any, applied.
	crashes    bool
	afterCrash bool
	promoted   error
	// log is every applied entry by index, and history every application in order.
	log        []raftpb.Entry
	history    []byte
	next       uint64
	crashed    bool
	sinceCrash uint64
	done       bool
	// crashedAt is when the leader crashed, crashedID its replica, and campaignAt when another replica first asked for a pre-vote after it.
	crashedAt, campaignAt core.Tick
	crashedID             int
	early                 error
	disagree              error
	// leaders is each term's leader, maxApplied the highest index any replica applied while it led, and leaseReads the passes that could serve a lease read.
	leaders    map[uint64]int
	maxApplied uint64
	leaseReads int
	twoLeaders error
	forgot     error
	overlap    error
	stale      error
	removed    error
	unended    error
	confSplit  error
	// disk, if set, runs each replica on a disk log, which a restart replays.
	disk *diskRun
	// cutOff is the leader's node cut off from every other node until healAt, if healAt is set;
	// cuts counts the cut-offs, and timeoutNows the MsgTimeoutNow sent.
	cutOff            uint32
	healAt            core.Tick
	cuts, timeoutNows int
	// conform is whether each pass notes its replica's Raft records for a conformance trace, and
	// forcedTerm the leader's term of the last hand-off a test forced while it does.
	conform    bool
	forcedTerm uint64
	// calls are the values proposed by a replica that still leads, each answered once it applies it.
	calls sim.Calls
}

type simReplica struct {
	c       *simCluster
	id      int
	loop    core.NodeID
	s       *Shard
	out     Output
	applied int
	// leads is whether it leads, and deleted whether its node deleted it, after which the node
	// only renews its leases and answers asks about it.
	leads   bool
	deleted bool
	// index is the last index it applied, confAt the last configuration change's, flight the round in
	// flight or 0, taken the index it had applied when it took that round, and kept the same for its
	// last durable round.
	index  uint64
	confAt uint64
	flight uint64
	taken  uint64
	kept   uint64
	// clocks is its clocks at its last pass, and the rest its node-pair leases.
	clocks  core.Clocks
	rng     *core.Rand
	holder  *lease.Holder
	grantor *lease.Grantor
	leaseID uint64
	beatAt  core.Tick
	// cfg is the shard's settings, and the rest its disk log as a disk run's replica: host and lout
	// the log's host and output, rec its recovery while a restart replays it, dones the rounds done.
	cfg   Config
	host  *Host
	lout  disklog.Output
	rec   *disklog.Recovery
	dones []Done
	// state and support are the last RaftState and RaftSupport noted for a conformance trace,
	// logged whether the pass noted a log change since, heldTerm the term of the last support
	// noted, and allowed and held what noteEvent noted of the pass.
	state, support [trace.MaxFields]uint64
	logged         bool
	heldTerm       uint64
	allowed, held  bool
	// proposed are the values it proposed since it last began to lead.
	proposed []uint64
}

// forget closes the calls of the values r proposed: it no longer leads, so it acknowledges none.
func (r *simReplica) forget() {
	for _, v := range r.proposed {
		r.c.calls.Forget(v)
	}
	r.proposed = r.proposed[:0]
}

// drainFor is how long unanswered runs the cluster with no fault and no proposal: past the longest
// pause, 5 s, and an election after it.
const drainFor = core.Tick(8_000_000)

// unanswered runs the cluster for drainFor, faults healed and no value proposed as the run is done,
// and reports each value a replica on a running node proposed while it still leads and has not applied.
// A node still standing still once drainFor has run, as the replacement run's die stands one for
// good, counts as stopped.
func (c *simCluster) unanswered() error {
	end := c.s.Time()
	for until := end + drainFor; c.s.Time() < until; {
		cs := c.s.Choices()
		if len(cs) == 0 {
			break
		}
		c.s.Take(cs[0])
	}
	for id, r := range c.reps {
		if nd := c.s.Node(uint32(id)); r != nil && (!nd.Up() || nd.Paused()) {
			r.forget()
		}
	}
	return c.calls.Unanswered(end)
}

func newSimCluster(seed uint64, p plants) *simCluster {
	return newSimClusterOn(seed, p, faultSettings())
}

// faultSettings jitters, drops and duplicates messages, partitions links and steps clocks.
func faultSettings() sim.Settings {
	set := sim.DefaultSettings()
	set.NetJitter = 200
	set.DropNum, set.DropDen = 1, 100
	set.DupNum, set.DupDen = 1, 50
	set.PartitionNum, set.PartitionDen = 1, 3000
	set.SlewClocks()
	return set
}

// newSimClusterOn is newSimCluster on the scheduler settings set.
func newSimClusterOn(seed uint64, p plants, set sim.Settings) *simCluster {
	return newCluster(seed, p, set, nil, nil)
}

// newCluster runs a group of three, with rep a fourth node whose fresh replica, ID 4, replaces
// one of the three, or the voters and the plan rep names, and with disk each replica on a disk log.
func newCluster(seed uint64, p plants, set sim.Settings, rep *replacement, disk *diskRun) *simCluster {
	set.MsgType = simMsgType
	c := &simCluster{s: sim.New(seed, set), rng: core.NewRand(seed), plant: p, next: 1, leaders: map[uint64]int{}, rep: rep, crashes: disk == nil && (rep == nil || rep.crash), disk: disk}
	c.afterCrash = !c.crashes
	c.inv.Register("driver contract", c.s.DriverContract)
	c.inv.Register("acknowledged only once durable", func() error { return c.early })
	c.inv.Register("applied entries agree", func() error { return c.disagree })
	c.inv.Register(invOneLeader, func() error { return c.twoLeaders })
	c.inv.Register(invDurableCommit, func() error { return c.forgot })
	c.inv.Register(invOneLeaseReader, func() error { return c.overlap })
	c.inv.Register(invLeaseReadsCurrent, func() error { return c.stale })
	c.inv.Register(invCaughtUp, func() error { return c.promoted })
	c.inv.Register(invOnlyRemoved, func() error { return c.removed })
	c.inv.Register(invTransferEnds, func() error { return c.unended })
	c.inv.Register(invOneConf, func() error { return c.confSplit })
	nodes, voters := simNodes, simNodes
	if rep != nil {
		nodes++
		if rep.to != nil {
			nodes, voters = int(slices.Max(rep.to)), rep.voters
		}
		rep.voters = voters
		c.inv.Register(invNewLeader, c.newLeader)
		c.inv.Register(invHaltedStill, c.haltedStill)
	}
	c.storage, c.reps = make([]*Storage, nodes), make([]*simReplica, nodes)
	disks := []sim.DiskSpec{{Blocks: 16, Settings: sim.DefaultDiskSettings()}}
	if disk != nil {
		disks[0].Blocks = simGeometry.DiskBlocks()
		c.s.PoolAtLeast(int(disklog.RecoveryBytes(rigConfig())))
		c.inv.Register(invNeverLost, c.committedHeld)
		c.inv.Register(invKeepsVote, func() error { return c.disk.forgot })
	}
	for id := range nodes {
		// Without a disk log the storage outlives crashes: it is what the replica's rounds made durable.
		c.storage[id] = bootStorage(voters)
		if id >= voters {
			c.storage[id] = NewStorage()
		}
		c.s.AddNode(sim.DefaultClock, disks, func(n *sim.Node) { c.boot(n, id) })
	}
	return c
}

func (c *simCluster) boot(n *sim.Node, id int) {
	rng := n.Fork()
	cfg := testConfig(len(c.reps), id, c.storage[id], rng.Uint64())
	r := &simReplica{c: c, id: id, rng: rng, holder: lease.NewHolder(lease.DefaultConfig)}
	if old := c.reps[id]; old != nil {
		old.forget()
	}
	c.reps[id] = r
	r.loop = n.Start(sim.MachineFunc(r.onEvent), n.Disk(0))
	n.Call(r.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		r.grantor = lease.NewGrantor(lease.DefaultConfig, rng.Uint64(), lease.Now(ctx))
		cfg.Holder, cfg.Grantor = r.holder, r.grantor
		r.cfg = cfg
		r.out.Reset()
		if c.disk != nil && r.bootDisk(ctx) {
			return r.finish(ctx, acts)
		}
		r.start(ctx)
		return r.finish(ctx, acts)
	})
}

// start starts the replica's shard on its storage.
func (r *simReplica) start(ctx *core.Context) {
	s, err := newShard(r.cfg, r.c.plant)
	if err != nil {
		panic(err)
	}
	r.s = s
	if p := r.c.rep; p != nil && p.deleted && !p.wiped && r.id == p.dead {
		r.deleted = true
		r.out.Actions = append(r.out.Actions, core.Action{Kind: core.ActSetTimer, Timer: r.cfg.Timer, At: ctx.Now + TickInterval})
		return
	}
	if r.c.rep != nil {
		s.SetPlan(r.c.rep.plan)
	}
	s.Start(ctx, &r.out)
	if p := r.c.rep; p != nil && p.halted && r.id == p.wedged {
		// The entry its state machine cannot decode is still in the log, so it halts again.
		s.Halt()
	}
}

// run steps the group under faults for simRunFor, then heals every partition and queue and, while it is not
// done or a replacement's new leader is still owed, runs it with only drops left for simRunFor
// more, since a partition that never heals stops it.
func (c *simCluster) run(t *testing.T, seed uint64) *simCluster {
	c.drive(func() bool {
		c.after(t, seed)
		return false
	})
	if err := c.unanswered(); err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	return c
}

// breaks runs c as run does, checking inv alone, and reports whether inv broke.
func (c *simCluster) breaks(t *testing.T, seed uint64, inv string) bool {
	c.inv.Only(inv)
	broke := false
	c.drive(func() bool {
		if broke = c.inv.Check() != nil; !broke {
			c.after(t, seed)
		}
		return broke
	})
	return broke
}

// drive is run's schedule, calling each after every step until it reports true.
func (c *simCluster) drive(each func() bool) {
	for c.s.Time() < simRunFor && !(c.disk != nil && c.done) && c.s.Step() {
		c.pause()
		if each() {
			return
		}
	}
	for a := range uint32(len(c.reps)) {
		for b := range uint32(len(c.reps)) {
			c.s.Heal(a, b)
			c.s.Queue(a, b, 0)
		}
	}
	c.quietAt = c.s.Time()
	for end := c.s.Time() + simRunFor; c.s.Time() < end && (!c.done || c.awaitsLeader()); {
		cs := c.s.Choices()
		if len(cs) == 0 {
			break
		}
		c.s.Take(cs[0])
		if each() {
			return
		}
	}
}

// pauseStops are the stops a run draws: every kind but a stop in place on kvm-clock, which no
// Resumed reports and whose lost heartbeats leave a holder serving on an old lease, an open question.
var pauseStops = []clock.Stop{clock.Suspend, clock.PauseCounted, clock.Restore, clock.HeldMigration}

// pause stands a running node still, one step in 20,000, for up to 5 s, the messages sent to it
// queued or lost, and one step in 2,000 holds one direction of a link for up to 50 ms more. Without
// a replacement, which cuts and heals its own links, one step in 20,000 has a running leader hand
// its leadership to another replica, and one in 20,000 cuts a running leader off from every other
// node for 4 to 8 s, past its followers' grants, so they elect another before it hears of it.
func (c *simCluster) pause() {
	n := uint64(len(c.reps))
	if c.rep == nil {
		c.isolate()
		if l := c.leader(); l >= 0 && c.rng.Chance(1, 20000) {
			c.transfer(l, uint64(l+1+int(c.rng.Below(n-1)))%n+1)
		}
	}
	if c.rng.Chance(1, 2000) {
		from := uint32(c.rng.Below(n))
		c.s.Queue(from, (from+1+uint32(c.rng.Below(n-1)))%uint32(n), core.Tick(c.rng.Below(50_001)))
	}
	if !c.rng.Chance(1, 20000) {
		return
	}
	id := uint32(c.rng.Below(n))
	if nd := c.s.Node(id); nd.Up() && !nd.Paused() {
		c.s.Pause(id, pauseStops[c.rng.Below(uint64(len(pauseStops)))], 1+core.Tick(c.rng.Below(5_000_000)), c.rng.Chance(1, 2))
	}
}

// leader is a replica that leads on a running node, or -1.
func (c *simCluster) leader() int {
	for id, r := range c.reps {
		if nd := c.s.Node(uint32(id)); r != nil && r.s != nil && r.leads && nd.Up() && !nd.Paused() {
			return id
		}
	}
	return -1
}

// isolate heals the cut-off leader's links once healAt passes, and cuts a leader off.
func (c *simCluster) isolate() {
	n := uint32(len(c.reps))
	if c.healAt != 0 && c.s.Time() >= c.healAt {
		for o := range n {
			c.s.Heal(c.cutOff, o)
		}
		c.healAt = 0
	}
	if l := c.leader(); c.healAt == 0 && l >= 0 && c.rng.Chance(1, 20000) {
		c.cutOff, c.healAt = uint32(l), c.s.Time()+4_000_000+core.Tick(c.rng.Below(4_000_001))
		c.cuts++
		for o := range n {
			if o != c.cutOff {
				c.s.Partition(c.cutOff, o, false)
			}
		}
	}
}

// transfer has leader id hand its leadership to replica to.
func (c *simCluster) transfer(id int, to uint64) {
	r := c.reps[id]
	c.s.Node(uint32(id)).Call(r.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		r.out.Reset()
		if c.conform {
			r.output(trace.OutRaftForced, [trace.MaxFields]uint64{to})
			c.forcedTerm = r.s.rn.BasicStatus().Term
			r.allowed, r.held = false, false
		}
		r.s.rn.TransferLeader(to)
		r.s.ready(ctx, &r.out)
		return r.finish(ctx, acts)
	})
}

// after checks the invariants and crashes the first leader to apply crashAt values.
func (c *simCluster) after(t *testing.T, seed uint64) {
	if err := c.inv.Check(); err != nil {
		t.Fatalf("seed %d step %d: %v", seed, c.s.Steps(), err)
	}
	c.replace()
	if c.disk != nil {
		c.crashDisk()
		return
	}
	if c.crashed || !c.crashes {
		return
	}
	for id, r := range c.reps {
		if c.s.Node(uint32(id)).Up() && r.leads && r.applied >= crashAt {
			c.s.CrashRandom(uint32(id))
			c.crashed, c.sinceCrash, c.crashedAt, c.crashedID = true, c.next, c.s.Time(), id
			return
		}
	}
}

// With no faults but the crash, the followers of a leader whose node crashes and restarts in place
// campaign on its grants' lapse: within primary_lease, a heartbeat for the last renewal and
// raft_lapse_campaign of the crash, and not only once the restarted replica campaigns after its
// restart wait and election timeout. The run still applies a value proposed after the crash.
func TestALeaderRestartedInPlaceFailsOverOnTheLapse(t *testing.T) {
	seeds.Run(t, 0, 20, func(seed uint64) {
		c := newSimClusterOn(seed, plants{}, sim.DefaultSettings())
		for !c.done && c.s.Time() < simRunFor && c.s.Step() {
			c.after(t, seed)
		}
		bound := lease.DefaultConfig.Lease + lease.DefaultConfig.Heartbeat + LapseCampaignMax + 2*TickInterval
		if !c.done || c.campaignAt == 0 || c.campaignAt-c.crashedAt > bound {
			t.Fatalf("seed %d: crashed at %d, a follower campaigned at %d, past %d, or no later value applied (%v)", seed, c.crashedAt, c.campaignAt, bound, c.done)
		}
		if err := c.unanswered(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

func simMsgType(_ core.BufPool, m *core.Msg) uint64 {
	b := m.Inline()
	switch {
	case m.Buf != core.NoBuf:
		return 1 << 8
	case b[groupBytes] != kindRaft:
		return 1<<9 | uint64(b[groupBytes])
	}
	var pm raftpb.Message
	if err := pm.Unmarshal(b[kindBytes:]); err != nil {
		panic(err)
	}
	return uint64(pm.Type)
}

// Lease frames carry the test's node-pair leases: leaseGroup, a kind, then a request ID, the grantor's run ID, raw reading and support epoch.
const (
	leaseGroup                = 0
	leaseAsk             byte = 'a'
	leaseGrant           byte = 'g'
	leaseBeat            byte = 'h'
	leaseFrameBytes           = kindBytes + 4*8
	invOneLeader              = "at most one leader per shard per term"
	invDurableCommit          = "a replica's storage holds the commit index of each configuration change it applied, and of each entry it applied before its last durable round"
	invOneLeaseReader         = "no two replicas of a shard serve lease reads at overlapping times"
	invLeaseReadsCurrent      = "a lease read sees every applied entry"
	invNewLeader              = "a replica leads having applied the plan's configuration within newLeaderBound of the faults stopping"
	invHaltedStill            = "a halted replica neither votes nor takes appends after it restarts"
	invTransferEnds           = "a leader with no transfer pending leads no term a MsgTimeoutNow of its left in"
	// invOneConf is checked with no round in flight, when every snapshot etcd-raft restored has been
	// handed out, and with one in flight that hands over a configuration change, when none may be restored.
	invOneConf = "etcd-raft counts votes and quorums in the configuration its replica applied"
	// newLeaderBound is 17 election timeouts, past the longest wait a run allows once its faults
	// stop: a pause drawn before then holds a leader's node up to 5 s, its followers' grants to it
	// lapse primary_lease and a heartbeat after its last renewal, they campaign raft_lapse_campaign
	// later, a first split vote costs an election timeout of up to 2 s and a second, backed off,
	// up to 4 s, 16.3 s in all. Over 2,000 seeds the longest was 7.8 s.
	newLeaderBound = 17 * ElectionTick * TickInterval
)

func (r *simReplica) sendLease(kind byte, to core.NodeID, id, run uint64, raw core.Tick, support uint64) {
	a := core.Action{Kind: core.ActNetSend, Peer: to}
	b := le.AppendUint64([]byte{core.ProtoGroup}, leaseGroup)
	b = append(b, kind)
	for _, v := range [...]uint64{id, run, uint64(raw), support} {
		b = le.AppendUint64(b, v)
	}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], b))
	r.out.Actions = append(r.out.Actions, a)
}

// lease handles a lease frame, reporting false for any other event.
func (r *simReplica) lease(ctx *core.Context, ev *core.Event) bool {
	t := lease.Now(ctx)
	switch {
	case ev.Kind == core.EvResumed:
		r.holder.Resumed()
		r.grantor.Resumed(r.rng.Uint64())
		return false
	case ev.Kind != core.EvNetRecv || ev.Msg.Buf != core.NoBuf || ev.Msg.Len != leaseFrameBytes || le.Uint64(ev.Msg.Body[1:]) != leaseGroup:
		return false
	}
	b := ev.Msg.Body[kindBytes:]
	id, run, raw, support := le.Uint64(b), le.Uint64(b[8:]), core.Tick(le.Uint64(b[16:])), le.Uint64(b[24:])
	switch ev.Msg.Body[groupBytes] {
	case leaseAsk:
		if sup, ok := r.grantor.Grant(ev.Peer, 1, 1, t); ok {
			r.sendLease(leaseGrant, ev.Peer, id, r.grantor.Run(), ctx.Raw, sup)
			if r.beatAt == 0 {
				r.beatAt = ctx.Now + lease.DefaultConfig.Heartbeat
			}
		}
	case leaseGrant:
		r.holder.OnGrant(ev.Peer, lease.Grant{ID: core.RequestID(id), Run: run, Raw: raw, Support: support}, t)
	case leaseBeat:
		r.holder.OnHeartbeat(ev.Peer, run, raw, t)
	}
	return true
}

// leaseTick asks every peer due a request, none during the restart wait, and heartbeats every holder whose grant runs once a heartbeat is due.
func (r *simReplica) leaseTick(ctx *core.Context) {
	t := lease.Now(ctx)
	for id := range len(r.c.reps) {
		g := core.NodeID{Node: uint32(id)}
		if id == r.id || r.grantor.Waiting(t) || !r.holder.Due(g, t) {
			continue
		}
		r.leaseID++
		r.holder.Ask(g, core.RequestID(r.leaseID), t)
		r.sendLease(leaseAsk, g, r.leaseID, 0, 0, 0)
	}
	if r.beatAt == 0 || ctx.Now < r.beatAt {
		return
	}
	r.beatAt = 0
	for _, h := range r.grantor.Granting(nil, t) {
		r.sendLease(leaseBeat, h, 0, r.grantor.Run(), ctx.Raw, 0)
		r.beatAt = ctx.Now + lease.DefaultConfig.Heartbeat
	}
}

func (r *simReplica) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	r.out.Reset()
	r.noteEvent(ev)
	if r.lease(ctx, ev) {
		return r.finish(ctx, acts)
	}
	if r.c.disk != nil && r.diskEvent(ctx, ev) {
		return r.finish(ctx, acts)
	}
	if ev.Kind == core.EvTimer {
		r.leaseTick(ctx)
		if r.s.gone() || r.deleted {
			r.out.Actions = append(r.out.Actions, core.Action{Kind: core.ActSetTimer, Timer: r.cfg.Timer, At: ctx.Now + TickInterval})
		}
	}
	if r.deleted {
		var a core.Action
		if _, id, ok := Asked(&ev.Msg); ev.Kind == core.EvNetRecv && ok && id == uint64(r.id)+1 && Gone(&ev.Msg, ev.Peer, &a) {
			r.out.Actions = append(r.out.Actions, a)
		}
		if ev.Kind == core.EvNetRecv && ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
		return r.finish(ctx, acts)
	}
	if ev.Kind == core.EvDiskDone {
		if ev.Err != core.DiskOK {
			panic(ev.Err)
		}
		r.s.Durable(ctx, uint64(ev.IO), &r.out)
		return r.finish(ctx, acts)
	}
	r.s.OnEvent(ctx, ev, &r.out)
	if c := r.c; ev.Kind == core.EvTimer && r.leads && !r.s.halted && !c.done {
		v := binary.LittleEndian.AppendUint64(nil, c.next)
		if c.next%3 == 0 {
			v = append(v, make([]byte, 300)...)
		}
		if r.s.Propose(ctx, v, &r.out) == nil {
			c.calls.Open(c.next, "value", c.s.Time())
			r.proposed = append(r.proposed, c.next)
		}
		c.next++
	}
	return r.finish(ctx, acts)
}

// finish checks what the pass sent against what its replica holds durable, records what it applied and hands its actions to the scheduler.
func (r *simReplica) finish(ctx *core.Context, acts []core.Action) []core.Action {
	c := r.c
	if c.disk != nil {
		if acts = r.flushDisk(ctx, acts); r.s == nil {
			return acts
		}
	}
	for i := range r.out.Actions {
		if a := &r.out.Actions[i]; a.Kind == core.ActNetSend && c.early == nil {
			c.early = r.durableFor(ctx, a)
		}
	}
	for i := range r.out.Actions {
		if a := &r.out.Actions[i]; c.crashed && c.campaignAt == 0 && r.id != c.crashedID && a.Kind == core.ActNetSend && simMsgType(nil, &a.Msg) == uint64(raftpb.MsgPreVote) {
			c.campaignAt = c.s.Time()
		}
		if a := &r.out.Actions[i]; a.Kind == core.ActNetSend && simMsgType(nil, &a.Msg) == uint64(raftpb.MsgTimeoutNow) {
			c.timeoutNows++
		}
	}
	if p := c.rep; p != nil {
		p.take(r)
		r.out.Actions = slices.DeleteFunc(r.out.Actions, func(a core.Action) bool {
			if !c.lost(ctx, r, &a) {
				return false
			}
			if a.Msg.Buf != core.NoBuf {
				ctx.Pool.Free(a.Msg.Buf)
			}
			return true
		})
	}
	acts = append(acts, r.out.Actions...)
	if r.out.Flush != 0 && c.disk == nil {
		acts = append(acts, core.Action{Kind: core.ActDiskFsync, IO: core.IOID(r.out.Flush)})
	}
	// Only a leader acknowledges an entry, on applying it. A follower can apply an entry before its
	// leader does: the leader's commit index goes out with the next round's appends, while the leader
	// applies what that round's Ready commits only once the round is durable.
	leading := r.leads || r.s.rn.BasicStatus().RaftState == raft.StateLeader
	for _, e := range r.out.Committed {
		c.history = fmt.Appendf(c.history, "%d n%d %d/%d %x\n", ctx.Now, r.id, e.Index, e.Term, e.Data)
		for uint64(len(c.log)) <= e.Index {
			c.log = append(c.log, raftpb.Entry{})
		}
		switch got := &c.log[e.Index]; {
		case got.Index == 0:
			*got = e
		case got.Term != e.Term || !bytes.Equal(got.Data, e.Data):
			if c.disagree == nil {
				c.disagree = fmt.Errorf("replica %d applied %d/%d %x where another applied %d/%d %x", r.id, e.Index, e.Term, e.Data, got.Index, got.Term, got.Data)
			}
		}
		if e.Type == raftpb.EntryNormal && len(e.Data) > 0 {
			r.applied++
			v := binary.LittleEndian.Uint64(e.Data)
			c.afterCrash = c.afterCrash || c.crashed && v >= c.sinceCrash
			c.applied(r, e.Index, v)
			if leading {
				c.calls.Answer(v)
			}
		}
		r.index = e.Index
		if e.Type != raftpb.EntryNormal {
			r.confAt = e.Index
		}
		if leading {
			c.maxApplied = max(c.maxApplied, e.Index)
		}
	}
	if round := r.s.round; round != r.flight {
		if r.flight != 0 {
			r.kept = r.taken
		}
		r.flight, r.taken = round, r.s.applied
		if round != 0 {
			r.noteRound(&r.out.Round)
		}
	}
	if hs, _, _ := r.s.cfg.Storage.InitialState(); hs.Commit < max(r.confAt, r.kept) && c.forgot == nil {
		c.forgot = fmt.Errorf("replica %d would restart at commit index %d, having applied a configuration change at %d and up to %d before its last durable round", r.id, hs.Commit, r.confAt, r.kept)
	}
	c.done = c.afterCrash && (c.rep == nil || (c.rep.removed || c.rep.dead < 0) && c.rep.caughtUp) && (c.disk == nil || c.disk.crashes == diskCrashes)
	st := r.s.rn.BasicStatus()
	r.leads = st.RaftState == raft.StateLeader && !r.deleted
	if !r.leads {
		r.forget()
	}
	if c.rep != nil {
		c.replaced(r, &st, ctx.Now)
	}
	r.noteState(&st)
	r.noteSupport(ctx, &st)
	if l, ok := c.leaders[st.Term]; r.leads && ok && l != r.id && c.twoLeaders == nil {
		c.twoLeaders = fmt.Errorf("replicas %d and %d both led term %d", l, r.id, st.Term)
	}
	if r.leads {
		c.leaders[st.Term] = r.id
	}
	if s := r.s; (s.round == 0 || slices.ContainsFunc(s.rd.CommittedEntries, func(e raftpb.Entry) bool { return e.Type != raftpb.EntryNormal })) && !s.gone() && c.confSplit == nil {
		applied := s.conf
		applied.AutoLeave = false
		if err := applied.Equivalent(confOf(s.rn.Status().Config)); err != nil {
			c.confSplit = fmt.Errorf("replica %d applied a configuration etcd-raft does not count in: %v", r.id, err)
		}
	}
	if s := r.s; r.leads && s.round == 0 && !s.halted && !s.removed && s.ended == st.Term && st.LeadTransferee == 0 && c.unended == nil {
		c.unended = fmt.Errorf("replica %d leads term %d, which its MsgTimeoutNow left in, with no transfer pending", r.id, st.Term)
	}
	nd := c.s.Node(uint32(r.id))
	r.clocks = nd.Clock().Read(c.s.Time())
	if r.leads && r.s.LeaseRead(ctx) {
		c.leaseReads++
		if r.index < c.maxApplied && c.stale == nil {
			c.stale = fmt.Errorf("replica %d may serve a lease read in term %d having applied up to %d, a leader up to %d", r.id, st.Term, r.index, c.maxApplied)
		}
		if o := c.leaseReader(r.id); o >= 0 && c.overlap == nil {
			c.overlap = fmt.Errorf("replicas %d and %d may both serve lease reads", r.id, o)
		}
	}
	return acts
}

// confOf is the configuration c as a ConfState, its AutoLeave left out, as etcd-raft's Status
// drops it in cloning the configuration.
func confOf(c tracker.Config) raftpb.ConfState {
	return raftpb.ConfState{Voters: c.Voters[0].Slice(), VotersOutgoing: c.Voters[1].Slice(), Learners: quorum.MajorityConfig(c.Learners).Slice(), LearnersNext: quorum.MajorityConfig(c.LearnersNext).Slice()}
}

// leaseReader is a replica other than skip that may serve a lease read now: its node runs, and a pass now would neither see Resumed first nor find its lease ended.
func (c *simCluster) leaseReader(skip int) int {
	for id, r := range c.reps {
		nd := c.s.Node(uint32(id))
		if id == skip || r == nil || r.s == nil || !nd.Up() || nd.Paused() {
			continue
		}
		if core.Resumed(r.clocks, nd.Clock().Read(c.s.Time()), core.ResumeThreshold) {
			continue
		}
		if ctx := nd.Context(); r.s.LeaseRead(&ctx) {
			return id
		}
	}
	return -1
}

// durableFor reports an acknowledgment of entries, or a granted vote, that a sends before the
// replica's storage holds them. One Ready can hold a vote and a later term the replica moved to
// before the Ready was taken; once that term is durable the replica never votes in the older one
// again, so the vote may leave.
func (r *simReplica) durableFor(ctx *core.Context, a *core.Action) error {
	var m raftpb.Message
	if a.Msg.Buf == core.NoBuf && le.Uint64(a.Msg.Body[1:]) == leaseGroup {
		return nil
	}
	if _, _, err := decode(ctx.Pool, &a.Msg, &m, &fortify{}); err != nil {
		return err
	}
	st := r.c.storage[r.id]
	hs, _, _ := st.InitialState()
	switch {
	case m.Type == raftpb.MsgAppResp && !m.Reject:
		if last, _ := st.LastIndex(); last < m.Index {
			return fmt.Errorf("replica %d acknowledged index %d in term %d holding up to %d in term %d", r.id, m.Index, m.Term, last, hs.Term)
		}
	case m.Type == raftpb.MsgVoteResp && !m.Reject && hs.Term <= m.Term:
		if hs.Term < m.Term || hs.Vote != m.To {
			return fmt.Errorf("replica %d granted %d its vote in term %d holding %+v", r.id, m.To, m.Term, hs)
		}
	}
	return nil
}

func TestRaftRunsReplayFromTheirSeed(t *testing.T) {
	seen, leaseReads := map[string]int{}, 0
	seeds.Run(t, 0, 20, func(seed uint64) {
		a := newSimCluster(seed, plants{}).run(t, seed)
		for _, name := range []string{"msg=256", " Pause ", " Restart", " PeerLost "} {
			seen[name] += bytes.Count(a.s.Trace(), []byte(name))
		}
		seen["cut-off"] += a.cuts
		seen["MsgTimeoutNow"] += a.timeoutNows
		leaseReads += a.leaseReads
		if !a.done {
			t.Fatalf("seed %d: crashed %v, no value proposed after the crash applied", seed, a.crashed)
		}
		b := newSimCluster(seed, plants{}).run(t, seed)
		if err := sim.CompareTraces(a.s.Trace(), b.s.Trace()); err != nil {
			t.Fatalf("seed %d: trace replays differently: %v", seed, err)
		}
		if err := sim.CompareTraces(a.history, b.history); err != nil {
			t.Fatalf("seed %d: applied history replays differently: %v", seed, err)
		}
	})
	if !seeds.Default() {
		return
	}
	for name, n := range seen {
		if n == 0 {
			t.Errorf("no %q in 20 seeds' runs", name)
		}
	}
	if leaseReads == 0 {
		t.Error("no pass in 20 seeds could serve a lease read")
	}
}

// Only an answer of the replica that still leads at the end can stay open: seed 1's 395th and 396th.
func TestADroppedAnswerFailsTheVoterReplacementRun(t *testing.T) {
	c := newReplaceCluster(1, plants{}, faults(), true, false)
	c.calls.Drop = 396
	c.drive(func() bool {
		c.after(t, 1)
		return false
	})
	if err := c.unanswered(); err == nil {
		t.Fatalf("the run with its 396th answer dropped ends %v; want an unanswered call", err)
	}
}

// Seeds that found bugs: 120, a leader cut off and then suspended for 0.92 s, which the kernel's
// whole-second count of a sleep hides, so it kept a follower's lease past the grant while that
// follower, elected, served lease reads; 1, a leader whose transfer aborted leading on in the term
// its MsgTimeoutNow left in, serving no lease read for the rest of the run.
func TestRaftRunsRegressionSeeds(t *testing.T) {
	for _, seed := range []uint64{120, 1} {
		if c := newSimCluster(seed, plants{}).run(t, seed); !c.done {
			t.Fatalf("seed %d: crashed %v, no value proposed after the crash applied", seed, c.crashed)
		}
	}
}

func TestFollowersVotingWhileSupportingBreakTheLeaseInvariant(t *testing.T) {
	for seed := range uint64(20) {
		c := newSimCluster(seed, plants{disloyal: true})
		c.inv.Only(invOneLeaseReader)
		for c.s.Time() < simRunFor && c.s.Step() {
			c.pause()
			if c.inv.Check() != nil {
				return
			}
		}
	}
	t.Fatal("20 seeds whose followers vote and campaign while supporting a leader broke no lease reader invariant")
}

func TestUnseededElectionTimeoutsBreakReplay(t *testing.T) {
	a, b := newSimCluster(1, plants{unseeded: true}).run(t, 1), newSimCluster(1, plants{unseeded: true}).run(t, 1)
	if sim.CompareTraces(a.s.Trace(), b.s.Trace()) == nil {
		t.Fatal("two runs of seed 1 with crypto/rand election timeouts gave one trace, so the replay test would miss unseeded randomness")
	}
}

func TestSendingBeforeTheFlushBreaksTheDurabilityInvariant(t *testing.T) {
	for seed := range uint64(20) {
		c := newSimCluster(seed, plants{early: true})
		c.inv.Only("acknowledged only once durable")
		for c.s.Time() < simRunFor && c.s.Step() {
			if c.inv.Check() != nil {
				return
			}
		}
	}
	t.Fatal("20 seeds sending every message before its round's flush broke no invariant")
}

// A leader serving lease reads before an entry of its term commits may not have applied what the
// previous leader applied. Most leaders apply in time: 4 of the first 500 seeds show it.
func TestLeaseReadsBeforeAnEntryOfTheTermCommitsBreakTheInvariant(t *testing.T) {
	if !breaksWithin(t, 630, plants{uncommitted: true}, invLeaseReadsCurrent) {
		t.Fatal("630 seeds serving lease reads before an entry of the term commits broke no invariant")
	}
}

// The epoch change model's two counterexamples for property 2, each planted, break the lease
// reader invariant, 11 of the first 500 seeds each: a leader that counts a fortification under
// whatever support epoch its lease from the peer now runs, as it would if a lapsed grant were renewed
// in its old epoch (neg-no-epoch-bump), once it is cut off past its followers' grants and they
// elect another; and a leader that keeps serving after MsgTimeoutNow left (neg-transfer-keeps-lease).
// A follower that serves lease reads while it supports its leader breaks it in every seed.
func TestPlantedLeaseBugsBreakTheLeaseReaderInvariant(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    uint64
		p    plants
	}{{"neg-no-epoch-bump", 230, plants{noEpochBump: true}}, {"neg-transfer-keeps-lease", 230, plants{transferKeepsLease: true}}, {"follower lease reads", 10, plants{followerReads: true}}} {
		if !breaksWithin(t, tc.n, tc.p, invOneLeaseReader) {
			t.Errorf("%s: %d seeds broke no lease reader invariant", tc.name, tc.n)
		}
	}
}

// A replica that grants every vote it is asked for, so two candidates of one term can both win,
// breaks the one-leader-per-term invariant in 8 of the first 500 seeds, the first at seed 59.
func TestVotingForEveryCandidateBreaksTheOneLeaderInvariant(t *testing.T) {
	if !breaksWithin(t, 320, plants{voteEveryone: true}, invOneLeader) {
		t.Fatal("320 seeds voting for every candidate broke no one-leader invariant")
	}
}

// breaksWithin reports whether a fault run with p breaks invariant inv alone in one of the first n
// seeds. A test's n is about 5 / the plant's rate over 500 seeds, so a change that re-rolls the
// draws fails it less than 1% of the time.
func breaksWithin(t *testing.T, n uint64, p plants, inv string) bool {
	for seed := range n {
		c := newSimCluster(seed, p)
		c.inv.Only(inv)
		for c.s.Time() < simRunFor && c.s.Step() {
			c.pause()
			if c.inv.Check() != nil {
				return true
			}
			c.after(t, seed)
		}
	}
	return false
}
