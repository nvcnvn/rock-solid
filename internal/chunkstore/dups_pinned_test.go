package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A seed pinned for the bug it found replays that bug's schedule only while it draws no duplicates,
// as a run that draws them takes another random draw at each send.
func TestPinnedSeedsDrawNoDuplicates(t *testing.T) {
	const primaries, reads = 0xd002, 0xd014
	for _, p := range []struct {
		test      string
		seed, key uint64
	}{
		{"TestALeftPGNeverSettledBreaksItsInvariant", 4, primaries},
		{"TestPeeringNeverMarksUpADiskNoNodeServes", 67, primaries},
		{"TestAnOKAnsweredWhileThePrimaryPeersCountsItsOwnLoggedCopy", 194, primaries},
		{"TestConformSweepSeeds", 1, primaries},
		{"TestConformSweepSeeds", 333, primaries},
		{"TestConformSweepSeeds", 387423, primaries},
		{"TestAResentWriteIsKeptAtItsLaterVersion", 35, primaries},
		{"TestAResentWriteIsKeptAtItsLaterVersion", 46, primaries},
		{"TestABadBlockIsRepairedFromAMemberListingItsChunk", 110, primaries},
		{"TestAVersionRottedOnEveryCopyIsUnfound", 1915, primaries},
		{"TestAnUnreadableBlockOfARefilledMemberIsRepaired", 96, primaries},
		{"TestTheScrubRepairsABadBlockOfAListedChunk", 589, primaries},
		{"TestABaseFetchAcrossATableChangeListsNothingItDidNotAsk", 414, primaries},
		{"TestChunkClientsRunSeed1733AWriteOrderedTwiceKeepsItsFirstVersion", 1733, reads},
		{"TestChunkClientsRunSeedsAReadMissesAFencedWriteThatThenCommits", 464, reads},
		{"TestChunkClientsRunSeedsAReadMissesAFencedWriteThatThenCommits", 209, reads},
		{"TestReadRunSeed313RecoveredCopyIsASource", 313, reads},
		{"TestFencedReadRunSeed66KeepsASourceOfAChunkWhoseCleanCopyIsOnADownDisk", 66, reads},
		{"TestReadRunSeed24KeepsASourceOfAChunkAFullDiskOnceHeld", 24, reads},
		{"TestReadRunSeed246KeepsAFullSourceThatRestartedNotFull", 246, reads},
		{"TestFencedReadRunSeed243WaitsForAPrimary", 243, reads},
		{"TestReadRunSeed126TakesAnOrderBeforeItsRefusal", 126, reads},
		{"TestReadRunSeed470OrdersNothingPastItsOwnFailure", 470, reads},
		{"TestFencedReadRunSeed419OrdersNothingPastItsOwnFailure", 419, reads},
		{"TestSweepRunSeed94GatedCopyIsASource", 94, reads},
		{"TestSweepRunSeed281ReadSentAgainIsReadAgain", 281, reads},
		{"TestSweepRunSeed3571ReadAnsweredAfterAPauseIsReadAtItsFirstSend", 3571, reads},
		{"TestSweepRunSeed13246DampedDiskSweepsOnItsReturn", 13246, reads},
	} {
		var set sim.Settings
		if set.DrawDups(p.seed ^ p.key) {
			t.Errorf("%s: pinned seed %d draws duplicates", p.test, p.seed)
		}
	}
}
