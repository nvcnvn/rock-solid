DO NOT LAND: a disk that lost the first blocks of a write still calls its copy whole and serves the old bytes, in a case that main doubts

Review of `a1d23b0de` and `ae3d653ec` (#551) on `cloud/base-midpart551`. Nothing is fixed here. The tests are in `internal/chunkstore/review_midpart_*_test.go`.
Mailbox: no note found, last looked for before this report.

The two ways of #551 are closed, and the change doubts about half as many sound chunks as main does. One hole is new, and comes from the second loosening the author asked about.

## 1. BLOCKING, worse than main: first blocks from block 0 on "need no proof"

`internal/chunkstore/store_peer.go:445` (the `e.First > 0 &&` in `Store.unbroken`). Run.

1. An undecided write from block 0 on lies in several records. The disk logs its writer's entry and its first blocks again.
2. The new record of the writer's entry rots, and the disk restarts before a checkpoint passed the first records. Replay finds the writer's first record, so the copy is whole. The
   first blocks lie after the lost record, away from the writer: main doubts the chunk. This change does not, as they start at block 0, so no doubt is kept.
3. The entries now lie in another order: the writer, the later parts, then the first blocks. The disk logs them again in that order.
4. The record of the first blocks rots, and the disk restarts. The writer lies before the parts left, and nothing of the chunk follows the lost record. The check
   for such chunks takes "the writer before the blocks" as proof that no block is missing, and the disk reports the copy whole.

A user reads the start of the range as it was before the write, with no error. It takes two rotted records and two restarts while one group stays undecided, so it is rare; a group that
waits for an operator is in that state for hours. The author's argument (the writer is always logged again first) holds only while the entries lie in their first order.

- Scripted: `go test ./internal/chunkstore -run TestReviewMidpartTheFirstBlocksLoggedAgainAfterTheRestAreMissed` **fails here** (block 0 reads 0, want 1) and **passes on `origin/main` and on `a1d23b0de^`**.
- Found by the author's own run on fresh seeds: `go test ./internal/chunkstore -run '^TestAWriteLoggedAgainAndLostInPartIsNotWhole$' -seed 551230987`. It passes on main and on `a1d23b0de^`.
  It is 1 failure in 5,000 fresh seeds (551230000 to 551230999, 660000000 to 660003999).

Two repairs tried in scratch copies, neither pushed. Both pass the scripted test and that seed:

| Repair for a chunk named after a lost record | Copies reported whole, author's run, seeds 0 to 299 | Author's tests of the gap and of block 0 |
|---|---|---|
| Ask that a write's entries lie in rising LSN order, else doubt | 48 | pass |
| Ask for the writer's own record also from block 0 on | 42 | `TestAWriteFromBlockZeroIsWholeThoughItsWriterLiesApart` fails |

I recommend the first. It also passed 4,000 fresh seeds of the author's run (from 660000000) and 400 of my long histories. The full suite was not run on it.

## 2. FOLLOW-UP: replay reads every held entry once per decision marker

`store_peer.go:539` (`noteGaps`), called at `:523`. Run (`TestReviewMidpartReplayTime`, `-review.held=N`, 128 PGs with one marker each after the lost record, on this shared 4-CPU machine, so rough):

| Chunks held | Markers, without the check | Markers, with it | The check at the end |
|---|---|---|---|
| 16,384 | 0.1 s | 0.5 to 0.9 s | 0.05 s |
| 65,536 | 0.35 s | 2.7 to 3.0 s | 0.2 s |
| 262,144 | 1.8 s | 14 to 15 s | 0.7 to 1.1 s |

The first row is about what a replay window of 64 MiB holds in 4 KiB writes. The last needs many small entries, such as punches, or a floor held for long (read, not run). It happens only past a lost record, but on the core that serves the node.
Most of the time goes into building the map of held entries again after each marker. Looking at the PG before the chunk's list saves only a third (9.8 s in the last row); grouping the held entries by PG would save the rest.

## 3. FOLLOW-UP: the 400 seeds of `scripts/seeds.sh` do not reach finding 1

Its scripted test should land with the repair. For each part of the rule taken out, the first seed that fails:

| Part taken out | The new run, 400 seeds | `TestAVersionReportedWholePastLostRecordsIsWhole`, 200 seeds |
|---|---|---|
| the check at the start | 162 | none |
| the check before a decision | 44 | none |
| the writer after its blocks | 174 | none |
| the writer's own record | 3 | 159 |
| a gap in block numbers | 49 | 51 |
| a gap in version numbers | none | 0 |
| a decision after the record | 44 | 15 |
| a write that lacks its end | none | none |

The last row changes no report that my histories could see either: such a write is torn, so it is never reported whole. Every other part is found by one of the two runs.

## The brief's questions

1. **The order.** Broken, finding 1. These hold: every part logged again twice, a restart between two parts, two lost records, a second write over the range, a checkpoint past the lost record and a second
   restart (`TestReviewMidpartCases`, 8 cases, 5 of which fail on `a1d23b0de^`). About 8,400 long random histories of two chunks (`TestReviewMidpartLongHistories`: overlapping writes and punches, commits, refills, crashes in the middle, stalled
   checkpoints) found nothing, and did not find finding 1 either, so they are weak evidence for that corner.
2. **The two loosenings.** Block 0: finding 1. Versions that the checkpoint maps whole: no torn copy found.
3. **Ways to settle.** A decision, twice restarted, one of another PG count, and one that keeps an older image: covered, run. A give-up's revert, a purge and a drop name the chunk in an entry that is no write, so it is doubted: read. A truncate is a numbered punch: in the histories.
4. **The cost of a doubt.** 48 chunks in 4 PGs, one record lost, 300 histories from seed 1000, 218 past a lost record (`TestReviewMidpartDoubtsOnABusyDisk`):

   | | `origin/main` | `a1d23b0de^` | here |
   |---|---|---|---|
   | chunks doubted | 6,455 | 6,043 | 3,170 |
   | of them sound | 6,294 | 5,882 | 3,048 |
   | per history, of 48 | 30 | 28 | 15 |

   Refills end: no start that found no lost record still reported a doubt. A second restart while the log still shows the lost record doubts about as many chunks again, on main too. An operator sees the lost record's LSN and the PGs that
   answer as lost, not the chunks in doubt, as on main (read).
5. **The seeded run:** finding 3.
6. **Replay time:** finding 2.

## Checks

All on `ae3d653ec`, or on this branch, which adds tests alone.

| Check | Result |
|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE=ae3d653ec` | passed, before the last report commits |
| `internal/chunkstore` whole, in 24 parts | passed. A first run in one piece hit its 40-minute limit beside my other runs; no test had failed |
| dependents: storetest, ops, meta, node, fsclient, csi, both drivers, fuse, looptest, nettest, `cmd/rock-solid`, fuselayers, recalldata | passed |
| 1,000 fresh seeds from 551230000 of each of 17 runs with restarts, rot, lost records or give-ups | 15 passed; the new run fails at 551230987 (finding 1), the slot run at 551230433 (below) |
| the new run, 4,000 more seeds from 660000000 | passed |
| epoch conformance: scripted; primary-change and resend on seeds 0 to 39 and 551230000 to 551230009 | passed: 62 scripted traces, then 80 and 20 |
| `scripts/fault-cost.sh`, `scripts/pathcost.sh --check epoch` | passed |

The 17 runs: `TestAMemberRestartingPastALostRecordLosesNoWrite`, `TestAVersionReportedWholePastLostRecordsIsWhole`, `TestAWriteLoggedAgainAndLostInPartIsNotWhole`, `TestCleanerSurvivesCrashes`, `TestGiveUpsUnderFaultsLoseOnlyWhatIsLost`, `TestPeeringKeepsAcknowledgedWritesAcrossPrimaries`, `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne`, `TestRecoveryAndRebuildEqualLiveIndex`, `TestReplayBuildsScenario`, `TestReplayPastPendingWrites`, `TestReplicatedWritesSurviveFaults`, `TestRestartsKeepTheHeldWritesOfPGsDecidedApart`, `TestRotAmongFaultsIsRepairedOrTrulyLost`, `TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost`, `TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost`, `TestStickyBadRegionsOnSlotDisksAreRepaired`, `TestSubBlockWritesMatchTheByteOracle`.

**A failure of the stack, not of this change:** `go test ./internal/chunkstore -run '^TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost$' -seed 551230433` says "no two members hold different data under one
version". It fails on `a1d23b0de^` too and passes on `origin/main`. By bisection the first commit it fails on is `4a0211d6c` (a drive is formatted only if its first 64 MiB read as zeros), the first of the stack over
`e90a94864`, which passes. That commit adds reads at a disk's start, so it may only move the schedule onto an older bug: not looked into. It needs an owner before the stack lands. The other 999 seeds of that run passed.

## Not checked

- Slot disks in my own histories: only the repository's slot runs. A slot write is one entry from block 0 on, so it has no middle part (read).
- The log full in the middle of logging again: my histories end where the log takes no more writes, so nothing is proven there.
- No round, no TLC model run, no conformance plants. The two repairs above beyond what is said.
- My four test files are not in `scripts/seeds.sh` or the liveness registry; lift the scripted test of finding 1, not the rest.

Tokens: session=c3dba541-e135-5037-a660-820720e02301 fresh=808490 cached=16390182 out=80723
