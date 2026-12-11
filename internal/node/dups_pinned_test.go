package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A seed pinned for the bug it found replays that bug's schedule only while it draws no duplicates,
// as a run that draws them takes another random draw at each send. Seed 442 is pinned under
// duplicates on purpose.
func TestPinnedSeedsDrawNoDuplicates(t *testing.T) {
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
	} {
		var set sim.Settings
		if set.DrawDups(p.seed ^ 0xd00a) {
			t.Errorf("%s: pinned seed %d draws duplicates", p.test, p.seed)
		}
	}
}
