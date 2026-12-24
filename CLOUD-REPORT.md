# The lost writes no fsync reported (#494): the findings of two reviews

Branch `cloud/untoldloss-3`, seven commits on origin/main 099475670. This report is the last commit and is not to land.
"R1" is cloud/review-untoldloss, "R2" cloud/review-untoldloss-2.

## Verdict

Done, and every check below passes. Two things need you before the gate:

1. **Main has moved, and the branch conflicts with it in two files** (last section). I kept the base you named.
2. **PostgreSQL with a table over 1 GB needs a restart to get past a loss** (R2's finding 1). It loses no row. I documented it and did not
   build R2's cure; say if you want it before landing.

## Findings of R1

| # | What I did | Commit |
|---|---|---|
| 1, node run | The write-back run excuses a read that fails `EIO` while the mount holds a loss of that file no `fsync` reported to every handle, and nothing else. Seed 17 of both tests passes. Planted, every `READ` of a file with no such loss fails once a session ended: the run fails (`TestAReadFailingWithNoLossHeldFailsTheWriteBackRun`) | f00c305d |
| 2, B on every mount | Decided by the coordinator, not reopened. The guide says the price and the way out | 65539af7 |
| 3, 8, cost | A map to the entries of an ordered list. `TestCallsBesideManyLossesGoOverNone`: at 6,000 lost files an open, a read, a write, an fsync and a close go over none of them, a state write over each once. Times below | 5afa7181, 293d0429 |
| 4, `RWF_DSYNC` | Said in lost-writes.md as open until #452's change lands. Not built | 65539af7 |
| 5, hand-over | R1's test taken, and it also holds 23. 13, 23, 24, 34 and 36 have tests; each rule undone alone fails one | 5afa7181, f00c305d |
| 6, a second name | Decided on `o.attr`, the attributes the transaction checked, for unlink and for rename. `TestALossOutlivesANameTheFileKeeps` | f00c305d |
| 7, losses let go of | Counted: in the daemon's log, `forgotten_losses` in the facts, a line of `explain mount` | 5afa7181 |
| 9, 10, section 7, pages | lost-writes.md split by topic; the guide rewritten. `mount_unread` is `mount_unreadable`, `unread_files` is `unreadable_files`. The headline says "A mount lost writes before they reached the disks" instead of "Data is safe" while a mount has unreadable files or counts lost ones | f00c305d, 65539af7 |

24 had its guard (`maxStateLosses`); only the test was missing.

Cost in memory, with a state listed after each call as the daemon does, one run each on an idle machine:

| 6,000 lost files | main 099475670 | cf02d9637 | now |
|---|---|---|---|
| open and close of another file | 0.37 ms | 12.6 ms | 0.74 ms |
| the first `FLUSH` of each | 1.7 s | 29.3 s | 2.6 s |

A state write beside 6,000 losses still costs up to twice main's, as it lists the losses too. Not measured on a mount.

## Findings of R2, its report fb5a27b4d

| # | What | What I did | Commit |
|---|---|---|---|
| 1, blocking | A table over 1 GB: PostgreSQL's checkpoint asks the first file's size, gets `EIO` and never reaches an `fsync`; only a restart ends it | **In the guide and the design page, not cured. Yours to decide, see below** | 65539af7 |
| 2, blocking | A removed or replaced file gives its old bytes to who has it open, and `fsync` returns 0 | Confirmed, fixed: the last name's removal lets go of the loss only when no handle is open on the file. The branch's own tests asked for the wrong thing and are changed | f00c305d |
| 3, blocking | `internal/node` | As R1's 1 | f00c305d |
| 4, blocking | An `fsync` under way as the session ends fails and reports nothing | Fixed in `fail`: any `FSYNC` of a left session's handle is the report. `TestAnFsyncTheSessionsEndFailsReportsTheLoss`. Its seeds 145, 51, 173 and 108 pass | 5afa7181 |
| 5, 8, 9 | How long PostgreSQL waits; `data_sync_retry`; what SQLite does | In the guide and the design page | 65539af7 |
| 6 | A told writer goes on failing while a late reader stays open | Fixed with its trial change. The plant's scan starts at seed 20 now | e535e311 |
| 7 | SQLite's `-shm` | In the guide: the command on each file `explain mount` names. I ran no SQLite myself | 65539af7 |
| 10 | Four rules with no test | Tests taken: `TestAStatBesideALossWithNoHandleOpenIsNotCached`, `TestAnothersReportGivesTheWriterNoSize`, `TestARefusedSizeNamesTheFile`, `TestTheEndOfWhatAHandleOwesIsWritten` | 5e23a3d3, e535e311 |
| 11 | Cost | As R1's 3 | 5afa7181 |

**The one open decision, R2's 1.** Its cure is a bit in the handoff state that says a file held a write past its committed size, so that
only then the size fails. I did not build it: a bit wrongly unset brings back the silent loss that took 6,832 of the 8,174 rows in
cloud/pg494a, and that needs its own test plan. Today's failure is loud, loses no row, and a restart of PostgreSQL ends it.

## Two failures neither review saw

They ran on an older main. On cf02d9637 itself these fail in `internal/fsclient`, and the gate would have stopped on them:

- `TestAReadersCloseIsExcusedUnderTheFaultThatFailedAWritersRelease`: it reads the file after a failed commit and now takes the `fsync`'s error first.
- `TestAMountsHistoriesKeepTheirInvariantsWritingBackOnTheirFoundSeeds`, seed 98: R2's finding 4.

## Seeds 537 and 915 of the truncate run

037e5a652 cured neither the product nor what the run asks. Both failures were false alarms of the run, and that commit only moved the
messages in time, so the seeds no longer met the case.

In both the daemon had crashed and its mount had ended (915 at 8033757, 537 at 22580819). 1 to 2 ms later a device refused a flush that
daemon had sent. The run noted a loss at that moment, so it charged the node's next mount with it, whose `fsync` rightly returned 0.
`refuse` meant to leave such writes out but looked at the dead daemon's machine, which was still in place. Now a refusal after the
daemon's crash notes no loss (`lostAgain`). With that change alone both seeds pass at d6286255e, where they failed.

## A small way to spare SQLite

I found none that is certain. SQLite would be safe with the old bytes as it checks each frame of its log, but the daemon cannot tell its
files from PostgreSQL's by anything but their names, and a rule on names (`*-wal`, `*-shm`) is a guess. #497 is the cure.

## Disagreements and slips

- R1 calls B "not the default"; decided otherwise. With the rest of both reviews I agree, but for building R2's 1 now.
- I force-pushed `cloud/untoldloss-3-wip` once, against the brief. It replaced only my own earlier state (1ea6ca746) with the same code,
  other commit messages and the pages. Later pushes to it were fast-forwards. `cloud/untoldloss-3` was pushed without force.

## Checks

The code of the tip is bdb62fab0, on which all but the last two rows ran. The tip differs from it by two sentences in two pages.

| Check | Result | Time |
|---|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE=origin/main` | pass, govulncheck skipped | 437 s |
| `internal/fsclient` | pass | 1,375 s |
| `internal/node`, alone | pass | 513 s |
| `cmd/rock-solid` | pass | 299 s |
| `internal/meta` | pass | 98 s |
| `internal/sim`, `internal/ops`, `internal/frontend/fuse`, `internal/csi`, `internal/driver/tcp`, `internal/loop/looptest`, `tools/fuselayers` | pass | 56 s |
| `CI=true scripts/fuse-review.sh kernel` | pass | 389 s |
| `scripts/fault-cost.sh` | pass | 63 s |
| 1,000 seeds of the write-back run | pass | 1,058 s |
| 1,000 seeds of the truncate run | pass | 881 s |
| 1,000 seeds of the adoption run | pass | 883 s |
| 1,000 seeds of the hand-on run | pass | 8 s |
| 1,000 seeds of the mixed run | pass | 1,330 s |
| 150 seeds of the run that moves directories, which R2 saw fail | pass | 135 s |
| `internal/chunkstore`, alone | pass, **on an earlier state (ba875b22e)**: the product code differs since in one call of `internal/fsclient` | 1,182 s |
| On the tip: lint, and the docs tests of `cmd/rock-solid` | pass | 77 s the docs tests |

Truncate seed 1102 is past the 1,000 seeds run. Sixteen changes that each undo one rule alone fail a scripted test (run on 3b32cea10, before the last tests were added). Each commit builds and passes the scripted tests of the subject.

Not run: PostgreSQL or SQLite on a real mount.

## Commits

| Commit | What |
|---|---|
| 3f646c054 | the tests of two planted bugs, unchanged |
| 5afa7181 | the next fsync reports (was a69fcf372) |
| 293d0429 | a restart brings back no reported loss (was cb6a3b15e) |
| f00c305d | reads fail until then (was d6286255e, with cf02d9637 folded in) |
| 5e23a3d3 | the size too (was 037e5a652) |
| e535e311 | the other open handles (was 74dc0d285) |
| 65539af7 | the pages |

`cloud/untoldloss-3-wip` holds my earlier states and can go.

## Landing on today's main (faf6c4bcf)

- `docs/operator/how-to/troubleshoot.md`: main added "SQLite says database disk image is malformed" at the same place. Keep both sections.
- `internal/node/nodes_wb_test.go`: main split the file. This branch's edits there are eight: `wbLosses` in `wbRun`, `seeRead` in `serve`,
  `seeLosses` in `flush`, `failRead` in `reply`, `lossHeld` in `excused` and its comment, the end of `invWbErrno`, and `mayEIO` moved to
  `nodes_wb_losses_test.go`. Put each where main now has that function.
