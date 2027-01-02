package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// A pool of two disks on two nodes runs. Disk 1 reports its oldest I/O past member_timeout while
// disk 2 reports its log failed in the same heartbeat. At disk 1's next normal heartbeat its stall
// was not shared by another stall, so it must count as a flicker; a failed log is not a stall.
func TestAStallBesideAFailedLogIsAFlicker(t *testing.T) {
	r := newCtlRun(t, "a", "a", "b", "b", "b")
	in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4)}
	s := spec(2, 16)
	s.DiskClass = "a"
	if err := r.ctl.SetPool(1, s, in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.beat(1, 0, true)
	r.settle(in)
	r.now += sec
	r.beat(0, 0, false)
	r.settle(in)
	if n := r.ctl.det.Flicker(1, r.now).Count; n != 1 {
		t.Fatalf("after one stall beside a failed log of its pool, disk 1 has %d flickers, want 1", n)
	}
}

// A disk stalls once, then stalls again just before flap_window from its last flicker ends. Its
// heartbeats stop for three seconds, so its first normal heartbeat after the second stall arrives
// just after that window. The second stall was within flap_window of the last flicker and so counts
// as failed: the disk must still be down, waiting out slow_disk_window.
func TestAStallWithinFlapWindowOfAFlickerIsHeldEvenWhenWeighedLater(t *testing.T) {
	r, in := poolRun(t)
	r.run(sec)
	r.settle(in)
	r.flick(in)
	if n := r.ctl.Detector().Flicker(1, r.now).Count; n != 1 {
		t.Fatalf("after one stall disk 1 has %d flickers, want 1", n)
	}
	last := r.now
	r.run(chunkstore.FlapWindow - 2*sec)
	r.settle(in)
	stalled := r.now
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.settle(in)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatal("disk 1 is up after its second stall")
	}
	r.run(3*sec, 0)
	r.beat(0, 0, false)
	r.settle(in)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatalf("disk 1 is up %d s after its second stall, which began %d s after its last flicker (flap_window %d s), want it held as failed for slow_disk_window %d s",
			(r.now-stalled)/sec, (stalled-last)/sec, chunkstore.FlapWindow/sec, chunkstore.SlowDiskWindow/sec)
	}
}

// A disk slow for a whole slow_disk_window stays up while marking it down would leave a PG below
// min_live, and the pool reports it through Detector.Slow. A gap of more than two heartbeats in its
// latency figures restarts the slow window, so the next slow figure must not leave it reported as
// slow for a whole window until the new window has passed.
func TestASlowKeptDiskIsNotReportedAgainAfterAGapInItsFigures(t *testing.T) {
	r, in := poolRun(t)
	r.fail(2)
	r.settle(in)
	slow := func(withDisk1 bool) {
		var ls []chunkstore.Latency
		for id := range uint32(5) {
			if id == 0 && !withDisk1 {
				continue
			}
			l := core.Tick(100)
			if id == 0 {
				l = 2000
			}
			ls = append(ls, chunkstore.Latency{Disk: id + 1, Latency: l})
		}
		r.event(4, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Latencies: ls}))
	}
	for end := r.now + chunkstore.SlowDiskWindow + 2*sec; r.now < end; {
		r.run(sec)
		slow(true)
	}
	if !slices.Contains(r.ctl.Detector().Slow(), 1) {
		t.Fatalf("after a slow_disk_window with disk 2 down, Slow() is %v, want disk 1 kept", r.ctl.Detector().Slow())
	}
	for range 3 {
		r.run(sec)
		slow(false)
	}
	slow(true)
	if slices.Contains(r.ctl.Detector().Slow(), 1) {
		t.Fatalf("a slow figure after a 3 s gap restarted the window, yet Slow() still reports disk 1: %v", r.ctl.Detector().Slow())
	}
}

// A new leader has never heard node 4, whose disk is in the record, because node 4 reports only to the old leader.
// Node 2 reaches the new leader and keeps reporting, while nodes 3 and 5 reach it at S and then go silent, so the
// leader is cut off itself from S+2s to S+5s, which starts before the failover grace at S+3s. Node 4's disk is
// silent for node_down_after and is kept up only by that cut, so status must name it as doubted.
func TestASilentUnheardDiskKeptUpByACutIsNamedAsDoubted(t *testing.T) {
	says := func(n uint32) *NodeReport { return drives(n, 1, 1) }
	r, l := failedOver(t, says, false)
	c := r.hs[l].Control()
	if c == nil {
		t.Fatal("no leader after failover")
	}
	var id uint32
	c.EachDisk(func(d DiskEntry) {
		if d.Node == 4 {
			id = d.ID
		}
	})
	if id == 0 {
		t.Fatalf("the record has no disk of node 4: %+v", c.Disks())
	}
	beat := func(n uint32) {
		var m core.Msg
		if err := chunkstore.Attach(r.pool, &m, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: []chunkstore.DiskState{{Log: uint64(n) << 8}}}), core.NoBuf); err != nil {
			t.Fatal(err)
		}
		r.recvAt(l, core.NodeID{Node: n, Loop: 1}, m)
	}
	const sec = core.Tick(1_000_000)
	s := c.grace.Boot - 3*sec
	if r.now < s {
		r.run(s - r.now)
	}
	for _, n := range []uint32{2, 3, 5} {
		r.reportAt(l, says(n))
	}
	beat(2)
	for range 4 {
		r.run(sec)
		r.reportAt(l, says(2))
		beat(2)
		if c := r.hs[l].Control(); r.now < s+3*sec && c.Detector().Doubted(id, r.now) {
			t.Fatal("a disk the grace keeps up is named as kept up by the cut")
		}
	}
	c = r.hs[l].Control()
	if c == nil {
		t.Fatal("the leader lost its Control")
	}
	m, _ := c.Detector().Mark(id)
	if m == chunkstore.MarkUp && !c.Detector().Doubted(id, r.now) {
		t.Fatalf("disk %d of node 4, silent past the failover grace and kept up only by the leader's cut, is not named as doubted", id)
	}
}

// Every I/O of a pool hangs, as when the storage under its machines stops, and then fails on each disk, whose log fails with it
// and shows no late I/O any more. The pool shared the stall, so no disk is charged a flicker.
func TestAHangThePoolSharedIsNoFlickerOnceTheLogsFail(t *testing.T) {
	r, in := poolRun(t)
	r.run(sec)
	r.settle(in)
	for _, failed := range []bool{false, true} {
		for n := range uint32(5) {
			r.beat(n, map[bool]core.Tick{false: chunkstore.MemberTimeoutAfter}[failed], failed)
		}
		r.settle(in)
	}
	r.run(sec)
	r.settle(in)
	for id := uint32(1); id <= 5; id++ {
		if n := r.ctl.Detector().Flicker(id, r.now).Count; n != 0 {
			t.Errorf("disk %d has %d flickers after a hang of the whole pool, want none", id, n)
		}
	}
}

// Two disks of a pool, the second stalled and back a while ago: its log failing beside the first one's stall is no share of it,
// under one leader or when the leader changes between the two.
func TestAFailedLogIsNoShareOfAStall(t *testing.T) {
	for _, failover := range []bool{false, true} {
		r := newCtlRun(t, "a", "a", "b", "b", "b")
		in := &ControlInputs{Disks: disks(0, 1, 2, 3, 4)}
		s := spec(2, 16)
		s.DiskClass = "a"
		if err := r.ctl.SetPool(1, s, in.Disks); err != nil {
			t.Fatal(err)
		}
		r.settle(in)
		r.beat(1, chunkstore.MemberTimeoutAfter, false)
		r.run(30 * sec)
		r.settle(in)
		r.beat(1, 0, true)
		r.settle(in)
		if failover {
			at := r.ctl.recordAt
			r.failover()
			r.ctl.recordAt = at
			r.hearAll(1)
		}
		r.beat(0, chunkstore.MemberTimeoutAfter, false)
		r.settle(in)
		r.now += sec
		r.beat(0, 0, false)
		if n := r.ctl.Detector().Flicker(1, r.now).Count; n != 1 {
			t.Errorf("failover %v: disk 1 has %d flickers after one stall beside a failed log, want 1", failover, n)
		}
	}
}

// The record rounds the last flicker down to a second, past the start of a stall just after it.
func TestAStallJustAfterAFlickerAcrossAFailover(t *testing.T) {
	r, in := poolRun(t)
	r.run(sec)
	r.settle(in)
	r.flick(in)
	r.now += sec / 2
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.now += sec / 10
	r.settle(in)
	at := r.ctl.recordAt
	r.failover()
	r.ctl.recordAt = at
	r.now += sec / 2
	r.hearAll()
	st := r.ctl.det.Stalls(1, r.now)
	if st.Failed != chunkstore.FailedAgain {
		t.Errorf("a stall within flap_window of the last flicker is not named failed at the next leader: %+v", st)
	}
}
