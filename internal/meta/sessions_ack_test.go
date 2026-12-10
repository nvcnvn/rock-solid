package meta

import "testing"

// Seed 11266 of the session run: the leader fences session 3 in version 1, and half a second
// later, before any node acknowledged it, stands still for 3.6 s, so the session leaves the table
// more than a heartbeat interval of leased time after the fence; the count restarts at the stall's
// end (TestSeed11266StillStallsAcrossTheAckRound).
func TestAStallSpanningTheAcknowledgmentRoundRestartsItsCount(t *testing.T) {
	if err := sessionRun(t, 11266, sessionPlants{}, clientPlants{}, ""); err != nil {
		t.Fatal(err)
	}
}

// Seed 16488 of the session run: a client that died starts its session at a failover, the run
// hands out its start at the commit's answer and the leader starts the session's dead_wait at its
// next step, a run step (100 ms) later, then fences it 158 ms after that wait: 20.257 s after the
// start on the leader's clocks.
func TestADeadClientsSessionStartedAtAFailoverIsFencedInTime(t *testing.T) {
	if err := sessionRun(t, 16488, sessionPlants{}, clientPlants{}, ""); err != nil {
		t.Fatal(err)
	}
}
