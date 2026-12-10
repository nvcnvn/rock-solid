package meta

import (
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// stallKeepsOwed and purgeCountAnsweredOnly plant back the run checkers' bugs that seed 26788
// (26315f55) and seed 283285 (555914b9) found, so a test can show a seed still replays each
// schedule: seed 11266 now stalls as 26788 did.
var stallKeepsOwed, purgeCountAnsweredOnly bool

func stallOwed(owed map[uint64]core.Tick) map[uint64]core.Tick {
	if stallKeepsOwed {
		return owed
	}
	return map[uint64]core.Tick{}
}

// Seed 11266 of the session run, with the acknowledgment count kept across a stall, breaks "a
// dead client's locks are free in time": its schedule still stalls the leader across the round.
func TestSeed11266StillStallsAcrossTheAckRound(t *testing.T) {
	stallKeepsOwed = true
	defer func() { stallKeepsOwed = false }()
	err := sessionRun(t, 11266, sessionPlants{}, clientPlants{}, "")
	if err == nil || !strings.Contains(err.Error(), "a dead client's locks are free in time") {
		t.Fatalf("seed 11266 no longer replays its stall: %v", err)
	}
}

// Seed 283285 of the purge run, counting only answered removals, finds no purge entry removed:
// its schedule still loses its one removal's answer to a reboot.
func TestSeed283285StillLosesItsRemovalsAnswer(t *testing.T) {
	purgeCountAnsweredOnly = true
	defer func() { purgeCountAnsweredOnly = false }()
	err := newPurgeRun(t, 283285, purgePlants{}, false, steadyClocks).run()
	if err == nil || !strings.Contains(err.Error(), "no purge entry was removed") {
		t.Fatalf("seed 283285 no longer replays its lost answer: %v", err)
	}
}
