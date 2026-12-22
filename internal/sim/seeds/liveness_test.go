package seeds

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// noCalls are the seeded runs that send no call whose answer they wait for, or await each one in a
// step that fails the run when it never comes: each tests a pure function, a decoder or one
// machine fed events, or blocks on every answer, so a hang has nowhere to hide.
var noCalls = map[string]string{
	"TestPoolIsFirstFit":                                  "a pure allocator",
	"TestKeyByteOrderIsLogicalOrder":                      "a pure encoding",
	"TestReplayInMatchesItsDefinition":                    "a pure function",
	"TestEveryAcceptedItemDecodes":                        "a decoder",
	"TestAnythingSubmitAcceptsDecodes":                    "a decoder",
	"TestPoolFiguresHoldTheirBounds":                      "pure arithmetic",
	"TestFileHistoriesKeepCloseToOpen":                    "a checker fed histories",
	"TestPlacementKeepsItsRules":                          "a pure placement function",
	"TestMetamorphic":                                     "one store fed operations",
	"TestRandomCrashesOverChunkSlotsOpen":                 "one log fed disk completions, each recovery run to its end",
	"TestDamagedSegmentHeadersNeverLoseARoundUnseen":      "one log fed disk completions, each recovery run to its end",
	"TestSteppedResumedComesOncePerStop":                  "one loop fed timers and clock faults",
	"TestSteppedLoopsReplayFromTheirSeed":                 "one-way messages, each counted received",
	"TestSuiteOnTheSimulatedNetwork":                      "its Txn calls each awaited by Rig.Run, which fails the case without an answer",
	"TestHeldSendsInterleavedKeepOrderAndFreeEveryBuffer": "one-way sends, each checked received in order",
	"TestUpgradeTakesTheNextNodeOnlyWhenHealthy":          "synchronous calls to a fake cluster",
	"TestADriveThatKeepsFlickeringEndsOutAndLosesNoWrite": "writes and reads each awaited at the run's end, which fails it without an answer",
	"TestMaintainedNodeRebootsWithoutARefill":             "writes and reads each awaited at the run's end, which fails it without an answer",
	"TestOverwritesOnASmallDiskKeepTheCleanersInvariants": "one store fed writes, each reply awaited by settleReply, which fails the run without one",
	"TestRestartsKeepTheHeldWritesOfPGsDecidedApart":      "one store fed writes, run until none is left to finish",
	"TestTwoRunsOfASeedGiveByteIdenticalTraces":           "two runs of one seed compared byte for byte",
	"TestMemtableMatchesModel":                            "one tree fed operations",
	"TestRangeRemovalsMatchModel":                         "one tree fed operations",
	"TestViewsCopyOnWrite":                                "one tree fed operations",
	"TestCheckedTxnsDecodeToThemselves":                   "a decoder",
	"TestADiskLostMidCopyLeavesNoChunkOfADeletedVolume":   "the mount's writes each awaited before the faults, and the run fails unless every PG recovers and the volume's record goes",
	"TestAbsentFreezeE3":                                  "one index fed records",
	"TestRangeRemovalsMatchPointRemovals":                 "one index fed records",
}

// owed are the seeded runs that send calls and do not check them yet; each is owed by the unticked
// sub-item of "Liveness after faults in every seeded run" in docs/checklist/phase-6-testing.md.
var owed = map[string]bool{
	"TestABitFlipInARecordFailsItsChecksum":                                 true,
	"TestAClientKeepsItsRequestIDRules":                                     true,
	"TestAClonedDiskIsRefused":                                              true,
	"TestADiskCutOffBrieflyRejoinsAfterTheHeal":                             true,
	"TestAFailedWriteOrFlushIsFinalForTheOpenLog":                           true,
	"TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWrites":               true,
	"TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup": true,
	"TestALeftMemberSettledEarlyLosesAnAcknowledgedWrite":                   true,
	"TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes":                  true,
	"TestAMountsHistoriesKeepTheirInvariantsCopying":                        true,
	"TestAMountsHistoriesKeepTheirInvariantsWritingBack":                    true,
	"TestARefillLeavesTheGrantsTheirRoomOnTheRealGroup":                     true,
	"TestARestartedProcessAdoptsOrMountsAnew":                               true,
	"TestAResumedProcessEndsItsLeaseBeforeItsMountsSession":                 true,
	"TestASlowDiskIsNotMarkedStalled":                                       true,
	"TestAStoppedNodesDiskIsNotMarkedStalled":                               true,
	"TestAStoppedClientProcessResumesWithItsLocksLeft":                      true,
	"TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen":                    true,
	"TestAuditorQuietOnAHaltedReplica":                                      true,
	"TestAuditorQuietOnPassingSeeds":                                        true,
	"TestChunkClientsNextHolderOnAnOldTable":                                true,
	"TestChunkClientsWriteAcrossPrimaryChangesAndAFence":                    true,
	"TestCleanerSurvivesCrashes":                                            true,
	"TestCrashBetweenRunAndManifest":                                        true,
	"TestEveryItemIsAcknowledgedOnAFailSlowDisk":                            true,
	"TestGiveUpsUnderFaultsLoseOnlyWhatIsLost":                              true,
	"TestMetaReplicasOnADeviceCheckpointCompactAndRecover":                  true,
	"TestMountsWriteBackUnderTheLeadersGrants":                              true,
	"TestNoChunkOfADeletedVolumeOutlivesItsSweep":                           true,
	"TestNoFencedSessionsWriteIsApplied":                                    true,
	"TestNoGrantIsRaisedWhileARefillCopies":                                 true,
	"TestNoGrantedFlushIsRefusedForSpace":                                   true,
	"TestNoLeaseOutlastsItsGrant":                                           true,
	"TestNoOwnerEvictsARunningClientWhileTheOldOwnerIsCutOff":               true,
	"TestNoPGServesReadsFromTwoPrimaries":                                   true,
	"TestNoSessionIsFencedWhileItsClientsLeaseRuns":                         true,
	"TestTheProtocolFuzzerRenewsNoFencedOrEvictedSession":                   true,
	"TestTheProtocolFuzzerEndsNoGracePeriodWithAStaleTerm":                  true,
	"TestNodesKeepTheirReplicasCurrentAcrossFailoversAndRestarts":           true,
	"TestNodesRunAFencedVoterFirstInANodesListMarksNoLiveDiskDown":          true,
	"TestNodesRunAStoppedLeadersSuccessorMarksNoLiveDiskDown":               true,
	"TestOnceAPurgeSettlesNoChunkOfADeletedInodeRemains":                    true,
	"TestOracleCatchesReplayPastATornRound":                                 true,
	"TestP7SplitsAPoolWithWritesInFlight":                                   true,
	"TestPeeringKeepsAcknowledgedWritesAcrossPrimaries":                     true,
	"TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne":         true,
	"TestPeeringKeepsAcknowledgedWritesAcrossPrimariesOnTheRealGroup":       true,
	"TestPeeringKeepsAcknowledgedWritesInTwoPools":                          true,
	"TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles":                true,
	"TestQuarantinedSegmentsAreNeverReused":                                 true,
	"TestRaftShardsOnTheStoreCheckpointCompactAndRecover":                   true,
	"TestRaftShardsRetainAtMostTheirShare":                                  true,
	"TestRandomCrashesKeepAcknowledgedRecords":                              true,
	"TestReadsCompletingOutOfOrderReadWhatWasWritten":                       true,
	"TestReadsSeeEveryTxnAcknowledgedBeforeThem":                            true,
	"TestRecoveriesMatchTheCrashOracle":                                     true,
	"TestRecoveryAndRebuildEqualLiveIndex":                                  true,
	"TestReplayBuildsScenario":                                              true,
	"TestReplayPastPendingWrites":                                           true,
	"TestReplayedRequestsReturnTheirFirstFinalResult":                       true,
	"TestReplicatedWritesSurviveFaults":                                     true,
	"TestReplicatedWritesSurviveFaultsInTwoPools":                           true,
	"TestReplicatedWritesSurviveFaultsOnASmallMemberDisk":                   true,
	"TestResentFSOpsReturnTheirFirstFinalResult":                            true,
	"TestRotAmongFaultsIsRepairedOrTrulyLost":                               true,
	"TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost":                    true,
	"TestSlotRoundsKeepTheTraceRules":                                       true,
	"TestStalledCheckpointBoundsReplay":                                     true,
	"TestStatusTellsTheTruthAcrossFaults":                                   true,
	"TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost":           true,
	"TestStickyBadRegionsOnSlotDisksAreRepaired":                            true,
	"TestSubBlockWrites":                                                    true,
	"TestSubBlockWritesMatchTheByteOracle":                                  true,
	"TestTheDetectorMarksAFailedDiskDown":                                   true,
	"TestTheDiskRecordKeepsItsIdentitiesAcrossFailovers":                    true,
	"TestTheFilesystemWorkloadKeepsItsInvariantsAcrossElections":            true,
	"TestTheFirstFlushFailedOnEverySeedKeepsTheFailureRule":                 true,
	"TestTheMixedClientsRunKeepsItsInvariants":                              true,
	"TestTheMountsAdoptionRunKeepsItsInvariants":                            true,
	"TestTheMountsAdoptionRunKeepsItsInvariantsCopying":                     true,
	"TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack":                 true,
	"TestTheMountsLapseRunKeepsItsInvariants":                               true,
	"TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther":    true,
	"TestTheMountsSizedRunKeepsItsInvariants":                               true,
	"TestTheTruncateRunKeepsItsInvariants":                                  true,
	"TestTxnsMatchTheOracle":                                                true,
	"TestWriteAdmissionHoldsAt90And95PercentFull":                           true,
	"TestWritesPassTheWriteLimitOnlyWhereAdmitted":                          true,
}

// Every seeded run in scripts/seeds.sh checks its calls are answered after its quiet period: its
// test reaches a call of sim.Calls.Unanswered through its package's functions, unless it sends no
// call or is owed.
func TestEverySeededRunChecksLiveness(t *testing.T) {
	b, err := os.ReadFile("../../../scripts/seeds.sh")
	if err != nil {
		t.Fatal(err)
	}
	pkgs := map[string]*pkgFuncs{}
	listed := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || !strings.HasPrefix(f[1], "Test") || !(strings.HasPrefix(f[0], "internal/") || strings.HasPrefix(f[0], "cmd/")) {
			continue
		}
		dir, test := f[0], f[1]
		listed[test] = true
		p := pkgs[dir]
		if p == nil {
			p = parsePkg(t, "../../../"+dir)
			pkgs[dir] = p
		}
		reaches := p.reaches(test, "Unanswered")
		_, exempt := noCalls[test]
		switch {
		case reaches && (exempt || owed[test]):
			t.Errorf("%s %s checks liveness: take it off noCalls or owed", dir, test)
		case !reaches && !exempt && !owed[test]:
			t.Errorf("%s %s never checks its calls with sim.Calls.Unanswered", dir, test)
		}
	}
	for _, m := range []map[string]bool{owed, keys(noCalls)} {
		for test := range m {
			if !listed[test] {
				t.Errorf("%s is no seeded run in scripts/seeds.sh: take it off noCalls or owed", test)
			}
		}
	}
}

func keys(m map[string]string) map[string]bool {
	k := map[string]bool{}
	for n := range m {
		k[n] = true
	}
	return k
}

type pkgFuncs struct{ funcs map[string][]*ast.FuncDecl }

func parsePkg(t *testing.T, dir string) *pkgFuncs {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no Go files in %s: %v", dir, err)
	}
	p := &pkgFuncs{funcs: map[string][]*ast.FuncDecl{}}
	fs := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fs, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				p.funcs[fd.Name.Name] = append(p.funcs[fd.Name.Name], fd)
			}
		}
	}
	return p
}

// reaches reports whether from, through every function or method of the package it names (by name
// alone, so a method reaches each of that name), calls a method target.
func (p *pkgFuncs) reaches(from, target string) bool {
	seen := map[string]bool{from: true}
	queue := []string{from}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		found := false
		for _, fd := range p.funcs[name] {
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if s, ok := n.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == target {
						found = true
					}
				case *ast.Ident:
					if _, ok := p.funcs[n.Name]; ok && !seen[n.Name] {
						seen[n.Name] = true
						queue = append(queue, n.Name)
					}
				}
				return !found
			})
		}
		if found {
			return true
		}
	}
	return false
}
