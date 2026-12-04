package meta

import (
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// recoverAll reports every PG of pool 1 recovered at its current interval and commits it.
func (r *ctlRun) recoverAll(in *ControlInputs) {
	r.t.Helper()
	t := r.ctl.Table()
	for i, e := range t.Pools[0].PGs {
		r.ctl.Report(&chunkstore.Report{Recovered: []chunkstore.PGReport{{PGFields: chunkstore.PGFields{Epoch: t.Epoch, PG: core.PGID{Pool: 1, Index: uint32(i)}, Interval: e.Interval}, PGCount: uint32(len(t.Pools[0].PGs))}}})
	}
	r.settle(in)
}

// marksOf is the mark of each member on disk id in pool 1's PGs that hold it.
func marksOf(t *chunkstore.Table, id uint32) []chunkstore.Mark {
	var ms []chunkstore.Mark
	for _, e := range t.Pools[0].PGs {
		for _, m := range e.Members {
			if m.Disk == id {
				ms = append(ms, m.Mark)
			}
		}
	}
	return ms
}

func allMarked(t *testing.T, tb *chunkstore.Table, id uint32, want chunkstore.Mark) {
	t.Helper()
	ms := marksOf(tb, id)
	if len(ms) == 0 || slices.ContainsFunc(ms, func(m chunkstore.Mark) bool { return m != want }) {
		t.Fatalf("disk %d's members are marked %v, want each %d", id, ms, want)
	}
}

// The leader refuses a maintenance mark on a node it does not know, one with a disk down, and one
// that may hold a chunk's last clean copy, which a PG whose interval is not recorded recovered may,
// unless forced; it takes one on a node up whose PGs all recovered, and an end of no mark.
func TestMaintenanceRefusals(t *testing.T) {
	r, in := poolRun(t)
	if err := r.ctl.Maintenance(r.now, 9, AgeStep, false, false); !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("an unknown node: %v", err)
	}
	if err := r.ctl.Maintenance(r.now, 0, AgeStep, false, false); !errors.Is(err, ErrLastCleanCopy) {
		t.Fatalf("PGs not yet recovered: %v", err)
	}
	if err := r.ctl.Maintenance(r.now, 0, AgeStep, false, true); err != nil {
		t.Fatalf("forced: %v", err)
	}
	if err := r.ctl.Maintenance(r.now, 0, 0, true, false); err != nil {
		t.Fatal(err)
	}
	r.recoverAll(in)
	r.fail(2)
	r.settle(in)
	if err := r.ctl.Maintenance(r.now, 1, AgeStep, false, true); !errors.Is(err, ErrNodeNotUp) {
		t.Fatalf("a node with its disk down: %v", err)
	}
	if err := r.ctl.Maintenance(r.now, 1, 0, true, false); err != nil {
		t.Fatalf("an end of no mark: %v", err)
	}
	r.run(chunkstore.SlowDiskWindow + sec)
	r.settle(in)
	r.recoverAll(in)
	if err := r.ctl.Maintenance(r.now, 0, 3*AgeStep, false, false); err != nil {
		t.Fatalf("a node whose PGs recovered: %v", err)
	}
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	if d := r.disk(1); !d.Maint || d.MaintLeft != 3*AgeStep {
		t.Fatalf("disk 1 committed as %+v", d)
	}
	// The mark started new intervals, so no PG of them shows a clean copy off node 2 yet.
	if err := r.ctl.Maintenance(r.now, 2, AgeStep, false, false); !errors.Is(err, ErrLastCleanCopy) {
		t.Fatalf("a second node while the first is in maintenance: %v", err)
	}
}

// A maintenance mark is refused, forced or not, when a metadata group with a voter on the node
// would keep no majority of up voters: counted over the newest configuration a replica reports,
// so a replacement under way counts the voter it adds, and over the control-plane voters' hosts.
func TestMaintenanceRefusedOnGroupMajority(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	rep := func(id, at uint64, voters ...uint64) []ReplicaReport {
		return []ReplicaReport{{Group: 7, ID: id, ConfIndex: at, Voters: voters}}
	}
	// Replica 3 on node 2 is being replaced by replica 4 on node 3, whose node is silent.
	for n, reps := range map[uint32][]ReplicaReport{0: rep(1, 6, 1, 2, 4), 1: rep(2, 6, 1, 2, 4), 2: rep(3, 4, 1, 2, 3)} {
		nr := r.reports[n]
		nr.Replicas = reps
		r.reports[n] = nr
	}
	delete(r.reports, 3)
	r.run(chunkstore.NodeDownAfter+sec, 3)
	r.settle(in)
	r.recoverAll(in)
	if err := r.ctl.Maintenance(r.now, 0, AgeStep, false, true); !errors.Is(err, ErrGroupMajority) {
		t.Fatalf("group 7 with its new voter silent: %v", err)
	}
	r.reports[3] = NodeReport{Node: 3, Meta: true, Opened: []OpenedDisk{{Device: devOf(3), Log: logOf(3)}}, Replicas: rep(4, 6, 1, 2, 4)}
	r.run(sec)
	if err := r.ctl.Maintenance(r.now, 0, AgeStep, false, true); err != nil {
		t.Fatalf("group 7 with its new voter heard: %v", err)
	}
	if err := r.ctl.Maintenance(r.now, 0, 0, true, false); err != nil {
		t.Fatal(err)
	}
	ctl := []ReplicaReport{{Group: 1, ID: 1, ConfIndex: 2, Voters: []uint64{1, 2, 3}}}
	r.ctl.VoterReport(r.now, 0, ctl)
	ctl[0].ID = 2
	r.ctl.VoterReport(r.now, 1, ctl)
	if err := r.ctl.Maintenance(r.now, 0, AgeStep, false, true); !errors.Is(err, ErrGroupMajority) {
		t.Fatalf("the control-plane group with voter 3 unheard: %v", err)
	}
}

// An expired maintenance mark marks a silent node's members down at its deadline and not before,
// and refill_after counts from the expiry, not from when the node went silent.
func TestMaintenanceExpiry(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	deadline := r.now + 3*AgeStep
	if err := r.ctl.Maintenance(r.now, 0, 3*AgeStep, false, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	epoch := r.ctl.Table().Epoch
	r.run(deadline-sec-r.now, 0)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	if e := r.ctl.Table().Epoch; e != epoch && slices.ContainsFunc(marksOf(r.ctl.Table(), 1), func(m chunkstore.Mark) bool { return m != chunkstore.MarkMaint }) {
		t.Fatal("the silent node's members changed mark under maintenance")
	}
	r.run(sec, 0)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkDown)
	if d := r.disk(1); d.Maint {
		t.Fatalf("disk 1 committed as %+v after the deadline", d)
	}
	r.run(chunkstore.RefillAfter-sec, 0)
	r.settle(in)
	if members(r.ctl.Table(), 1) == 0 {
		t.Fatal("refilled before refill_after from the expiry")
	}
	r.run(2*sec, 0)
	r.settle(in)
	if n := members(r.ctl.Table(), 1); n != 0 {
		t.Fatalf("%d PGs keep disk 1 refill_after past the expiry", n)
	}
}

// leavingOn reports whether every PG of pool 1 naming disk id names it leaving.
func leavingOn(t *chunkstore.Table, id uint32) bool {
	return !slices.ContainsFunc(t.Pools[0].PGs, func(e chunkstore.PGEntry) bool {
		return slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk == id && !m.Leaving })
	})
}

// A hold is refused on a node it does not know, one up and one in maintenance; it keeps a down
// node's members past refill_after until it ends, but not a PG's below min_live past
// degraded_refill_after.
func TestHoldRefusals(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	if err := r.ctl.Hold(r.now, 9, AgeStep, false); !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("an unknown node: %v", err)
	}
	if err := r.ctl.Hold(r.now, 0, AgeStep, false); !errors.Is(err, ErrNodeNotDown) {
		t.Fatalf("a node up: %v", err)
	}
	if err := r.ctl.Maintenance(r.now, 0, 3*AgeStep, false, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.run(chunkstore.NodeDownAfter+sec, 0)
	if err := r.ctl.Hold(r.now, 0, AgeStep, false); !errors.Is(err, ErrNodeNotDown) {
		t.Fatalf("a node in maintenance: %v", err)
	}
	if err := r.ctl.Maintenance(r.now, 0, 0, true, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if err := r.ctl.Hold(r.now, 0, 20*AgeStep, false); err != nil {
		t.Fatalf("a node down: %v", err)
	}
	r.settle(in)
	if d := r.disk(1); !d.Hold || d.HoldLeft != 20*AgeStep {
		t.Fatalf("disk 1 committed as %+v", d)
	}
	r.run(chunkstore.RefillAfter+AgeStep, 0)
	r.settle(in)
	if members(r.ctl.Table(), 1) == 0 {
		t.Fatal("a held disk was refilled after refill_after")
	}
	r.fail(2)
	if err := r.ctl.Hold(r.now, 1, 20*AgeStep, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.run(chunkstore.DegradedRefillAfter+sec, 0, 1)
	r.settle(in)
	for i, e := range r.ctl.Table().Pools[0].PGs {
		both := 0
		for _, m := range e.Members {
			if (m.Disk == 1 || m.Disk == 2) && !m.Leaving {
				both++
			}
		}
		if both == 2 {
			t.Fatalf("PG %d below min_live keeps both held disks past degraded_refill_after: %+v", i, e.Members)
		}
	}
	if err := r.ctl.Hold(r.now, 0, 0, true); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if !leavingOn(r.ctl.Table(), 1) || r.disk(1).Hold {
		t.Fatalf("the hold's end refilled nothing: disk 1 %+v", r.disk(1))
	}
}

// A refill is refused on a node it does not know, one up, and one no eligible disk can take.
func TestRefillRefusals(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2)}
	if err := r.ctl.SetPool(1, spec(3, 8), in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if err := r.ctl.Refill(r.now, 9, in.Disks); !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("an unknown node: %v", err)
	}
	if err := r.ctl.Refill(r.now, 0, in.Disks); !errors.Is(err, ErrNodeNotDown) {
		t.Fatalf("a node up: %v", err)
	}
	r.fail(1)
	r.settle(in)
	if err := r.ctl.Refill(r.now, 0, in.Disks); !errors.Is(err, ErrNoRefillDisk) {
		t.Fatalf("three disks for rep3: %v", err)
	}
	in.Disks = disks(0, 1, 2, 3)
	if err := r.ctl.Refill(r.now, 0, in.Disks); err != nil {
		t.Fatalf("a fourth disk: %v", err)
	}
}

// Refill now refills a down node's members in the leader's next table, committing the age
// refill_after, and keeps each old member as a leaving member until its replacement recovers.
func TestRefillNowKeepsSources(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	r.fail(1)
	r.settle(in)
	n := members(r.ctl.Table(), 1)
	if err := r.ctl.Refill(r.now, 0, in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if !leavingOn(r.ctl.Table(), 1) || len(marksOf(r.ctl.Table(), 1)) != n || r.disk(1).Age != chunkstore.RefillAfter {
		t.Fatalf("after the refill disk 1 is %+v, in %d PGs of %d, leaving %v", r.disk(1), len(marksOf(r.ctl.Table(), 1)), n, leavingOn(r.ctl.Table(), 1))
	}
	r.recoverAll(in)
	if left := len(marksOf(r.ctl.Table(), 1)); left != 0 {
		t.Fatalf("%d PGs keep disk 1 once their replacements recovered", left)
	}
}

// A maintenance deadline and a hold survive a control-plane failover within an AgeStep, the time
// left being committed rounded down: the new leader ends each no earlier than an AgeStep before
// its deadline, and no later than the deadline plus the failover.
func TestDeadlinesSurviveFailover(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	r.fail(2)
	r.settle(in)
	maint, hold := r.now+10*AgeStep, r.now+20*AgeStep
	if err := r.ctl.Maintenance(r.now, 0, maint-r.now, false, true); err != nil {
		t.Fatal(err)
	}
	if err := r.ctl.Hold(r.now, 1, hold-r.now, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.run(5*AgeStep/2, 0, 1)
	r.settle(in)
	r.failover()
	r.hearAll()
	r.run(maint-AgeStep-sec-r.now, 0, 1)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	r.run(AgeStep+2*sec, 0, 1)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkDown)
	r.run(hold-AgeStep-sec-r.now, 0, 1)
	r.settle(in)
	if members(r.ctl.Table(), 2) == 0 {
		t.Fatal("the hold ended more than an AgeStep early")
	}
	r.run(AgeStep+2*sec, 0, 1)
	r.settle(in)
	if !leavingOn(r.ctl.Table(), 2) {
		t.Fatal("the hold outlived its deadline")
	}
}

// A drain is refused while placement finds no destination for some member of the disk, as on
// three nodes under rep3, and taken once a fourth disk can take them.
func TestDrainRefusedWithoutDestination(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2)}
	if err := r.ctl.SetPool(1, spec(3, 8), in.Disks); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if err := r.ctl.Drainable(1, in.Disks); !errors.Is(err, ErrNoDestination) {
		t.Fatalf("three disks for rep3: %v", err)
	}
	in.Disks = disks(0, 1, 2, 3)
	if err := r.ctl.Drainable(1, in.Disks); err != nil {
		t.Fatalf("a fourth disk: %v", err)
	}
}
