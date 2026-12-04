package meta

import "testing"

// Seed 26788 of the session run: a cut storage node comes back just after a heartbeat round, and
// the leader stands still before the next, so it first hears that node hold the fence at the round
// after the stall, more than a heartbeat interval of leased time after the node came back.
func TestAStallSpanningTheAcknowledgmentRoundRestartsItsCount(t *testing.T) {
	if err := sessionRun(t, 26788, sessionPlants{}, clientPlants{}, ""); err != nil {
		t.Fatal(err)
	}
}
