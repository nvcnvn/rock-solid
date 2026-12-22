package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// maintained is a poolRun with node 0 in maintenance for 30 AgeSteps, its record just written, so
// for an AgeStep nothing but a change of the node's own is.
func maintained(t *testing.T) (*ctlRun, *ControlInputs) {
	r, in := poolRun(t)
	r.recoverAll(in)
	if err := r.ctl.Maintenance(r.now, 0, 30*AgeStep, false, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.run(sec)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	return r, in
}

// secs runs d a second at a time on both clocks, committing after each, with the nodes skip silent.
func (r *ctlRun) secs(in *ControlInputs, d core.Tick, skip ...uint32) {
	r.t.Helper()
	for end := r.now + d; r.now < end; {
		r.raw += sec
		r.run(sec, skip...)
		r.settle(in)
	}
}

// back commits after one more second in which every node heartbeats, and fails unless node 0's mark
// ended with its members up.
func (r *ctlRun) back(in *ControlInputs) {
	r.t.Helper()
	r.run(sec)
	r.settle(in)
	allMarked(r.t, r.ctl.Table(), 1, chunkstore.MarkUp)
	if d := r.disk(1); d.Maint || !d.Up || len(r.ctl.Maintained(nil)) != 0 {
		r.t.Fatalf("disk 1 is back and committed as %+v, nodes %v in maintenance", d, r.ctl.Maintained(nil))
	}
}

// A node silent for node_down_after under its maintenance mark ends the mark with its first
// heartbeat that shows nothing wrong: one that shows its disk stalled does not, nor does the
// silence itself.
func TestMaintenanceEndsWhenTheNodeIsBack(t *testing.T) {
	r, in := maintained(t)
	r.run(chunkstore.NodeDownAfter+2*AgeStep, 0)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	r.now += sec
	nr := r.reports[0]
	r.heartbeat(&nr)
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	r.back(in)
	if n := members(r.ctl.Table(), 1); n == 0 {
		t.Fatal("the node's members were refilled")
	}
}

// A node that never goes silent for node_down_after keeps its mark, though its daemon restarts
// within it or its disk stalls and recovers, until the operator ends it or its deadline.
func TestMaintenanceHoldsWhileTheNodeStaysUp(t *testing.T) {
	for _, end := range []bool{true, false} {
		r, in := maintained(t)
		deadline := r.now + 30*AgeStep - sec
		r.run(chunkstore.NodeDownAfter-sec, 0)
		r.run(sec)
		r.beat(0, chunkstore.MemberTimeoutAfter, false)
		r.settle(in)
		if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
			t.Fatal("the stall marked nothing down")
		}
		r.run(chunkstore.SlowDiskWindow + sec)
		r.settle(in)
		if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkUp {
			t.Fatal("the stall over, the detector holds the disk down")
		}
		allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
		if end {
			if err := r.ctl.Maintenance(r.now, 0, 0, true, false); err != nil {
				t.Fatal(err)
			}
		} else {
			r.run(deadline - sec - r.now)
			r.settle(in)
			allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
		}
		r.back(in)
	}
}

// The end by return starts a new interval of every PG with a member on the node and of no other, so
// a request, lease or report of a node holding the old table names an interval that has passed.
func TestMaintenanceReturnStartsInterval(t *testing.T) {
	r, in := maintained(t)
	r.run(chunkstore.NodeDownAfter+sec, 0)
	r.settle(in)
	was := *r.ctl.Table()
	r.back(in)
	now := r.ctl.Table()
	for i, e := range now.Pools[0].PGs {
		want := was.Pools[0].PGs[i].Interval
		if slices.ContainsFunc(e.Members, func(m chunkstore.Member) bool { return m.Disk == 1 }) {
			want++
		}
		if e.Interval != want {
			t.Errorf("PG %d, on %+v, is in interval %d after the return, not %d", i, e.Members, e.Interval, want)
		}
	}
	if now.Epoch != was.Epoch+1 {
		t.Errorf("the return took the table from epoch %d to %d", was.Epoch, now.Epoch)
	}
}

// A return ends the mark at a leader that took over while the node was away: one whose record has
// the disk silent, though it holds a disk in maintenance up, at once, and one whose record does not,
// once the node was silent for node_down_after to it too. Until its heartbeat the mark stays.
func TestMaintenanceReturnSurvivesFailover(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		r, in := maintained(t)
		if recorded {
			r.run(chunkstore.NodeDownAfter+sec, 0)
			r.settle(in)
		} else {
			r.run(2*sec, 0)
		}
		if d := r.disk(1); !d.Up || (d.Cause == chunkstore.DownSilent) != recorded {
			t.Fatalf("disk 1 is committed as %+v", d)
		}
		r.failover()
		r.hearAll(0)
		if !recorded {
			for end := r.now + MoveAfter + chunkstore.RetryAfter + chunkstore.NodeDownAfter + 2*sec; r.now < end; {
				r.raw += sec
				r.run(sec, 0)
			}
		}
		r.settle(in)
		allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
		r.back(in)
	}
}

// A leader that reads its state again before the silence committed starts a detector that has heard
// no disk yet: the mark waits for the node's heartbeat there too.
func TestMaintenanceWaitsForAHeartbeatAfterAReload(t *testing.T) {
	r, in := maintained(t)
	r.run(chunkstore.NodeDownAfter+sec, 0)
	r.ctl.det = nil
	r.run(sec, 0)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	r.back(in)
}

// A disk that stalled before its node went silent was silent all the same: a leader that takes over
// while the node is away ends the mark at its return.
func TestMaintenanceReturnAfterAStallSurvivesFailover(t *testing.T) {
	r, in := maintained(t)
	r.now += sec
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	r.settle(in)
	r.secs(in, chunkstore.NodeDownAfter+2*sec, 0)
	r.failover()
	r.hearAll(0)
	r.settle(in)
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	r.back(in)
}

// A probe that went unanswered while its node heartbeats is no silence: the mark stays, also at a
// leader that takes over with the disk down for it.
func TestMaintenanceHoldsAfterAnUnansweredProbe(t *testing.T) {
	for _, failover := range []bool{false, true} {
		r, in := maintained(t)
		r.event(1, chunkstore.AppendMemberTimeout(nil, &chunkstore.MemberTimeout{ID: 1, PG: chunkstore.PGFields{PG: core.PGID{Pool: 1}, Epoch: 1, Interval: 1}, Disk: 1}))
		for i := 0; ; i++ {
			if m, _ := r.ctl.Detector().Mark(1); m == chunkstore.MarkDown {
				break
			}
			if i == 10 {
				t.Fatal("the probe marked nothing down")
			}
			r.run(sec)
		}
		r.settle(in)
		if failover {
			r.failover()
			r.hearAll()
		}
		r.secs(in, 5*sec)
		allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
	}
}

// Only silence under the mark counts: a node away and back before it was marked, whose disk then
// stalls and recovers, keeps its mark.
func TestMaintenanceHoldsAfterAnEarlierSilence(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	r.secs(in, chunkstore.NodeDownAfter+sec, 0)
	r.secs(in, sec)
	r.recoverAll(in)
	if err := r.ctl.Maintenance(r.now, 0, 30*AgeStep, false, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	r.now += sec
	r.beat(0, chunkstore.MemberTimeoutAfter, false)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkDown {
		t.Fatal("the stall marked nothing down")
	}
	r.secs(in, chunkstore.SlowDiskWindow+sec)
	if m, _ := r.ctl.Detector().Mark(1); m != chunkstore.MarkUp {
		t.Fatal("the stall over, the detector holds the disk down")
	}
	allMarked(t, r.ctl.Table(), 1, chunkstore.MarkMaint)
}

// twoDisks is maintained with a second disk on node 0, disk 6, in maintenance too and with no
// member; beat heartbeats for the node with it, failed or not, and without it.
func twoDisks(t *testing.T) (r *ctlRun, in *ControlInputs, beat func(second, failed bool)) {
	r, in = maintained(t)
	const log = 0xff
	nr := r.reports[0]
	nr.Opened = append(slices.Clone(nr.Opened), OpenedDisk{Device: 0xee, Log: log})
	if err := r.ctl.Maintenance(r.now, 0, 0, true, false); err != nil {
		t.Fatal(err)
	}
	r.heartbeat(&nr)
	r.settle(in)
	beat = func(second, failed bool) {
		ds := []chunkstore.DiskState{{Log: logOf(0)}}
		if second {
			ds = append(ds, chunkstore.DiskState{Log: log, Failed: failed})
		}
		r.event(0, chunkstore.AppendReport(nil, &chunkstore.Report{ID: 1, Disks: ds}))
	}
	beat(true, false)
	if err := r.ctl.Maintenance(r.now, 0, 30*AgeStep, false, true); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if len(r.ctl.Disks()) != 6 || !r.disk(1).Maint || !r.disk(6).Maint || names(r.ctl.Table(), 6, true) {
		t.Fatalf("not two disks in maintenance, the second with no member: %+v", r.ctl.Disks())
	}
	return r, in, beat
}

// Each disk ends its own mark: one that did not come back with its node stays in maintenance.
func TestMaintenanceEndsForTheDiskThatIsBack(t *testing.T) {
	r, in, beat := twoDisks(t)
	r.secs(in, chunkstore.NodeDownAfter+sec, 0)
	for range 20 {
		r.secs(in, sec, 0)
		beat(false, false)
		r.settle(in)
	}
	if r.disk(1).Maint || !r.disk(6).Maint {
		t.Fatalf("disk 1 is back and disk 6 is not, committed as %+v and %+v", r.disk(1), r.disk(6))
	}
}

// A disk down in the record keeps the cause it is down for though its node then went silent under a
// mark: a failed one waits out slow_disk_window at the next leader too.
func TestMaintenanceKeepsAFailedDisksCause(t *testing.T) {
	r, in, beat := twoDisks(t)
	r.now += sec
	beat(true, true)
	r.settle(in)
	r.secs(in, chunkstore.NodeDownAfter+sec, 0)
	r.failover()
	if d := r.disk(6); d.Up || d.Cause != chunkstore.DownLog {
		t.Fatalf("disk 6, failed and then silent, is committed as %+v", d)
	}
}

// A hold ends once its node is back, also at a leader that took over meanwhile, so the node's next
// failure refills after refill_after.
func TestHoldEndsWhenTheNodeIsBack(t *testing.T) {
	for _, failover := range []bool{false, true} {
		r, in := poolRun(t)
		r.recoverAll(in)
		r.run(chunkstore.NodeDownAfter+sec, 0)
		r.settle(in)
		if err := r.ctl.Hold(r.now, 0, 60*AgeStep, false); err != nil {
			t.Fatal(err)
		}
		r.settle(in)
		if failover {
			r.failover()
			r.hearAll(0)
		}
		r.run(chunkstore.RefillAfter+AgeStep, 0)
		r.settle(in)
		if members(r.ctl.Table(), 1) == 0 || !r.disk(1).Hold {
			t.Fatalf("a held disk was refilled, or its hold ended while it was down: %+v", r.disk(1))
		}
		r.back(in)
		if r.disk(1).Hold {
			t.Fatalf("the node is back and its disk held: %+v", r.disk(1))
		}
		r.recoverAll(in)
		r.run(chunkstore.NodeDownAfter+chunkstore.RefillAfter+2*sec, 0)
		r.settle(in)
		if n := members(r.ctl.Table(), 1); n != 0 {
			t.Fatalf("%d PGs keep disk 1 refill_after past its next failure", n)
		}
	}
}

// A hold ends at any return: one taken on a disk down for a failed log, whose node never went silent,
// ends once the disk is up again.
func TestHoldEndsAfterAFailedLog(t *testing.T) {
	r, in := poolRun(t)
	r.recoverAll(in)
	r.fail(1)
	r.settle(in)
	if err := r.ctl.Hold(r.now, 0, 60*AgeStep, false); err != nil {
		t.Fatal(err)
	}
	r.settle(in)
	if !r.disk(1).Hold {
		t.Fatal("no hold taken")
	}
	r.secs(in, chunkstore.SlowDiskWindow+2*sec)
	if d := r.disk(1); !d.Up || d.Hold {
		t.Fatalf("the disk is back, committed as %+v", d)
	}
}
