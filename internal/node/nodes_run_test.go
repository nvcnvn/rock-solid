package node

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop/looptest"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// The nodes run: three control-plane voters, each a meta.CtlHost on a disk of its own, on nodes 1
// to 3 (node 0, which a Device takes for no voter, stays idle), and storage nodes 4 to 6 of one,
// two and one devices, each running its NodeLoop on loop 0 and a DeviceLoop per device on a
// loop.Loop of its own, the loops handing each other their outputs as mail, so it interleaves
// with the loops' events as the daemon's does. Each node starts on a rotation of the voters drawn
// from the seed, so its first voter is often a follower, and node 4 holds a client session, which
// each of its starts renews under a new ID. Once every disk joined, the leader's Control takes a
// pool over them. Then each of runRounds rounds faults for faultFor: a voter crashed, the leader
// among them, and restarted, the leader or every voter paused past node_down_after, their clocks
// as a stop of any kind leaves them (every voter as a stop of a cluster's only voter; the leader
// alone as any but a stop in place on kvm-clock, an open question), a link
// between a voter and another node cut, and a storage node crashed and restarted; but for the
// pause of every voter, at most one voter is down or paused at once. Then every link heals and every node comes back, a paused voter at its pause's end, and once a leader leads every node under its lease and every device's replica runs, within settleWithin,
// every running replica must report to its node's voter, hold the placement epoch and session
// version committed then within three heartbeats, and keep its disk up, which the run checks
// again past node_down_after. Then one storage node restarts within node_down_after, with no
// failover to resend the table, and the run settles and checks again. Throughout, a replica
// starts on the newest placement table its device's loop was handed.
const (
	runGroup   = 7
	runPool    = core.PoolID(1)
	runBlocks  = 1 << 16
	runRounds  = 3
	firstVoter = 1
	firstStore = 4
)

var (
	faultFor     = 15 * Interval
	settleWithin = 30 * Interval
	setupWithin  = 60 * Interval
	devicesOn    = []int{1, 2, 1}
	runClock     = sim.Clock{Now: 5_000_000, Raw: 5_000_226}
	ctlGeometry  = disklog.Geometry{SegmentBlocks: 256, SegmentCount: 64}
)

const (
	invAuthority = "every running replica reports to its node's voter"
	invCurrent   = "every running replica holds the committed epoch and session version within three heartbeats"
	invUp        = "a running replica's disk is up"
	invSettled   = "every node settles on the leader after a heal"
	invVoters    = "no voter fails"
	invLoops     = "no device loop loses an event or blocks with work pending"
	invStart     = "a replica starts on the newest placement table its device's loop was handed"
	invOlder     = "a restarted replica's first placement table is no older than any an earlier start of its device held"
	invZeroSend  = "no device sends to the zero address, which names no loop"
	invUsage     = "every running store's usage table counts the blocks its index refers to"
	invRestored  = "every MetaStore replica a store restores holds a log contiguous from its base through its commit index"
	invStorm     = "no millisecond takes over stormSteps steps, as a message storm does"
)

// stormSteps is far above the busiest millisecond of a passing run, which averages a few steps a
// millisecond, and below what a storm takes in a few seconds.
const stormSteps = 20_000

// cut is a link cut between nodes a and b until healAt.
type cut struct {
	a, b   uint32
	healAt core.Tick
}

type nodesRun struct {
	t      testing.TB
	s      *sim.Scheduler
	rng    *core.Rand
	inv    sim.Invariants
	plants loopPlants
	vs     [3]*voterRep
	ns     []*storeRep
	// cuts are the links cut.
	cuts []cut
	// The errors the checks found; epoch and sessions are the leader's committed epoch and session
	// version when the last heal settled.
	voterErr, loopErr, authErr, currentErr, upErr, settleErr, startErr, zeroErr, usageErr, stormErr error
	epoch, sessions                                                                                 uint64
	// held is the newest table epoch each device's replica held over its starts, and olderErr a start
	// that began on an older one.
	held     map[uint64]uint64
	olderErr error
	// behind draws the round leaveBehind runs in, none when nil, and behinds counts the restarts it made.
	behind  *core.Rand
	behinds int
	// wipes, when not nil, draws the storage disks a crash wipes, as a drive reimaged or replaced
	// in its slot before its node restarts; wiped is each wiped device's log before the wipe.
	// voterWipes draws a voter's: the voter stays fenced, so the run draws no voter fault after it.
	wipes, voterWipes *core.Rand
	// wipeOne stops the storage wipes after the first, for a run whose filesystem group's voters
	// sit on the storage disks: two wipes may take that group's majority, which waits for an operator.
	wipeOne bool
	wiped   []chunkstore.RecordedDisk
	// stormAt and stormFrom are the time and step count the current millisecond began at.
	stormAt   core.Tick
	stormFrom uint64
	// boots counts each node's boots, its run ID; audit reads the run as the auditor does, nil for
	// none; planted plants a bug in each voter's host running, every step; with evicts the
	// leader evicts node 4's session at evictAt, drawn from erng once a round.
	boots   []uint64
	audit   *auditReads
	oracle  *statusOracle
	planted func()
	evicts  bool
	erng    *core.Rand
	evictAt core.Tick
	// sent, if set, sees each send a device's loop makes, and hold, if set, keeps back each one it
	// reports true for: the scheduler never sees it.
	sent func(dm *devMachine, a *core.Action)
	hold func(dm *devMachine, a *core.Action) bool
	// noMount drops the evictions a device asks for, in a run whose session has no mount to answer a grace period.
	noMount bool
	// begin, if set, sees each device as a step of its loop begins.
	begin func(dm *devMachine)
	// take, if set, sees and may change what a node mails each of its devices.
	take func(dm *devMachine, o *Output)
	// pools is how many pools setup places on the disks, from runPool up, each of pgs PGs.
	pools int
	pgs   uint32
	disk  runDisk
	ring  *factsRing
}

// runDisk is how a run sets up its disks: the replicas of the pools it places, 0 for 2, their
// write_limit, 0 for the default, each storage log's replay window and merge step, 0 for disklog's, and the
// consistency_interval of the voters' replicas, 0 for the default.
type runDisk struct {
	replicas   int
	writeLimit uint8
	replay     uint64
	checkEvery core.Tick
	// up is the run's rolling upgrade, nil for none.
	up *upgradeRun
}

func newNodesRun(t testing.TB, seed uint64, p loopPlants) *nodesRun {
	return newNodesRunOf(t, seed, p, runDisk{})
}

func newNodesRunOf(t testing.TB, seed uint64, p loopPlants, d runDisk) *nodesRun {
	set := sim.DefaultSettings()
	// A sim node's devices share its one pool, where the daemon gives each its own, reserve included.
	set.PoolBytes, set.PoolReserve = 32<<20, slices.Max(devicesOn)*chunkstore.RecoveryReserve(storetest.Config())
	set.PoolCleaning = slices.Max(devicesOn) * chunkstore.CleaningReserve(storetest.Config())
	// The mount's node grows its pool by twice its write-back, as the daemon grows its mount loop's.
	set.PoolOn = map[uint32]int{firstStore: set.PoolBytes + 2*wbWriteBack}
	set.MsgType = chunkstore.MsgType
	set.SlewClocks()
	set.DrawDups(seed ^ nodesDups)
	r := &nodesRun{t: t, s: sim.New(seed, set), rng: core.NewRand(seed), plants: p, boots: make([]uint64, firstStore+len(devicesOn)), pools: 1, pgs: 8, disk: d, held: map[uint64]uint64{}}
	r.inv.Register("driver contract", r.s.DriverContract)
	r.inv.Record(invVoters, &r.voterErr)
	r.inv.Register(invLoops, r.loopsRun)
	r.inv.Record(invSettled, &r.settleErr)
	r.inv.Record(invAuthority, &r.authErr)
	r.inv.Record(invCurrent, &r.currentErr)
	r.inv.Record(invUp, &r.upErr)
	r.inv.Record(invStart, &r.startErr)
	r.inv.Record(invOlder, &r.olderErr)
	r.inv.Record(invZeroSend, &r.zeroErr)
	r.inv.Register(invUsage, r.usage)
	r.inv.Register(invRestored, r.restored)
	r.inv.Record(invStorm, &r.stormErr)
	r.ring = &factsRing{r: r, seed: seed}
	r.inv.Dump(r.ring.write)
	var ctls []core.NodeID
	r.s.AddNode(runClock, nil, func(*sim.Node) {})
	for i := range r.vs {
		r.vs[i] = &voterRep{r: r}
		ctls = append(ctls, core.NodeID{Node: uint32(i) + firstVoter})
		r.s.AddNode(runClock, []sim.DiskSpec{{Blocks: ctlGeometry.DiskBlocks(), Settings: sim.DefaultDiskSettings()}}, r.vs[i].boot)
	}
	for i, devs := range devicesOn {
		k := int(r.rng.Below(uint64(len(ctls))))
		sr := &storeRep{r: r, ctls: append(slices.Clone(ctls[k:]), ctls[:k]...), session: i == 0}
		var specs []sim.DiskSpec
		for range devs {
			specs = append(specs, sim.DiskSpec{Blocks: runBlocks, Settings: sim.DefaultDiskSettings()})
		}
		r.ns = append(r.ns, sr)
		r.s.AddNode(runClock, specs, sr.boot)
	}
	// One seed in 3 slows one storage disk 2 to 100 times for the whole run, never failing, from a
	// source of its own so a seed that draws none keeps its schedule; the seeds pinned for a bug they
	// found or a plant they catch (0 to 3, 17, 28, 37, 50, 151, 157, 237, 442, 8679) draw none.
	if rng := core.NewRand(seed ^ 0x5397); rng.Chance(1, 3) {
		i := rng.Below(uint64(len(devicesOn)))
		r.s.Node(uint32(firstStore + i)).Disk(int(rng.Below(uint64(devicesOn[i])))).SetSlow(rng.Range(2, 100))
	}
	return r
}

// voterRep is a control-plane voter's loop: its host, formatted at the first boot and opened from
// its disk at every other. A boot on a wiped disk asks its peers first, as -format does, and stays
// fenced once they show the lost log was heard.
type voterRep struct {
	r         *nodesRun
	h         *meta.CtlHost
	out       meta.CtlHostOutput
	formatted bool
	pages     looptest.Pages
	// wiped is set by the crash that wiped the voter's disk; ask is its boot asking its peers since,
	// rng the boot's source.
	id    uint32
	wiped bool
	ask   *meta.CtlAsk
	rng   *core.Rand
}

func ctlLog() disklog.Config {
	lc := disklog.DefaultConfig()
	lc.MaxRecordBytes, lc.ReadDepth, lc.NoReserve, lc.NoTrim, lc.Check = 64<<10, 4, true, true, true
	return lc
}

func (v *voterRep) boot(n *sim.Node) {
	v.r.boots[n.ID()]++
	v.id, v.rng = n.ID(), n.Fork()
	l := n.Start(sim.MachineFunc(v.onEvent), n.Disk(0))
	n.Call(l, func(ctx *core.Context, acts []core.Action) []core.Action {
		v.out.Reset()
		var err error
		switch {
		case v.wiped:
			v.ask = meta.NewCtlAsk(runGroup, n.ID(), v.rng.Uint64()|1, []uint32{firstVoter, firstVoter + 1, firstVoter + 2})
			v.ask.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: meta.AskTimer}, &v.out)
		case v.formatted:
			v.h, err = meta.OpenCtlHost(ctx, v.config(ctx), ctlLog(), ctlGeometry.DiskBlocks(), &v.out)
		default:
			cfg := v.config(ctx)
			v.h, err = meta.FormatCtlHost(ctx, cfg, ctlLog(), disklog.Superblock{LogID: v.rng.Uint64() | 1, Geometry: ctlGeometry}, &v.out)
			v.formatted = true
		}
		if err != nil {
			v.r.t.Fatal(err)
		}
		return append(acts, v.out.Actions...)
	})
}

// config is the voter's host configuration, its replica's boot state the three voters.
func (v *voterRep) config(ctx *core.Context) meta.Config {
	cs := raftpb.ConfState{}
	var peers []raftshard.Peer
	for i := range v.r.vs {
		cs.Voters = append(cs.Voters, uint64(i)+firstVoter)
		peers = append(peers, raftshard.Peer{ID: uint64(i) + firstVoter, Node: core.NodeID{Node: uint32(i) + firstVoter}})
	}
	st := raftshard.NewStorage()
	if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: cs}}); err != nil {
		v.r.t.Fatal(err)
	}
	return meta.Config{Raft: raftshard.Config{Group: runGroup, ID: uint64(v.id), Peers: peers, Storage: st, Seed: v.rng.Uint64(), Timer: 1,
		Holder: lease.NewHolder(lease.DefaultConfig), Grantor: lease.NewGrantor(lease.DefaultConfig, v.rng.Uint64(), lease.Now(ctx))},
		Tree: lsm.Config{MaxPiece: 32 << 10, StepBytes: int(ctlLog().CompactionStepBytes), Pages: &v.pages}, CheckEvery: v.r.disk.checkEvery, Release: v.r.disk.up.release(v.id, 0)}
}

func (v *voterRep) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	v.out.Reset()
	if v.ask != nil {
		v.ask.OnEvent(ctx, ev, &v.out)
		if ok, _ := v.ask.Done(); ok {
			h, err := v.ask.Format(ctx, v.config(ctx), ctlLog(), ctlGeometry, &v.out)
			if err != nil {
				v.r.t.Fatal(err)
			}
			v.h, v.ask = h, nil
		}
		return append(acts, v.out.Actions...)
	}
	v.h.OnEvent(ctx, ev, &v.out)
	if err := v.h.Err(); err != nil && v.r.voterErr == nil && !v.r.disk.up.refused(v.id, err) {
		v.r.voterErr = fmt.Errorf("at %d: %w", v.r.s.Time(), err)
	}
	return append(acts, v.out.Actions...)
}

// storeRep is a storage node's process: its NodeLoop on loop 0 and a DeviceLoop per disk on the
// loops after it, each loop's mail an actor of the loop.
type storeRep struct {
	r       *nodesRun
	id      uint32
	ctls    []core.NodeID
	session bool
	nl      Process
	box     mailbox
	dms     []*devMachine
	// wb is the write-back run's mount, which node 4 serves on its loop 0 beside the node.
	wb *wbRun
}

// mailbox is the node loop's mail: calls run on the loop one per step, in the order posted.
type mailbox struct {
	fs []func(ctx *core.Context, acts []core.Action) []core.Action
}

func (b *mailbox) Ready() bool { return len(b.fs) > 0 }

func (b *mailbox) Next(ctx *core.Context, acts []core.Action) []core.Action {
	f := b.fs[0]
	b.fs = b.fs[1:]
	return f(ctx, acts)
}

func (sr *storeRep) boot(n *sim.Node) {
	sr.r.boots[n.ID()]++
	sr.id = n.ID()
	sr.nl = Process{NodeLoop: NodeLoop{Cfg: Config{Node: sr.id, Release: sr.r.disk.up.release(sr.id, 1), Ctls: sr.ctls, Group: runGroup, Seed: n.Fork().Uint64(), Session: sr.session}}}
	if sr.wb != nil {
		sr.nl.Mount, sr.nl.WriteBack = sr.wb, wbWriteBack
	}
	sr.box, sr.dms = mailbox{}, nil
	l0 := n.Start(sim.MachineFunc(sr.onNode), nil)
	n.AddActor(l0, &sr.box)
	for k := range devicesOn[sr.id-firstStore] {
		sr.dms = append(sr.dms, sr.startDevice(n, k))
	}
	n.Call(l0, func(ctx *core.Context, acts []core.Action) []core.Action {
		sr.nl.Begin(ctx)
		return sr.nodeDone(ctx, sr.nl.OnEvent(ctx, nil, acts))
	})
}

func (sr *storeRep) onNode(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	sr.nl.Begin(ctx)
	if sr.wb != nil {
		sr.wb.answered(ctx, ev)
		sr.wb.resumed(ev)
	}
	return sr.nodeDone(ctx, sr.nl.OnEvent(ctx, ev, acts))
}

// nodeDone does the process's steps, then mails each device what the node output for it.
func (sr *storeRep) nodeDone(ctx *core.Context, acts []core.Action) []core.Action {
	if sr.wb != nil {
		sr.wb.done(ctx)
	}
	for _, dm := range sr.dms {
		if o, ok := sr.nl.Out.Clone(); ok {
			dm.post(func(ctx *core.Context) {
				if o.Table != nil {
					dm.handed = max(dm.handed, o.Table.Epoch)
				}
				if sr.r.take != nil {
					sr.r.take(dm, &o)
				}
				dm.dl.Take(ctx, &o)
			})
		}
	}
	return append(acts, sr.nl.Out.Actions...)
}

// toNode mails the node what a device output for it.
func (sr *storeRep) toNode(device uint64, o DeviceOutput) {
	sr.box.fs = append(sr.box.fs, func(ctx *core.Context, acts []core.Action) []core.Action {
		sr.nl.Begin(ctx)
		sr.nl.Take(ctx, device, &o)
		return sr.nodeDone(ctx, sr.nl.OnEvent(ctx, nil, acts))
	})
}

// loopsRun is the first device loop that lost an event or asked to block with work pending.
func (r *nodesRun) loopsRun() error {
	if r.loopErr != nil {
		return r.loopErr
	}
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if err := dm.k.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// leader is the voter whose host has a Control in the highest term, or -1.
func (r *nodesRun) leader() int {
	at, term := -1, uint64(0)
	for i, v := range r.vs {
		if !r.s.Node(uint32(i)+firstVoter).Up() || v.h == nil || v.h.Control() == nil {
			continue
		}
		if t := v.h.Shard().Raft().Term(); t > term {
			at, term = i, t
		}
	}
	return at
}

// until steps until done holds, false if within passes first.
func (r *nodesRun) until(within core.Tick, done func() bool) bool {
	end := r.s.Time() + within
	for !done() {
		if r.s.Time() > end || r.stopped() {
			return false
		}
		r.step()
	}
	return true
}

// stopped reports whether the auditor confirmed a violation or a store resumed with a usage table
// short of its index, or a message storm began, any of which ends the run.
func (r *nodesRun) stopped() bool {
	return r.audit != nil && r.audit.err != nil || r.usageErr != nil || r.stormErr != nil
}

// step takes a step, healing a link once due and evicting once due.
func (r *nodesRun) step() {
	now := r.s.Time()
	if r.evictAt != 0 && now >= r.evictAt {
		r.evictAt = 0
		r.evict()
	}
	r.cuts = slices.DeleteFunc(r.cuts, func(c cut) bool {
		if now >= c.healAt {
			r.s.Heal(c.a, c.b)
		}
		return now >= c.healAt
	})
	if !r.s.Step() {
		r.s.Advance(now + 1000)
	}
	if steps := r.s.Steps(); now >= r.stormAt+1000 {
		r.stormAt, r.stormFrom = now, steps
	} else if steps-r.stormFrom > stormSteps && r.stormErr == nil {
		r.stormErr = fmt.Errorf("%d steps from %d to %d", steps-r.stormFrom, r.stormAt, r.s.Time())
	}
	if r.planted != nil {
		r.planted()
	}
	r.ring.step()
	if r.audit != nil {
		r.audit.step()
	}
	if r.oracle != nil {
		r.oracle.step()
	}
}

// evict has the leader evict node 4's session, as a lock's owner asks of a holder that stopped
// answering it.
func (r *nodesRun) evict() {
	l, n := r.leader(), r.ns[0].nl.N
	if l < 0 || n == nil || n.sess == nil || n.sess.Session() == 0 {
		return
	}
	id, at := n.sess.Session(), core.NodeID{Node: uint32(l) + firstVoter}
	r.s.Node(at.Node).Call(at, func(ctx *core.Context, acts []core.Action) []core.Action {
		if h := r.vs[l].h; h != nil && h.Control() != nil {
			_ = h.Control().Evict(id, 0, 0)
		}
		return acts
	})
}

// run sets the pool up, then runs the rounds, failing on the first invariant broken.
func (r *nodesRun) run() error {
	if err := r.setup(); err != nil {
		return err
	}
	at := -1
	if r.behind != nil {
		at = int(r.behind.Below(runRounds))
	}
	for i := range runRounds {
		if i == at {
			k := int(r.behind.Below(uint64(len(r.ns))))
			if err := r.leaveBehind(r.ns[k], r.ns[(k+1+int(r.behind.Below(2)))%len(r.ns)]); err != nil {
				return errors.Join(err, r.inv.Check())
			}
		}
		r.faults()
		if err := r.heal(i%2 == 0); err != nil {
			return err
		}
	}
	return nil
}

// setup waits for every disk to join and places the pool over them.
func (r *nodesRun) setup() error {
	disks := 0
	for _, d := range devicesOn {
		disks += d
	}
	if !r.until(setupWithin, func() bool {
		l := r.leader()
		return l >= 0 && len(r.vs[l].h.Control().Disks()) == disks
	}) {
		return errors.Join(errors.New("the disks never joined"), r.stormErr)
	}
	placedOn := -1
	place := func(l int) {
		placedOn = l
		r.s.Node(uint32(l)+firstVoter).Call(core.NodeID{Node: uint32(l) + firstVoter}, func(ctx *core.Context, acts []core.Action) []core.Action {
			c := r.vs[l].h.Control()
			replicas, pgs, limit := cmp.Or(r.disk.replicas, 2), r.pgs, &r.disk.writeLimit
			if *limit == 0 {
				limit = nil
			}
			ds := c.AppendDisks(nil)
			for i := range ds {
				for _, e := range c.Disks() {
					if e.ID == ds[i].ID {
						ds[i].Node, ds[i].Class = e.Node, e.Class
					}
				}
			}
			for p := range core.PoolID(r.pools) {
				if err := c.SetPool(runPool+p, chunkstore.PoolSpec{Replicas: &replicas, PGCount: &pgs, WriteLimit: limit}, ds); err != nil {
					r.t.Fatal(err)
				}
			}
			return acts
		})
	}
	// A pool staged on a voter that stops leading, or halted, is never proposed: stage it again on
	// each leader the run moves to until one places it.
	if !r.until(setupWithin, func() bool {
		l := r.leader()
		if l >= 0 && l != placedOn {
			place(l)
		}
		return l >= 0 && len(r.vs[l].h.Control().Table().Pools) == r.pools
	}) {
		return errors.New("the pool was never placed")
	}
	r.t.Logf("pool placed at %d", r.s.Time())
	return nil
}

// faults runs faultFor of faults, each up to two heartbeats after the last.
func (r *nodesRun) faults() {
	end := r.s.Time() + faultFor
	if r.evicts {
		r.evictAt = r.s.Time() + core.Tick(r.erng.Below(uint64(faultFor)))
	}
	for r.s.Time() < end && !r.stopped() {
		r.until(core.Tick(r.rng.Below(uint64(2*Interval))), func() bool { return false })
		down := 0
		for i := range r.vs {
			if n := r.s.Node(uint32(i) + firstVoter); !n.Up() || n.Paused() || r.vs[i].wiped {
				down++
			}
		}
		switch r.rng.Below(5) {
		case 0:
			if i := int(r.rng.Below(3)); down == 0 {
				r.crash(uint32(i)+firstVoter, 300_000+core.Tick(r.rng.Below(uint64(5*Interval))), end)
			}
		case 1:
			if l := r.leader(); l >= 0 && down == 0 {
				r.crash(uint32(l)+firstVoter, 300_000+core.Tick(r.rng.Below(uint64(5*Interval))), end)
			}
		case 2:
			a, b := firstVoter+uint32(r.rng.Below(3)), 1+uint32(r.rng.Below(uint64(firstStore-1+len(devicesOn))))
			if a != b {
				r.s.Partition(a, b, false)
				r.cuts = append(r.cuts, cut{a, b, r.s.Time() + 500_000 + core.Tick(r.rng.Below(uint64(8*Interval)))})
			}
		case 3:
			id := uint32(firstStore + r.rng.Below(uint64(len(devicesOn))))
			r.crash(id, 100_000+core.Tick(r.rng.Below(uint64(12*Interval))), end)
		case 4:
			if l := r.leader(); l >= 0 && down == 0 {
				stop := clock.Stop(1 + r.rng.Below(uint64(clock.HeldMigration)))
				d, lost := chunkstore.NodeDownAfter+core.Tick(r.rng.Below(uint64(3*chunkstore.NodeDownAfter))), r.rng.Below(2) == 0
				ids := []int{l}
				if r.rng.Below(2) == 0 {
					ids = []int{0, 1, 2}
				} else if stop == clock.PauseFrozen {
					// A leader stopped in place on kvm-clock alone, its grantors' heartbeats lost or cut
					// off, keeps its lease past its successor's: an open question (roadmap), which the
					// raftshard and chunkstore runs leave out too. Remapped, not redrawn, to keep every
					// other seed's draws.
					stop = clock.PauseCounted
				}
				for _, i := range ids {
					r.s.Pause(uint32(i)+firstVoter, stop, d, lost)
				}
			}
		}
	}
}

// crash crashes node id, if up, to restart it after d but by end.
func (r *nodesRun) crash(id uint32, d, end core.Tick) {
	if !r.s.Node(id).Up() || r.s.Time() >= end {
		return
	}
	if id < firstStore {
		if v := r.vs[id-firstVoter]; v.h != nil {
			v.h.Close()
			v.h = nil
		}
	}
	d = min(d, end-r.s.Time())
	r.s.CrashFor(id, d)
	if id < firstStore && r.voterWipes != nil && r.voterWipes.Chance(1, 4) {
		r.s.Node(id).Disk(0).Wipe()
		r.vs[id-firstVoter].wiped = true
	}
	if id >= firstStore && r.wipes != nil && r.wipes.Chance(1, 4) {
		k := r.wipes.Below(uint64(devicesOn[id-firstStore]))
		r.s.Node(id).Disk(int(k)).Wipe()
		if d := r.ns[id-firstStore].dms[k].dl.D; d != nil && d.log != 0 {
			r.wiped = append(r.wiped, chunkstore.RecordedDisk{Node: id, Device: d.cfg.Device, Log: d.log})
		}
		if r.wipeOne {
			r.wipes = nil
		}
	}
}

// rejoined is the first wiped disk whose device is not up at the leader under another log and
// disk ID than before its wipe, as a reformatted drive joins as a new disk, or whose old disk ID is
// up again, or the first wiped voter its peers did not fence.
func (r *nodesRun) rejoined() error {
	for i, v := range r.vs {
		if !v.wiped {
			continue
		}
		if v.ask == nil {
			return fmt.Errorf("voter %d started on its wiped disk", i+firstVoter)
		}
		if _, err := v.ask.Done(); !errors.Is(err, meta.ErrVoterFenced) {
			return fmt.Errorf("voter %d on its wiped disk is not fenced: %v, waiting on %v", i+firstVoter, err, v.ask.Waiting(nil))
		}
	}
	l := r.leader()
	if l < 0 {
		return errors.New("no voter leads")
	}
	ds := r.vs[l].h.Control().Disks()
	for _, w := range r.wiped {
		was := slices.IndexFunc(ds, func(d meta.DiskEntry) bool { return d.Log == w.Log })
		if !slices.ContainsFunc(ds, func(d meta.DiskEntry) bool {
			return d.Node == w.Node && d.Device == w.Device && d.Up && d.Log != w.Log && (was < 0 || d.ID != ds[was].ID)
		}) {
			return fmt.Errorf("device %#x wiped from log %#x is not up under a new log and disk ID: %+v", w.Device, w.Log, ds)
		}
		if was >= 0 && ds[was].Up {
			return fmt.Errorf("disk %d, device %#x's log %#x before its wipe, is up again: %+v", ds[was].ID, w.Device, w.Log, ds)
		}
	}
	return nil
}

// drawWipes has one seed in 3 wipe a storage disk at some of its node's crashes, and one in 4 a
// voter's disk at one of its crashes, from sources of their own, so the seeds that draw none run as
// before.
func (r *nodesRun) drawWipes(seed uint64) {
	r.drawStoreWipes(seed)
	if core.NewRand(seed^0xd1e2).Chance(1, 4) {
		r.voterWipes = core.NewRand(seed ^ 0xd1e3)
	}
}

// drawStoreWipes is drawWipes' storage disks alone.
func (r *nodesRun) drawStoreWipes(seed uint64) {
	if core.NewRand(seed^0xd1e0).Chance(1, 3) {
		r.wipes = core.NewRand(seed ^ 0xd1e1)
	}
}

// heal heals every link and waits for the nodes to come back and the run to settle, then restarts
// a storage node within node_down_after, one whose first voter follows if viaFollower and leads if
// not, where there is one, and waits for it to settle again. Through a follower the node moves to
// the leader and its table fetch overtakes its heartbeat, so the table reaches it before the
// membership that starts its devices; through the leader the membership comes first.
func (r *nodesRun) heal(viaFollower bool) error {
	for i := range r.cuts {
		r.cuts[i].healAt = 0
	}
	// A pause outlasts the faults, and a paused leader still holds its Control, so the run would
	// take it for the leader and settle on nodes still talking to it.
	r.until(4*chunkstore.NodeDownAfter, func() bool {
		return !r.s.Node(firstVoter).Paused() && !r.s.Node(firstVoter+1).Paused() && !r.s.Node(firstVoter+2).Paused()
	})
	if err := r.settle(); err != nil {
		return err
	}
	lead := core.NodeID{Node: uint32(r.leader()) + firstVoter}
	var ids []uint32
	for _, sr := range r.ns {
		if (sr.ctls[0] != lead) == viaFollower {
			ids = append(ids, sr.id)
		}
	}
	if len(ids) == 0 {
		for _, sr := range r.ns {
			ids = append(ids, sr.id)
		}
	}
	id := ids[r.rng.Below(uint64(len(ids)))]
	r.s.CrashFor(id, 100_000+core.Tick(r.rng.Below(uint64(chunkstore.NodeDownAfter-2*Interval))))
	return r.settle()
}

// settle waits for the run to settle and checks the replicas three heartbeats on and again past
// node_down_after.
func (r *nodesRun) settle() error {
	from := r.s.Time()
	r.step()
	if !r.until(settleWithin, r.settled) {
		if !r.stopped() {
			r.settleErr = fmt.Errorf("at %d, %s", r.s.Time(), r.unsettled())
		}
		return r.inv.Check()
	}
	r.t.Logf("settling from %d, settled at %d", from, r.s.Time())
	c := r.vs[r.leader()].h.Control()
	r.epoch, r.sessions = c.Table().Epoch, c.SessionTable().Version
	r.until(3*Interval, func() bool { return false })
	r.checkReplicas()
	r.until(chunkstore.NodeDownAfter+2*Interval, func() bool { return false })
	r.checkReplicas()
	return r.inv.Check()
}

// settled reports whether a leader leads under its lease, without which it answers no node's
// session fetch, and every storage node talks to it, each device's replica running.
func (r *nodesRun) settled() bool { return r.unsettled() == "" }

func (r *nodesRun) unsettled() string {
	l := r.leader()
	if l < 0 {
		return "no voter leads"
	}
	if ctx := r.s.Node(uint32(l) + firstVoter).Context(); !r.vs[l].h.Shard().Raft().LeaseRead(&ctx) {
		return fmt.Sprintf("voter %d leads without its lease", l)
	}
	for _, sr := range r.ns {
		if !r.s.Node(sr.id).Up() {
			return fmt.Sprintf("node %d is down", sr.id)
		}
		if sr.nl.N == nil || sr.nl.N.Ctl() != (core.NodeID{Node: uint32(l) + firstVoter}) {
			return fmt.Sprintf("node %d talks to %+v, not voter %d", sr.id, sr.nl.N.Ctl(), l)
		}
		for _, dm := range sr.dms {
			dl := &dm.dl
			if dl.D == nil || dl.D.Replica() == nil {
				return fmt.Sprintf("device %#x runs no replica", dl.Cfg.Device)
			}
		}
	}
	return ""
}

// usage checks each running store's usage table against its index.
func (r *nodesRun) usage() error {
	if r.usageErr != nil {
		return r.usageErr
	}
	for _, sr := range r.ns {
		if !r.s.Node(sr.id).Up() {
			continue
		}
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Store() != nil {
				if err := d.Store().CheckUsage(); err != nil {
					return fmt.Errorf("device %#x: %w", dm.dl.Cfg.Device, err)
				}
			}
		}
	}
	return nil
}

// restored is the first MetaStore replica on an up node that its replay stopped on a round that
// leaves a gap in its log, or that ends below its commit index.
func (r *nodesRun) restored() error {
	for _, sr := range r.ns {
		if !r.s.Node(sr.id).Up() {
			continue
		}
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil {
				for _, a := range d.metas {
					if a != nil && errors.Is(a.Err(), raftshard.ErrBadRound) {
						return fmt.Errorf("device %#x, replica %d of owner %d: %w", dm.dl.Cfg.Device, a.ReplicaID(), a.Owner(), a.Err())
					}
				}
			}
		}
	}
	return nil
}

// checkReplicas records the first running replica on an up node that reports to a voter other
// than its node's, holds an epoch or session version older than those committed when the run
// settled, or whose disk is not up at the leader, unless the leader holds it down by design (heldDown).
func (r *nodesRun) checkReplicas() {
	l := r.leader()
	if l < 0 {
		if r.settleErr == nil {
			r.settleErr = fmt.Errorf("at %d no voter leads", r.s.Time())
		}
		return
	}
	disks, det := r.vs[l].h.Control().Disks(), r.vs[l].h.Control().Detector()
	now := r.s.Time()
	for _, sr := range r.ns {
		if !r.s.Node(sr.id).Up() {
			continue
		}
		for _, dm := range sr.dms {
			dl := &dm.dl
			d := dl.D
			if d == nil || d.Replica() == nil {
				continue
			}
			if d.auth != sr.nl.N.Ctl() && r.authErr == nil {
				r.authErr = fmt.Errorf("at %d device %#x reports to %+v, its node to %+v", now, dl.Cfg.Device, d.auth, sr.nl.N.Ctl())
			}
			e, v := d.Replica().Table().Epoch, d.Store().Sessions().Version
			if (e < r.epoch || v < r.sessions) && r.currentErr == nil {
				r.currentErr = fmt.Errorf("at %d device %#x holds epoch %d and session version %d, below the %d and %d committed", now, dl.Cfg.Device, e, v, r.epoch, r.sessions)
			}
			i := slices.IndexFunc(disks, func(de meta.DiskEntry) bool { return de.Log == d.log })
			if (i < 0 || !disks[i].Up && !heldDown(det, disks[i].ID)) && r.upErr == nil {
				r.upErr = fmt.Errorf("at %d device %#x's disk, log %#x, whose replica runs, is down at voter %d: %+v", now, dl.Cfg.Device, d.log, l, disks)
			}
		}
	}
}

// heldDown reports whether det holds disk id down past the run's checks by design: flap damping for flap_window, or its flickers until an operator takes it back.
func heldDown(det *chunkstore.Detector, id uint32) bool {
	st, down := det.Down(id)
	return down && (st.Damped || st.Out)
}

// runNodes runs the nodes run at seed with plants p.
func runNodes(t *testing.T, seed uint64, p loopPlants) error {
	r := newNodesRun(t, seed, p)
	err := r.run()
	t.Logf("seed %d: %d steps, %d s simulated", seed, r.s.Steps(), r.s.Time()/1_000_000)
	return err
}

func TestNodesKeepTheirReplicasCurrentAcrossFailoversAndRestarts(t *testing.T) {
	wiped, voters, behinds := 0, 0, 0
	seeds.Run(t, 0, 4, func(seed uint64) {
		r := newNodesRun(t, seed, loopPlants{})
		r.drawWipes(seed)
		r.drawBehind(seed)
		err := r.run()
		if err == nil {
			err = r.rejoined()
		}
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		wiped, behinds = wiped+len(r.wiped), behinds+r.behinds
		for _, v := range r.vs {
			if v.wiped {
				voters++
				t.Logf("seed %d: voter %d wiped, fenced", seed, v.id)
			}
		}
	})
	t.Logf("%d storage disks and %d voter disks wiped, %d nodes restarted beside a leader left behind", wiped, voters, behinds)
}

// Seed 8679 of TestNodesKeepTheirReplicasCurrentAcrossFailoversAndRestarts: the last heal's restart of node 6 keeps
// disk 4 silent past node_down_after, from its last heartbeat a second before the crash to its loop's first after the
// restart, a fifth mark within flap_window. Flap damping holds it down while its replica runs: its PGs fall below
// min_live, but placement can refill them on node 4.
func TestNodesRunSeed8679ADampedDiskStaysDown(t *testing.T) {
	if err := runNodes(t, 8679, loopPlants{}); err != nil {
		t.Fatal(err)
	}
}

func TestPlantedNodeGlueBugsFailTheNodesRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, p := range []struct {
		name  string
		seed  uint64
		n     int
		plant loopPlants
		inv   string
	}{
		{"a table handed before the start dropped", 0, seeds.For(60, 60), loopPlants{dropPreStartTable: true}, invStart},
		{"the first voter kept past a move", 0, seeds.For(60, 60), loopPlants{keepFirstVoter: true}, invAuthority},
	} {
		if !seeds.Catch(t, &budget, p.seed, p.n, func(seed uint64) (bool, error) { return breaks(runNodes(t, seed, p.plant), p.inv) }) {
			t.Errorf("%s: the scan from seed %d broke no %q", p.name, p.seed, p.inv)
		}
	}
}

// plantBudget is the seeds one test's plant scans may run past their first, at 1 to 2 s a seed on a
// hosted runner.
const plantBudget = 400

// breaks reports whether err, a run's, is a failure of invariant inv, and err.
func breaks(err error, inv string) (bool, error) {
	return err != nil && strings.Contains(err.Error(), inv), err
}

// A leader stopped with its connections open, every storage node whose first voter follows
// restarted meanwhile: a follower that has not yet heard of the stop names the stopped leader, and the
// node waits there MoveAfter; its successor must not mark that node's disks down for the
// silence, nor any other node's (issue #38).
func TestNodesRunAStoppedLeadersSuccessorMarksNoLiveDiskDown(t *testing.T) {
	seeds.Run(t, 0, 4, func(seed uint64) {
		r := newNodesRun(t, seed, loopPlants{})
		if err := r.setup(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		l := r.leader()
		var logs []uint64
		for _, sr := range r.ns {
			for _, dm := range sr.dms {
				logs = append(logs, dm.dl.D.log)
			}
		}
		r.s.Pause(uint32(l)+firstVoter, clock.PauseCounted, 9*Interval, false)
		for _, sr := range r.ns {
			if sr.ctls[0] != (core.NodeID{Node: uint32(l) + firstVoter}) {
				r.s.CrashFor(sr.id, 300_000)
			}
		}
		for end := r.s.Time() + 30*Interval; r.s.Time() < end; {
			r.step()
			for i, v := range r.vs {
				if i == l || v.h == nil || v.h.Control() == nil {
					continue
				}
				for _, d := range v.h.Control().Disks() {
					if !d.Up && slices.Contains(logs, d.Log) {
						t.Fatalf("seed %d: at %d voter %d marks disk %d, log %#x, down", seed, r.s.Time(), i+firstVoter, d.ID, d.Log)
					}
				}
			}
		}
		if !r.until(settleWithin, r.settled) {
			t.Fatalf("seed %d: never settled after the faults: %s", seed, r.unsettled())
		}
	})
}

// A settled cluster's pool buffers hold steady while it idles, with every disk leading enough PGs
// that a replica's heartbeat goes in a pool buffer: one a send kept was a buffer a second, which
// filled a storage loop's pool in hours and left it no room for a client's write (#124).
func TestASettledClusterHoldsItsPoolBuffersSteady(t *testing.T) {
	r := newNodesRun(t, 0, loopPlants{})
	r.pgs = 64
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	if !r.until(settleWithin, r.settled) {
		t.Fatalf("never settled: %s", r.unsettled())
	}
	most := func() []int {
		m := make([]int, firstStore+len(devicesOn))
		for range 10 {
			r.until(Interval, func() bool { return false })
			for i := range m {
				m[i] = max(m[i], r.s.Node(uint32(i)).Pool().Live())
			}
		}
		return m
	}
	before := most()
	r.until(60*Interval, func() bool { return false })
	for i, n := range most() {
		if n > before[i] {
			t.Fatalf("node %d's pool held at most %d buffers over 10 s, and %d over 10 s a minute later", i, before[i], n)
		}
	}
}
