package meta

import "testing"

// Seed 11266 of the session run stalls the leader across a fence's acknowledgment round, so the
// fenced session leaves the table more than a heartbeat interval of leased time after the round
// began; the count restarts at the stall's end (TestSeed11266StillStallsAcrossTheAckRound).
func TestAStallSpanningTheAcknowledgmentRoundRestartsItsCount(t *testing.T) {
	if err := sessionRun(t, 11266, sessionPlants{}, clientPlants{}, ""); err != nil {
		t.Fatal(err)
	}
}
