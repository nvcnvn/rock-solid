READY

# A synced write is committed before its answer (#452), moved onto base-stack3-b

Base: origin/cloud/base-stack3-b, ab26b8b55. Machine: 4 CPUs, 15 GB, Linux 6.18.44, 2026-12-24. "Run" means seen here, "read" means from source alone.

**Cause.** Linux sends no FSYNC after an `O_DIRECT|O_DSYNC` write by io_uring or libaio inside the file's size. The daemon answered that WRITE from its memory, so a daemon killed right after lost bytes the program was told were durable. The WRITE now goes to the disks and commits before its answer.

**On a real mount (run).** `TestEachSyncedWriteSurvivesItsDaemonsKill`, 39 calls that write, daemon killed after the last answer: the base loses 8, the tip none it should keep. `TestSyncedWritesInFlightSurviveADaemonsKill`, 16 in flight: the base lost 1,025 pages of 2,048, the tip 0 of 8,374 answered writes.

## Commits

1. `f008a074` models/recall: neg-sync-no-mtime-lock, as it was (TLC: violates LockCarriesWrites, 10 s).
2. `3fe63aa3` the change of #452, ported, with the runs repaired (finding 1) and the review's tests.
3. `4b0daf08` who hears of a loss (point 3 of the brief), and #494's cached `O_DSYNC` open goes.
4. `23b8c639` the two tests on a real mount, in `scripts/fuse-review.sh`.
5. `f6c5aad4` the benchmark entry.
6. `d70a1cdd` a bug of the base that a fresh seed found (below).
7. `10218c11` the recall check ends at a sync of a freed file (below).
8. Four small ones: `ee534b70` a page's size, `169ca355`, `6c9ccb61` and `501fc196` tests. Commits 2 to 5 fail lint on that page's size alone; the tip passes.

## The decision on losses, and where the base's rules bend it

A synced write with no FSYNC behind it reports a loss nobody was told of, once, as you decided: its own bytes are stored and committed, the call fails, and that is the file's report. **One case is told twice, please check it.** Through a handle the daemon opened for direct I/O, Linux sends a call's WRITEs one by one and drops the error of one that follows others (`fuse_direct_io`, read). Told once there, a loss that comes between two of them goes unheard. So for a loss that came while such a handle was open, the first error counts as a `close`'s does, and the next sync fails too. That is the base's own rule for an error that may go unread, and needs nothing new in the saved state. A loss from before the open is told once.

- `openDsync` is declared once, in `io.go`.
- #494's rule that an `O_DSYNC` open beside a loss is cached is gone: `TestASyncedWriteReportsALossNobodyWasToldOf` shows such a handle direct, its writes kept across a crash and the loss told. This also closes the gap `lost-writes.md` listed for `RWF_DSYNC`.
- The saved state is unchanged: the base reads versions 5 to 10 and writes 10 at most, and the mark for a direct handle (6) is all this needs.
- A rollback to a release without this change, while such a handle is open, puts its writes back in the daemon's memory (read).

## The review's findings

| Finding | |
| --- | --- |
| 1, runs make no synced write | Done, with the condition you gave. `TestTheMountsRunsMakeSyncedWrites` holds it. With the whole fix undone, all six kinds of run I tried fail at seed 1 or 2 (run) |
| 1, planted bugs' seeds | Moved and measured again over 60 seeds; the numbers are in `3fe63aa3`. A loss told to its own handle alone is now caught at 14 of 60 seeds, 48 of 59 before. Two scans that need plain writes run without synced ones. The dropped-take plant still catches at its seed 0. The mounts' plant table takes 14 s alone, after 597 s under load with the old seeds |
| 2, `!p.write` untested | Reversed by your decision: such a write reports what its commit's flush loses, and `TestASyncedWriteReportsTheBufferItsCommitLoses` holds that |
| 3, six lines no test holds | Done. I undid 17 lines or rules one by one; a scripted test fails for each |
| 4, a failed call leaves zeros | Said in `guarantees.md` and `failed-direct-writes.md`. Not committing past every size the kernel can hold is not done: a wrong bound loses data, as the review says |
| 5, the merge with #494 | Done, above |
| 6, pages | Done |
| 7, `copy_file_range` into an `O_DSYNC` file | Not done: the handle's flag would have to go into the saved state, a new version. The guide names the exception |
| 8, comment in `fusedirect.go` | Done |

## Found on the way

- **A bug of the base (run there too), fixed.** Cutting a file to 0 bytes ends a loss. A handle not told yet still takes its error once; if a `close` took it, the daemon marked the handle as owing one again, so its reads failed with EIO until an fsync did. No byte was lost. Found by `TestTheTruncateRunKeepsItsInvariantsRecreatingFiles` at seed 142665; `TestALossTheFileWasCutOfIsToldOnce`.
- **An fsync of a file its owner freed after the session's fence returns 0 (run), left as it is.** It is a plain fsync, on code this branch does not change. The recall model has no file that goes, and seed 2 of the truncate run, which the gate checks, now gets there. The trace has a record for it, `FileGone`, and the check ends at it.
- 4 of 500 fresh adoption seeds failed on my first form of the run's check, not the product; `6c9ccb61` says why.

## Checks

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | pass at 501fc196 |
| internal/fsclient, all 837 tests | pass, 10 min: 836 at 10218c11, the last at the tip, after its repair |
| internal/node; cmd/rock-solid; internal/meta; raftshard; disklog; lsm | pass, 591; 353; 102; 39; 666; 486 s |
| internal/sim, loop, driver, lease, trace, frontend/fuse, tools | pass |
| internal/chunkstore | pass, 1,590 s |
| 22 seeded tests of fsclient, 100 fresh seeds each from 142651 | pass, but for the four adoption seeds above; the six adoption tests then passed 200 each from 142651 |
| conformance: recall and purge traces, seeds 0 to 39 and 142651 to 142660 | pass, but recall-truncate-2-3, above; that test's traces then passed on both windows |
| recall plants | all caught |
| `scripts/fault-cost.sh` | pass, 104 s. Path costs: lint's own part |
| the two mount tests | pass, 15 s each |

disklog was once killed for lack of memory beside a test of mine that never ended (repaired in `501fc196`) and passed alone.

## Meeting points

By a trial merge of the tip: cloud/cutback-b merges clean. cloud/latetxn3-c conflicts in fsclient.go, dump.go and three test files of the runs, cloud/keepbuild in most files of #494, as its base is older, and cloud/staleattr2-b in purge files this branch does not touch. In writeback.go this branch changes `count`, `tellLoss` and `through` alone.

## Mailbox

One note, on the purge model's corrections in cloud/base-delete7-c. No purge trace of mine failed, so I did not need it.

## Not done

- The benchmark was not measured again. Its entry says which build it was: 24bfff1aa plus the change as it was on 2026-12-23, by the dates of the commits.
- A power cut or lost disk; a pool really full, on a mount; NFS; kernels other than 6.18; arm64.
- A loss reported by a synced write on a real mount with an adopted daemon: scripted and seeded tests only.
- `scripts/fuse-review.sh kernel` as a whole: only its two new tests ran.
