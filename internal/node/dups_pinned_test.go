package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// nodesDups keys the node runs' duplicate draw (sim.Settings.DrawDups), chosen so that every seed
// TestPinnedSeedsDrawNoDuplicates lists draws none and seed 442 draws.
const nodesDups = 0xd86a

// A seed pinned for the bug it found, or a plant scan's first seed, replays that schedule only while it draws no
// duplicates, as a run that draws them takes another random draw at each send. Seed 442 is pinned under
// duplicates on purpose.
func TestPinnedSeedsDrawNoDuplicates(t *testing.T) {
	var set sim.Settings
	if !set.DrawDups(442 ^ nodesDups) {
		t.Error("TestAStopOutlastingTheFaultsEndsBeforeTheQuietTime: seed 442 draws no duplicates")
	}
	for _, p := range []struct {
		test string
		seed uint64
	}{
		{"TestAStoppedStorageProcessSurvivesSeed13sFullDiskHoldingALeftPGsWrite", 13},
		{"TestTheWriteBackRunSurvivesSeed28sReplayHeldOverwrite", 28},
		{"TestTheWriteBackRunSurvivesSeed151sReadAtARejoinedPrimary", 151},
		{"TestTheWriteBackRunSurvivesSeed37sReplicaItsLeaderNeverReached", 37},
		{"TestTheWriteBackRunSurvivesSeed17sWriteSentWhileATakeFailsItsFlush", 17},
		{"TestTheWriteBackRunSurvivesSeed237sResentWritesHeldAtARecoveringPrimary", 237},
		{"TestTheWriteBackRunSurvivesSeed3454sWriteBehindRecoveryOnASlowDisk", 3454},
		{"TestNodesRunSeed8679ADampedDiskStaysDown", 8679},
		{"TestAPurgersResentPunchKeepsTheFloorItWasMadeUnder", 4},
		{"TestThePurgeRunsClientGetsTheTableItAsksFor", 249},
		{"TestTheRunsPoolIsStagedAgainOnANewLeader", 271},
		{"TestEveryDiskSweepsADeletedVolumeAcrossARestart", 1},
		{"TestAuditorCatchesPlants", 0},
		{"TestAuditorCatchesPlants", 2},
		{"TestAuditorCatchesPlants", 160},
		{"TestAPlantedLeadingSessionHandoffFailsTheResumeRun", 3},
		{"TestPlantedNodeGlueBugsFailTheNodesRun", 0},
	} {
		var set sim.Settings
		if set.DrawDups(p.seed ^ nodesDups) {
			t.Errorf("%s: pinned seed %d draws duplicates", p.test, p.seed)
		}
	}
}
