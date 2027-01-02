package seeds

import (
	"go/ast"
	"go/types"
	"os"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// noCalls are the seeded runs that send no call whose answer they wait for, or await each one in a
// step that fails the run when it never comes: each tests a pure function, a decoder or one
// machine fed events, or blocks on every answer, so a hang has nowhere to hide.
var noCalls = map[string]string{
	"TestPoolIsFirstFit":                                  "a pure allocator",
	"TestKeyByteOrderIsLogicalOrder":                      "a pure encoding",
	"TestReplayInMatchesItsDefinition":                    "a pure function",
	"TestEveryReadAndTxnSettlesOnceOneLeaderStays":        "one router fed answers, each Read and Txn counted settled at the run's end",
	"TestEveryAcceptedItemDecodes":                        "a decoder",
	"TestAnythingSubmitAcceptsDecodes":                    "a decoder",
	"TestPoolFiguresHoldTheirBounds":                      "pure arithmetic",
	"TestFileHistoriesKeepCloseToOpen":                    "a checker fed histories",
	"TestPlacementKeepsItsRules":                          "a pure placement function",
	"TestMetamorphic":                                     "one store fed operations",
	"TestRandomCrashesOverChunkSlotsOpen":                 "one log fed disk completions, each recovery run to its end",
	"TestDamagedSegmentHeadersNeverLoseARoundUnseen":      "one log fed disk completions, each recovery run to its end",
	"TestRotAndPowerCutsAreToldApart":                     "one log fed disk completions, each recovery run to its end",
	"TestATornAndRottedDiskOpensAtEveryStart":             "one log fed disk completions, each recovery run to its end",
	"TestNoStartBringsBackWhatOneOpenedWithout":           "one log fed disk completions, each recovery run to its end",
	"TestNoRecordIsOutrankedWithoutAMisread":              "one log fed disk completions, each recovery run to its end",
	"TestARoundThatAStartOpenedWithoutNeverComesBack":     "one log fed disk completions, each recovery run to its end",
	"TestWritesSinceAStartThatMisreadHeadersAreKept":      "one log fed disk completions, each recovery run to its end",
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
	"TestAVersionReportedWholePastLostRecordsIsWhole":     "one store fed operations, run until none is left to finish",
	"TestARefillPastALostRecordHoldsWhatItReports":        "one store fed operations, run until none is left to finish",
	"TestASlotIsNeverGivenAwayWhileARestartNamesIt":       "one store fed operations, run until none is left to finish",
	"TestAWriteLoggedAgainAndLostInPartIsNotWhole":        "one store fed operations, run until none is left to finish",
	"TestAbsentFreezeE3":                                  "one index fed records",
	"TestRangeRemovalsMatchPointRemovals":                 "one index fed records",

	"TestLoopsThatDialEachOtherAtAnyTimeKeepOrderAndHearEachOther":     "one-way messages, the last each way heard within a bound of the last break, which fails the run otherwise",
	"TestTheFirstFlushFailedOnEverySeedKeepsTheFailureRule":            "each item's ticket awaited at the run's end, which fails it without an answer",
	"TestEveryCallResentAfterARestartAnswersAsItsFirstSendDid":         "one mount's calls, each awaited at the run's end, which fails it without an answer",
	"TestTheRestartRunReadsNoOldPageUnderTheLock":                      "two nodes' calls, each awaited within 5,000 steps before the next lock, which fails the run otherwise",
	"TestUndoingADirectCallKeepsBothNodesBytesAndSizes":                "two mounts' calls, each awaited in turn, which fails the run without an answer",
	"TestLocksHoldInRandomOrders":                                      "the lock calls of one mount, each answered once every process let go, which fails the run otherwise",
	"TestACallOnANameIsDoneOnceInEveryInterleaving":                    "one mount's call, run until it is answered, which fails it past 2,000 steps",
	"TestACallOnANameIsDoneOnceWithACopyOfAnUnansweredTxn":             "one mount's call, run until it is answered, which fails it past 2,000 steps",
	"TestACallOnANameIsDoneOnceWithACopyOfAnyTxn":                      "one mount's call, run until it is answered, which fails it past 2,000 steps",
	"TestTxnsMatchTheOracle":                                           "one state fed Txns, each result returned by the call",
	"TestReplayedRequestsReturnTheirFirstFinalResult":                  "one state fed Txns, each result returned by the call",
	"TestResentFSOpsReturnTheirFirstFinalResult":                       "one state fed Txns, each result returned by the call",
	"TestTheDiskRecordKeepsItsIdentitiesAcrossFailovers":               "synchronous calls to the control plane, each proposal settled before the next",
	"TestOnlyADaemonThatKeepsRestartingIsEvicted":                      "each heartbeat answered by the call, a daemon left without answers evicted, which fails the run, as does an eviction not taken within a bound",
	"TestNodesKeepTheirReplicasCurrentAcrossFailoversAndRestarts":      "node heartbeats only, every node and replica settled within a bound of each heal, which fails the run otherwise",
	"TestAuditorQuietOnAHaltedReplica":                                 "node heartbeats only, every node and replica but the one voter it halts settled within a bound of each heal, which fails the run otherwise",
	"TestAuditorQuietOnPassingSeeds":                                   "node heartbeats only, every node and replica settled within a bound of each heal, which fails the run otherwise",
	"TestStatusTellsTheTruthAcrossFaults":                              "node heartbeats only, every node and replica settled within a bound of each heal, which fails the run otherwise",
	"TestNodesRunAStoppedLeadersSuccessorMarksNoLiveDiskDown":          "node heartbeats only, every node and replica settled within a bound of the faults, which fails the run otherwise",
	"TestNodesRunAFencedVoterFirstInANodesListMarksNoLiveDiskDown":     "node heartbeats only, every node and replica settled within a bound of the faults, which fails the run otherwise",
	"TestARollingUpgradeKeepsTheFormatLevel":                           "node heartbeats and finalizes only, the level reached and every node and replica settled within a bound, which fails the run otherwise",
	"TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles":           "each change, chunk write and purge entry awaited within a bound, which fails the run otherwise",
	"TestTheSwarmRunKeepsItsInvariants":                                "its processes' system calls, each returned within a bound of the last fault, which fails the run otherwise",
	"TestARestartedProcessAdoptsOrMountsAnew":                          "one process fed events, a mount not held within a bound of its holder's start failing the run",
	"TestWriteAdmissionHoldsAt90And95PercentFull":                      "one store fed writes, each awaited by its writer, the run failing if it stops with one outstanding",
	"TestNoOrderOfFailuresAfterAHeardRestoreFreesTheChunk":             "one client's writes, any of which a crash may leave without an answer, the group serving within a bound of the last start, which fails the run otherwise",
	"TestReplayPastPendingWrites":                                      "one index fed records",
	"TestAClientKeepsItsRequestIDRules":                                "one client fed answers, every byte written counted completed at the run's end, which fails it otherwise",
	"TestAMountsWritesLandOnceAcrossSplits":                            "one mount's writes, each awaited whenever the run looks and at its end, which fails it without an answer",
	"TestAClientsListsMatchAPlainList":                                 "one client fed answers, every part left sent and answered at the run's end, which fails it otherwise",
	"TestPeeringOnASlowNodeEndsAfterARestart":                          "each write awaited in turn, all PGs active and all disks up within a bound, which fails the run otherwise",
	"TestP7SplitsAPoolWithWritesInFlight":                              "each write awaited in its round, which fails the run without an answer",
	"TestTheFirstOpenAfterACleanStopWaitsForNoSession":                 "each call awaited in turn, which fails the run without an answer",
	"TestACleanStopAroundAFaultLosesNothing":                           "each call awaited in turn, which fails the run without an answer",
	"TestNoPoolIsMadeTooSmallInSilence":                                "node reports and an operator's commands, the last command answered within a bound of the faults, which fails the run otherwise",
	"TestAVoterHaltedOnALostLogIsReplacedAcrossFailovers":              "node reports only, the halted voter's replacement within a bound of refill_after and of the faults, which fails the run otherwise",
	"TestSubBlockWritesMatchTheByteOracle":                             "every write awaited at the run's end, which fails it without an answer",
	"TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost":      "each write and read awaited in turn, which fails the run without an answer",
	"TestStickyBadRegionsOnSlotDisksAreRepaired":                       "each write and read awaited in turn, which fails the run without an answer",
	"TestALeftMemberSettledEarlyLosesAnAcknowledgedWrite":              "one write, awaited at the run's end, which fails it without an answer",
	"TestARefillLeavesTheGrantsTheirRoomOnTheRealGroup":                "each granted flush answered within 2 s, or the run fails; its plain writes are load, refused past write_limit, and none waits for one",
	"TestNoGrantIsRaisedWhileARefillCopies":                            "each granted flush awaited in turn, the run failing on one that does not land",
	"TestAMachineThatDiesStopsWritesNoLongerWhenItLedTheControlPlane":  "one writer per PG, its longest wait bounded, one still waiting included, which fails the run otherwise",
	"TestANodeCutFromTheNewLeaderAloneComesBackOnceTheCutHeals":        "every disk up and every PG whole within a bound of the heal, which fails the run otherwise",
	"TestAStopOfTheWholeNetworkMarksNoLiveDiskDown":                    "node heartbeats only, every disk up 25 s after the network is back, which fails the run otherwise",
	"TestALeaderThatStoodStillMarksNoLiveDiskDown":                     "node heartbeats only, every disk up 25 s after the leader runs again, which fails the run otherwise",
	"TestWritesOfADeadPrimaryGoOnThoughTheLeaderStandsStillNowAndThen": "one writer per PG, its longest wait bounded, one still waiting included, which fails the run otherwise",
	"TestWritesThatOnlyLoseTheirPrimaryAsThreeOfFiveNodesDie":          "one writer per PG, its longest wait bounded, one still waiting included, which fails the run otherwise",
	"TestAWriteWaitsOutOneRestartWaitWhenVoterAndStoreRestartTogether": "one writer per PG, its longest wait bounded, one still waiting included, which fails the run otherwise",

	"TestNoWriteFailsForSpaceWhileAPoolWithRoomCountsMountsNotHeardFrom": "one program's writes, each awaited in turn, which fails the run without an answer",

	"TestARefillIsWholeOrNotThereAndNoChunkReadsAsAnother": "one store fed operations, run until none is left to finish",
}

// Every seeded run in scripts/seeds.sh checks its calls are answered after its quiet period: its
// test reaches a call of sim.Calls.Unanswered through its package's functions, unless it is in noCalls.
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
		case reaches && exempt:
			t.Errorf("%s %s checks liveness: take it off noCalls", dir, test)
		case !reaches && !exempt:
			t.Errorf("%s %s never checks its calls with sim.Calls.Unanswered", dir, test)
		}
	}
	for test := range noCalls {
		if !listed[test] {
			t.Errorf("%s is no seeded run in scripts/seeds.sh: take it off noCalls", test)
		}
	}
}

// pkgFuncs is the functions and methods of a package and its tests, by full name.
type pkgFuncs struct{ funcs map[string]pkgFunc }

type pkgFunc struct {
	decl *ast.FuncDecl
	info *types.Info
}

func parsePkg(t *testing.T, dir string) *pkgFuncs {
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax, Tests: true}, dir)
	if err != nil {
		t.Fatal(err)
	}
	p := &pkgFuncs{funcs: map[string]pkgFunc{}}
	for _, pkg := range pkgs {
		for _, err := range pkg.Errors {
			t.Fatalf("%s: %v", dir, err)
		}
		for _, f := range pkg.Syntax {
			for _, d := range f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
					p.funcs[pkg.TypesInfo.Defs[fd.Name].(*types.Func).FullName()] = pkgFunc{fd, pkg.TypesInfo}
				}
			}
		}
	}
	return p
}

// reaches reports whether test, through every function or method of the package it names, called or
// passed on, calls a method target.
func (p *pkgFuncs) reaches(test, target string) bool {
	seen := map[string]bool{}
	var queue []string
	for name, f := range p.funcs {
		if f.decl.Recv == nil && f.decl.Name.Name == test {
			seen[name] = true
			queue = append(queue, name)
		}
	}
	for len(queue) > 0 {
		f := p.funcs[queue[0]]
		queue = queue[1:]
		found := false
		ast.Inspect(f.decl.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if s, ok := n.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == target {
					found = true
				}
			case *ast.Ident:
				if fn, ok := f.info.Uses[n].(*types.Func); ok {
					name := fn.Origin().FullName()
					if _, ok := p.funcs[name]; ok && !seen[name] {
						seen[name] = true
						queue = append(queue, name)
					}
				}
			}
			return !found
		})
		if found {
			return true
		}
	}
	return false
}
