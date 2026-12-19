package meta

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// sizedRun is a ctlRun whose nodes report a size for their disks, with pool 1 at rep replicas
// over disks ids, committed, then failed over.
func sizedRun(t *testing.T, rep int, ids ...uint32) (*ctlRun, func(nodes ...uint32)) {
	r := newCtlRun(t)
	sized := func(nodes ...uint32) {
		for _, n := range nodes {
			r.heartbeat(&NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Blocks: 1 << 28}}})
		}
	}
	sized(0, 1, 2, 3, 4)
	in := &ControlInputs{Disks: only(r.ctl.AppendDisks(nil), ids...)}
	if err := r.ctl.SetPool(1, spec(rep, 16), r.ctl.poolDisks(in.Disks)); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	return r, sized
}

func only(ds []chunkstore.Disk, ids ...uint32) []chunkstore.Disk {
	return slices.DeleteFunc(ds, func(d chunkstore.Disk) bool { return !slices.Contains(ids, d.ID) })
}

// A leader that took over answers a drain on three nodes under rep3 as one no disk can take before
// the nodes report the disks' sizes, since every disk of no known size holds the PG's other members.
func TestADrainOfRep3OnThreeNodesAfterAFailoverHasNoDestination(t *testing.T) {
	r, sized := sizedRun(t, 3, 1, 2, 3)
	r.failover()
	r.ctl.begin(r.now)
	err := r.ctl.Drainable(1, only(r.ctl.AppendDisks(nil), 1, 2, 3))
	t.Logf("before reports: %v", err)
	sized(0, 1, 2)
	if err2 := r.ctl.Drainable(1, only(r.ctl.AppendDisks(nil), 1, 2, 3)); !errors.Is(err2, ErrNoDestination) {
		t.Fatalf("after reports: %v", err2)
	}
	if !errors.Is(err, ErrNoDestination) {
		t.Fatalf("rep3 on three nodes before reports answered %v, though no unsized disk could take the member", err)
	}
}

// A down disk of no known size, under rep3 over disks 1 to 4, leaves the drain one no disk can take
// once disks 2 and 3 are sized, since its node may never report again.
func TestADownDiskOfNoKnownSizeHoldsNoDrainForItsSize(t *testing.T) {
	r, sized := sizedRun(t, 3, 1, 2, 3, 4)
	r.fail(4)
	in := &ControlInputs{Disks: only(r.ctl.AppendDisks(nil), 1, 2, 3, 4)}
	for range 5 {
		r.settle(in)
	}
	if m, _ := r.ctl.det.Mark(4); m != chunkstore.MarkDown {
		t.Fatalf("disk 4 is %v", m)
	}
	r.failover()
	r.ctl.begin(r.now)
	if m, _ := r.ctl.det.Mark(4); m != chunkstore.MarkDown {
		t.Fatalf("disk 4 after failover is %v", m)
	}
	t.Logf("before reports: %v", r.ctl.Drainable(1, only(r.ctl.AppendDisks(nil), 1, 2, 3, 4)))
	sized(0, 1, 2)
	if err := r.ctl.Drainable(1, only(r.ctl.AppendDisks(nil), 1, 2, 3, 4)); !errors.Is(err, ErrNoDestination) {
		t.Fatalf("disk 4 down and unsized: %v", err)
	}
}

// A disk up in the record whose node died before the leader took over holds a drain under rep3
// over disks 1 to 4 for its size only until the leader marks it down: then no disk can take it.
func TestADeadNodesDiskHoldsADrainForItsSizeOnlyUntilItIsMarkedDown(t *testing.T) {
	r, sized := sizedRun(t, 3, 1, 2, 3, 4)
	r.failover()
	delete(r.reports, 3)
	delete(r.reports, 4)
	sized(0, 1, 2)
	start := r.now
	var err error
	for r.now-start < 120*sec {
		err = r.ctl.Drainable(1, only(r.ctl.AppendDisks(nil), 1, 2, 3, 4))
		if !errors.Is(err, ErrSizeUnknown) {
			break
		}
		// run moves only the boot clock, and a new leader's grace ends on both.
		r.tick(sec)
		for n := range uint32(3) {
			r.heartbeat(new(r.reports[n]))
			r.beat(n, 0, false)
		}
		r.event(0, nil)
	}
	t.Logf("after %d s: %v", (r.now-start)/sec, err)
	if !errors.Is(err, ErrNoDestination) {
		t.Fatalf("a dead node's disk kept the drain at %v for %d s", err, (r.now-start)/sec)
	}
}

// Up disks of no known size of another class leave a drain no disk of the pool's class can take
// one no disk can take.
func TestADiskOfAnotherClassHoldsNoDrainForItsSize(t *testing.T) {
	r := newCtlRun(t, "ssd", "ssd", "ssd", "hdd", "hdd")
	sized := func(nodes ...uint32) {
		for _, n := range nodes {
			r.heartbeat(&NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Class: r.classOf(n), Blocks: 1 << 28}}})
		}
	}
	sized(0, 1, 2)
	in := &ControlInputs{Disks: r.ctl.AppendDisks(nil)}
	sp := spec(3, 16)
	sp.DiskClass = "ssd"
	if err := r.ctl.SetPool(1, sp, r.ctl.poolDisks(in.Disks)); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if err := r.ctl.Drainable(1, r.ctl.AppendDisks(nil)); !errors.Is(err, ErrNoDestination) {
		t.Fatalf("three ssd disks for rep3, hdd disks 4 and 5 unsized and up: %v", err)
	}
}

// A refill of a down node right after a failover is refused as one to repeat, not as one no disk
// can take, and status names no PG without a destination, until the nodes report the sizes.
func TestARefillAfterAFailoverWaitsForSizes(t *testing.T) {
	r, sized := sizedRun(t, 2, 1, 2, 3, 4, 5)
	r.fail(5)
	in := &ControlInputs{Disks: r.ctl.AppendDisks(nil)}
	for range 5 {
		r.settle(in)
	}
	r.failover()
	r.ctl.begin(r.now)
	before := r.ctl.Refill(r.now, 4, r.ctl.AppendDisks(nil))
	_, nowhere := r.ctl.NoDestination(5, r.ctl.AppendDisks(nil))
	sized(0, 1, 2, 3)
	if err := r.ctl.Refill(r.now, 4, r.ctl.AppendDisks(nil)); err != nil {
		t.Fatalf("after reports: %v", err)
	}
	if !errors.Is(before, ErrSizeUnknown) {
		t.Errorf("refill of node 4 before reports: %v", before)
	}
	if nowhere {
		t.Errorf("status's no_destination for down disk 5 before reports names a PG though four disks could take it")
	}
}

// A draining disk of no known size leaves a drain no other disk can take one no disk can take.
func TestADrainingDiskOfNoKnownSizeHoldsNoDrainForItsSize(t *testing.T) {
	r, sized := sizedRun(t, 3, 1, 2, 3, 4)
	if err := r.ctl.Drain(4, true); err != nil {
		t.Fatal(err)
	}
	in := &ControlInputs{Disks: only(r.ctl.AppendDisks(nil), 1, 2, 3, 4)}
	for range 5 {
		r.settle(in)
	}
	r.failover()
	r.ctl.begin(r.now)
	sized(0, 1, 2)
	if err := r.ctl.Drainable(1, only(r.ctl.AppendDisks(nil), 1, 2, 3, 4)); !errors.Is(err, ErrNoDestination) {
		t.Fatalf("disk 4 draining and unsized: %v", err)
	}
}

// The refusal to repeat names an up disk that will report its size, never a down or draining one.
func TestASizeRefusalNamesAnUpDiskThatWillReport(t *testing.T) {
	for _, down := range []bool{true, false} {
		r, sized := sizedRun(t, 2, 1, 2, 3, 4, 5)
		if down {
			r.fail(2)
		} else if err := r.ctl.Drain(2, true); err != nil {
			t.Fatal(err)
		}
		in := &ControlInputs{Disks: r.ctl.AppendDisks(nil)}
		for range 5 {
			r.settle(in)
		}
		r.failover()
		r.ctl.begin(r.now)
		sized(0)
		if err := r.ctl.Drainable(1, r.ctl.AppendDisks(nil)); !errors.Is(err, ErrSizeUnknown) || !strings.HasSuffix(err.Error(), "disk 3 has not reported its size") {
			t.Errorf("disk 2 down %v, else draining: %v", down, err)
		}
	}
}

// A refill under rep3 on three nodes after a failover is refused as one no disk can take before
// the nodes report, since no disk of no known size could take the member either.
func TestARefillOfRep3OnThreeNodesAfterAFailoverHasNoDisk(t *testing.T) {
	r, _ := sizedRun(t, 3, 1, 2, 3)
	r.fail(3)
	in := &ControlInputs{Disks: only(r.ctl.AppendDisks(nil), 1, 2, 3)}
	for range 5 {
		r.settle(in)
	}
	r.failover()
	r.ctl.begin(r.now)
	if err := r.ctl.Refill(r.now, 2, only(r.ctl.AppendDisks(nil), 1, 2, 3)); !errors.Is(err, ErrNoRefillDisk) {
		t.Fatalf("refill of node 2: %v", err)
	}
}
