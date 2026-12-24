READY: the two small findings are fixed and folded in, and nothing failed that passes on main. 29 of the 48 other chunkstore seeded tests did not get their fresh seeds in the four hours (listed below).

# Review of the write applied twice (#408, #391, #329)

Rebased onto origin/main b271999d, which holds base-tests9-c. Four commits; the function's commit and the older test's are in the first.
Use cloud/triagestore2-c: cloud/triagestore2 is the plain rebase, from before the findings were folded in, and -b has the same code as -c with older reports.
The mailbox had one note: no phone notifications. None was sent.

## Findings

1. **An older interval's late failure wiped a newer interval's note** (`versions.go`; fixed, in the first commit). The chunk then took writes past the
   newer interval's failed version again. Shown by TestAnOlderIntervalsLateFailureLeavesTheNewersNoted, which fails on the rule as it was: the store reports 5.2 whole
   without 5.1's blocks. It is the store's rule alone: by reading, a replica never gets there. A member takes only its current interval's
   versions (`memberUpdate`; `sameMembersAt` is a plant) and only once it persisted that interval's list (`mayJoin`), which follows a `PeerState` that answers
   ErrUnresolved while a record of the PG is open. A primary activates only with nothing unsettled (`Activate`).
2. **The give-up run's own last give-up counted toward "some seed gave up"** (test, #391; fixed, in its commit). The guard could pass with no
   give-up drawn by a seed.

No other fault found.

## The questions of the brief

- **Who clears the note.** Nothing has to: it binds only its own interval, and goes with the chunk's state once nothing of the chunk is open. The failure
  that sets it reaches the replica when the version's last record resolves (`Logged` with an error), and that ends the interval, as before the change. A version
  given back unsent sets no note. So the refusals last no longer than the interval did before. By reading.
- **A recovery or a restart.** A member refuses a recovery of the chunk in the failed interval already in the replica; a restart joins only the next interval. By reading.
- **ErrDropped.** The client is told `refused`; it keeps the operation and sends it again under the same request ID (`client.go`, `recv`). By reading.
- **A write waiting in admission** is refused once it is taken up again, or earlier by `dropWaiting` when the interval ends. Now a case of
  TestAPrimarysDiskIsNotWholePastAVersionItFailed.
- **Other paths.** Punches, and so truncates, pass the same check: a case of the same test. A recovery copy is left out on purpose; the replica drops it when the failure is
  heard (`fail`), by reading. Metadata shards log Raft rounds, not chunk versions, so the note does not concern them.
- **The request record without its data, after a restart.** The table of requests does not claim the write: a request counts only once its version's last record is there. The same test
  now restarts the disk, has peering keep 4.2 and asks. With `waitWhole` changed to take every request at once, the test fails.

## The three checks, each with a bug planted

| Check | Planted | Result |
| --- | --- | --- |
| #391, the give-up run | one interval in four never activates | seeds 0 to 23: the same 5 fail before and after the change, with "still unanswered" |
| #329, held writes over restarts | replay holds entries in the order it reads them | seeds 0 to 24: the same 5 fail before and after. The commit message says 11, with another form of the bug |
| #408, the source check | the former primary drops the acknowledged write; or holds it torn | the check fails both times, and passes with neither; its chunk was marked unfound by hand and the two members' credit removed |

The rule against writes past a failed version taken out: the scripted test fails, 4.3 whole without 4.2.

## A trace of the epoch model

**The read run can leave one, and it would have caught #408.** Tried, not kept: `conformBegin` and `conformWrite` in the run, `noteTable` where the real control plane's
tables are taken (`tendReal`), and in `tools/tracedata` versions of a chunk that fail together written newest first, as `OwnFail` takes only the newest. Seed
1073767754698 on main is then rejected at `ownfail` of 2.1 on disk 1, whose 2.2 is logged two lines later: the bug. With the fix the same seed passes that place.
What stops it from going on:
- The second writer, a new incarnation of the session: the model takes no `order` of it (two seeds of two that got there). Cut the trace where it starts, with `rcluster.traced`.
- An `unready` refusal by a member that had restarted has no step (seeds 0 and 1). Not looked into: code, mapping or spec.

TLC took 7 to 29 s to get to these places. With the cut, and if `unready` turns out to be mapping, I judge it under a day's work.

**The give-up run: not under a day**, I think. The model has the step (`GiveUp`), but the table's records carry no give-up, and neither `tracedata` nor `trace_epoch.tla` has a line for one. All three are needed.

## Checks

On the last code commit, a01d6b0b; nothing but this report came after it. Machine: 4 CPUs.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE=origin/main | every check passed, govulncheck too | 196 s |
| `internal/chunkstore`, whole and alone | ok | 1,436 s |
| `internal/node`, `meta`, `fsclient`, `ops`, `cmd/rock-solid`, two at a time | ok | 924, 189, 1,895, 1, 328 s |
| `scripts/fault-cost.sh` | passes; node-reboot was out of margin and passed when measured again over 72 seeds | 250 s |
| `scripts/pathcost.sh --check epoch` | passes | 11 s |
| conform, scripted traces | 43 of 43 | 848 s |
| conform, primary-change and resend runs, 20 seeds each from 61533644, and 3 fixed seeds | 41 of 43 traces | 974 s |
| #408's seeds 1073767754698 and 1074198906333 | pass | 3 s |
| TestNoPGServesReadsFromTwoPrimaries, 3,000 seeds | ok | 2,100 s |
| TestGiveUpsUnderFaultsLoseOnlyWhatIsLost, 1,000 seeds (#391) | ok | 1,353 s |
| TestRestartsKeepTheHeldWritesOfPGsDecidedApart, 1,000 seeds (#329) | ok | 365 s |
| 19 of the 48 other seeded tests of chunkstore, at their own count | ok | 3,955 s |

All random seeds start at 167549966000.

**The two traces that fail, fail on main too**: seed 61533648, primary-change and resend run, "no step for line 9", `persisted` of disk 4, PG 3, interval 1. Both were replayed on b271999d with the
same line. It stands before any write. An open discrepancy, not of this change, and I found no open issue that names it.

The 19 that ran: TestReplicatedWritesSurviveFaults, its small-disk and two-pools runs, the four TestPeeringKeepsAcknowledgedWrites runs, both
TestALeftMemberDownAtItsMovesEnd runs, TestALeftMemberSettledEarlyLosesAnAcknowledgedWrite, TestAMemberRestartingPastALostRecordLosesNoWrite, TestNoFencedSessionsWriteIsApplied,
TestTheProtocolFuzzerKeepsTheChunkServersInvariants, TestChunkClientsWriteAcrossPrimaryChangesAndAFence, TestNoChunkOfADeletedVolumeOutlivesItsSweep, TestReplayPastPendingWrites,
TestP7SplitsAPoolWithWritesInFlight, TestMetamorphic, TestCleanerSurvivesCrashes.

## What is left

- Fresh seeds of the 29 others, which passed only with the package's own few seeds:
  TestOverwritesOnASmallDiskKeepTheCleanersInvariants, TestReadsCompletingOutOfOrderReadWhatWasWritten, TestRecoveryAndRebuildEqualLiveIndex, TestRecoveriesMatchTheCrashOracle, TestRaftShardsOnTheStoreCheckpointCompactAndRecover, TestRaftShardsRetainAtMostTheirShare, TestPoolFiguresHoldTheirBounds, TestPlacementKeepsItsRules, TestSubBlockWrites, TestSubBlockWritesMatchTheByteOracle, TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost, TestRotAmongFaultsIsRepairedOrTrulyLost, TestStickyBadRegionsOnSlotDisksAreRepaired, TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost, TestReplayBuildsScenario, TestChunkClientsNextHolderOnAnOldTable, TestAClientKeepsItsRequestIDRules, TestWritesPassTheWriteLimitOnlyWhereAdmitted, TestARefillLeavesTheGrantsTheirRoomOnTheRealGroup, TestNoGrantIsRaisedWhileARefillCopies, TestTheDetectorMarksAFailedDiskDown, TestAStoppedNodesDiskIsNotMarkedStalled, TestASlowDiskIsNotMarkedStalled, TestAClonedDiskIsRefused, TestWriteAdmissionHoldsAt90And95PercentFull, TestAbsentFreezeE3, TestADiskCutOffBrieflyRejoinsAfterTheHeal, TestCrashBetweenRunAndManifest, TestRangeRemovalsMatchPointRemovals.
- For whoever takes the trace on: what the `unready` lines of the read run's seeds 0 and 1 are.
- Seed 61533648 of the conformance runs, above.
