# Checks of cloud/base-lostrecord: giving up a lost log record (#419, #405)

**PASSED for every check that ran to its end; the review found one BLOCKING bug.** No check failed. Not every check ran: 51 of 51
TLC configurations and 47 of 65 seeded tests finished; the table names the seeded tests that did not run.

| Commit | Verdict | Why |
|---|---|---|
| `1b0e1e16` #419, a group whose disks all lost a log record can be given up | **FIX** | B1: after the second give-up the copies of a chunk differ for good, and a block reads one value or another as the primary moves |
| `e3f7e118` #405, a record passed as lost stays lost | **LAND**, with M1 and M2 fixed first if possible | no data bug found; the text tells an operator to look where nothing is shown, and that other disks have the data when they may not |

`e3f7e118` sits on `1b0e1e16`, so it lands alone only after a rebase.

## Checks

| Check | Result |
|---|---|
| 1. `scripts/lint.sh`, `MODEL_GATE_BASE=7d0285cb1` | passed |
| 2. `internal/chunkstore`, whole | passed: its 1,139 tests, of which 8 skip themselves, in four processes of a quarter each (see below) |
| 2. `internal/disklog`, `node`, `meta`, `ops`, `loop` and below, `cmd/rock-solid`, whole | passed |
| 2. importers: `chunkstore/storetest`, `csi`, `driver/tcp`, `driver/uring`, `frontend/fuse`, `fsclient`, `lsm`, `raftshard`, `sim/metamorphic`, `tools/recalldata` | passed |
| 3. TLC | all 51 of 51 configurations finished, each as expected |
| 4. conformance, every scripted trace (`^TestConformSc`) | passed |
| 4. conformance, seeds 0 to 4 of `TestPeeringKeepsAcknowledgedWritesAcrossPrimaries` | passed |
| 4. conformance plants: the 8 scripted epoch ones, `lostHoldsZero` among them, and the voter, lease, recall and purge ones | passed |
| 4. conformance plants `ownInterval`, `reportDecided`, `recoverFromListed`, `peerInOldInterval`, `oldReport` on seeds 0 to 9 | passed, each caught |
| 4. `scripts/fault-cost.sh` | passed; `node-reboot` was out of margin at first and within it over 72 seeds |
| 4. `scripts/pathcost.sh --check epoch` | passed |
| 4. seeded tests of chunkstore and disklog | 47 of 65 finished, all passed; the rest not run |
| 5. the first commit alone | builds; its own tests pass |

The first run of `internal/chunkstore`, as one process, was killed for memory at 10 GB after 46 minutes: I had TLC running beside it. It had
reported no failure. I ran it again in four parts, with `GOMEMLIMIT=3GiB`, so not as the one process the brief asks for.
The branch changes no conformance plant, so the five primary-change plants are my choice of those nearest its peering rules.

## Findings

### B1. BLOCKING, commit 1, run: after the second give-up two disks hold different bytes under one version

`internal/chunkstore/giveup.go:188` (`Revert`), reached through `checkGiveUp`, `giveup.go:31`.

Disks 1 and 2 are both up. A chunk takes 11, then 14 over it, on block 0, then 18 on block 1; every write is acknowledged on both disks. Disk 1 restarts
past the record of 14, disk 2 past an older record, of another chunk. So disk 2 holds the chunk complete, and disk 1 holds 11 beside 18.

1. The first give-up leaves the chunk unfound. That is right.
2. At the second, each disk clears its own listing and keeps its own copy, as both name 18's version. Peering takes both for
   the same version. The PG is active, with 0 chunks unfound and 0 lacking.
3. Block 0 reads 11 while disk 1 leads, 14 once disk 2 leads, and 11 again when disk 1 is back. Nobody wrote in between.

If disk 1 leads, the acknowledged 14 is gone from every read though disk 2 holds it. Over every pair of lost records of an 8-write
history, 20 of 64 end with two copies that differ. Nothing I ran repaired the difference.

It is new with this commit: the rule before it refuses this give-up (`TestReviewTheOldRuleRefusesTheGiveUpOfTwoMuteDisks`). TLC could not see it, as
`ci-giveup-mute` and `ci-giveup-mute-again` have one block a chunk (`Blocks1`), where a version is its content.

The operator is not told. The second question says the chunks "go back to the newest version a member left holds whole"
(`cmd/rock-solid/admin.go:178`), and here the copy served is a mix. The guide does say it "may mix newer blocks with older ones", but not
that another disk may hold a better copy, or that the disks may disagree.

Repro: `go test -run 'TestReviewCopiesAgreeAfterASecondGiveUp|TestReviewASecondGiveUpKeepsTheWholeCopy' ./internal/chunkstore` (both fail).

Suggested fix, not tried: let one disk's copy win. The give-up names, per chunk, the disk whose copy is kept, and every other member that answered as
lost drops its own, is listed, and is refilled from it. Then say in the question that the copy may mix old and new blocks, and which disk it comes
from, so that the operator can choose. Add a two-block configuration of the mute give-up with an invariant that members off the list hold the same content.

### M1. MINOR, commit 2, run: `inspect` never names a record the node has given up

`cmd/rock-solid/inspect.go:134` (`gaveUp`). It lists what its own recovery would write over. Once the node's start has done so, the next
recovery finds the dead header and writes nothing, so `records_given_up` is `[]`; `lost_lsn` still names the record while the index does not
cover it. `docs/operator/how-to/troubleshoot.md` says "the node's log and `rock-solid inspect` name it and its block". `inspect` needs the node
stopped, so an operator who follows the guide always runs it after that start, sees an empty list, and concludes that nothing was given up.

Repro: `go test -run TestReviewInspectNamesARecordTheNodeGaveUp ./cmd/rock-solid` (fails).
Fix: have recovery also report the dead headers it finds (`PassLost` skips them at `recovery_lost.go:155`), or say in the guide that only the node's log names the block.

### M2. MINOR, commit 2: the log line for a given-up record says two things that may be false

`cmd/rock-solid/node_linux.go:324`.

- "its placement groups take what it held from other disks" (read). They do when another disk has it. In the case of #419 none does, and the write is gone. A person reading
  this at 3 in the morning goes back to bed, or wipes another disk of the PG. Say: "if no other disk holds it, that write is lost: see `explain disk`".
- "block N, which held it" (run). One record that may lie in either of two places is logged twice, each time as the block that held it:
  `go test -run TestReviewOneLostRecordIsNamedAtOneBlock ./internal/disklog` (fails). Say "which may have held it".

### M3. MINOR, commit 2, read: "block N of its log" is a block of the device

`node_linux.go:329`, and "as block N" at 324. The number is an LBA of the device, in 4 KiB blocks, not an offset in the log, and neither line gives the
unit. Someone who checks the sector with `dd` or `smartctl` looks in the wrong place. Say "4 KiB block N of the device".

### M4. MINOR, commit 1, read: the question before the first yes is hard to follow

`cmd/rock-solid/admin.go:182`. Naming the disks is right. But the sentence runs on through a colon into "its primary reports no chunk
unfound, so if the interval never activated every chunk goes on from ...", which asks the reader to know intervals. "lost" means declared lost in one
sentence and a lost record in the next. That a chunk may read old data **with no error and without being listed** is only in the guide. Lead with
that, then name the disks, then say that a second give-up may be needed.

### M5. MINOR, commit 1, read: `status` says two things about the same disk

`internal/ops/items.go:156` still says that the PGs of a disk past a lost record are "each waiting for another member up in every interval the disk was".
Beside it the new line says that no other disk is left that can answer. Someone who reads the first waits for a disk that will not help.

### M6. MINOR, both commits, run: rules with no test

These planted bugs pass every test I ran on them:

- `lost-any-reply` (`replica_peer.go:723`): a disk that answered soundly is reported as past a lost record, so the leader could take a give-up it must
  refuse. `TestReviewOnlyALostAnswerIsReportedLost` checks the rule.
- `facts-no-lost` (`internal/node/facts.go:293`): `status` and `explain pg` never name the give-up.
- `clone-drops-rereading` and `device-drops-overwritten` (`internal/node/device.go:102` and `:530`), `take-no-overwritten-line` and `take-no-rereading-line`: the node's log says nothing of
  the wait or of the records given up. `TestReviewTakeLogsWhatTheDeviceWaitsForAndGaveUp` checks the last two.
- `overwrites-blobs-only` and `sum-not-compared` (`recovery_lost.go`): `TestReviewALostRecordOfBlobsAloneIsLeftAsItWas` and `TestReviewABlockThatSettlesLosesNothing` check them; each fails under its plant.
- `no-rearm` (`recovery_lost.go:107`): a start could wait for ever with two lanes waiting until different times. The code is right by reading; I have no test that reaches it.
- `inspect-no-lost-lsn`. `mute-while-active` and `lost-while-decided` hide behind each other: either rule alone gives the same answer.

## The questions of the brief

- **Can the give-up lose an acknowledged write a disk still held?** The first one, no: in all 64 pairs of lost records on two disks, and all 8 on one disk
  left, no wrong byte was read with status OK but for what the lost record itself held. The second one, yes: B1.
- **Can it bring back a dropped write?** Only one nobody was told was safe, which the question says (`TestAGiveUpOfMuteDisksKeepsEveryAcknowledgedWrite`).
- **Does a long wait to read a block again say so once, and end?** Yes. With 2, 8 and 20 bad headers the device names one block once and opens within
  5 s (`TestReviewADeviceWithManyBadHeadersSaysSoOnce`), and a block that gives other bytes at every read ends the wait after 2.1 s
  (`TestReviewABlockThatNeverReadsTheSameEndsTheWait`). After that first line nothing more is logged until the disk opens, however long a slow drive takes.

## TLC configurations

| Configuration | Result |
|---|---|
| `neg-give-up-not-stopped` | ok: violates GiveUpOnlyLost, 8s |
| `neg-give-up-candidate` | ok: violates GiveUpOnlyLost, 7s |
| `neg-member-no-ask` | ok: violates GatesSettle, 63s |
| `ci-full-source` | ok: depth 29, 6168 distinct states, 37s |
| `ci-peer-ready` | ok: depth 21, 734 distinct states, 25s |
| `neg-give-up-found` | ok: violates GiveUpOnlyLost, 8s |
| `neg-restart-no-ask` | ok: violates PeeringSettles, 47s |
| `neg-restart-same-interval` | ok: violates OneWritePerVersion, 27s |
| `neg-lost-record-returns` | ok: violates ReadsAcked, 22s |
| `neg-lost-replay-clears` | ok: violates NothingCommittedDropped, 59s |
| `ci-lost-stays` | ok: depth 32, 7823 distinct states, 48s |
| `neg-lost-counts` | ok: violates NothingCommittedDropped, 73s |
| `neg-doubt-in-memory` | ok: violates NothingCommittedDropped, 272s |
| `ci-lost` | ok: depth 23, 134391 distinct states, 290s |
| `neg-skip-past-give-up` | ok: violates NothingCommittedDropped, 362s |
| `neg-no-restart-wait` | ok: violates OneReader, 383s |
| `neg-lost-not-stopped` | ok: violates PeeringSettles, 67s |
| `neg-replay-forgets-drops` | ok: violates NoStranded, 189s |
| `ci-lost-fill-source` | ok: depth 31, 279292 distinct states, 296s |
| `ci-giveup-lose-lost` | ok: depth 37, 208926 distinct states, 401s |
| `neg-unfound-ahead` | ok: violates PrimarySource, 306s |
| `ci-giveup-revert` | ok: depth 32, 484026 distinct states, 938s |
| `neg-map-on-replay` | ok: violates NoStranded, 1137s |
| `ci-giveup-stopped` | ok: depth 30, 856165 distinct states, 1526s |
| `ci-lost-two-blocks` | ok: depth 28, 903964 distinct states, 804s |
| `ci-giveup-restart` | ok: depth 38, 561295 distinct states, 725s |
| `ci-giveup-mute-again` | ok: depth 24, 263795 distinct states, 565s |
| `ci-giveup-lose` | ok: depth 34, 835144 distinct states, 1078s |
| `ci-giveup-mute` | ok: depth 27, 341001 distinct states, 2061s |
| `ci-giveup-found-lost` | ok: depth 33, 285409 distinct states, 559s |
| `ci-giveup-left` | ok: depth 31, 39201 distinct states, 52s |
| `ci-giveup-lost-blocks` | ok: depth 36, 381117 distinct states, 495s |
| `ci-giveup-lost` | ok: depth 36, 381117 distinct states, 379s |
| `ci-giveup-removed-in2` | ok: depth 30, 1334398 distinct states, 1094s |
| `ci-giveup-removed-later` | ok: depth 29, 396574 distinct states, 162s |
| `ci-giveup-removed` | ok: depth 29, 596339 distinct states, 468s |
| `ci-giveup-restart-before` | ok: depth 36, 234063 distinct states, 284s |
| `ci-giveup-two-chunks-later` | ok: depth 26, 146131 distinct states, 81s |
| `ci-giveup-two-chunks-other-first` | ok: depth 30, 593318 distinct states, 406s |
| `ci-giveup-two-chunks` | ok: depth 30, 593318 distinct states, 431s |
| `ci-giveup-window` | ok: depth 32, 262373 distinct states, 430s |
| `ci-lost-dropped-listed` | ok: depth 22, 146021 distinct states, 202s |
| `neg-give-up-keeps-activated` | ok: violates GiveUpKeepsHeld, 13s |
| `neg-give-up-skips-silent` | ok: violates GiveUpKeepsHeld, 6s |
| `neg-give-up-wipes-lost` | ok: violates GiveUpKeepsHeld, 23s |
| `neg-lost-dropped-returns` | ok: violates ReadsAcked, 111s |
| `neg-skip-past-found` | ok: violates NothingCommittedDropped, 361s |
| `ci-giveup-restart-back` | ok: depth 41, 1229182 distinct states, 619s |
| `ci-lost-image-in1` | ok: depth 35, 289477 distinct states, 161s |
| `ci-lost-image` | ok: depth 37, 261552 distinct states, 158s |
| `ci-lost-image-upto1` | ok: depth 36, 376386 distinct states, 212s |


## Seeded tests, each at its own count in `scripts/seeds.sh`

| Test | Result |
|---|---|
| `TestEveryAcceptedItemDecodes` | ok, 2000 seeds in 1210 s |
| `TestGiveUpsUnderFaultsLoseOnlyWhatIsLost` | ok, 200 seeds in 863 s |
| `TestAMemberRestartingPastALostRecordLosesNoWrite` | ok, 200 seeds in 217 s |
| `TestRotAmongFaultsIsRepairedOrTrulyLost` | ok, 200 seeds in 135 s |
| `TestRotAndPowerCutsAreToldApart` | ok, 500 seeds in 51 s |
| `TestRandomCrashesKeepAcknowledgedRecords` | ok, 500 seeds in 280 s |
| `TestRandomCrashesOverChunkSlotsOpen` | ok, 300 seeds in 109 s |
| `TestDamagedSegmentHeadersNeverLoseARoundUnseen` | ok, 2000 seeds in 222 s |
| `TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost` | ok, 40 seeds in 971 s |
| `TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost` | ok, 200 seeds in 79 s |
| `TestStickyBadRegionsOnSlotDisksAreRepaired` | ok, 40 seeds in 109 s |
| `TestRestartsKeepTheHeldWritesOfPGsDecidedApart` | ok, 400 seeds in 194 s |
| `TestRecoveriesMatchTheCrashOracle` | ok, 200 seeds in 293 s |
| `TestRecoveryAndRebuildEqualLiveIndex` | ok, 200 seeds in 537 s |
| `TestReplicatedWritesSurviveFaults` | ok, 1000 seeds in 730 s |
| `TestPeeringKeepsAcknowledgedWritesAcrossPrimaries` | ok, 500 seeds in 364 s |
| `TestTheProtocolFuzzerKeepsTheChunkServersInvariants` | ok, 500 seeds in 582 s |
| `TestAnythingSubmitAcceptsDecodes` | ok, 2000 seeds in 395 s |
| `TestOracleCatchesReplayPastATornRound` | ok, 1000 seeds in 378 s |
| `TestQuarantinedSegmentsAreNeverReused` | ok, 500 seeds in 59 s |
| `TestPoolFiguresHoldTheirBounds` | ok, 20000 seeds in 4 s |
| `TestABitFlipInARecordFailsItsChecksum` | ok, 20 seeds in 7 s |
| `TestADiskCutOffBrieflyRejoinsAfterTheHeal` | ok, 6 seeds in 9 s |
| `TestCrashBetweenRunAndManifest` | ok, 4 seeds in 4 s |
| `TestEveryItemIsAcknowledgedOnAFailSlowDisk` | ok, 10 seeds in 7 s |
| `TestAFailedWriteOrFlushIsFinalForTheOpenLog` | ok, 20 seeds in 11 s |
| `TestAbsentFreezeE3` | ok, 50 seeds in 14 s |
| `TestStalledCheckpointBoundsReplay` | ok, 10 seeds in 11 s |
| `TestTheFirstFlushFailedOnEverySeedKeepsTheFailureRule` | ok, 100 seeds in 26 s |
| `TestRangeRemovalsMatchPointRemovals` | ok, 6 seeds in 20 s |
| `TestAClonedDiskIsRefused` | ok, 30 seeds in 86 s |
| `TestAClientKeepsItsRequestIDRules` | ok, 2000 seeds in 49 s |
| `TestSubBlockWrites` | ok, 500 seeds in 91 s |
| `TestReplayPastPendingWrites` | ok, 2000 seeds in 90 s |
| `TestRaftShardsRetainAtMostTheirShare` | ok, 200 seeds in 79 s |
| `TestNoGrantIsRaisedWhileARefillCopies` | ok, 200 seeds in 101 s |
| `TestCleanerSurvivesCrashes` | ok, 500 seeds in 114 s |
| `TestRaftShardsOnTheStoreCheckpointCompactAndRecover` | ok, 200 seeds in 147 s |
| `TestASlowDiskIsNotMarkedStalled` | ok, 300 seeds in 139 s |
| `TestReplicatedWritesSurviveFaultsOnASmallMemberDisk` | ok, 20 seeds in 64 s |
| `TestPlacementKeepsItsRules` | ok, 1000 seeds in 154 s |
| `TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWrites` | ok, 200 seeds in 116 s |
| `TestALeftMemberSettledEarlyLosesAnAcknowledgedWrite` | ok, 200 seeds in 134 s |
| `TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup` | ok, 300 seeds in 159 s |
| `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesOnTheRealGroup` | ok, 120 seeds in 180 s |
| `TestARefillLeavesTheGrantsTheirRoomOnTheRealGroup` | ok, 300 seeds in 163 s |
| `TestChunkClientsNextHolderOnAnOldTable` | ok, 300 seeds in 230 s |

Not run, for lack of time (18): `TestSlotRoundsKeepTheTraceRules`, `TestP7SplitsAPoolWithWritesInFlight`, `TestMetamorphic`, `TestOverwritesOnASmallDiskKeepTheCleanersInvariants`, `TestReadsCompletingOutOfOrderReadWhatWasWritten`, `TestSubBlockWritesMatchTheByteOracle`, `TestReplicatedWritesSurviveFaultsInTwoPools`, `TestReplayBuildsScenario`, `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne`, `TestPeeringKeepsAcknowledgedWritesInTwoPools`, `TestNoPGServesReadsFromTwoPrimaries`, `TestNoFencedSessionsWriteIsApplied`, `TestChunkClientsWriteAcrossPrimaryChangesAndAFence`, `TestNoChunkOfADeletedVolumeOutlivesItsSweep`, `TestWritesPassTheWriteLimitOnlyWhereAdmitted`, `TestTheDetectorMarksAFailedDiskDown`, `TestAStoppedNodesDiskIsNotMarkedStalled`, `TestWriteAdmissionHoldsAt90And95PercentFull`.

## One bug planted in each new rule

The tests of the branch, not mine. The seeded runs of give-ups and lost records were left out of these runs.

| Plant | Result | By |
|---|---|---|
| `rereading-always-0` | caught | `TestADeviceOnALoopOpensPastAnUnreadableHeader` |
| `store-rereading-0` | caught | `TestADeviceOnALoopOpensPastAnUnreadableHeader` |
| `device-floods` | caught | `TestADeviceOnALoopOpensPastAnUnreadableHeader` |
| `clone-drops-rereading` | survived | - |
| `device-drops-overwritten` | survived | - |
| `take-no-overwritten-line` | survived | - |
| `take-no-rereading-line` | survived | - |
| `gaveup-empty` | caught | `TestInspectOpensPastAnUnreadableHeader` |
| `inspect-no-lost-lsn` | survived | - |
| `timer-not-to-recovery` | caught | `TestADeviceOnALoopOpensPastAnUnreadableHeader` |
| `loop-drops-timer` | caught | `TestADeviceOnALoopOpensPastAnUnreadableHeader` |
| `wait-per-block` | caught | `TestAStartWaitsOnceForAllItsBadBlocks` |
| `no-wait` | caught | `TestAHeaderIsReadAgainForTwoSecondsBeforeItIsGivenUp` |
| `sum-not-compared` | survived | - |
| `late-reads-twice` | caught | `TestAStartWaitsOnceForAllItsBadBlocks` |
| `overwrites-covered` | caught | `TestALostRecordTheIndexHoldsKeepsItsHeader` |
| `overwrites-blobs-only` | survived | - |
| `only-used-hole` | caught | `TestALostRecordStaysLostOnceItsBlocksReadWell` |
| `dead-count-off` | caught | `TestALostRecordStaysLostOnceItsBlocksReadWell` |
| `dead-not-seen` | caught | `TestALastHeaderReadingAnEarlierLostLSNIsLost` |
| `no-rearm` | survived | - |
| `store-after-0` | caught | `TestABadBlobBlockUnderARoundAndChunkWritesHaltsTheReplicaAndLosesThePGs` |
| `store-refuses-late` | caught | `TestAStoreHostingRaftFailsOpenPastALostRecord` |
| `voter-passes-lost` | caught | `TestACtlVoterPastALostRecordStopsAtEveryRestart` |
| `mute-old-interval` | caught | `TestAGiveUpNeedsEveryMemberMute` |
| `mute-while-active` | survived | - |
| `any-lost-is-all` | caught | `TestAGiveUpNeedsEveryMemberMute` |
| `must-hear-mute` | caught | `TestAMuteDiskAPGMustHearIsNotGone` |
| `hear-nobody` | caught | `TestAGiveUpKeepsWhatADiskThatIsOffForAMomentHolds` |
| `hear-not-mute` | caught | `TestAPGWhoseMembersAllPassedALostRecordHasAWayOut` |
| `all-drops` | caught | `TestAGiveUpCannotNameTheChunkOfTheLostRecord` |
| `lost-while-decided` | survived | - |
| `lost-any-reply` | survived | - |
| `admin-no-lost` | caught | `TestAGiveUpIsAnsweredWithWhatItDropped` |
| `facts-no-lost` | survived | - |

## My tests

All are in `review_*_test.go`. Four fail on purpose, each the repro of a finding: `TestReviewCopiesAgreeAfterASecondGiveUp`,
`TestReviewASecondGiveUpKeepsTheWholeCopy` (B1), `TestReviewInspectNamesARecordTheNodeGaveUp` (M1) and `TestReviewOneLostRecordIsNamedAtOneBlock` (M2). The checks above
ran on the branch's tip without them.
