package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// primariesDups and readsDups key the primaries and read runs' duplicate draws (sim.Settings.DrawDups), chosen
// so that every seed TestPinnedSeedsDrawNoDuplicates lists draws none.
const primariesDups, readsDups = 0x1092c, 0x2075b

// A seed pinned for the bug it found, or a plant scan's first seed, replays that schedule only while it draws no
// duplicates, as a run that draws them takes another random draw at each send.
func TestPinnedSeedsDrawNoDuplicates(t *testing.T) {
	for _, p := range []struct {
		test      string
		seed, key uint64
	}{
		{"TestALeftPGNeverSettledBreaksItsInvariant", 4, primariesDups},
		{"TestPeeringNeverMarksUpADiskNoNodeServes", 67, primariesDups},
		{"TestAnOKAnsweredWhileThePrimaryPeersCountsItsOwnLoggedCopy", 194, primariesDups},
		{"TestConformSweepSeeds", 1, primariesDups},
		{"TestConformSweepSeeds", 333, primariesDups},
		{"TestConformSweepSeeds", 387423, primariesDups},
		{"TestAResentWriteIsKeptAtItsLaterVersion", 35, primariesDups},
		{"TestAResentWriteIsKeptAtItsLaterVersion", 46, primariesDups},
		{"TestABadBlockIsRepairedFromAMemberListingItsChunk", 110, primariesDups},
		{"TestAVersionRottedOnEveryCopyIsUnfound", 1915, primariesDups},
		{"TestAnUnreadableBlockOfARefilledMemberIsRepaired", 96, primariesDups},
		{"TestTheScrubRepairsABadBlockOfAListedChunk", 589, primariesDups},
		{"TestABaseFetchAcrossATableChangeListsNothingItDidNotAsk", 414, primariesDups},
		{"TestAVersionInDoubtSurvivesASecondRestartAmongFaults", 1375, primariesDups},
		{"TestPrimariesAtMinLiveOneKeepASourceOfEachChunk", 24, primariesDups},
		{"TestPrimariesAtMinLiveOneKeepASourceOfEachChunk", 57, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 0, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 2, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 3, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 8, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 58, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 62, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 122, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 184, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 221, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 291, primariesDups},
		{"TestPlantedPeeringBugsBreakTheOracle", 562, primariesDups},
		{"TestChunkClientsRunSeed1733AWriteOrderedTwiceKeepsItsFirstVersion", 1733, readsDups},
		{"TestChunkClientsRunSeedsAReadMissesAFencedWriteThatThenCommits", 464, readsDups},
		{"TestChunkClientsRunSeedsAReadMissesAFencedWriteThatThenCommits", 209, readsDups},
		{"TestReadRunSeed313RecoveredCopyIsASource", 313, readsDups},
		{"TestFencedReadRunSeed66KeepsASourceOfAChunkWhoseCleanCopyIsOnADownDisk", 66, readsDups},
		{"TestReadRunSeed24KeepsASourceOfAChunkAFullDiskOnceHeld", 24, readsDups},
		{"TestReadRunSeed246KeepsAFullSourceThatRestartedNotFull", 246, readsDups},
		{"TestFencedReadRunSeed243WaitsForAPrimary", 243, readsDups},
		{"TestReadRunSeed126TakesAnOrderBeforeItsRefusal", 126, readsDups},
		{"TestReadRunSeed470OrdersNothingPastItsOwnFailure", 470, readsDups},
		{"TestFencedReadRunSeed419OrdersNothingPastItsOwnFailure", 419, readsDups},
		{"TestSweepRunSeed94GatedCopyIsASource", 94, readsDups},
		{"TestSweepRunSeed281ReadSentAgainIsReadAgain", 281, readsDups},
		{"TestSweepRunSeed3571ReadAnsweredAfterAPauseIsReadAtItsFirstSend", 3571, readsDups},
		{"TestSweepRunSeed13246DampedDiskSweepsOnItsReturn", 13246, readsDups},
		{"TestPlantedReadBugsBreakTheReadRun", 0, readsDups},
		{"TestPlantedReadBugsBreakTheReadRun", 5, readsDups},
		{"TestPlantedReadBugsBreakTheReadRun", 12, readsDups},
		{"TestPlantedReadBugsBreakTheReadRun", 184, readsDups},
		{"TestPlantedReadBugsBreakTheReadRun", 27, readsDups},
		{"TestPlantedReadBugsBreakTheReadRun", 65, readsDups},
		{"TestPlantedClientBugsBreakTheClientRun", 52, readsDups},
		{"TestPlantedBelowFloorBreaksTheLockOrder", 59, readsDups},
		{"TestPlantedReadUnsettledBreaksTheLockRead", 18, readsDups},
		{"TestPlantedReadAfterFailBreaksTheLockRead", 11, readsDups},
		{"TestPlantedReadBelowFloorBreaksTheLockRead", 88, readsDups},
		{"TestPlantedListingBugsLeaveAChunk", 37, readsDups},
		{"TestPlantedSweepBugLeavesAChunk", 16, readsDups},
	} {
		var set sim.Settings
		if set.DrawDups(p.seed ^ p.key) {
			t.Errorf("%s: pinned seed %d draws duplicates", p.test, p.seed)
		}
	}
}
