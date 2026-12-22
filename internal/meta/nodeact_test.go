package meta

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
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
	if err := r.ctl.Maintenance(r.now, 1, AgeStep, false, true); err != nil {
		t.Fatal(err)
	}
	if err := r.ctl.Maintenance(r.now, 0, AgeStep, false, true); !errors.Is(err, ErrGroupMajority) {
		t.Fatalf("group 7 with node 1 heard but in maintenance: %v", err)
	}
	if err := r.ctl.Maintenance(r.now, 1, 0, true, false); err != nil {
		t.Fatal(err)
	}
	ctl := []ReplicaReport{{Group: 1, ID: 1, ConfIndex: 2, Voters: []uint64{1, 2, 3}}}
	r.ctl.VoterReport(r.now, 0, 0, ctl)
	ctl[0].ID = 2
	r.ctl.VoterReport(r.now, 1, 0, ctl)
	if err := r.ctl.Maintenance(r.now, 0, AgeStep, false, true); !errors.Is(err, ErrGroupMajority) {
		t.Fatalf("the control-plane group with voter 3 unheard: %v", err)
	}
}

// A voter whose node is heard but whose replica halted, or holds no configuration as one no
// leader reached, counts down, and a group in a joint configuration, whose outgoing half no report
// carries, refuses every node hosting a replica of it: each refuses maintenance on node 0 forced.
func TestMaintenanceCountsHaltedBlankAndJointVoters(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(reps map[uint32]*NodeReport)
	}{
		{"healthy", func(map[uint32]*NodeReport) {}},
		{"halted", func(reps map[uint32]*NodeReport) { reps[1].Halts = []HaltReport{{Group: 7, ID: 2, Index: 5}} }},
		{"blank", func(reps map[uint32]*NodeReport) { reps[1].Replicas[0].Voters = nil }},
		{"joint", func(reps map[uint32]*NodeReport) { reps[2].Replicas[0].Joint, reps[2].Replicas[0].ConfIndex = true, 9 }},
	} {
		r, in := poolRun(t)
		r.recoverAll(in)
		reps := map[uint32]*NodeReport{}
		for n := range uint32(3) {
			nr := r.reports[n]
			nr.Replicas = []ReplicaReport{{Group: 7, ID: uint64(n + 1), ConfIndex: 4, Voters: []uint64{1, 2, 3}}}
			reps[n] = &nr
		}
		c.edit(reps)
		for n, nr := range reps {
			r.reports[n] = *nr
		}
		r.run(sec)
		err := r.ctl.Maintenance(r.now, 0, AgeStep, false, true)
		if (c.name == "healthy") != (err == nil) || err != nil && !errors.Is(err, ErrGroupMajority) {
			t.Fatalf("%s: %v", c.name, err)
		}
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
	var m Membership
	r.ctl.Membership(lease.Time{}, &m, func(*DiskEntry) (core.NodeID, bool) { return core.NodeID{}, true })
	if !slices.Equal(m.Maint, []uint32{0}) {
		t.Fatalf("the membership names %v in maintenance, not node 0", m.Maint)
	}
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
	if d := r.disk(1); d.Maint || len(r.ctl.Maintained(nil)) != 0 {
		t.Fatalf("disk 1 committed as %+v after the deadline, nodes %v in maintenance", d, r.ctl.Maintained(nil))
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

// A node action's preview is the PG changes of the table the leader then commits for it, and
// changes nothing itself: a maintenance mark's members marked maint, its end's marked up, and a
// refill's replacements beside the members leaving.
func TestPreviewIsNextTable(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	next := func(a *Admin) {
		t.Helper()
		prev := *r.ctl.Table()
		p, err := r.ctl.Preview(r.now, a, in.Disks)
		if err != nil {
			t.Fatal(err)
		}
		for r.settle(in) {
		}
		if r.ctl.Table().Epoch != prev.Epoch {
			t.Fatalf("the preview of %+v committed a table", a)
		}
		if err := r.ctl.act(r.now, a, in.Disks); err != nil {
			t.Fatal(err)
		}
		for r.ctl.Table().Epoch == prev.Epoch && r.settle(in) {
		}
		if got := chunkstore.MakeDelta(&prev, r.ctl.Table()); len(p.Entries) == 0 || !reflect.DeepEqual(got, p) {
			t.Fatalf("%+v previewed %+v, committed %+v", a, p, got)
		}
	}
	next(&Admin{Op: AdminMaintenance, Node: 0, For: 10 * AgeStep})
	next(&Admin{Op: AdminMaintenance, Node: 0, End: true})
	r.fail(1)
	r.settle(in)
	next(&Admin{Op: AdminRefill, Node: 0})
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
	r.hearAll(0, 1)
	r.run(maint-AgeStep-sec-r.now, 0, 1)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	r.run(AgeStep+2*sec, 0, 1)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkDown)
	r.run(AgeStep, 0, 1)
	r.settle(in)
	r.failover()
	r.hearAll(0, 1)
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

// A new leader that has not heard the disks' sizes yet refuses a drain as one to repeat, not as
// one no disk can take, and takes it once their nodes report.
func TestDrainAfterFailoverWaitsForSizes(t *testing.T) {
	r := newCtlRun(t)
	sized := func(nodes ...uint32) {
		for _, n := range nodes {
			r.heartbeat(&NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n), Blocks: 1 << 28}}})
		}
	}
	sized(0, 1, 2, 3, 4)
	in := &ControlInputs{Disks: r.ctl.AppendDisks(nil)}
	if err := r.ctl.SetPool(1, spec(2, 16), r.ctl.poolDisks(in.Disks)); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.failover()
	r.ctl.begin(r.now)
	if err := r.ctl.Drainable(1, r.ctl.AppendDisks(nil)); !errors.Is(err, ErrSizeUnknown) {
		t.Fatalf("before any node reported to the new leader: %v", err)
	}
	sized(0, 1, 2, 3, 4)
	if err := r.ctl.Drainable(1, r.ctl.AppendDisks(nil)); err != nil {
		t.Fatalf("once every node reported: %v", err)
	}
}

// drive steps the leader holding its lease up to n times, answering each proposal whether it
// commits or fails its checks.
func (r *ctlRun) drive(n int) {
	r.t.Helper()
	for range n {
		if !r.propose(&ControlInputs{Now: r.now, Raw: r.raw, Leased: true}) {
			continue
		}
		r.answer()
		r.c.agree()
	}
}

// outRun is a ctlRun whose node 3 started a session that was then fenced and acknowledged, so it
// left the table, and whose disk 4, node 3's, is down.
func outRun(t *testing.T) *ctlRun {
	r := newCtlRun(t)
	r.ctl.StartSession(3, 7)
	first := r.sessStep().Started[0].ID
	r.fail(4)
	if err := r.ctl.OutOfService(r.now, 3, false); !errors.Is(err, ErrSessionsLive) {
		t.Fatalf("a live session: %v", err)
	}
	for !r.fenced(first) {
		r.tick(sec)
		r.sessStep()
	}
	if err := r.ctl.OutOfService(r.now, 3, false); !errors.Is(err, ErrSessionsLive) {
		t.Fatalf("a fence not acknowledged: %v", err)
	}
	for _, n := range []uint32{0, 1, 2, 4} {
		nr := r.reports[n]
		nr.Sessions = r.ctl.SessionTable().Version
		r.heartbeat(&nr)
	}
	r.drive(4)
	if !fencedAll(r.ctl.SessionTable(), 3) {
		t.Fatalf("the fence was not acknowledged: %+v", *r.ctl.SessionTable())
	}
	return r
}

// The leader refuses a node's out-of-service fact while a disk of it is up, a session of it live,
// or fenced with its fence not yet acknowledged, and commits it once the fence is acknowledged.
func TestOutOfServiceNeedsAcknowledgedFence(t *testing.T) {
	r := outRun(t)
	if err := r.ctl.OutOfService(r.now, 2, false); !errors.Is(err, ErrNodeNotDown) {
		t.Fatalf("a node with its disk up: %v", err)
	}
	if err := r.ctl.OutOfService(r.now, 3, false); err != nil {
		t.Fatal(err)
	}
	r.drive(2)
	if err := r.ctl.Drain(1, true); err != nil {
		t.Fatal(err)
	}
	r.drive(2)
	if got := r.ctl.OutOfServiceNodes(); !slices.Equal(got, []uint32{3}) || r.ctl.OutOfServiceStaged(3, true) || !r.disk(1).Drain {
		t.Fatalf("out of service after a table commit: %v", got)
	}
	if err := r.ctl.OutOfService(r.now, 3, true); err != nil {
		t.Fatal(err)
	}
	r.drive(2)
	if got := r.ctl.OutOfServiceNodes(); len(got) != 0 {
		t.Fatalf("out of service after the end: %v", got)
	}
}

// A node out of service gets no new session: the leader refuses its start, and a start a leader
// that has not seen the fact staged fails its Txn's check of the node's fact; planted without
// that check, it starts, and planted to take the start, the leader starts one.
func TestOutOfServiceRefusesStarts(t *testing.T) {
	r := outRun(t)
	r.ctl.plant.acceptOutStart = true
	if err := r.ctl.OutOfService(r.now, 3, false); err != nil {
		t.Fatal(err)
	}
	r.drive(2)
	if !r.ctl.StartSession(3, 8) {
		t.Fatal("planted, the leader refused the start")
	}
	r.drive(2)
	if fencedAll(r.ctl.SessionTable(), 3) {
		t.Fatal("planted, the leader started no session")
	}
	for _, planted := range []bool{false, true} {
		r := outRun(t)
		stale := r.load(r.l)
		stale.plant.startNoFactCheck = planted
		if err := r.ctl.OutOfService(r.now, 3, false); err != nil {
			t.Fatal(err)
		}
		r.drive(2)
		if r.ctl.StartSession(3, 8) {
			t.Fatal("the leader took a start from a node out of service")
		}
		if !stale.StartSession(3, 9) {
			t.Fatal("a stale leader refused the start")
		}
		r.ctl = stale
		r.drive(4)
		live := !fencedAll(r.ctl.SessionTable(), 3)
		if live != planted {
			t.Fatalf("planted %v: a session of node 3 live %v, table %+v", planted, live, *r.ctl.SessionTable())
		}
	}
}

// A start that commits between the leader's check of the node's sessions and its fact's commit
// fails the fact's check of the session table's head, and the fact, checked again, is refused;
// planted without that check, the fact commits beside the live session.
func TestOutOfServiceFailsOnRacingStart(t *testing.T) {
	for _, planted := range []bool{false, true} {
		r := outRun(t)
		mine, other := r.ctl, r.load(r.l)
		mine.plant.factNoHeadCheck = planted
		if err := mine.OutOfService(r.now, 3, false); err != nil {
			t.Fatal(err)
		}
		other.StartSession(3, 9)
		r.ctl = other
		r.drive(2)
		r.ctl = mine
		r.drive(4)
		if fencedAll(other.SessionTable(), 3) {
			t.Fatal("the racing start did not commit")
		}
		out := slices.Contains(r.ctl.OutOfServiceNodes(), 3)
		if out != planted || !planted && (fencedAll(r.ctl.SessionTable(), 3) || r.ctl.OutOfServiceStaged(3, true)) {
			t.Fatalf("planted %v: out of service %v beside node 3's sessions %+v", planted, out, *r.ctl.SessionTable())
		}
	}
}

// audits is every audit entry the leader's replica holds, oldest first, with its sequence numbers.
func (r *ctlRun) audits() ([]uint64, [][]byte) {
	r.t.Helper()
	var seqs []uint64
	var vs [][]byte
	k := ctlKey(CtlAudit, nil)
	for start := k; ; {
		var res ScanResult
		if err := r.c.n[r.l].s.State().Scan(start, PrefixEnd(k), 1<<16, &res); err != nil {
			r.t.Fatal(err)
		}
		for _, kv := range res.KVs {
			seqs, vs = append(seqs, bigEndian.Uint64(kv.Key[2:])), append(vs, slices.Clone(kv.Value))
		}
		if !res.More {
			return seqs, vs
		}
		start = append(slices.Clone(res.KVs[len(res.KVs)-1].Key), 0)
	}
}

// An audit entry exists exactly when its command's change committed: none for a staged change
// whose commit failed, one once it commits, none for a command whose state already held; past
// MaxAudit the oldest goes in the Txn that adds one.
func TestAuditEntryWithCommit(t *testing.T) {
	r, in := failedDeclarationAudited(t)
	if seqs, _ := r.audits(); len(seqs) != 0 {
		t.Fatalf("entries %v after a failed commit", seqs)
	}
	r.settle(in)
	seqs, vs := r.audits()
	want := appendAudit(nil, &AuditInfo{At: 7, Command: "disk lost", Args: "1", Operator: "ops"}, "")
	if len(seqs) != 1 || !bytes.Equal(vs[0], want) {
		t.Fatalf("entries %v %q after the commit", seqs, vs)
	}
	if got, err := r.ctl.AuditTail(r.c.n[r.l].s.State(), 16, nil); err != nil || !slices.Equal(got, []AuditEntry{{Seq: seqs[0], At: 7, Command: "disk lost", Args: "1", Operator: "ops"}}) {
		t.Fatalf("the audit tail reads %+v (%v)", got, err)
	}
	undrain := Admin{Op: AdminUndrain, Disk: 4}
	r.ctl.Audit(&undrain, chunkstore.Pool{}, "")
	r.settle(in)
	if seqs, _ := r.audits(); len(seqs) != 1 {
		t.Fatalf("an undrain of a disk not drained wrote entries %v", seqs)
	}
	for i := range MaxAudit + 1 {
		a := Admin{Op: AdminDrain, Disk: 4, Audit: AuditInfo{At: uint64(i)}}
		if i%2 == 1 {
			a.Op = AdminUndrain
		}
		if err := r.ctl.Drain(4, a.Op == AdminDrain); err != nil {
			t.Fatal(err)
		}
		r.ctl.Audit(&a, chunkstore.Pool{}, "")
		for r.settle(in) {
		}
	}
	if seqs, _ := r.audits(); len(seqs) != MaxAudit || seqs[0] != 2 || seqs[len(seqs)-1] != MaxAudit+1 {
		t.Fatalf("%d entries from %d to %d", len(seqs), seqs[0], seqs[len(seqs)-1])
	}
	if got, err := r.ctl.AuditTail(r.c.n[r.l].s.State(), 2, nil); err != nil || len(got) != 2 || got[0].Seq != MaxAudit || got[1].Seq != MaxAudit+1 || got[1].At != MaxAudit {
		t.Fatalf("the newest two entries read %+v (%v)", got, err)
	}
	r.failover()
	a := Admin{Op: AdminUndrain, Disk: 4, Audit: AuditInfo{At: 9}}
	if err := r.ctl.Drain(4, false); err != nil {
		t.Fatal(err)
	}
	r.ctl.Audit(&a, chunkstore.Pool{}, "")
	r.settle(in)
	if seqs, _ := r.audits(); len(seqs) != MaxAudit || seqs[0] != 3 || seqs[len(seqs)-1] != MaxAudit+2 {
		t.Fatalf("after a failover %d entries from %d to %d", len(seqs), seqs[0], seqs[len(seqs)-1])
	}
}

// failedDeclarationAudited is failedDeclaration with the declaration's audit entry staged.
func failedDeclarationAudited(t *testing.T) (*ctlRun, *ControlInputs) {
	r, in := poolRun(t)
	delete(r.reports, 0)
	r.run(chunkstore.NodeDownAfter, 0)
	r.settle(in)
	mine, other := r.ctl, r.load(r.l)
	if err := mine.Lost(r.now, 1); err != nil {
		t.Fatal(err)
	}
	mine.Audit(&Admin{Op: AdminLost, Disk: 1, Audit: AuditInfo{At: 7, Command: "disk lost", Args: "1", Operator: "ops"}}, chunkstore.Pool{}, "")
	if err := other.Drain(3, true); err != nil {
		t.Fatal(err)
	}
	r.ctl = other
	r.settle(in)
	r.ctl = mine
	if !r.propose(in) {
		t.Fatal("nothing proposed")
	}
	if a := r.answer(); a.Result.FailedCheck < 0 {
		t.Fatalf("a raced commit answered %+v", a)
	}
	return r, in
}

// An audit entry fits MaxValue whatever its arguments, which it cuts.
func TestAuditEntryFitsMaxValue(t *testing.T) {
	long := AuditInfo{At: 1 << 40, Command: "node maintenance", Args: strings.Repeat("x", 3*MaxValue), Operator: "ops@host"}
	e := appendAudit(nil, &long, "forced past: the node may hold a chunk's last clean copy")
	if len(e) > MaxValue || !bytes.Contains(e, []byte("ops@host")) || !bytes.Contains(e, []byte("forced past")) {
		t.Fatalf("an entry of %d bytes: %q", len(e), e)
	}
	big := strings.Repeat("y", 2*MaxValue)
	if e := appendAudit(nil, &AuditInfo{Command: big, Args: "2", Operator: big}, ""); len(e) > MaxValue {
		t.Fatalf("an entry of %d bytes with a long command and operator", len(e))
	}
	short := AuditInfo{Command: "node hold", Args: "2 --for 1h", Operator: "ops"}
	if e := appendAudit(nil, &short, ""); !bytes.Contains(e, []byte("2 --for 1h")) {
		t.Fatalf("short arguments cut: %q", e)
	}
}

// A node action over the wire is answered once it commits, with its audit entry in the same Txn;
// a refused one is answered at once and writes none.
func TestANodeActionOverTheWireIsAnsweredOnceItCommits(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.run(StepInterval * 3)
	r.answers()
	r.admin(1, Admin{Op: AdminHold, Node: 9, For: AgeStep})
	if got := r.answers(); len(got[1]) != 1 || !strings.Contains(got[1][0].Refused, ErrUnknownNode.Error()) {
		t.Fatalf("a hold of an unknown node answered %+v", got)
	}
	r.admin(2, Admin{Op: AdminOutOfService, Node: 9, Audit: AuditInfo{At: 3, Command: "node out-of-service", Args: "9", Operator: "ops"}})
	if got := r.answers(); len(got) != 0 {
		t.Fatalf("answered before the fact committed: %+v", got)
	}
	r.run(StepInterval * 5)
	if got := r.answers(); len(got[2]) != 1 || got[2][0].Refused != "" {
		t.Fatalf("answered %+v", got)
	}
	v, ok := r.h.Shard().State().Tree().Get(auditKey(0))
	if !slices.Equal(r.h.Control().OutOfServiceNodes(), []uint32{9}) || !ok || !bytes.Contains(v, []byte("node out-of-service")) {
		t.Fatalf("out of service %v, audit entry %q", r.h.Control().OutOfServiceNodes(), v)
	}
}

// A table over one Txn's budget leaves room for the audit entries the Txn carries, so a command
// staged beside a disk's down marks in 16,384 PGs commits within max_ctl_txn_bytes.
func TestAuditEntriesFitATableOverItsBudget(t *testing.T) {
	r := newCtlRun(t)
	in := &ControlInputs{Disks: disks(0, 1, 2, 3)}
	for id := range core.PoolID(3) {
		if err := r.ctl.SetPool(id+1, spec(3, 1<<13), in.Disks); err != nil {
			t.Fatal(err)
		}
		r.step(in)
	}
	if err := r.ctl.Drain(3, true); err != nil {
		t.Fatal(err)
	}
	r.ctl.Audit(&Admin{Op: AdminDrain, Disk: 3, Audit: AuditInfo{Command: "disk drain", Args: strings.Repeat("x", MaxValue), Operator: "ops"}}, chunkstore.Pool{}, "")
	r.fail(1)
	for txns := 0; r.settle(in); txns++ {
		if n, err := r.txn.Check(); err != nil || n > MaxCtlTxnBytes {
			t.Fatalf("Txn %d of %d bytes: %v", txns, n, err)
		}
	}
	if r.ctl.auditHi != 1 {
		t.Fatalf("%d audit entries", r.ctl.auditHi)
	}
}

// A new deadline for a node already in maintenance or held is a change: it is answered once the
// record commits it, with its audit entry.
func TestANewDeadlineCommitsWithItsEntry(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	if err := r.ctl.Maintenance(r.now, 0, 3*AgeStep, false, false); err != nil {
		t.Fatal(err)
	}
	for r.settle(in) {
	}
	a := Admin{Op: AdminMaintenance, Node: 0, For: 30 * AgeStep, Audit: AuditInfo{At: 1}}
	if err := r.ctl.Maintenance(r.now, 0, a.For, false, false); err != nil {
		t.Fatal(err)
	}
	r.ctl.Audit(&a, chunkstore.Pool{}, "")
	if done, _ := r.ctl.nodeSettled(&a); done {
		t.Fatal("a new deadline settled before it committed")
	}
	for r.settle(in) {
	}
	if d := r.disk(1); d.MaintLeft < 29*AgeStep {
		t.Fatalf("disk 1 committed as %+v", d)
	}
	if seqs, _ := r.audits(); len(seqs) != 1 {
		t.Fatalf("entries %v", seqs)
	}
	if done, _ := r.ctl.nodeSettled(&a); !done {
		t.Fatal("the new deadline committed and did not settle")
	}
}
