RUNNING: part 1's tool is in and half of its first table; the repairs of sim, raftshard, meta and disklog are in, those of fsclient, chunkstore and node begun

## Real bugs found
None so far. No invariant of the product broke in the 12 salts below. The two BROKEN runs are a test that frees its own buffer twice.

## The first table, on the base's tests
scripts/salts.sh internal/{lease,sim,disklog,raftshard,meta} at salts 1 to 12, 234 tests: 17 fail at some salt, at the number of salts given.

| Fails at | Test | Why |
| --- | --- | --- |
| 12 | meta TestSeed11266StillStallsAcrossTheAckRound | pinned seed |
| 12 | raftshard TestADroppedAnswerFailsTheVoterReplacementRun | pinned answer number |
| 12 | raftshard TestAHaltedLeaderThatStepsDownAndKeepsSilentLeavesNoLeader | plant at two pinned seeds |
| 12 | sim TestSeedTracesMatchInOtherProcesses | the child process ran without the salt |
| 7 | raftshard TestARemovedVoterThatAppliesItsRemovalLeavesNoLeader | plant scan too short |
| 5 | meta TestPlantedDaemonGrantBugsOverrun | plant scan too short |
| 4 | sim TestATapeRecordsTheSchedulersFaults | one draw taken for granted |
| 3 | sim TestTheTraceShowsCrashesRestartsAndDrops | one draw taken for granted |
| 2 | disklog TestCrashOracleCatchesPlantedBugs | plant scan too short |
| 2 | meta TestADroppedAnswerFailsTheGrantsRun, TestADroppedAnswerFailsTheSessionRun | one pinned seed each |
| 2 | raftshard TestPlantedLeaseBugsBreakTheLeaseReaderInvariant | plant scan too short |
| 2 | sim TestABufferSentOnResumedMayBeFreedByTheEventAfterIt (BROKEN), TestAnIdleHourCostsOneStepAndBothClocksMoveTogether | a timer that comes twice |
| 1 | disklog TestEveryAcceptedItemDecodes | floor: no checkpoint failed |
| 1 | meta TestPlantedGoodbyeBugsFenceEarly | plant scan too short |
| 1 | sim TestDiskMisdirectsWrites | one draw taken for granted |

fsclient, node and chunkstore are running.

## After the repairs
At salts 1000 to 1019: raftshard, 38 tests, 0 fail; meta, 47 tests, 0 fail. The other packages are to come.

Found beside this: chunkstore TestEveryFreedChunkIsInAStoppedDisksList fails on the base with no salt too ("0 chunks read zeros"). It is repaired.

No note found on cloud/briefs so far.
