package meta

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// stallKeepsOwed plants back the run checker's bug that seed 26788 (26315f55) found, so a test can
// show a seed still replays its schedule: seed 11266 now stalls as 26788 did.
var stallKeepsOwed bool

func stallOwed(owed map[uint64]core.Tick) map[uint64]core.Tick {
	if stallKeepsOwed {
		return owed
	}
	return map[uint64]core.Tick{}
}

// Seed 11266 of the session run, with the acknowledgment count kept across a stall, finds a
// fenced session still in the table: its schedule still stalls the leader across the round.
func TestSeed11266StillStallsAcrossTheAckRound(t *testing.T) {
	stallKeepsOwed = true
	defer func() { stallKeepsOwed = false }()
	err := sessionRun(t, 11266, sessionPlants{}, clientPlants{}, "", nil)
	if err == nil || !strings.Contains(err.Error(), "is still in the table") {
		t.Fatalf("seed 11266 no longer replays its stall: %v", err)
	}
}
