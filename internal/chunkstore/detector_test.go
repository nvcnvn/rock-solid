package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const sec = core.Tick(1_000_000)

// dharness feeds a Detector events on simulated time and computes tables from its marks with Next, as the stand-in authority does.
type dharness struct {
	t       *testing.T
	rec     DiskRecord
	d       *Detector
	ctx     core.Context
	pool    Pool
	table   Table
	timerAt core.Tick
	probes  []Probe
}

// newDetector records disks disks, disk i on node i-1, and starts a detector at start over a pool of pool.
func newDetector(t *testing.T, disks int, pool Pool, start core.Tick) *dharness {
	h := &dharness{t: t, pool: pool, ctx: core.Context{Now: start, Raw: start, Pool: sim.NewPool(1<<20, 64)}}
	for n := range disks {
		if _, err := h.rec.Report(uint32(n), 0, logOf(uint32(n+1)), ""); err != nil {
			t.Fatal(err)
		}
	}
	h.d = NewDetector(&h.rec, start, new(uint64))
	var empty Table
	h.table, _, _ = Next(&empty, &Inputs{Now: start, Pools: h.pools()})
	h.d.View(&h.table, h.pools())
	return h
}

func logOf(disk uint32) uint64 { return 0x10 + uint64(disk) }

func (h *dharness) pools() []PoolInputs {
	var disks []Disk
	for _, r := range h.rec.Disks() {
		dk := Disk{ID: r.ID, Node: r.Node, Blocks: tb(1)}
		if h.d != nil {
			dk.Mark, dk.DownSince = h.d.Mark(r.ID)
		}
		disks = append(disks, dk)
	}
	return []PoolInputs{{ID: testPool, Pool: h.pool, Disks: disks}}
}

// publish computes the next table from the detector's marks, as the authority does when they change.
func (h *dharness) publish() Table {
	prev := h.table
	h.table, _, _ = Next(&prev, &Inputs{Now: h.ctx.Now, Pools: h.pools()})
	h.d.View(&h.table, h.pools())
	return prev
}

// at moves time to t, firing DetectTimer on the way.
func (h *dharness) at(t core.Tick) {
	for h.timerAt != 0 && h.timerAt <= t {
		h.ctx.Now, h.timerAt = h.timerAt, 0
		h.feed(&core.Event{Kind: core.EvTimer, Timer: DetectTimer})
	}
	h.ctx.Now = max(h.ctx.Now, t)
}

func (h *dharness) feed(ev *core.Event) {
	for _, a := range h.d.OnEvent(&h.ctx, ev, nil) {
		switch a.Kind {
		case core.ActSetTimer:
			h.timerAt = a.At
		case core.ActNetSend:
			var p Probe
			if err := DecodeProbe(a.Msg.Inline(), 0, &p); err != nil {
				h.t.Fatal(err)
			}
			h.probes = append(h.probes, p)
		}
	}
}

func (h *dharness) send(frame []byte, from uint32) {
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: from}}
	if err := Attach(h.ctx.Pool, &ev.Msg, frame, core.NoBuf); err != nil {
		h.t.Fatal(err)
	}
	h.feed(&ev)
}

// beat is disk's heartbeat at t with its oldest unfinished I/O's age and whether its log failed, carrying lats as a primary.
func (h *dharness) beat(t core.Tick, disk uint32, oldest core.Tick, failed bool, lats ...Latency) {
	h.at(t)
	h.send(AppendReport(nil, &Report{ID: 1, Disks: []DiskState{{Log: logOf(disk), Oldest: oldest, Failed: failed}}, Latencies: lats}), disk-1)
}

// beats is a normal heartbeat of every disk but those in skip each second from t to end, both included.
func (h *dharness) beats(t, end core.Tick, skip ...uint32) {
	for ; t <= end; t += sec {
		for _, r := range h.rec.Disks() {
			if !slices.Contains(skip, r.ID) {
				h.beat(t, r.ID, 0, false)
			}
		}
	}
}

func (h *dharness) timeout(t core.Tick, disk uint32) {
	h.at(t)
	h.send(AppendMemberTimeout(nil, &MemberTimeout{ID: 1, PG: PGFields{Epoch: 1, PG: core.PGID{Pool: testPool}, Interval: 1}, Disk: disk}), 0)
}

func (h *dharness) reply(t core.Tick, p Probe, log uint64, oldest core.Tick, failed bool) {
	h.at(t)
	h.send(AppendProbeReply(nil, &ProbeReply{ID: p.ID, Log: log, Oldest: oldest, Failed: failed}), p.Disk-1)
}

func (h *dharness) down(disk uint32) (bool, core.Tick) {
	m, since := h.d.Mark(disk)
	return m == MarkDown, since
}

func (h *dharness) wantDown(disk uint32, since core.Tick) {
	h.t.Helper()
	if down, s := h.down(disk); !down || s != since {
		h.t.Fatalf("at %d: disk %d down %v since %d, want down since %d", h.ctx.Now, disk, down, s, since)
	}
}

func (h *dharness) wantUp(disk uint32) {
	h.t.Helper()
	if down, s := h.down(disk); down {
		h.t.Fatalf("at %d: disk %d down since %d, want up", h.ctx.Now, disk, s)
	}
}

var (
	rep3Pool     = Pool{Replicas: 3, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 8}
	failSlowPool = Pool{Replicas: 3, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 16}
)

// A disk whose heartbeats stop is marked down node_down_after after the last, in a table that starts a new interval of every PG with a member on it; one heartbeat before that restarts the count.
func TestADiskSilentForNodeDownAfterIsMarkedDown(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 10*sec)
	h.beats(11*sec, 14*sec, 3)
	h.at(15*sec - 1)
	h.wantUp(3)
	h.at(15 * sec)
	h.wantDown(3, 15*sec)
	prev := h.publish()
	for i, e := range h.table.Pools[0].PGs {
		on := slices.ContainsFunc(prev.Pools[0].PGs[i].Members, func(m Member) bool { return m.Disk == 3 })
		if raised := e.Interval > prev.Pools[0].PGs[i].Interval; raised != on {
			t.Errorf("PG %d: interval raised %v, a member on disk 3 %v", i, raised, on)
		}
	}

	h = newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 10*sec)
	h.beats(11*sec, 14*sec, 3)
	h.beat(14*sec+900_000, 3, 0, false)
	h.beats(15*sec, 19*sec, 3)
	h.at(19*sec + 899_999)
	h.wantUp(3)
	h.at(19*sec + 900_000)
	h.wantDown(3, 19*sec+900_000)
}

// A detector that may have stood still, on Resumed or when its last event is more than two heartbeats old, gives every disk one more heartbeat before it counts as silent: heartbeats queued behind a stop of its own node mark nothing down, while every disk falling silent at once is marked down within a heartbeat after node_down_after.
func TestADetectorThatStoodStillGivesEveryDiskAHeartbeat(t *testing.T) {
	for _, timerFirst := range []bool{false, true} {
		h := newDetector(t, 3, rep3Pool, sec)
		h.beats(sec, 3*sec)
		h.timerAt, h.ctx.Now = 0, 8*sec+500_000
		if timerFirst {
			h.feed(&core.Event{Kind: core.EvTimer, Timer: DetectTimer})
		}
		h.beats(8*sec+500_000, 8*sec+500_000)
		for id := uint32(1); id <= 3; id++ {
			h.wantUp(id)
		}
	}

	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 3*sec)
	h.beats(4*sec, 7*sec, 1)
	h.at(7*sec + 500_000)
	h.feed(&core.Event{Kind: core.EvResumed})
	h.beats(8*sec, 8*sec, 1)
	h.at(8*sec + 499_999)
	h.wantUp(1)
	h.at(8*sec + 500_000)
	h.wantDown(1, 8*sec+500_000)

	h = newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 10*sec)
	h.at(15*sec - 1)
	h.wantUp(1)
	h.at(16 * sec)
	for id := uint32(1); id <= 3; id++ {
		if down, _ := h.down(id); !down {
			t.Fatalf("disk %d up a heartbeat after node_down_after of every disk's silence", id)
		}
	}
}

// A new control-plane leader counts node_down_after from its own leader lease: a disk last heard from before it is marked down at the lease's start plus node_down_after.
func TestANewLeaderCountsNodeDownAfterFromItsLease(t *testing.T) {
	const start = 30 * sec
	h := newDetector(t, 3, rep3Pool, start)
	h.beats(start, start+4*sec, 1)
	h.at(start + NodeDownAfter - 1)
	h.wantUp(1)
	h.at(start + NodeDownAfter)
	h.wantDown(1, start+NodeDownAfter)
}

// A primary's member_timeout report is answered by a probe of the member's loop: a failed log, an I/O older than member_timeout, another log or no answer within member_timeout marks it down at once, and an answer with no I/O that old leaves it up. A disk whose loop did not answer rejoins at its next normal heartbeat, as a silent one does; the others wait slow_disk_window.
func TestAMemberTimeoutReportIsAnsweredByAProbe(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer bool
		log    uint64
		oldest core.Tick
		failed bool
		down   bool
		held   bool
	}{
		{"probe fails", true, logOf(2), 0, true, true, true},
		{"a write 1.2 s old", true, logOf(2), 1_200_000, false, true, false},
		{"another log", true, 0x99, 0, false, true, true},
		{"no answer", false, 0, 0, false, true, false},
		{"healthy", true, logOf(2), 900_000, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newDetector(t, 3, rep3Pool, sec)
			h.beats(sec, 3*sec)
			h.timeout(3*sec+100, 2)
			if len(h.probes) != 1 || h.probes[0].Disk != 2 {
				t.Fatalf("probes %+v", h.probes)
			}
			h.timeout(3*sec+200, 2)
			if len(h.probes) != 1 {
				t.Fatalf("a second report while a probe is out sent another: %+v", h.probes)
			}
			at := 3*sec + 100 + MemberTimeoutAfter
			if c.answer {
				at = 3*sec + 5_000
				h.reply(at, h.probes[0], c.log, c.oldest, c.failed)
			}
			h.at(at)
			if c.down {
				h.wantDown(2, at)
				h.beats(at+sec, at+sec)
				if down, _ := h.down(2); down != c.held {
					t.Fatalf("at %d, after a normal heartbeat: disk 2 down %v", h.ctx.Now, down)
				}
			} else {
				h.at(4*sec - 1)
				h.wantUp(2)
			}
		})
	}
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.timeout(2*sec+1, 9)
	h.reply(2*sec+2, Probe{ID: 77, Disk: 1}, 0, 5*sec, true)
	if len(h.probes) != 0 {
		t.Fatalf("a report of an unknown disk sent %+v", h.probes)
	}
	h.wantUp(1)
}

// A member_timeout report that reaches a new leader before the disk's first heartbeat sends no probe: the heartbeat, due within a second, stands for it.
func TestAReportBeforeAFirstHeartbeatSendsNoProbe(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, 10*sec)
	h.timeout(10*sec+100, 2)
	h.beats(10*sec+500_000, 10*sec+500_000)
	h.at(11*sec + 200_000)
	if len(h.probes) != 0 {
		t.Fatalf("probes sent: %+v", h.probes)
	}
	h.wantUp(2)
}

// A new control-plane leader keeps the marks of the leader before, as the disk record holds them: a disk down stays down from when it was marked, and is up in the record once it rejoins.
func TestANewLeaderKeepsTheRecordedMarks(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.beat(3*sec, 1, MemberTimeoutAfter, false)
	h.wantDown(1, 3*sec)
	h.publish()
	if r := h.rec.Disks()[0]; r.Up || r.DownSince != 3*sec {
		t.Fatalf("the record has %+v", r)
	}
	h.d = NewDetector(&h.rec, 10*sec, new(uint64))
	h.d.View(&h.table, h.pools())
	h.timerAt, h.ctx.Now = 0, 10*sec
	h.wantDown(1, 3*sec)
	h.beats(10*sec, 10*sec)
	h.wantUp(1)
	if !h.rec.Disks()[0].Up {
		t.Fatal("the record still has disk 1 down")
	}
}

// A heartbeat naming a disk whose oldest unfinished I/O passed node_down_after, or whose log failed, marks it down at once as failed, even when that leaves a PG below min_live; it rejoins only once a whole slow_disk_window passes normal.
func TestAStalledOrFailedDiskIsMarkedDownFromItsHeartbeat(t *testing.T) {
	for _, failed := range []bool{false, true} {
		h := newDetector(t, 3, rep3Pool, sec)
		h.beats(sec, 2*sec)
		h.beat(2*sec+10, 1, 0, false)
		h.beat(3*sec, 1, NodeDownAfter, failed)
		h.wantDown(1, 3*sec)
		if st, sl := h.d.Marked(1, 3*sec+FlapWindow); !st || sl {
			t.Fatalf("marked failed %v, slow %v within flap_window", st, sl)
		}
		if st, _ := h.d.Marked(1, 3*sec+FlapWindow+1); st {
			t.Fatal("still marked failed past flap_window")
		}
		h.publish()
		h.beats(3*sec+1, 53*sec+1)
		h.wantDown(1, 3*sec)
		h.beats(54*sec+1, 64*sec+1)
		h.wantUp(1)
	}

	h := newDetector(t, 3, Pool{Replicas: 3, MinLive: 3, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 8}, sec)
	h.beats(sec, 2*sec)
	h.beat(3*sec, 2, 2*sec, false)
	h.wantDown(2, 3*sec)
}

// A disk marked down as stalled rejoins at its first normal heartbeat while a PG it belongs to is below min_live without it, which stops that PG anyway: a 1 s stall on rep2 copies nothing away, though a third disk could take its members.
func TestAStalledDiskRejoinsAPGStoppedWithoutIt(t *testing.T) {
	rep2 := Pool{Replicas: 2, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 8}
	h := newDetector(t, 3, rep2, sec)
	on := func() []int {
		var pgs []int
		for i, e := range h.table.Pools[0].PGs {
			if slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == 1 && !m.Leaving }) {
				pgs = append(pgs, i)
			}
		}
		return pgs
	}
	h.beats(sec, 2*sec)
	before := on()
	h.beat(3*sec, 1, MemberTimeoutAfter, false)
	h.wantDown(1, 3*sec)
	h.publish()
	h.beats(4*sec, 4*sec)
	h.wantUp(1)
	h.publish()
	if !slices.Equal(on(), before) {
		t.Fatalf("a 1 s stall moved disk 1's PGs from %v to %v", before, on())
	}
}

// A disk whose heartbeats say its log is full is marked down at once, even where its PGs are at
// min_live (rep2), and held down while they say so, though a PG cannot serve without it; once they
// stop it rejoins as a stalled disk does: at once there, after a whole slow_disk_window in rep3.
// With noFullFail the detector ignores full and the disk stays up.
func TestAFullDiskIsMarkedDownAndHeldWhileFull(t *testing.T) {
	rep2 := Pool{Replicas: 2, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 8}
	full := func(h *dharness, from, end core.Tick) {
		for ; from <= end; from += sec {
			h.at(from)
			h.send(AppendReport(nil, &Report{ID: 1, Disks: []DiskState{{Log: logOf(1), Full: true}}}), 0)
			h.beats(from, from, 1)
		}
	}
	for _, c := range []struct {
		pool   Pool
		rejoin core.Tick
	}{{rep2, 0}, {rep3Pool, SlowDiskWindow}} {
		h := newDetector(t, 3, c.pool, sec)
		h.beats(sec, 2*sec)
		full(h, 3*sec, 3*sec)
		h.wantDown(1, 3*sec)
		h.publish()
		full(h, 4*sec, 3*sec+2*FlapWindow)
		h.wantDown(1, 3*sec)
		if st, ok := h.d.Down(1); !ok || !st.Full || !st.Failed {
			t.Fatalf("down state of a full disk: %+v", st)
		}
		back := 4*sec + 2*FlapWindow
		h.beats(back, back+c.rejoin-sec)
		if c.rejoin > 0 {
			h.wantDown(1, 3*sec)
		}
		h.beats(back+c.rejoin, back+c.rejoin)
		h.wantUp(1)
	}

	h := newDetector(t, 3, rep3Pool, sec)
	h.d.noFullFail = true
	h.beats(sec, 2*sec)
	full(h, 3*sec, 10*sec)
	h.wantUp(1)
}

// A probe or heartbeat of a disk marked failed restarts its normal window.
func TestAStallWhileDownRestartsTheWindow(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.beat(3*sec, 1, MemberTimeoutAfter, false)
	h.beats(4*sec, 4*sec)
	h.beat(5*sec, 1, MemberTimeoutAfter, false)
	h.beats(6*sec, 64*sec)
	h.beat(64*sec+1, 1, MemberTimeoutAfter, false)
	h.beats(65*sec, 124*sec)
	h.wantDown(1, 5*sec)
	h.beats(125*sec, 125*sec)
	h.wantUp(1)
}

// One I/O of a slow disk past member_timeout marks the disk down at once, since a hung disk
// looks the same then, but it rejoins at its next normal heartbeat and is not found failed: on
// slow drives (a VM image, a cloud volume, an HDD under a burst) one long write marked every disk
// failing for flap_window (#197). A stall again within flap_window, or one that lasts
// node_down_after, finds it failed, held down for slow_disk_window.
func TestOneStallIsNotAFailure(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.beat(3*sec, 1, MemberTimeoutAfter+200_000, false)
	h.wantDown(1, 3*sec)
	h.beat(3*sec+500_000, 1, MemberTimeoutAfter+700_000, false)
	h.publish()
	h.beats(4*sec, 4*sec)
	h.wantUp(1)
	if failed, slow := h.d.Marked(1, 4*sec); failed || slow {
		t.Fatalf("a disk that stalled once is found failed %v, slow %v", failed, slow)
	}
	h.publish()

	h.beats(5*sec, 90*sec)
	h.beat(91*sec, 1, MemberTimeoutAfter, false)
	h.wantDown(1, 91*sec)
	h.beats(92*sec, 92*sec)
	if st := h.d.Stalls(1, 92*sec); st.Failed != FailedAgain || st.At != 91*sec || st.IO != MemberTimeoutAfter {
		t.Fatalf("a disk that stalled twice within flap_window, alone, is %+v", st)
	}
	h.beats(93*sec, 92*sec+SlowDiskWindow-sec)
	h.wantDown(1, 91*sec)
	h.beats(92*sec+SlowDiskWindow, 92*sec+SlowDiskWindow)
	h.wantUp(1)

	h = newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	for age := MemberTimeoutAfter; age < NodeDownAfter; age += sec {
		h.beats(2*sec+age, 2*sec+age, 1)
		h.beat(2*sec+age, 1, age, false)
		if failed, _ := h.d.Marked(1, h.ctx.Now); failed {
			t.Fatalf("a disk stalled for %d found failed before node_down_after", age)
		}
	}
	h.wantDown(1, 3*sec)
	h.beats(2*sec+NodeDownAfter, 2*sec+NodeDownAfter, 1)
	h.beat(2*sec+NodeDownAfter, 1, NodeDownAfter, false)
	if st := h.d.Stalls(1, h.ctx.Now); st.Failed != FailedLong {
		t.Fatalf("a disk stalled for node_down_after is %+v", st)
	}
	h.beats(3*sec+NodeDownAfter, 3*sec+NodeDownAfter)
	h.wantDown(1, 3*sec)
}

// A disk marked down flap_count times within flap_window stays down until its heartbeats have been normal for a whole flap_window, from the mark that held it; never refilled meanwhile in rep3 or rep2, but refilled once down for refill_after.
func TestAFlappingDiskIsHeldDown(t *testing.T) {
	for _, pool := range []Pool{rep3Pool, {Replicas: 2, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 8}} {
		h := newDetector(t, 4, pool, sec)
		on := func() []int {
			var pgs []int
			for i, e := range h.table.Pools[0].PGs {
				if slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == 4 && !m.Leaving }) {
					pgs = append(pgs, i)
				}
			}
			return pgs
		}
		before := on()
		intervals := func() uint32 {
			var n uint32
			for _, i := range before {
				n += h.table.Pools[0].PGs[i].Interval
			}
			return n
		}
		t0 := intervals()
		at := sec
		for flap := range FlapCount {
			h.beats(at, at+4*sec)
			h.beats(at+5*sec, at+10*sec, 4)
			h.at(at + 10*sec)
			h.wantDown(4, at+9*sec)
			h.publish()
			at += 10 * sec
			h.beats(at, at)
			if flap < FlapCount-1 {
				h.wantUp(4)
				h.publish()
				if got := intervals() - t0; got != 2*uint32(len(before))*uint32(flap+1) {
					t.Fatalf("after flap %d: %d intervals started", flap+1, got)
				}
			}
			if !slices.Equal(on(), before) {
				t.Fatalf("flap %d refilled disk 4: %v, was %v", flap+1, on(), before)
			}
			at += sec
		}
		damped := at - 2*sec
		h.wantDown(4, damped)
		for ; at < damped+9*60*sec; at += 10 * sec {
			h.beats(at, at+9*sec)
			h.publish()
		}
		h.wantDown(4, damped)
		for ; at <= damped+FlapWindow+sec; at += sec {
			h.beats(at, at)
			h.publish()
		}
		h.wantUp(4)
		if pool.Replicas == 3 && slices.Equal(on(), before) {
			t.Fatalf("held down past refill_after, disk 4 keeps its members %v", before)
		}
	}
}

// A disk marked down as stalled flap_count times within flap_window stays down until its I/O ages have been normal for a whole flap_window.
func TestADiskStalledFlapCountTimesIsHeldDown(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	at := sec
	for range FlapCount {
		h.beats(at, at)
		h.beat(at+sec, 1, MemberTimeoutAfter, false)
		h.wantDown(1, at+sec)
		at += 2 * sec
		h.beats(at, at+SlowDiskWindow)
		at += SlowDiskWindow + sec
	}
	held := at - SlowDiskWindow - 2*sec
	h.wantDown(1, held)
	h.beats(at, held+FlapWindow+sec)
	h.wantUp(1)
}

// A damped disk is released at its first normal heartbeat when a PG it belongs to would otherwise stay below min_live with no disk to refill onto: rep2 on two storage nodes.
func TestADampedDiskNeededForMinLiveIsReleased(t *testing.T) {
	h := newDetector(t, 2, Pool{Replicas: 2, MinLive: 2, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 4}, sec)
	at := sec
	for range FlapCount {
		h.beats(at, at+sec)
		h.beats(at+2*sec, at+7*sec, 2)
		h.at(at + 7*sec)
		h.publish()
		at += 8 * sec
	}
	h.wantDown(2, at-2*sec)
	h.beat(at, 2, 0, false)
	h.wantUp(2)
}

// A damped disk peering waits for is released at its first normal heartbeat, though another disk could take its place: on rep2 with min_live 1, the PGs it ran alone after their other member went down cannot activate without it, and placement does not refill a member peering waits for.
func TestADampedDiskPeeringWaitsForIsReleased(t *testing.T) {
	h := newDetector(t, 3, Pool{Replicas: 2, MinLive: 1, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 8}, sec)
	alone := slices.ContainsFunc(h.table.Pools[0].PGs, func(e PGEntry) bool {
		return slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == 1 }) && slices.ContainsFunc(e.Members, func(m Member) bool { return m.Disk == 2 })
	})
	if !alone {
		t.Fatal("no PG on disks 1 and 2")
	}
	h.beats(sec, 2*sec)
	h.beats(3*sec, 7*sec, 2)
	h.wantDown(2, 7*sec)
	h.publish()
	at := 8 * sec
	for range FlapCount {
		h.beats(at, at+sec, 2)
		h.beats(at+2*sec, at+7*sec, 1, 2)
		h.at(at + 7*sec)
		h.publish()
		at += 8 * sec
	}
	h.wantDown(1, at-2*sec)
	// As at a new leader that has not heard the others' sizes yet.
	for i := range h.d.pools[0].Disks {
		h.d.pools[0].Disks[i].Blocks = 0
	}
	h.beat(at, 1, 0, false)
	h.wantUp(1)
}

// Each primary's member latencies are judged against the pool: a disk above slow_disk_factor times the median of the others for a whole slow_disk_window is marked down unless a PG would drop below min_live, and rejoins after a whole window normal.
func TestAFailSlowDiskIsMarkedDown(t *testing.T) {
	const base = core.Tick(2_000)
	// run feeds a second of latencies, X's at ratio times the others', from a primary that is not X.
	run := func(h *dharness, from, to core.Tick, ratio func(t core.Tick) core.Tick) {
		for t := from; t <= to; t += sec {
			var lats []Latency
			for id := uint32(2); id <= 6; id++ {
				lats = append(lats, Latency{Disk: id, Latency: base + core.Tick(id)})
			}
			lats = append(lats, Latency{Disk: 1, Latency: base * ratio(t) / 10})
			for id := uint32(1); id <= 6; id++ {
				h.beat(t, id, 0, false)
			}
			h.beat(t, 6, 0, false, lats...)
		}
	}
	steady := func(r core.Tick) func(core.Tick) core.Tick { return func(core.Tick) core.Tick { return r } }
	pool6 := failSlowPool

	h := newDetector(t, 6, pool6, sec)
	run(h, sec, 60*sec, steady(120))
	h.wantUp(1)
	run(h, 61*sec, 61*sec, steady(120))
	h.wantDown(1, 61*sec)
	if st, sl := h.d.Marked(1, 61*sec); st || !sl {
		t.Fatalf("marked stalled %v, slow %v", st, sl)
	}
	prev := h.publish()
	run(h, 62*sec, 121*sec, steady(10))
	h.wantDown(1, 61*sec)
	run(h, 122*sec, 122*sec, steady(10))
	h.wantUp(1)
	if h.publish(); h.table.Pools[0].PGs[0].Interval == prev.Pools[0].PGs[0].Interval && slices.ContainsFunc(prev.Pools[0].PGs[0].Members, func(m Member) bool { return m.Disk == 1 }) {
		t.Fatal("rejoining started no interval")
	}

	h = newDetector(t, 6, pool6, sec)
	run(h, sec, 60*sec, steady(120))
	run(h, 61*sec, 120*sec, steady(10))
	h.wantUp(1)

	h = newDetector(t, 6, pool6, sec)
	run(h, sec, 600*sec, steady(90))
	h.wantUp(1)

	h = newDetector(t, 6, pool6, sec)
	run(h, sec, 600*sec, func(t core.Tick) core.Tick {
		if (t/sec)%60 < 50 {
			return 120
		}
		return 10
	})
	h.wantUp(1)

	h = newDetector(t, 6, Pool{Replicas: 3, MinLive: 3, FailureDomain: DomainNode, MaxPerDomain: 1, Locality: LocalitySpread, Overcommit: true, WriteLimit: 90, PGCount: 16}, sec)
	run(h, sec, 120*sec, steady(120))
	h.wantUp(1)
	if !slices.Equal(h.d.Slow(), []uint32{1}) {
		t.Fatalf("slow disks kept up for min_live: %v", h.d.Slow())
	}
	if _, sl := h.d.Marked(1, 120*sec); !sl {
		t.Fatal("a slow disk kept up for min_live is not marked slow")
	}
	h.beat(121*sec, 6, 0, false, Latency{Disk: 42, Latency: sec})
}

// A disk is marked down as fail-slow only once it has been slow for a whole slow_disk_window: two slow figures a window apart with none between leave it up.
func TestFailSlowNeedsAWholeSlowWindow(t *testing.T) {
	const base = core.Tick(2_000)
	h := newDetector(t, 6, failSlowPool, sec)
	for at := sec; at <= 61*sec; at += sec {
		var lats []Latency
		for id := uint32(2); id <= 5; id++ {
			lats = append(lats, Latency{Disk: id, Latency: base})
		}
		if at == sec || at == 61*sec {
			lats = append(lats, Latency{Disk: 1, Latency: 12 * base})
		}
		for id := uint32(1); id <= 6; id++ {
			h.beat(at, id, 0, false)
		}
		h.beat(at, 6, 0, false, lats...)
	}
	h.wantUp(1)
}

// Two disks slow at once are judged against the marks the detector made, not only the table's: the second is kept up where marking both would leave a PG below min_live.
func TestTwoSlowDisksKeepMinLive(t *testing.T) {
	const base = core.Tick(2_000)
	h := newDetector(t, 6, failSlowPool, sec)
	for at := sec; at <= 61*sec; at += sec {
		var lats []Latency
		for id := uint32(3); id <= 5; id++ {
			lats = append(lats, Latency{Disk: id, Latency: base})
		}
		lats = append(lats, Latency{Disk: 1, Latency: 12 * base}, Latency{Disk: 2, Latency: 12 * base})
		for id := uint32(1); id <= 6; id++ {
			h.beat(at, id, 0, false)
		}
		h.beat(at, 6, 0, false, lats...)
	}
	for i, e := range h.table.Pools[0].PGs {
		live := 0
		for _, m := range e.Members {
			if down, _ := h.down(m.Disk); !down {
				live++
			}
		}
		if live < int(failSlowPool.MinLive) {
			t.Fatalf("PG %d members %v: %d live by the detector's marks", i, e.Members, live)
		}
	}
	if len(h.d.Slow()) != 1 {
		t.Fatalf("slow disks kept up: %v", h.d.Slow())
	}
}

// A heartbeat whose pools count more than its disk's fill, as a counting bug would leave them, still keeps the disk up.
func TestAHeartbeatWithPoolsPastItsFillKeepsItsDiskUp(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	for at := sec; at <= 10*sec; at += sec {
		h.beats(at, at, 1)
		h.send(AppendReport(nil, &Report{ID: 1, Disks: []DiskState{{Log: logOf(1), Fill: 1, Pools: []PoolLive{{Pool: 1, Live: core.BlocksPerChunk}}}}}), 0)
	}
	h.wantUp(1)
}

// Down says why a held-down disk is, and from when its heartbeats have been normal, which its rejoin counts from.
func TestDownSaysWhyADiskIsHeldAndFromWhenItIsNormal(t *testing.T) {
	h := newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 10*sec)
	h.beats(11*sec, 14*sec, 3)
	h.at(15 * sec)
	h.wantDown(3, 15*sec)
	if st, ok := h.d.Down(3); !ok || st != (DownState{}) {
		t.Fatalf("a silent disk is %+v, %v; want held down for silence, not damped, not normal", st, ok)
	}
	if _, ok := h.d.Down(1); ok {
		t.Fatal("an up disk has a down state")
	}

	h = newDetector(t, 3, rep3Pool, sec)
	h.beats(sec, 2*sec)
	h.beat(3*sec, 1, MemberTimeoutAfter, false)
	if st, _ := h.d.Down(1); st != (DownState{Stalled: true}) {
		t.Fatalf("a disk stalled once is %+v, want held down as stalled, not normal", st)
	}
	h.publish()
	h.beats(3*sec+1, 3*sec+1)
	h.beat(3*sec+2, 1, MemberTimeoutAfter, false)
	if st, _ := h.d.Down(1); st != (DownState{Stalled: true}) {
		t.Fatalf("a disk stalled twice, not yet weighed, is %+v, want held down as stalled, not normal", st)
	}
	h.publish()
	h.beats(3*sec+3, 3*sec+3)
	if st, _ := h.d.Down(1); st != (DownState{Failed: true, Normal: true, NormalFrom: 3*sec + 3}) {
		t.Fatalf("a stalled disk with a normal heartbeat at %d is %+v", 3*sec+3, st)
	}
	h.beat(4*sec, 1, MemberTimeoutAfter, false)
	if st, _ := h.d.Down(1); st != (DownState{Failed: true}) {
		t.Fatalf("a stall while down is %+v, want the normal window restarted", st)
	}
}

// A new leader's detector marks a disk it has not heard from silent only once both its clocks pass
// the grace, here the raw one running 10% slow; a disk it heard counts node_down_after from its heartbeat.
func TestANewLeaderWaitsItsGraceOnTheSlowerClock(t *testing.T) {
	const start = 30 * sec
	h := newDetector(t, 3, rep3Pool, start)
	h.d.Await(&Grace{Boot: start + 13*sec})
	h.beats(start, start+sec, 1)
	for at := start + sec; at <= start+16*sec; at += sec / 10 {
		h.ctx.Raw = start + (at-start)*9/10
		h.at(at)
		if at == start+6*sec {
			h.wantDown(2, start+6*sec)
			h.wantUp(1)
		}
	}
	if down, since := h.down(1); !down || since < start+13*sec*10/9 || since > start+15*sec {
		t.Fatalf("the disk never heard from is down %v since %d µs into the lease", down, since-start)
	}
}

// A leader cut off itself marks no disk down for its silence until both its clocks show the time it waits after the cut, here the
// raw one running 10% slow, then the silent one's alone; a primary's report whose probe goes unanswered still marks its disk.
func TestALeaderCutOffItselfWaitsBeforeItTakesSilenceForDeath(t *testing.T) {
	const start, until = 30 * sec, 40 * sec
	h := newDetector(t, 3, rep3Pool, start)
	h.beats(start, start+sec)
	h.d.Doubt(&Doubt{Until: Grace{Boot: until, Raw: until}})
	doubted := false
	for at := start + sec; at <= start+14*sec; at += sec / 10 {
		h.ctx.Raw = start + (at-start)*9/10
		if at >= start+9*sec {
			h.beat(at, 3, 0, false)
		}
		h.at(at)
		if at == start+7*sec {
			doubted = h.d.Doubted(1, at) && h.d.Doubted(3, at)
			h.timeout(at, 1)
		}
	}
	if !doubted {
		t.Error("the detector does not say it keeps the silent disks up in doubt")
	}
	if down, since := h.down(1); !down || since < start+8*sec || since > start+8*sec+sec/5 {
		t.Errorf("the disk whose primary reported it is down %v since %d µs in, want member_timeout after the report", down, int64(since)-int64(start))
	}
	if down, since := h.down(2); !down || since < start+11*sec || since > start+(until-start)*10/9+sec/5 {
		t.Errorf("the disk silent throughout is down %v since %d µs in, want both clocks past the wait", down, int64(since)-int64(start))
	}
	h.wantUp(3)
}

// A leader cut off itself again and again is never past the wait after the latest cut: a disk goes down once the leader was in touch for
// DoubtMost in all since its last word, counted across the detectors of its lease, and a word from it or its node starts the count again.
func TestALeaderCutOffAgainAndAgainMarksADiskDownForTheTimeItWasInTouch(t *testing.T) {
	const start = 30 * sec
	h := newDetector(t, 4, rep3Pool, start)
	b := &Doubt{}
	h.d.Doubt(b)
	h.beats(start, start, 4)
	h.d.Quiet(4, lease.Time{Boot: start - sec, Raw: start - sec})
	in, word := core.Tick(0), map[uint32]core.Tick{}
	for s := core.Tick(1); s <= 60; s++ {
		at := start + s*sec
		h.ctx.Raw = at
		b.Until = Grace{Boot: at + 8*sec, Raw: at + 8*sec}
		if s%3 != 0 {
			b.InTouch(sec)
			in += sec
		}
		h.beat(at, 3, 0, false)
		switch s {
		case 5:
			h.d.Spoke(4, at)
			word[4] = in
		case 10:
			h.beat(at, 2, 0, false)
			word[2] = in
		case 12:
			h.d = NewDetector(&h.rec, at, new(uint64))
			h.d.Doubt(b)
			h.d.View(&h.table, h.pools())
			h.beat(at, 3, 0, false)
		}
		h.beat(at, 3, 0, false)
		for _, id := range []uint32{1, 2, 4} {
			if down, _ := h.down(id); down != (in-word[id] >= DoubtMost) {
				t.Fatalf("%d s in, the leader in touch for %d s since disk %d's last word: down %v", s, (in-word[id])/sec, id, down)
			}
		}
		h.wantUp(3)
	}
}

// Disks of nodes that spoke to the new leader before it led and fell silent are marked down once both its clocks show
// node_down_after since, here the raw one running 10% slow, within the grace; one whose node speaks again gets the grace.
func TestADiskWhoseNodeFellSilentBeforeTheFailoverGetsNoGrace(t *testing.T) {
	const start = 30 * sec
	h := newDetector(t, 3, rep3Pool, start)
	h.d.Await(&Grace{Boot: start + 13*sec})
	for id := uint32(1); id <= 2; id++ {
		h.d.Quiet(id, lease.Time{Boot: start - 3*sec, Raw: start - 3*sec})
	}
	h.beat(start, 3, 0, false)
	h.d.Spoke(2, start+sec)
	for at := core.Tick(start); at <= start+12*sec; at += sec / 10 {
		h.ctx.Raw = start + (at-start)*9/10
		h.at(at)
	}
	if down, since := h.down(1); !down || since < start+22*sec/10 || since > start+3*sec {
		t.Fatalf("the disk of the node silent since 3 s before the lease is down %v since %d µs into it", down, int64(since)-int64(start))
	}
	h.wantUp(2)
}

// Within a new leader's grace, a primary's member_timeout report naming a disk it has not heard
// from marks the disk down at once: no probe can reach it, and a live node waiting on the old
// leader still answers its PGs' primaries.
func TestAMemberTimeoutInTheGraceMarksAnUnheardDiskDown(t *testing.T) {
	const start = 30 * sec
	h := newDetector(t, 3, rep3Pool, start)
	h.d.Await(&Grace{Boot: start + 13*sec})
	h.beats(start, start+sec, 1)
	h.timeout(start+2*sec, 1)
	h.wantDown(1, start+2*sec)
	if len(h.probes) != 0 {
		t.Fatalf("probes sent: %+v", h.probes)
	}
}
