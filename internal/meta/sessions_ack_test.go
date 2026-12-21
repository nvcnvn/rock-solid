package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

// Seed 11266 of the session run: the leader fences session 3 in version 1, and half a second
// later, before any node acknowledged it, stands still for 3.6 s, so the session leaves the table
// more than a heartbeat interval of leased time after the fence; the count restarts at the stall's
// end (TestSeed11266StillStallsAcrossTheAckRound).
func TestAStallSpanningTheAcknowledgmentRoundRestartsItsCount(t *testing.T) {
	if err := sessionRun(t, 11266, sessionPlants{}, clientPlants{}, "", nil); err != nil {
		t.Fatal(err)
	}
}

// Seed 16488 of the session run: a client that died starts its session at a failover, the run
// hands out its start at the commit's answer and the leader starts the session's dead_wait at its
// next step, a run step (100 ms) later, then fences it 158 ms after that wait: 20.257 s after the
// start on the leader's clocks.
func TestADeadClientsSessionStartedAtAFailoverIsFencedInTime(t *testing.T) {
	if err := sessionRun(t, 16488, sessionPlants{}, clientPlants{}, "", nil); err != nil {
		t.Fatal(err)
	}
}

// A session is fenced and the leader fails over at once; the new leader stands still for 5 s from
// the failover, past its lease's start, and node 4 is cut off from it, while nodes 0 to 3 hold the
// fence. The new leader's failover grace for disk 5, which it never heard, starts at its first
// step, after the stall, so the fence is acknowledged and the session leaves the table within
// MoveAfter, a heartbeat and node_down_after of that step, plus the detector's next check.
func TestALeaderStalledAcrossItsLeaseStartAcknowledgesAFenceWithinTheGraceFromItsFirstStep(t *testing.T) {
	r := newCtlRun(t)
	id := r.startSessions(1)[0].id
	hear := func(nodes uint32) {
		for n := range nodes {
			r.heartbeat(&NodeReport{Node: n, Meta: true, Opened: []OpenedDisk{{Device: devOf(n), Log: logOf(n)}}, Sessions: r.ctl.SessionTable().Version})
			r.beat(n, 0, false)
		}
		r.event(0, nil)
	}
	for i := 1; !r.fenced(id); i++ {
		r.tick(sec / 10)
		if i%10 == 0 {
			hear(5)
		}
		r.sessStep()
	}
	r.failover()
	r.tick(5 * sec)
	first := r.now
	for i := 0; slices.ContainsFunc(r.ctl.SessionTable().Sessions, func(e SessionEntry) bool { return e.ID == id }); i++ {
		if r.now-first > MoveAfter+chunkstore.RetryAfter+chunkstore.NodeDownAfter+2*sec {
			t.Fatalf("session %d is still in the table %+v %v after the new leader's first step", id, r.ctl.SessionTable(), r.now-first)
		}
		if i%10 == 0 {
			hear(4)
		}
		r.sessStep()
		r.tick(sec / 10)
	}
}

// A new leader whose failover grace runs 5 s late keeps a dead client's locks past their bound in
// one of the first 430 seeds of the seeded run, which only the grace's window, counted from the
// lease start or the later first step, catches; about 1.2% of seeds do.
func TestALateFailoverGraceKeepsADeadClientsLocksPastTheirBound(t *testing.T) {
	if !breaksWithin(t, 430, sessionPlants{lateGrace: true}, clientPlants{}, invLocksFree) {
		t.Errorf("430 seeds broke no %q with the failover grace 5 s late", invLocksFree)
	}
}
