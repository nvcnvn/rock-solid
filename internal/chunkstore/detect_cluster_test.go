package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invMarkedFaulty = "the detector marks down only a disk whose node was cut off, whose I/O stalled or slowed, or whose log failed"

const invStopNotStall = "a disk is never marked stalled for a stop of its own process or for running slow"

// dcluster is a replica cluster whose stand-in authority runs the detector on a simulated node of its own: the replicas heartbeat it and report the members that keep them waiting over the simulated network, it probes their loops, and the authority publishes a table computed with Next whenever its marks change or a replica asks for an interval or reports an activation.
// On the real control plane det is nil: its own detector marks the disks, and the run reads its marks
// in the committed record, changes counting each mark that record changed.
type dcluster struct {
	*rcluster
	a       *authority
	det     *Detector
	changes uint64
	up      map[uint32]bool
	// faulty is the disks the run made fail; downAt when each disk was first marked down.
	faulty map[uint32]bool
	downAt map[uint32]core.Tick
	// cut is the nodes cut off from the authority, which get no tables.
	cut map[int]bool
	// unstalled is the disks whose node the run stopped, with no fault of their disk, or that it slowed.
	unstalled map[uint32]bool
	// late is the nodes whose disk loop was busy when the newest table came: they take it once their pass ends.
	late map[int]bool
}

func newDCluster(t *testing.T, seed uint64, set sim.Settings) *dcluster {
	return newDClusterOn(t, seed, set, false)
}

// newDClusterOn is newDCluster, on the real control plane if real.
func newDClusterOn(t *testing.T, seed uint64, set sim.Settings, real bool) *dcluster {
	return newDClusterOnDisks(t, seed, set, real, nil)
}

// newDClusterOnDisks is newDClusterOn with each store's settings edited by edit, if set, and the
// nodes' disks cut as geos, if given.
func newDClusterOnDisks(t *testing.T, seed uint64, set sim.Settings, real bool, edit func(*Config), geos ...disklog.Geometry) *dcluster {
	return newDClusterOf(t, 4, seed, set, real, edit, geos...)
}

// newDClusterOf is newDClusterOnDisks with a pool of pgs PGs.
func newDClusterOf(t *testing.T, pgs, seed uint64, set sim.Settings, real bool, edit func(*Config), geos ...disklog.Geometry) *dcluster {
	s := sim.New(seed, set)
	a := &authority{pool: Pool{Replicas: 3, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: uint32(pgs)},
		down: map[uint32]core.Tick{}, opened: map[uint32][]OpenedLog{}}
	var tbl Table
	if real {
		tbl = realControl(t, a, 3)
	} else {
		for n := range 3 {
			if _, err := a.rec.Report(uint32(n), 0, 0x5eed+uint64(n), ""); err != nil {
				t.Fatal(err)
			}
		}
		var empty Table
		tbl, _, _ = Next(&empty, &Inputs{Pools: a.pools(), plant: placementPlants{pickOrder: true}})
	}
	if len(geos) == 0 {
		geo, err := disklog.GeometryFor(diskBytes)
		if err != nil {
			t.Fatal(err)
		}
		geos = []disklog.Geometry{geo}
	}
	c := newRClusterOnDisks(t, tbl, s, edit, geos...)
	d := &dcluster{rcluster: c, a: a, faulty: map[uint32]bool{}, downAt: map[uint32]core.Tick{}, up: map[uint32]bool{}, unstalled: map[uint32]bool{}, late: map[int]bool{}}
	if real {
		a.attach(c)
	} else {
		d.det = c.detect(a)
		c.unrecorded = true
	}
	c.inv.Register(invMarkedFaulty, func() error {
		for _, r := range a.rec.Disks() {
			if m, since := d.mark(r.ID); m == MarkDown && !d.faulty[r.ID] {
				return fmt.Errorf("disk %d marked down at %d", r.ID, since)
			}
		}
		return nil
	})
	c.inv.Register(invStopNotStall, func() error {
		if d.det == nil {
			return nil
		}
		now := d.s.Node(uint32(len(d.reps) + 1)).Context().Now
		for id := range d.unstalled {
			if w := d.det.watch(id); w != nil && w.stalledSeen && now-w.stalledAt <= FlapWindow {
				return fmt.Errorf("disk %d marked stalled", id)
			}
		}
		return nil
	})
	return d
}

// detect starts a detector on a node of its own as a's marks, which every replica heartbeats from each start.
func (c *rcluster) detect(a *authority) *Detector {
	var det *Detector
	node := c.s.AddNode(sim.DefaultClock, nil, func(n *sim.Node) {
		c.auth = n.Start(sim.MachineFunc(func(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
			return det.OnEvent(ctx, ev, out)
		}), nil)
	})
	det = NewDetector(&a.rec, node.Context().Now, new(uint64))
	a.det = det
	det.View(&c.table, a.pools())
	c.reporting = true
	for k := range c.reps {
		c.call(k, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetAuthority(ctx, c.auth, out) })
	}
	return det
}

// tend publishes a table when the detector's marks changed or a replica asked or activated, noting when each disk was first marked down.
func (d *dcluster) tend() {
	c := d.rcluster
	if d.det == nil {
		d.tendReal()
		return
	}
	for n := range c.reps {
		if node := c.s.Node(uint32(n)); d.late[n] && (!node.Up() || !node.Busy(c.loops[n].Loop)) {
			delete(d.late, n)
			if !node.Up() {
				continue
			}
			c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, c.table, out) })
		}
	}
	if d.det.Changes() == d.changes && len(c.asks) == d.a.seen && len(c.activations) == d.a.acts && len(d.a.edits)+len(d.a.giveUps) == 0 {
		return
	}
	d.changes = d.det.Changes()
	for _, r := range d.a.rec.Disks() {
		if m, _ := d.det.Mark(r.ID); m == MarkDown && d.downAt[r.ID] == 0 {
			d.downAt[r.ID] = c.s.Time()
		}
	}
	next, _, _ := Next(&c.table, d.a.inputs(c))
	if len(MakeDelta(&c.table, &next).Entries) > 0 {
		c.noteTable(&next)
		c.table = next
		for n := range c.reps {
			if !c.s.Node(uint32(n)).Up() || d.cut[n] {
				continue
			}
			if d.late[n] = c.s.Node(uint32(n)).Busy(c.loops[n].Loop); !d.late[n] {
				c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, next, out) })
			}
		}
	}
	d.det.View(&c.table, d.a.pools())
}

// tendReal hands the nodes not cut off the real control plane's newest table, once it commits one or
// a replica asked or activated, and notes each mark its record changed.
func (d *dcluster) tendReal() {
	c, a := d.rcluster, d.a
	if a.due() || len(c.asks) > a.seen || len(c.activations) > a.acts || len(a.edits) > 0 {
		if next := a.next(c); len(MakeDelta(&c.table, &next).Entries) > 0 {
			c.table = next
			for n := range c.reps {
				if c.s.Node(uint32(n)).Up() && !d.cut[n] {
					c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, next, out) })
				}
			}
		}
	}
	for _, r := range a.rec.Disks() {
		if up, ok := d.up[r.ID]; ok && up != r.Up {
			d.changes++
		}
		d.up[r.ID] = r.Up
		if !r.Up && d.downAt[r.ID] == 0 {
			d.downAt[r.ID] = c.s.Time()
		}
	}
}

// mark is disk id's mark and since when it is down: the detector's, or the real control plane's
// committed record's.
func (d *dcluster) mark(id uint32) (Mark, core.Tick) {
	if d.det != nil {
		return d.det.Mark(id)
	}
	if r := d.a.rec.Disks()[id-1]; !r.Up {
		return MarkDown, r.DownSince
	}
	return MarkUp, 0
}

// marks is the count of marks changed: the detector's, or the real control plane's record's.
func (d *dcluster) marks() uint64 {
	if d.det != nil {
		return d.det.Changes()
	}
	return d.changes
}

// run steps the cluster for dur of simulated time, tending the table.
func (d *dcluster) run(dur core.Tick) {
	end := d.s.Time() + dur
	for d.s.Time() < end {
		d.tend()
		if next := d.s.Next(); next == 0 || next > end {
			d.s.Advance(end)
			return
		}
		d.step()
	}
}

// dclient writes a block at a time to the chunks of every PG, with up to pipe writes unanswered, abandoning one after abandonAfter.
type dclient struct {
	c    *rcluster
	rng  *core.Rand
	pipe int
	at   map[core.RequestID]core.Tick
	ok   int
}

func (dc *dclient) Ready() bool {
	out := 0
	for id, at := range dc.at {
		if rp, done := dc.c.cl.replies[id]; done {
			if rp.Status == StatusOK {
				dc.ok++
			}
			delete(dc.at, id)
		} else if dc.c.s.Time()-at < abandonAfter {
			out++
		}
	}
	return out < dc.pipe
}

func (dc *dclient) Next(ctx *core.Context, acts []core.Action) []core.Action {
	c := dc.c
	pg := core.PGID{Pool: testPool, Index: uint32(dc.rng.Below(4))}
	ch := chunkIn(pg, 4, uint32(dc.rng.Below(4)))
	_, e := c.table.entry(pg)
	lead, ok := e.primary()
	if !ok {
		return acts
	}
	c.nextID++
	id := c.nextID
	dc.at[id] = c.s.Time()
	u := Update{Kind: KindWrite, ID: id, Oldest: sendOnceOldest(id), PG: c.pgFields(pg), Session: 1, Incarnation: 1, Chunk: ch, Off: uint32(dc.rng.Below(8)) * core.BlockSize, Len: core.BlockSize}
	a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.node(lead))}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendUpdate(nil, &u)))
	buf, err := ctx.Pool.AllocZeroed(core.BlockSize)
	if err != nil {
		panic(err)
	}
	ctx.Pool.Bytes(buf)[0] = byte(id)
	a.Msg.Buf = buf
	c.cl.sent[id] = buf
	return append(acts, a)
}

type diskFault uint8

const (
	faultCut diskFault = iota
	faultHang
	faultLog
)

func (f diskFault) String() string {
	return [...]string{"node cut off", "hang", "failed log"}[f]
}

// noisy is the settings of a run with slewed and drifting clocks and jittered delivery.
func noisy() sim.Settings {
	set := sim.DefaultSettings()
	set.ClockNum, set.ClockDen, set.NetJitter = 1, 200, 20_000
	return set
}

// runDetection loads every PG with writes, then fails disk with fault and runs on: the detector marks it down within the fault's bound, and only once, marks no other disk, and the PGs take writes again. With noise the bound is a quarter earlier and 1000/739 later: the detector counts on the leader's CLOCK_BOOTTIME alone, whose raw clock may run 4.5% slow (drift and a step) and its time daemon slew it 22.6% slower, 0.739 of real time. With noise, clocks slew and drift, delivery is jittered, and the detector's own node stops for up to 4.5 s, counted by its clocks, before the fault.
func runDetection(t *testing.T, seed uint64, fault diskFault, disk uint32, noise, real bool) {
	set := sim.DefaultSettings()
	if noise {
		set = noisy()
	}
	d := newDClusterOn(t, seed, set, real)
	cl := &dclient{c: d.rcluster, rng: core.NewRand(seed ^ 0xdec), pipe: 6, at: map[core.RequestID]core.Tick{}}
	d.s.Node(d.client.Node).AddActor(d.client, cl)
	if noise {
		rng := core.NewRand(seed ^ 0x9a05e)
		d.run(sec + core.Tick(rng.Below(uint64(sec))))
		stop := core.Tick(rng.Below(4_500_000))
		d.s.Pause(uint32(len(d.reps)+1), clock.PauseCounted, stop, false)
		d.run(stop)
	}
	d.run(3 * sec)
	if cl.ok == 0 || d.det != nil && !slices.ContainsFunc(d.det.disks, func(w watched) bool { return w.lat > 0 }) || d.det == nil && d.a.latencies == 0 {
		t.Fatalf("seed %d: before the fault, %d writes completed and no primary reported a member's latency", seed, cl.ok)
	}
	n := uint32(d.node(disk))
	d.faulty[disk] = true
	from := d.s.Time()
	var earliest, latest core.Tick
	switch fault {
	case faultCut:
		for k := range uint32(5) {
			if k != n {
				d.s.Partition(n, k, false)
			}
		}
		earliest, latest = MemberTimeoutAfter, NodeDownAfter+100_000
	case faultHang:
		d.s.Node(n).Disk(0).Hang(true)
		earliest, latest = MemberTimeoutAfter, 2*MemberTimeoutAfter+500_000
	case faultLog:
		d.s.Node(n).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
		earliest, latest = 0, RetryAfter+500_000
	}
	if noise {
		earliest, latest = earliest*3/4, latest*1000/739
	}
	d.run(latest + sec)
	at := d.downAt[disk]
	if at == 0 || at-from < earliest || at-from > latest {
		t.Fatalf("seed %d: %v of disk %d at %d: marked down at %d, want within [%d, %d] of the fault", seed, fault, disk, from, at, earliest, latest)
	}
	if d.marks() != 1 {
		t.Fatalf("seed %d: %d marks changed, want the one of disk %d", seed, d.marks(), disk)
	}
	before := cl.ok
	d.run(5 * sec)
	if cl.ok == before {
		t.Fatalf("seed %d: no write completed after disk %d was marked down", seed, disk)
	}
	if err := d.serves(d.tend, nil); err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
}

// Each seed fails one disk of a loaded rep3 cluster: its node is cut off from every other, its I/O hangs or its log fails, on a clean network and clocks or, every other nine seeds, on noisy ones with a stop of the detector's node. The detector marks it down within the bound of its fault and no other disk, and the PGs take writes again. Fail-slow is judged on the latencies primaries report (TestAFailSlowDiskIsMarkedDown): the simulator advances its one clock to each completion it takes, so a slow disk delays the other disks' completions in flight as much as its own.
func TestTheDetectorMarksAFailedDiskDown(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 9, func(seed uint64) {
		runDetection(t, seed, diskFault(seed%3), uint32(1+seed/3%3), seed/9%2 == 1, true)
	})
}

// Seed 25065 cut off disk 1's node while the leader's clocks ran at 0.961 raw slewed 22.1% slower, 0.749 of real time: node_down_after's 5 s took 6.59 s.
func TestTheDetectorMarksDownOnASlowLeaderClock(t *testing.T) {
	runDetection(t, 25065, faultCut, 1, true, true)
}

// A primary waiting on a member whose disk hangs reports it and the member's loop answers the probe from memory; the member is marked down within 2 s of the write, by the probe or, when the hung write was not yet member_timeout old as the probe arrived, by the member's next heartbeat.
func TestAHungMemberIsMarkedDownOnItsPrimarysReport(t *testing.T) {
	t.Parallel()
	d := newDCluster(t, 3, sim.DefaultSettings())
	d.run(3 * sec)
	_, e := d.table.entry(pg0)
	member := e.Members[1].Disk
	d.faulty[member] = true
	d.s.Node(uint32(d.node(member))).Disk(0).Hang(true)
	from := d.s.Time()
	id := d.write(pg0, chunkIn(pg0, 4, 0), 0, fill(core.BlockSize, 7))
	var probed bool
	d.onPass = func(n int, acts []core.Action) {
		for _, a := range acts {
			if k, _ := Peek(a.Msg.Inline()); a.Kind == core.ActNetSend && k == KindProbeReply && n == d.node(member) {
				probed = true
			}
		}
	}
	d.run(2*MemberTimeoutAfter + 500_000)
	if !probed || d.downAt[member] == 0 || d.downAt[member]-from > 2*MemberTimeoutAfter+100_000 {
		t.Fatalf("hung member %d: probed %v, marked down %d after the write", member, probed, d.downAt[member]-from)
	}
	if w := d.det.watch(member); w == nil || !w.stalledSeen {
		t.Fatalf("hung member %d marked down but not as stalled", member)
	}
	d.run(sec)
	if _, ok := d.cl.replies[id]; !ok {
		t.Fatal("the write waiting on the hung member got no reply")
	}
	if d.reps[d.primary(pg0)].disk(member).lat.N > 0 {
		t.Fatal("a member that never acknowledged has a latency")
	}
}

// Once warm, a replicated write allocates nothing in any replica's events with reporting on: the acknowledgment latencies, the waits watched and the heartbeats included.
func TestReportingAllocatesNothingPerWrite(t *testing.T) {
	d := newDCluster(t, 5, sim.DefaultSettings())
	ch := chunkIn(pg0, 4, 0)
	write := func(i int) {
		w := d.write(pg0, ch, uint32(i%8)*core.BlockSize, fill(core.BlockSize, byte(i)))
		d.until(w)
		if d.reply(w).Status != StatusOK {
			t.Fatal(d.reply(w))
		}
	}
	for i := range 200 {
		write(i)
	}
	d.run(12 * sec)
	for i := range 200 {
		write(i)
	}
	if n := d.mallocsIn(func() {}, func() {
		for i := range 100 {
			write(i)
		}
		d.run(3 * sec)
	}); n != 0 {
		t.Fatalf("%d heap allocations over 100 writes' events and 3 heartbeats", n)
	}
}

// A node cut off for 2.5 s while writes wait on it is marked down when its probe goes unanswered, as silent, and rejoins at its first heartbeat after the cut heals.
func TestADiskCutOffBrieflyRejoinsAfterTheHeal(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 6, func(seed uint64) {
		d := newDCluster(t, seed, sim.DefaultSettings())
		cl := &dclient{c: d.rcluster, rng: core.NewRand(seed ^ 0xdec), pipe: 6, at: map[core.RequestID]core.Tick{}}
		d.s.Node(d.client.Node).AddActor(d.client, cl)
		d.run(3 * sec)
		disk := uint32(1 + seed%3)
		n := uint32(d.node(disk))
		d.faulty[disk] = true
		for k := range uint32(5) {
			if k != n {
				d.s.Partition(n, k, false)
			}
		}
		d.run(2_500_000)
		for k := range uint32(5) {
			if k != n {
				d.s.Heal(n, k)
			}
		}
		d.run(2 * sec)
		if m, since := d.det.Mark(disk); m == MarkDown {
			t.Fatalf("seed %d: disk %d cut off 2.5 s, still down 2 s after the heal, since %d", seed, disk, since)
		}
		if err := d.serves(d.tend, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// A storage node stopped past member_timeout, as SIGSTOP stops it, while writes wait on its disk,
// is marked down as silent at most: its disk is never marked stalled, and it rejoins at its first
// heartbeat after the stop. A disk that stalls while its node runs is still marked
// (TestAHungMemberIsMarkedDownOnItsPrimarysReport).
func TestAStoppedNodesDiskIsNotMarkedStalled(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 6, func(seed uint64) {
		d := newDCluster(t, seed, sim.DefaultSettings())
		cl := &dclient{c: d.rcluster, rng: core.NewRand(seed ^ 0xdec), pipe: 6, at: map[core.RequestID]core.Tick{}}
		d.s.Node(d.client.Node).AddActor(d.client, cl)
		d.run(3 * sec)
		disk := uint32(1 + seed%3)
		d.faulty[disk], d.unstalled[disk] = true, true
		stop := MemberTimeoutAfter + core.Tick(core.NewRand(seed^0x5709).Below(4_000_000))
		d.s.Pause(uint32(d.node(disk)), clock.PauseCounted, stop, false)
		d.run(stop + 3*sec)
		if m, since := d.det.Mark(disk); m == MarkDown {
			t.Fatalf("seed %d: disk %d stopped %d µs, still down 3 s after, since %d", seed, disk, stop, since)
		}
		if err := d.serves(d.tend, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// A disk slowed a hundredfold, never failing, while writes wait on it, is never marked stalled:
// its oldest I/O and its primaries' waits stay under member_timeout. Fail-slow is judged on the
// latencies primaries report (TestAFailSlowDiskIsMarkedDown).
func TestASlowDiskIsNotMarkedStalled(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 6, func(seed uint64) {
		d := newDCluster(t, seed, sim.DefaultSettings())
		cl := &dclient{c: d.rcluster, rng: core.NewRand(seed ^ 0xdec), pipe: 6, at: map[core.RequestID]core.Tick{}}
		d.s.Node(d.client.Node).AddActor(d.client, cl)
		d.run(3 * sec)
		disk := uint32(1 + seed%3)
		d.faulty[disk], d.unstalled[disk] = true, true
		d.s.Node(uint32(d.node(disk))).Disk(0).SetSlow(100)
		ok := cl.ok
		d.run(4 * MemberTimeoutAfter)
		if cl.ok == ok {
			t.Fatalf("seed %d: no write completed while disk %d ran slow", seed, disk)
		}
		if err := d.serves(d.tend, nil); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// A primary cut off from one member, which still answers the detector's probes, reports it once per member_timeout for as long as its write waits, not once.
func TestAPrimaryReportsAWaitEveryMemberTimeout(t *testing.T) {
	t.Parallel()
	d := newDCluster(t, 3, sim.DefaultSettings())
	d.run(3 * sec)
	_, e := d.table.entry(pg0)
	p, m := uint32(d.node(e.Members[0].Disk)), uint32(d.node(e.Members[1].Disk))
	reports := 0
	d.onPass = func(n int, acts []core.Action) {
		for _, a := range acts {
			if k, _ := Peek(a.Msg.Inline()); a.Kind == core.ActNetSend && k == KindMemberTimeout && uint32(n) == p {
				reports++
			}
		}
	}
	d.s.Partition(p, m, false)
	d.write(pg0, chunkIn(pg0, 4, 0), 0, fill(core.BlockSize, 7))
	d.run(3*MemberTimeoutAfter + 500_000)
	if reports != 3 {
		t.Fatalf("%d member_timeout reports over 3.5 s of waiting", reports)
	}
	if n, at, held, waits := d.reps[d.primary(pg0)].Writes(pg0, nil); n != 1 || at == 0 || held || !slices.Equal(waits, []uint32{e.Members[1].Disk}) {
		t.Fatalf("the primary's writes: %d, the oldest taken at %d waiting on %v; want 1 waiting on disk %d", n, at, waits, e.Members[1].Disk)
	}
}

// A version sent again after its member's connection broke gives no acknowledgment latency: the wait for the reconnect is not the disk's.
func TestAResentVersionGivesNoLatency(t *testing.T) {
	t.Parallel()
	d := newDCluster(t, 3, sim.DefaultSettings())
	d.run(3 * sec)
	_, e := d.table.entry(pg0)
	member := e.Members[1].Disk
	p, m := uint32(d.node(e.Members[0].Disk)), uint32(d.node(member))
	d.s.Partition(p, m, false)
	id := d.write(pg0, chunkIn(pg0, 4, 0), 0, fill(core.BlockSize, 7))
	d.run(500_000)
	d.s.Heal(p, m)
	d.run(2 * sec)
	if d.reply(id).Status != StatusOK {
		t.Fatal(d.reply(id))
	}
	if w := d.det.disks[member-1]; w.latAt != 0 {
		t.Fatalf("disk %d reported a latency of %d at %d", member, w.lat, w.latAt)
	}
}

// P22: rep3 with min_live 2 loses two members, cut off, while writes are in flight: no write is
// acknowledged on the one copy left, every write sent then is refused, the last once a member
// returns, and the writes after are acknowledged on two copies at least.
func TestWritesWaitForMinLiveAfterTwoMembersGoDown(t *testing.T) {
	t.Parallel()
	d := newDCluster(t, 1, sim.DefaultSettings())
	d.run(3 * sec)
	_, e := d.table.entry(pg0)
	m1, m2 := uint32(d.node(e.Members[1].Disk)), uint32(d.node(e.Members[2].Disk))
	d.faulty[e.Members[1].Disk], d.faulty[e.Members[2].Disk] = true, true
	for _, n := range []uint32{m1, m2} {
		for k := range uint32(5) {
			if k != n {
				d.s.Partition(n, k, false)
			}
		}
	}
	ch := chunkIn(pg0, 4, 0)
	var ids []core.RequestID
	for i := range 4 {
		ids = append(ids, d.write(pg0, ch, uint32(i)*core.BlockSize, fill(core.BlockSize, byte(i+1))))
	}
	d.run(NodeDownAfter + 2*sec)
	if _, e := d.table.entry(pg0); e.live() >= 2 {
		t.Fatalf("both cut-off members not marked down: %+v", e.Members)
	}
	ids = append(ids, d.write(pg0, ch, 0, fill(core.BlockSize, 9)))
	d.run(sec)
	for _, id := range ids {
		if rp, ok := d.cl.replies[id]; ok && rp.Status == StatusOK {
			t.Fatalf("write %d acknowledged as %+v with one member live", id, rp)
		}
	}
	for k := range uint32(5) {
		d.s.Heal(m1, k)
	}
	d.run(5 * sec)
	w := d.write(pg0, ch, 0, fill(core.BlockSize, 10))
	d.run(2 * sec)
	rp, ok := d.cl.replies[w]
	if !ok || rp.Status != StatusOK {
		t.Fatalf("a write once a member returned: %+v", rp)
	}
	for _, id := range ids {
		if rp, ok := d.cl.replies[id]; !ok || rp.Status != StatusRefused {
			t.Fatalf("write %d sent with one member live: answered %v, %+v", id, ok, rp)
		}
	}
	holders := 0
	for n := range d.reps {
		if d.newest(n, ch) >= rp.Version {
			holders++
		}
	}
	if holders < 2 {
		t.Fatalf("%#x acknowledged with %d disks holding it", rp.Version, holders)
	}
}

// The same failover, but the dead disk is the primary of the PG written to, so no primary is left to report it. Its node
// spoke to the new leader until it died, so the disk is marked down node_down_after later, not after the grace. The node dies
// before that leader starts, so no heartbeat of its disk is still on its way there.
func TestAPrimaryDeadAcrossAFailoverHoldsNoWriteForTheGrace(t *testing.T) {
	t.Parallel()
	d := newDCluster(t, 3, sim.DefaultSettings())
	d.run(3 * sec)
	_, e := d.table.entry(pg0)
	primary := e.Members[0].Disk
	d.faulty[primary] = true
	ctx := d.s.Node(d.auth.Node).Context()
	died := lease.Now(&ctx)
	d.s.CrashFor(uint32(d.node(primary)), 60*sec)
	d.run(sec / 10)
	now := d.s.Node(d.auth.Node).Context().Now
	*d.det = *NewDetector(&d.a.rec, now, new(uint64))
	d.det.View(&d.table, d.a.pools())
	d.det.Await(&Grace{Boot: now + 13_500_000})
	d.det.Quiet(primary, died)
	from := d.s.Time()
	d.write(pg0, chunkIn(pg0, 4, 0), 0, fill(core.BlockSize, 7))
	d.run(20 * sec)
	if at := d.downAt[primary]; at == 0 || at-from > NodeDownAfter+sec {
		t.Fatalf("primary %d of a node dead across the failover: marked down %d us after the new leader started (negative: never)", primary, int64(at)-int64(from))
	}
}

// A control-plane failover's grace holds no dead disk with writes waiting on it: a new leader's
// detector, which has heard from no disk yet, takes over as a member's node dies, and the write's
// primary's member_timeout report, looked for once a second, marks the member down a second or two after that, not after the grace.
func TestAMemberDeadAcrossAFailoverIsMarkedDownOnItsPrimarysReport(t *testing.T) {
	t.Parallel()
	d := newDCluster(t, 3, sim.DefaultSettings())
	d.run(3 * sec)
	_, e := d.table.entry(pg0)
	member := e.Members[1].Disk
	d.faulty[member] = true
	d.s.CrashFor(uint32(d.node(member)), 60*sec)
	// A heartbeat still on its way would have the new leader know the disk, and probe it first.
	d.run(sec / 100)
	now := d.s.Node(d.auth.Node).Context().Now
	*d.det = *NewDetector(&d.a.rec, now, new(uint64))
	d.det.View(&d.table, d.a.pools())
	d.det.Await(&Grace{Boot: now + 13*sec})
	d.changes = 0
	from := d.s.Time()
	d.write(pg0, chunkIn(pg0, 4, 0), 0, fill(core.BlockSize, 7))
	d.run(4 * sec)
	if d.downAt[member] == 0 || d.downAt[member]-from > MemberTimeoutAfter+2*sec {
		t.Fatalf("member %d of a node dead across the failover at %d: marked down at %d (0: not)", member, from, d.downAt[member])
	}
}
