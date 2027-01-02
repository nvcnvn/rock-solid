package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// Three rep3 pools of 8,192 PGs put a disk's down mark over more than one table. The disk is
// silent long enough to be marked down everywhere, then heartbeats normally again, so the first
// table of its return marks some of its PGs up and leaves the rest down, while the record says up.
// A failover before the next table must keep the disk up; its record says it is up and a heartbeat
// shows nothing wrong.
func TestAReturningDiskStaysUpAcrossAFailoverBetweenTables(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3)}
	for id := range core.PoolID(3) {
		if err := r.ctl.SetPool(id+1, spec(3, 1<<13), in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	r.run(chunkstore.NodeDownAfter, 0)
	for range 6 {
		r.settle(in)
	}
	if r.disk(1).Up || names(r.ctl.Table(), 1, false) {
		t.Fatalf("disk 1 is not marked down everywhere: %+v, named live %v", r.disk(1), names(r.ctl.Table(), 1, false))
	}
	r.beat(0, 0, false)
	r.settle(in)
	up, down := 0, 0
	for _, pt := range r.ctl.Table().Pools {
		for _, e := range pt.PGs {
			for _, m := range e.Members {
				if m.Disk == 1 {
					if m.Mark == chunkstore.MarkUp {
						up++
					} else if m.Mark == chunkstore.MarkDown {
						down++
					}
				}
			}
		}
	}
	if !r.disk(1).Up || up == 0 || down == 0 {
		t.Fatalf("the first table of the return left disk 1 %+v, with %d PGs up and %d down", r.disk(1), up, down)
	}
	r.failover()
	nr := r.reports[0]
	r.heartbeat(&nr)
	r.beat(0, 0, false)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkUp {
		t.Fatalf("after a failover the detector marks disk 1 down (mark %d), though its record says up and its next heartbeat is normal", m)
	}
}

// A disk taken out of use for its flickers is held up in the record while a table cut
// before its pool leaves its PGs live. A failover before the next table must not forget
// that the disk is out of use: normal heartbeats must not bring it back.
func TestADiskOutOfUseStaysOutAcrossAFailoverDuringACutTable(t *testing.T) {
	r := newCtlRun(t, "b", "a", "a", "a", "a")
	in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4)}
	for id := range core.PoolID(3) {
		s := spec(3, 1<<13)
		s.DiskClass = "a"
		if err := r.ctl.SetPool(id+1, s, in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	s := spec(3, 8)
	s.FlickerLimit = new(uint8(1))
	if err := r.ctl.SetPool(4, s, in.Disks); err != nil {
		t.Fatal(err)
	}
	r.step(in)
	for id := core.PoolID(1); id <= 3; id++ {
		for i := range uint32(1 << 13) {
			if err := r.ctl.Edit(chunkstore.Edit{PG: core.PGID{Pool: id, Index: i}, Pinned: true}); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.beat(0, 0, false)
	if !r.ctl.Detector().Flicker(1, r.now).Out {
		t.Fatal("disk 1 did not reach its flicker limit")
	}
	if !r.settle(in) {
		t.Fatal("no table proposed for the edits and the out mark")
	}
	if d := r.disk(1); !d.Up || !d.Out {
		t.Fatalf("setup: disk 1 committed as %+v, want held up and out", d)
	}
	r.failover()
	r.hearAll()
	r.run(3 * sec)
	r.settle(in)
	d := r.disk(1)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown || !d.Out {
		t.Fatalf("after failover and normal heartbeats disk 1 is marked %v and committed as %+v, want out and down", m, d)
	}
}

// Three rep3 pools of 8,192 PGs put a disk's down mark over more than one table. Disk 1 is
// marked down five times within flap_window, so the fifth mark damps it. The first table of
// that fifth mark leaves some PGs live while the record still holds the disk up, and the
// leader fails over before the rest. The disk is damped and must stay down for a whole
// flap_window from its fifth mark, not rejoin after slow_disk_window.
func TestADampedDiskStaysDownAcrossAFailoverDuringASplitDownMark(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3)}
	for id := range core.PoolID(3) {
		if err := r.ctl.SetPool(id+1, spec(3, 1<<13), in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	settleAll := func() {
		for r.settle(in) {
		}
	}
	for k := 1; k <= 4; k++ {
		r.beat(0, chunkstore.MemberTimeoutAfter, false)
		settleAll()
		if d := r.disk(1); d.Up {
			t.Fatalf("setup: after mark %d disk 1 is still up", k)
		}
		r.beat(0, 0, false)
		if k == 1 {
			settleAll()
		} else {
			r.run(chunkstore.SlowDiskWindow + 2*sec)
			settleAll()
		}
		if d := r.disk(1); !d.Up || len(d.Flickers) != k {
			t.Fatalf("setup: after flicker %d disk 1 is %+v", k, d)
		}
	}
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	if !r.settle(in) {
		t.Fatal("setup: the fifth mark proposed no table")
	}
	if !r.ctl.Detector().Health(1).Damped {
		t.Fatal("setup: the fifth mark did not damp disk 1")
	}
	up, down := 0, 0
	for _, pt := range r.ctl.Table().Pools {
		for _, e := range pt.PGs {
			for _, m := range e.Members {
				if m.Disk == 1 {
					if m.Mark == chunkstore.MarkUp {
						up++
					} else if m.Mark == chunkstore.MarkDown {
						down++
					}
				}
			}
		}
	}
	if up == 0 || down == 0 {
		t.Fatalf("setup: the first table of the fifth mark left %d members up and %d down", up, down)
	}
	if d := r.disk(1); !d.Up {
		t.Fatalf("setup: the held-up record already marks disk 1 down: %+v", d)
	}
	marked := r.now
	r.failover()
	r.hearAll()
	settleAll()
	r.run(chunkstore.SlowDiskWindow + 5*sec)
	settleAll()
	if d := r.disk(1); d.Up {
		t.Fatalf("disk 1 is back %d s after its fifth mark and a failover, want it held down for flap_window %d s: %+v",
			(r.now-marked)/sec, chunkstore.FlapWindow/sec, d)
	}
}

// Three rep3 pools of 8,192 PGs on class a disks hold disk 1 out of their tables, and pool 4 holds
// disk 1's members. An operator's pinned edits fill the first table, so disk 1's failed-log down
// mark is held up in the record while the rest of the table is left for later. A failover before
// that table must not forget the failure: the new leader holds disk 1 down for slow_disk_window
// from the mark, even though its next heartbeat is normal.
func TestAFailedDiskStaysDownAcrossAFailoverDuringACutTable(t *testing.T) {
	r := newCtlRun(t, "b", "a", "a", "a", "a")
	in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4)}
	for id := range core.PoolID(3) {
		s := spec(3, 1<<13)
		s.DiskClass = "a"
		if err := r.ctl.SetPool(id+1, s, in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	if err := r.ctl.SetPool(4, spec(3, 8), in.Disks); err != nil {
		t.Fatal(err)
	}
	r.step(in)
	for id := core.PoolID(1); id <= 3; id++ {
		for i := range uint32(1 << 13) {
			if err := r.ctl.Edit(chunkstore.Edit{PG: core.PGID{Pool: id, Index: i}, Pinned: true}); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.fail(1)
	if !r.settle(in) {
		t.Fatal("setup: no table proposed for the edits and the failed disk")
	}
	if d := r.disk(1); !d.Up {
		t.Fatalf("setup: disk 1 committed as %+v, want held up by the cut table", d)
	}
	if !names(r.ctl.Table(), 1, false) {
		t.Fatal("setup: the first table marked disk 1 down in every PG")
	}
	r.failover()
	r.hearAll()
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatalf("after a failover inside the split down mark, disk 1 is marked %v, want it held down for slow_disk_window from its failed-log mark", m)
	}
}

// A disk marked down flap_count times within flap_window is damped and held down until a whole
// flap_window of normal heartbeats, released early only when a PG cannot serve without it and
// placement would not refill it. Here disk 1 is damped in a rep3 pool with min_live 3 on five
// disks, so PGs cannot serve without it, yet placement has other disks to refill it on. After a
// failover, before the new leader has heard the other nodes' disk sizes, disk 1's first normal
// heartbeat must not release it.
func TestADampedDiskStaysDownAfterAFailoverBeforeTheOtherDisksReportTheirSizes(t *testing.T) {
	r, in := poolRun(t)
	if err := r.ctl.SetPool(1, chunkstore.PoolSpec{MinLive: new(3)}, in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	for range chunkstore.FlapCount {
		r.run(chunkstore.NodeDownAfter, 0)
		r.settle(in)
		r.run(sec)
		r.settle(in)
	}
	if d := r.disk(1); !d.Damped || d.Up {
		t.Fatalf("disk 1 after %d silence marks is %+v, want damped down", chunkstore.FlapCount, d)
	}
	r.failover()
	nr0 := r.reports[0]
	nr0.Opened = slices.Clone(nr0.Opened)
	nr0.Opened[0].Blocks = 1 << 28
	r.heartbeat(&nr0)
	r.beat(0, 0, false)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatal("after a failover before the other disks report their sizes, damped disk 1 came up on its first normal heartbeat though placement can refill it")
	}
}

// A disk in maintenance stalls long enough to be a failure and then has a normal heartbeat. The
// control-plane leader fails over while the maintenance mark still holds its members, and the
// operator then ends the mark. The disk was marked down for a failure and must stay down for
// slow_disk_window from the stall at the new leader too, not come up when the maintenance mark ends.
func TestAMaintenanceMarkedDiskFailedBeforeAFailoverStaysDownAfterTheMarkEnds(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	if err := r.ctl.Maintenance(r.now, 0, 30*AgeStep, false, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	r.beat(0, chunkstore.NodeDownAfter, false)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatal("the long stall did not mark disk 1 down")
	}
	r.beat(0, 0, false)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatal("a failed stall rejoined at its first normal heartbeat")
	}
	r.settle(in)
	at := r.ctl.recordAt
	r.failover()
	r.ctl.recordAt = at
	r.hearAll()
	r.run(10 * sec)
	r.settle(in)
	if err := r.ctl.Maintenance(r.now, 0, 0, true, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if r.disk(1).Up {
		t.Fatalf("disk 1 came back up when the maintenance mark ended, 10 s after its normal heartbeat, though its failed stall holds it down for slow_disk_window (%d s)",
			chunkstore.SlowDiskWindow/sec)
	}
}

// A rep3 pool and a data group start on disks 1 to 5. Disk 1 fails and the operator asks node 0
// refilled, which commits the disk's age as refill_after and refills its members. The leader then
// fails over to a voter whose boot clock reads five minutes; the record still holds the disk down
// for refill_after, so the new leader must replace the group's voter on disk 1 rather than keep it
// until its own clock reaches refill_after.
func TestAFailoverAfterARefillReplacesTheDisksVoter(t *testing.T) {
	r, in := poolRun(t)
	g := r.ctl.ShardMap().Groups[1]
	i := slices.IndexFunc(g.Voters, func(v Replica) bool { return v.Disk == 1 })
	if i < 0 {
		t.Fatalf("group %d has no voter on disk 1: %+v", g.ID, g.Voters)
	}
	v := g.Voters[i]
	r.fail(1)
	r.settle(in)
	if r.disk(1).Up {
		t.Fatal("disk 1 stayed up after its log failed")
	}
	if err := r.ctl.Refill(r.now, 0, in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if d := r.disk(1); d.Age < chunkstore.RefillAfter {
		t.Fatalf("after the refill disk 1 is committed as %+v, want age refill_after", d)
	}
	r.c.cut[r.l] = true
	r.l = r.c.elect()
	r.ctl, r.now = r.load(r.l), 5*60*sec
	r.raw = r.now
	r.ctl.recordAt = r.now
	r.hearAll(0)
	r.beat(0, 0, true)
	r.run(10*sec, 0)
	r.settle(in)
	if d := r.disk(1); d.Age >= chunkstore.RefillAfter {
		if g := r.ctl.ShardMap().Groups[1]; slices.Contains(g.Voters, v) || slices.Contains(voterNodes(&g), v.Node) {
			t.Fatalf("10 s after the failover, disk 1 is committed down for %d s, past refill_after, yet group %d still has voter %+v on disk %d: %+v",
				d.Age/sec, g.ID, v, v.Disk, g.Voters)
		}
	}
}

// Four disks of a pool stall 2 s apart and their owner loops stop heartbeating, and the leader
// changes. The new leader then hears disk 1's first normal heartbeat. Disk 1's stall was not
// within a heartbeat of any other, so it is its own flicker and counts once at that heartbeat.
func TestAStallIsNotSharedAcrossAFailoverByWhenItHappened(t *testing.T) {
	r, in := poolRun(t)
	r.run(sec)
	var stalled []uint32
	for k := range uint32(4) {
		if k > 0 {
			r.run(2*sec, stalled...)
		}
		r.beat(k, chunkstore.MemberTimeoutAfter, false)
		r.settle(in)
		stalled = append(stalled, k)
	}
	at := r.ctl.recordAt
	r.failover()
	r.ctl.recordAt = at
	for n := range uint32(5) {
		nr := r.reports[n]
		r.heartbeat(&nr)
	}
	r.beat(0, 0, false)
	if st := r.ctl.det.Flicker(1, r.now); st.Count != 1 {
		t.Fatalf("after its unshared stall and a failover, disk 1 has %d flickers, want 1", st.Count)
	}
}

// A disk stalls alone three times and recovers, then stalls a fourth time whose mark is
// committed but not yet weighed when the control-plane leader fails over. The new leader weighs
// that fourth flicker. A fifth stall within flap_window is the fifth mark and must damp the disk
// for a whole flap_window, not let it rejoin after slow_disk_window.
func TestADiskMarkedDownFiveTimesWithinFlapWindowIsDampedAcrossAFailover(t *testing.T) {
	r, in := poolRun(t)
	r.run(sec)
	r.settle(in)
	r.flick(in)
	for k := 2; k <= 3; k++ {
		r.beat(0, chunkstore.MemberTimeoutAfter, false)
		r.settle(in)
		r.run(chunkstore.SlowDiskWindow + 2*sec)
		r.settle(in)
		if d := r.disk(1); !d.Up || len(d.Flickers) != k {
			t.Fatalf("after %d stalls the disk is %+v", k, d)
		}
	}
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.settle(in)
	if d := r.disk(1); d.Up || d.Weighed || len(d.Flickers) != 3 {
		t.Fatalf("fourth mark committed as %+v, want down and not weighed", d)
	}
	at := r.ctl.recordAt
	r.failover()
	r.ctl.recordAt = at
	r.hearAll()
	r.settle(in)
	r.run(chunkstore.SlowDiskWindow + 2*sec)
	r.settle(in)
	if d := r.disk(1); !d.Up || len(d.Flickers) != 4 {
		t.Fatalf("after the fourth mark was weighed and its wait passed the disk is %+v, want up with 4 flickers", d)
	}
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.settle(in)
	r.run(chunkstore.SlowDiskWindow + 2*sec)
	r.settle(in)
	if d := r.disk(1); d.Up {
		t.Fatalf("a disk marked down five times within flap_window came back after slow_disk_window: %+v", d)
	}
}

// Disk 1 stalls once and recovers, then its heartbeats stop for node_down_after and it is marked down for silence.
// The control-plane leader fails over; the disk's first heartbeats report its log failed, then normal.
// That failed log is a flicker of the disk's own making and must count at its first normal heartbeat, giving two
// flickers, not leave the disk at the one stall it had before the silence mark.
func TestAFailedLogAfterASilentMarkCountsItsFlickerAcrossAFailover(t *testing.T) {
	r, in := poolRun(t)
	r.run(sec)
	r.settle(in)
	r.flick(in)
	r.run(chunkstore.NodeDownAfter, 0)
	r.settle(in)
	if d := r.disk(1); d.Up || d.Cause != chunkstore.DownSilent {
		t.Fatalf("before the failover disk 1 is %+v, want it down for silence", d)
	}
	at := r.ctl.recordAt
	r.failover()
	r.ctl.recordAt = at
	nr := r.reports[0]
	r.heartbeat(&nr)
	r.beat(0, 0, true)
	r.beat(0, 0, false)
	if got := r.ctl.Detector().Flicker(1, r.now).Count; got != 2 {
		t.Fatalf("after the failed log and its first normal heartbeat disk 1 has %d flickers, want 2 (its stall before the silence mark and its failed log)", got)
	}
}

// A pool-wide stall makes disk 1's oldest I/O pass node_down_after and disks 2 to 4 stall briefly.
// Disks 2 to 4 recover and are back up before disk 1's first normal heartbeat, which the old leader
// weighs as shared pool load and does not count as a flicker. The leader then fails over within an
// age step: the mark was already weighed once, so the new leader must not count it as a flicker.
func TestAPoolWideStallExcusedBeforeAFailoverStaysNoFlicker(t *testing.T) {
	r, in := poolRun(t)
	r.beat(0, chunkstore.NodeDownAfter, false)
	for n := uint32(1); n <= 3; n++ {
		r.beat(n, chunkstore.MemberTimeoutAfter, false)
	}
	r.settle(in)
	// Disks 2 to 4 recover and commit back up, while disk 1 stays stalled.
	r.run(sec, 0)
	r.settle(in)
	// Disk 1's first normal heartbeat is weighed shared by the old leader.
	r.run(sec, 1, 2, 3, 4)
	r.settle(in)
	if st := r.ctl.det.Flicker(1, r.now); st.Count != 0 {
		t.Fatalf("the old leader counted %d flickers for the shared stall", st.Count)
	}
	at := r.ctl.recordAt
	r.failover()
	r.ctl.recordAt = at
	r.hearAll()
	if st := r.ctl.det.Flicker(1, r.now); st.Count != 0 {
		t.Fatalf("after failover the new leader counted %d flickers for the stall the old leader weighed shared", st.Count)
	}
}

// Every disk of a pool stalls at once and the leader changes before any is heard normal. The new leader takes the stall for the pool's too.
func TestAStallThePoolSharedIsNoFlickerAtTheNextLeader(t *testing.T) {
	r, in := poolRun(t)
	for n := range uint32(5) {
		r.beat(n, chunkstore.MemberTimeoutAfter, false)
	}
	r.settle(in)
	at := r.ctl.recordAt
	r.failover()
	r.ctl.recordAt = at
	r.hearAll()
	for id := uint32(1); id <= 5; id++ {
		if n := r.ctl.Detector().Flicker(id, r.now).Count; n != 0 {
			t.Errorf("disk %d has %d flickers, want none", id, n)
		}
	}
}

// A new leader counts a disk's marks toward flap damping as the one before did: a mark weighed as a flicker once, one not weighed too.
func TestANewLeaderCountsEachMarkOnce(t *testing.T) {
	for _, weighed := range []bool{true, false} {
		r, in := poolRun(t)
		r.run(sec)
		r.settle(in)
		r.flick(in)
		r.beat(0, chunkstore.MemberTimeoutAfter, false)
		r.settle(in)
		if weighed {
			r.run(sec)
			r.settle(in)
		}
		if d := r.disk(1); d.Up || d.Weighed != weighed {
			t.Fatalf("setup: disk 1 is %+v, want it down, weighed %v", d, weighed)
		}
		at := r.ctl.recordAt
		r.failover()
		r.ctl.recordAt = at
		r.settle(in)
		if _, n, _ := r.ctl.Detector().Heard(1); n != 2 {
			t.Errorf("weighed %v: the new leader counts %d marks of two", weighed, n)
		}
	}
}

// A node in maintenance is silent, and its disk's log turns out failed once it is back at a new leader: that is a flicker.
func TestALogFailedAfterMaintenanceCountsAtTheNextLeader(t *testing.T) {
	r, in := maintained(t)
	r.run(chunkstore.NodeDownAfter+2*sec, 0)
	r.settle(in)
	r.failover()
	nr := r.reports[0]
	r.heartbeat(&nr)
	r.beat(0, 0, true)
	r.beat(0, 0, false)
	if n := r.ctl.Detector().Flicker(1, r.now).Count; n != 1 {
		t.Fatalf("disk 1 has %d flickers after its log failed, want 1", n)
	}
}

// A disk in maintenance goes down for five probes in a row that stay unanswered, which damps it, though it was never silent for
// node_down_after. The leader changes and the operator ends the mark: the disk is held for flap_window, not taken back at once.
func TestADampedDiskInMaintenanceStaysDownAcrossAFailover(t *testing.T) {
	r, in := maintained(t)
	mt := chunkstore.AppendMemberTimeout(nil, &chunkstore.MemberTimeout{ID: 1, PG: chunkstore.PGFields{PG: core.PGID{Pool: 1}, Epoch: 1, Interval: 1}, Disk: 1})
	for range chunkstore.FlapCount {
		r.beat(0, 0, false)
		r.event(1, mt)
		r.run(chunkstore.MemberTimeoutAfter, 0)
	}
	r.settle(in)
	if d := r.disk(1); !d.Up || !d.Damped || d.Cause != 0 {
		t.Fatalf("setup: disk 1 is committed as %+v, want held up and damped", d)
	}
	r.failover()
	r.hearAll()
	if err := r.ctl.Maintenance(r.now, 0, 0, true, false); err != nil {
		t.Fatal(err)
	}
	r.run(3 * sec)
	r.settle(in)
	if d := r.disk(1); d.Up || !d.Damped {
		t.Fatalf("once its mark ended the damped disk is %+v, want it down", d)
	}
}

// Six rep3 pools put a disk's down mark over at least three tables. Its fourth silence has committed the first of them when the disk is
// back and silent once more, before the next step: the record, which holds it up, says from then on that it is damped.
func TestADiskDampedWhileHeldUpStaysDownAcrossAFailover(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3)}
	for id := range core.PoolID(6) {
		if err := r.ctl.SetPool(id+1, spec(3, 1<<13), in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	for range chunkstore.FlapCount - 2 {
		r.run(chunkstore.NodeDownAfter, 0)
		r.run(sec)
	}
	r.run(chunkstore.NodeDownAfter, 0)
	r.settle(in)
	if d := r.disk(1); !d.Up || d.Cause != chunkstore.DownSilent || d.Damped {
		t.Fatalf("setup: after the first table disk 1 is %+v, want held up, silent", d)
	}
	r.run(sec)
	r.run(chunkstore.NodeDownAfter, 0)
	r.settle(in)
	if d := r.disk(1); !d.Up {
		t.Fatalf("setup: after the next table disk 1 is %+v, want held up", d)
	}
	r.failover()
	r.hearAll()
	r.run(sec)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatal("a disk damped while the record held it up is back at the new leader's first heartbeats")
	}
}

// Four disks, one of them dead, and a rep3 pool that needs all three others: a damped disk that placement can put nowhere else is
// taken back by a new leader once the live disks gave their sizes, whatever the dead one's is.
func TestADampedDiskIsTakenBackWithADeadDisksSizeUnknown(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3)}
	s := spec(3, 16)
	s.MinLive = new(3)
	if err := r.ctl.SetPool(1, s, in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	for range chunkstore.FlapCount - 1 {
		r.run(chunkstore.NodeDownAfter, 0)
		r.run(sec)
	}
	r.run(chunkstore.NodeDownAfter, 0, 3)
	r.settle(in)
	if a, b := r.disk(1), r.disk(4); a.Up || !a.Damped || b.Up {
		t.Fatalf("setup: disk 1 is %+v, disk 4 %+v, want both down, the first damped", a, b)
	}
	r.failover()
	in.Disks[3].Blocks = 0
	r.settle(in)
	r.ctl.det.View(&r.ctl.table, r.ctl.pin)
	nr := r.reports[0]
	r.heartbeat(&nr)
	r.beat(0, 0, false)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkUp {
		t.Fatal("the damped disk is held down though its PGs cannot serve without it and no live disk can take its members")
	}
}

// As the cut table with a failed log, with the disk's node silent before the table: outside maintenance the failure is still the cause.
func TestAFailedDiskGoneSilentStaysDownAcrossAFailoverDuringACutTable(t *testing.T) {
	r := newCtlRun(t, "b", "a", "a", "a", "a")
	in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4)}
	for id := range core.PoolID(3) {
		s := spec(3, 1<<13)
		s.DiskClass = "a"
		if err := r.ctl.SetPool(id+1, s, in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	if err := r.ctl.SetPool(4, spec(3, 8), in.Disks); err != nil {
		t.Fatal(err)
	}
	r.step(in)
	for id := core.PoolID(1); id <= 3; id++ {
		for i := range uint32(1 << 13) {
			if err := r.ctl.Edit(chunkstore.Edit{PG: core.PGID{Pool: id, Index: i}, Pinned: true}); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.fail(1)
	r.run(chunkstore.NodeDownAfter+sec, 0)
	if !r.ctl.det.Silent(1) {
		t.Fatal("setup: disk 1 is not silent")
	}
	if !r.settle(in) {
		t.Fatal("setup: no table proposed for the edits and the failed disk")
	}
	if d := r.disk(1); !d.Up {
		t.Fatalf("setup: disk 1 committed as %+v, want held up by the cut table", d)
	}
	if !names(r.ctl.Table(), 1, false) {
		t.Fatal("setup: the first table marked disk 1 down in every PG")
	}
	r.failover()
	r.hearAll()
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatalf("after a failover inside the split down mark, disk 1 is marked %v, want it held down for slow_disk_window from its failed-log mark", m)
	}
}

// An entry an older build wrote: a disk out of use, held up in maintenance, its cause dropped as its node was not silent.
func TestAnOldEntryOutWithoutACauseStaysOut(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	s := spec(3, 16)
	s.FlickerLimit = new(uint8(1))
	if err := r.ctl.SetPool(1, s, in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if err := r.ctl.Maintenance(r.now, 0, 30*AgeStep, false, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.flick(in)
	d := r.ctl.disks[0]
	d.Cause = 0
	r.ctl.disks[0] = d
	r.ctl.detect(r.now)
	r.hearAll()
	if m, _ := r.ctl.det.Mark(1); m != chunkstore.MarkDown || !r.ctl.det.Flicker(1, r.now).Out {
		t.Errorf("entry %+v: disk 1 is %v at the next leader, want out of use", d, m)
	}
}
