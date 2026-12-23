package meta

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

const tenth = sec / 10

// quietLead is a new leader at 100 s whose voter last heard node 4 silentFor earlier.
func quietLead(t *testing.T, silentFor core.Tick) *ctlRun {
	r := newCtlRun(t)
	r.now, r.raw = 100*sec, 100*sec
	r.ctl = r.load(r.l)
	r.ctl.quiet = []quietNode{{4, lease.Time{Boot: r.now - silentFor, Raw: r.raw - silentFor}}}
	r.hearAllBut(4)
	return r
}

// failCommit has the leader propose something the group refuses unapplied, as an overloaded replica does: its detector
// starts again.
func (r *ctlRun) failCommit() {
	r.t.Helper()
	if err := r.ctl.Drain(1, true); err != nil {
		r.t.Fatal(err)
	}
	r.token++
	var out ControlOutput
	if err := r.ctl.Step(&ControlInputs{Now: r.now, Raw: r.raw}, r.token, &out); err != nil || !out.Propose {
		r.t.Fatalf("nothing proposed: %v", err)
	}
	if err := r.ctl.Answer(r.c.n[r.l].s.State(), &Answer{Token: r.token, Result: Result{FailedCheck: -1}, Err: ErrOverloaded}, &out); err != nil {
		r.t.Fatal(err)
	}
	if r.ctl.det != nil {
		r.t.Fatal("the failed commit left the detector")
	}
}

// downAt steps the leader by a tenth of a second until node 4's disk is down, for at most d, and is when that was, 0 for never.
func (r *ctlRun) downAt(d core.Tick, each func()) core.Tick {
	for end := r.now + d; r.now < end; {
		r.tick(tenth)
		each()
		r.hearAllBut(4)
		r.event(0, nil)
		if m, _ := r.ctl.det.Mark(5); m == chunkstore.MarkDown {
			return r.now
		}
	}
	return 0
}

// One failed commit, at any time of the wait, puts a dead machine's disk down no later than a heartbeat after it, and never
// before the time a leader with no failed commit takes.
func TestReviewAFailedCommitDelaysADeadDiskByAHeartbeatAtMost(t *testing.T) {
	plain := quietLead(t, 3*sec).downAt(20*sec, func() {})
	if plain != 102*sec {
		t.Fatalf("with no failed commit it is down at %d, want 102 s", plain)
	}
	for at := 100*sec + tenth; at < plain; at += tenth {
		r := quietLead(t, 3*sec)
		got := r.downAt(20*sec, func() {
			if r.now == at {
				r.failCommit()
			}
		})
		if want := max(plain, at+sec); got != want {
			t.Errorf("a commit failed at %d: the disk is down at %d, want %d", at, got, want)
		}
	}
}

// Commits that fail more often than once a heartbeat keep a dead disk up while they go on, when no mark could commit
// either; it is down a heartbeat after the last. Were its node heard by this leader, the wait would be node_down_after.
func TestReviewRepeatedFailedCommitsHoldADeadDiskOnlyWhileTheyLast(t *testing.T) {
	r := quietLead(t, 3*sec)
	last := core.Tick(0)
	got := r.downAt(120*sec, func() {
		if at := r.now - 100*sec; at <= 60*sec && at%(9*tenth) == 0 {
			r.failCommit()
			last = r.now
		}
	})
	if last < 150*sec || got != last+sec {
		t.Errorf("the last commit failed at %d, the dead disk is down at %d, want %d", last, got, last+sec)
	}
}

// The mark itself may be what fails to commit: the next detector marks the disk down again a heartbeat later.
func TestReviewAMarkWhoseCommitFailedComesAgainAHeartbeatLater(t *testing.T) {
	r := quietLead(t, 3*sec)
	first := r.downAt(20*sec, func() {})
	r.failCommit()
	r.hearAllBut(4)
	if got := r.downAt(20*sec, func() {}); got != first+sec {
		t.Errorf("marked down at %d and not committed, the disk is down again at %d, want %d", first, got, first+sec)
	}
}

// The heartbeat left at a restart is a floor alone: a node last heard 3 s before the lease waits its whole node_down_after
// on the boot clock, though the raw clock runs a fifth faster.
func TestReviewASilentNodesDiskWaitsForTheBootClockToo(t *testing.T) {
	r := quietLead(t, 3*sec)
	r.ctl.quiet[0].last.Raw = r.raw - 36*tenth
	r.ctl.det = nil
	r.hearAllBut(4)
	if got := r.downAt(20*sec, func() { r.raw += tenth / 5 }); got != 102*sec {
		t.Errorf("the disk is down at %d, want 102 s", got)
	}
}
