READY (part 1 and part 2). The repaired tests miss 0 floors and 0 scans over 20 fresh salts. One test still fails at one of them (1016), on purpose: it found a real bug, below. chunkstore's three files are left as they are, with a proposal.

## Real bugs found
**1. New: a program that only writes with `O_DSYNC` can close a file cleanly though its data was lost.** Not fixed, as found; no issue filed.
- **What breaks:** "a write lost after it was acknowledged fails the next fsync or close of each handle of its file open on its node then", in the unplanted run of mixed clients.
- **Replay** (1 s, on this branch at any commit from part 1's on): `go test ./internal/fsclient -run '^TestTheMixedClientsRunKeepsItsInvariants$' -seed 6 -seeds.salt 1016`. The test still fails at that salt, on purpose.
- **How:** one `write` through a direct handle goes out as two WRITEs. A loss of another process's buffered data on the same file comes between them. The daemon reports it by failing the second WRITE. Linux then returns the bytes of the first and drops the error (`fuse_direct_io`). The daemon knows that and still fails the handle's next `fsync` (`lostToWrite` in `internal/fsclient/adopt.go`), but counts the loss as told to `close`. This program calls no `fsync`, so nothing tells it.
- **What a user sees:** a short write, then a clean close. The process whose data was lost does hear of it. Only a program that relies on its `O_DSYNC` file for what others wrote to it is misled.
- **Scripted, for the regression test** (prints 5, then 0; `close` should fail too):

```go
h, ino, other := losing(t)
fh := h.openAs(ino, rdwr).Fh
h.m.handles[fh].direct = true
h.ok(h.dsyncWrite(ino, fh, 8192, words(2, 8192, 8)))
h.ok(h.write(ino, other, 0, []byte("lost")))
h.crash()
second, _ := h.reply(h.dsyncWrite(ino, fh, 8200, words(3, 8200, 8)))
closed, _ := h.reply(h.sync(fuseproto.OpFlush, ino, fh))
```

- **A cure to weigh:** keep that report owed to the next FLUSH too, not to an FSYNC alone. It needs one more bit of the handle's saved state, so it is a decision for you rather than for a branch about tests.

**2. Known, #514, met again:** a chunk stays out of reach while flap damping holds a disk down though an up disk holds its newest write. Replay at 83105c28e: `go test ./internal/node -run '^TestTheSwarmRunWaitsOutADiskHeldDown$' -seeds.salt 1000` (seed 6). That test's seeds had been picked to miss the bug. It now logs such a run and takes the next seed; any other call that hangs still fails it. `docs/tech-debts.md` has the entry, to go with #514.

Every other failure below was run down to the test, its harness or its seed. Worth knowing: a stale `ScrubTimer`, which the simulator fires for 1 timer in 8, earns the scrub one more tick of reads, so a store reads faster than `scrub_period` says by as much. I did not look whether a real driver ever fires one.

## The second table: the repaired tests at 20 fresh salts, 1000 to 1019
All eight packages, without the five tests of the three files below. **0 floors and 0 scans are missed on the final code.** One test still fails at one salt, for real bug 1.

| Package | Tests | Failed at some salt | Now |
| --- | --- | --- | --- |
| disklog, sim, lease | 139 | 0 | |
| raftshard, meta | 85 | 0 | |
| fsclient, node, chunkstore | 924 | 8 | 7 repaired since, 1 is real bug 1 |

The proof found seven weak tests more. Each was repaired, and they and three others whose scans changed (10 tests) ran again at the same 20 salts: 0 failed.

| Failed at | Test | Repair |
| --- | --- | --- |
| 3 of 20 | chunkstore TestAGiveUpRevertsToTheNewestWholeCopy, TestAListerRestartedPastItsDecisionRevertsToTheNewestWholeCopy, TestRevertNonWholeKeepsATornVersion | seeds run until a write tore where the case needs it |
| 2 of 20 | node TestPlantedPurgeHostBugsFailThePurgeRun | rate measured again, longer scan |
| 1 of 20 | chunkstore TestAPlantedFreePastTheReplayFloorFailsTheFaultsRun | its rare half dropped; TestTheCleanerKeepsWhatAGatedWriteOverwroteUntilTheFloorPassesIt catches that plant |
| 1 of 20 | node TestASlowChunkOfAPlacementGroupThatServesIsFreed | ran out of files to free 1.2 s early; has more |
| 1 of 20 | fsclient TestPlantedBugsFailTheMixedClientsRun | rate measured again, longer scan |

What the proof changed for every scan: `seeds.For` sized a scan to miss at 1 schedule in 1,000. With about 200 scans over 20 salts that is some 4 misses expected, so it is now 1 in 100,000. The tests not run again have only got longer scans since, so their passes stand.

## Time of each package, whole
Built first, then run alone at 4 CPUs, but lint and short test runs shared the machine with fsclient's second run.

| Package | Before (d128f86be) | After | CPU before, after |
| --- | --- | --- | --- |
| sim | 37 s | 35 s | 38, 35 s |
| lease | 0.3 s | 0.2 s | |
| raftshard | 53 s | 34 s | 55, 35 s |
| meta | 142 s | 121 s | 158, 138 s |
| disklog | 303 s | 283 s | 737, 699 s |
| fsclient | 1,295 s | 974 s | 1,314, 976 s |
| node | 792 s | 704 s | 986, 854 s |
| chunkstore | 1,383 s | 1,411 s (+2%) | 4,099, 4,253 s (+4%) |

## Left for chunkstore's three files
They are as they were: another session is changing their rows. All three share a mistake: each scan has a length that fits its plant's rate, but the scans of a test share a budget of 100 seeds (`plantBudget`), so a test runs out of it on most schedules. Three of the five tests below fail at every salt tried.

| Test | Scans | Seeds the scans need together: on average, and to miss once in 1,000 schedules |
| --- | --- | --- |
| peering_plants_test.go TestPlantedPeeringBugsBreakTheOracle | 17 | 637, 2,125 |
| peering_plants_test.go TestPlantedPeeringBugsBreakTheFaultRun | 8 | 377, 1,143 |
| peering_plants_test.go TestPlantedRecoveryBugBreaksTheFaultRun | 1 | 50, 339 |
| replica_reads_test.go TestPlantedReadBugsBreakTheReadRun | 5 | 263, 1,780 |
| rot_answered_test.go TestPlantedRestartBugsBreakTheAnsweredRun | 1 | 75, 507 |

A longer budget does not fit the package's time. I propose to drop the scans that catch their plant at fewer than 1 seed in 20, each behind a scripted test. The rest, at 10 to 99 of 99 seeds, then fit today's budget: they need 87, 29 and 63 seeds together to miss once in 1,000 schedules. I put each rare plant into the code in place of its rule and ran the package's quick unplanted tests, which all pass without it. These fail:

| Plant (its row) | Rate | Scripted tests that fail with it |
| --- | --- | --- |
| neverAsk (neg-restart-no-ask) | 1 of 99 | TestARestartedPrimaryTakesANewIntervalBeforeItServes and 5 more |
| memberNoAsk | 1 of 100 | TestAMemberWhoseIndexIsRebuiltAfterItsAnswerAsksForTheNextInterval and 7 more |
| resendNewestFirst (neg-log-out-of-order) | 2 of 99 | TestANewWriteToAMemberWaitsBehindTheResend and 4 more |
| ownInterval (neg-decide-by-own-interval) | 2 of 99 | TestAWriteDroppedAfterAnUnactivatedDecisionStaysDroppedBeforeItsRefill and 13 or more |
| writeOnUnfound | 4 of 299 | TestAWriteOnAnUnfoundChunkKeepsTheWayBack, TestAPartialWriteToAnUnfoundChunkIsAnsweredUnfound and 2 more |
| mergeWhileLacking, listerOrders (neg-merge-before-kept) | 2 of 99 | TestAPartialWriteWaitsWhileThePrimaryListsTheChunk and 8 more, 4 of them with listerOrders alone |
| recoverFromListed, sourceUnproven (neg-recover-from-listed) | 1 of 99 | TestARecoveredRecordNamesItsSource and 13 or more |
| clearNoSource (neg-recover-no-source) | 9 of 2,100 | TestARottedLastSourceLeavesTheChunkUnfound and 13 or more |
| mergeOnDropped, listerOrders (neg-merge-on-dropped) | 3 of 99 | TestADiskThatLostPartOfAWriteIsRefilledBeforeItServes and 10 more, 4 of them with listerOrders alone |
| editKeepsInterval (neg-edit-keeps-interval) | 1 of 100 | TestAPrimaryLackingTheKeptVersionIsListed and 13 or more |
| peerInOldInterval (neg-restart-same-interval) | 1 of 99 | TestARestartedPrimaryTakesANewIntervalBeforeItServes and 2 more |
| fenceOnArrival (neg-check-on-arrival) | 2 of 500 | TestAResendAfterACopyItsIntervalCoveredLandsOnce and 8 more |
| coverAtRead, writeOnLister (neg-recovery-covers-at-read) | 2 of 99 | none that writeOnLister alone does not fail: needs a script |
| listPastRestart, sourceUnproven | 2 of 150 | TestAMemberWhoseIndexIsRebuiltAfterItsAnswerAsksForTheNextInterval |

Before a row goes, read whether the test named fails for the row's rule or for a side effect of the plant; I only saw that it fails. fenceOnArrival, for one, also drops the write's session, which the resend tests see.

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

## Floors fail without their fault
The 20 floors that now run seeds until met were each run with one of their faults taken out of the test's run, never the counter: all 20 fail, naming the floor. For a floor of several counters that shows it for one of them. No other floor was tried so.

## Checks
- `scripts/lint.sh` with `MODEL_GATE_BASE` at the base: every check passed.
- Every package touched, whole: passed (the "After" column, at 869a66d27; the two code commits since move six tests to a file of their own and drop an unused variable).
- Every package that imports `internal/sim`: passed, but for one run of `cmd/rock-solid` TestTheOperatorsCommandLineOverTCP ("disk 2: chunkstore: disk not down"), which uses real sockets and the real clock, with other packages beside it. Alone it passes 5 of 5 on this branch and 5 of 5 on the base. As read, it waits for one of two dead disks to leave a group, then declares both lost, so the second may still count as up. The branch changes nothing under `cmd/`; not repaired.
- `scripts/seeds.sh`, its whole list with its own seeds: 213,202 seeds, 0 failed.
- Fresh seeds: 135 tests over 200 seeds each from 660039343, and the 36 tests whose own count is under 100 over a fresh range of that count: 0 failed.
- `scripts/conform.sh`: seeds 0 to 39 pass but for recall-truncate-2-3, the expected failure of #550; 10 fresh seeds from 14237 pass.

## Not checked
- Path cost and fault cost: no product code changes, only tests, the simulator and tools.
- Salts for tests with a fixed list of events or a pure function: they make no simulated run, so a salt does not reach them. Fault plans a harness draws from the seed itself keep their draw at every salt, on purpose.
- The five tests of chunkstore's three files are not in the second table.
- raftshard's seeded run no longer shows that its check of an old answer's lease can fail; the scripted tests hold the rule.

No note was found on cloud/briefs.
