READY PART 1. RUNNING part 2: every package's repairs are in but chunkstore's three files another session changes; the proof at fresh salts is running

## Real bugs found
None. No invariant of the product broke at any salt so far. Each failure below was run down to the test, its harness or its seed. The two that looked worst:
- a purge that stood still for 39.8 s: a control-plane leader change in the grace period, which `docs/design/metastore-keys.md` ("The end") allows for;
- a group of two voters that kept its leader with "one" gone: its other voter was on another node than the test took it for.

## The first table: the base's tests at salts 1 to K
`scripts/salts.sh internal/{lease,sim,disklog,raftshard,meta}`, 234 tests at salts 1 to 12 in 1h7m, and `internal/{fsclient,node,chunkstore}`, 936 tests at salts 1 to 3 in 2h29m; the machine did other work too, so 20 salts did not fit. 43 of the 1,170 tests fail at some salt: 2 runs with a broken invariant (the test's own), 11 scans that missed, 112 other checks, 3 past their time limit.

| Fails at | Test | Why |
| --- | --- | --- |
| 12 of 12 | meta TestSeed11266StillStallsAcrossTheAckRound | pinned seed |
| 12 of 12 | raftshard TestADroppedAnswerFailsTheVoterReplacementRun | pinned answer number |
| 12 of 12 | raftshard TestAHaltedLeaderThatStepsDownAndKeepsSilentLeavesNoLeader | plant at two pinned seeds |
| 12 of 12 | sim TestSeedTracesMatchInOtherProcesses | the child process ran without the salt |
| 7 of 12 | raftshard TestARemovedVoterThatAppliesItsRemovalLeavesNoLeader | scan too short |
| 5 of 12 | meta TestPlantedDaemonGrantBugsOverrun | scan too short |
| 4 of 12 | sim TestATapeRecordsTheSchedulersFaults | one draw taken for granted |
| 3 of 12 | sim TestTheTraceShowsCrashesRestartsAndDrops | one draw taken for granted |
| 2 of 12 | disklog TestCrashOracleCatchesPlantedBugs, raftshard TestPlantedLeaseBugsBreakTheLeaseReaderInvariant | scan too short |
| 2 of 12 | meta TestADroppedAnswerFailsTheGrantsRun, TestADroppedAnswerFailsTheSessionRun | one pinned seed each |
| 2 of 12 | sim TestABufferSentOnResumedMayBeFreedByTheEventAfterIt (BROKEN), TestAnIdleHourCostsOneStepAndBothClocksMoveTogether | a timer that comes twice |
| 1 of 12 | disklog TestEveryAcceptedItemDecodes | floor: no checkpoint failed |
| 1 of 12 | meta TestPlantedGoodbyeBugsFenceEarly | scan too short |
| 1 of 12 | sim TestDiskMisdirectsWrites | one draw taken for granted |
| 3 of 3 | chunkstore TestAPrimaryHoldingAResendsCopyFailsTheReplicaRun | plant at one pinned seed |
| 3 of 3 | chunkstore TestAPrimarysCopiesAllReachAMemberAfterTheirLinkBreaks | the harness client never sends a refused write again |
| 3 of 3 | chunkstore TestPlantedPeeringBugsBreakTheFaultRun, TestPlantedPeeringBugsBreakTheOracle, TestPlantedReadBugsBreakTheReadRun | scans share a budget of 100 seeds; left to the other session, see below |
| 3 of 3 | fsclient TestACutBroughtUnmarkedLosesAWriteInTheCutRun | the plant has the run go round for ever (20 min) |
| 3 of 3 | node TestOperatorFixture | which node leads |
| 3 of 3 | node TestStoppedGroupsHoldUpNoOtherChunkOfASweep | disks named by number |
| 2 of 3 | chunkstore TestACommittedVersionBehindAFailedOneKeepsItsOK | two writes taken to be ordered in 5 ms |
| 2 of 3 | node TestAGroupOfTwoVotersGoesOnAfterOneRestarts, TestAGroupThatLostOneOfTwoVotersForGoodElectsNobody | where the voters are |
| 2 of 3 | node TestAPunchLeftFreesNothingLater | where the chunks are |
| 1 of 3 | chunkstore TestALeftPGNeverSettledBreaksItsInvariant, TestPlantedSweepBugLeavesAChunk | pinned seed; scan too short |
| 1 of 3 | chunkstore TestARefillOnADiskTwoPoolsShareCompletesWhileBothAsk | asks once for a grant |
| 1 of 3 | chunkstore TestAWriteOnlyARemovedDiskHoldsWholeLeavesTheChunkServed, TestGiveWayUncleanLeavesAnAcknowledgedWriteUnfound | the harness never hands a node the table it missed |
| 1 of 3 | chunkstore TestPlantedBugsBreakTheirTraces | a wait too short |
| 1 of 3 | chunkstore TestRaftShardsOnTheStoreCheckpointCompactAndRecover | floor: no crash in one window |
| 1 of 3 | chunkstore TestRotOnAnotherChunksEarlierRecordExcusesTheVersionDroppedBehindIt | two records taken to be in flight together |
| 1 of 3 | fsclient TestPlantedLockBugsFailTheLockRun | scan too short |
| 1 of 3 | node TestAHaltedLeaderThatWatchesNoDiskAnswers | one draw taken for granted |
| 1 of 3 | node TestAPunchLeftAndSentAgainFailsTheRun | purges in 1,094 s, waits 1,000 s |
| 1 of 3 | node TestATryOfAFileOnADeadNodeSendsNoPunchBehindItsChunk | where the chunks are |
| 1 of 3 | node TestAuditorCatchesPlants | scan too short |
| 1 of 3 | node TestMountsWriteBackUnderTheLeadersGrants | floor: no write refused for space |

chunkstore TestEveryFreedChunkIsInAStoppedDisksList fails on the base with no salt too ("0 chunks read zeros"). It is repaired.

No note found on cloud/briefs so far.
