package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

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
// With its grace 5 s late (the lateGrace plant), the session's locks outstay that.
func TestALeaderStalledAcrossItsLeaseStartAcknowledgesAFenceWithinTheGraceFromItsFirstStep(t *testing.T) {
	const bound = MoveAfter + chunkstore.RetryAfter + chunkstore.NodeDownAfter + 2*sec
	if took := stalledAckTime(t, sessionPlants{}, bound); took > bound {
		t.Errorf("the session is still in the table %v after the new leader's first step", took)
	}
	if took := stalledAckTime(t, sessionPlants{lateGrace: true}, bound); took <= bound {
		t.Errorf("with the grace 5 s late the session left the table after %v, within its bound", took)
	}
}

// stalledAckTime is how long after its first step the new leader takes the fenced session out of the table, or a time past bound.
func stalledAckTime(t *testing.T, pl sessionPlants, bound core.Tick) core.Tick {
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
	r.ctl.plant = pl
	r.tick(5 * sec)
	first := r.now
	for i := 0; slices.ContainsFunc(r.ctl.SessionTable().Sessions, func(e SessionEntry) bool { return e.ID == id }); i++ {
		if r.now-first > bound {
			break
		}
		if i%10 == 0 {
			hear(4)
		}
		r.sessStep()
		r.tick(sec / 10)
	}
	return r.now - first
}
