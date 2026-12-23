# Review of a synced write committed before its answer (#452)

Tip e4ce0e68a, three commits above 4f2baff0f. Machine: 4 CPUs, 15 GB, Linux 6.18.44, 2026-12-23. "Run" means seen here, "read" means from source alone.

## Verdict: FIX, in the tests only

The product change is right. Every synced call I could make on a real mount kept its bytes when its daemon was killed right after the answer, and the same test loses eight of them at 4f2baff0f. One thing blocks: the mounts' and the adoption's seeded runs, which the commit says now make synced writes, make none (finding 1). With a one-line repair they do, and three of them pass 300 seeds each.

## Checks

| Check | Result | Time |
| --- | --- | --- |
| `go test` internal/fsclient | pass | 1,447 s |
| `go test` internal/node | pass | 654 s |
| `go test` internal/frontend/fuse | pass | 5 s |
| `go test` internal/sim | pass | 31 s |
| `go test` cmd/rock-solid | pass | 316 s |
| `CI=true scripts/fuse-review.sh kernel`, as given | stopped: this sandbox refuses to read `/proc/1/syscall`, so `TestTheCallOfAnotherProcessIsReadFromThisKernel` skips and the script takes that for a failure; nothing of the branch | 4 s |
| the same under `unshare --pid --fork --mount-proc`, where process 1 is our own | pass, no skip | 459 s |
| 300 seeds: truncate / adoption writing back / hand-on / mixed clients | pass / pass / pass / pass | 681 / 634 / 4 / 746 s |
| planted-bug tables of the mounts, write-back, truncate and mixed runs | all caught. The mounts' table catches at the same seeds as at 4f2baff0f | 480 s for the mounts' table |

Other checks ran beside these, so the times are upper bounds.

## 1. Is every synced write covered?

Yes, but for `copy_file_range`, which the guide names. `TestReview452ASyncedWriteSurvivesItsDaemonsKill` makes 39 calls on a client node's mount, kills its daemon with SIGKILL and reads each file on the other node, which had cached it. Plain writes come first and are lost, so nothing was flushed by itself. I logged the requests in a patched copy of the daemon. "Commit" is the metadata transaction.

| Call | The kernel sends, on a cached handle | Before (4f2baff0f) | Now |
| --- | --- | --- | --- |
| `pwrite`, `writev`, append, past the end, 1 MiB; `O_SYNC` or `O_DSYNC` | WRITE[DSYNC] each, then one FSYNC | safe | safe, 1 commit |
| `pwritev2` with `RWF_DSYNC` or `RWF_SYNC` | WRITE[DSYNC], FSYNC | safe | safe |
| `splice`, `sendfile` into `O_DSYNC` | WRITE[DSYNC], FSYNC | safe | safe |
| io_uring or libaio, buffered, by open flag or `RWF_DSYNC` (io_uring) | WRITE[DSYNC], FSYNC | safe | safe |
| `O_DIRECT` with `pwrite`, `pwritev2`, `writev`, `splice`, append | WRITE[DIRECT,DSYNC], FSYNC | safe | safe; the WRITE commits, the FSYNC finds nothing left |
| `O_DIRECT` by io_uring or libaio, inside the size; `O_DSYNC`, `O_SYNC`, `RWF_DSYNC`, `RWF_SYNC` | WRITE[DIRECT,DSYNC] alone | **lost** | safe |
| the same past the end, an append, or 1 MiB past the end | WRITE[DIRECT,DSYNC], FSYNC (the kernel makes an extending one wait) | safe | safe |
| `O_DIRECT` set by `fcntl` on an `O_DSYNC` file, io_uring | WRITE[DIRECT,DSYNC] alone | **lost** | safe |
| `O_DSYNC` set by `fcntl` | WRITE with no flag: Linux ignores it in `F_SETFL` | no promise | no promise |
| `copy_file_range` into an `O_DSYNC` file | COPY_FILE_RANGE with no flag, no FSYNC | not kept | not kept (finding 7) |

- **Direct handles.** With every open of the writer's daemon forced to direct I/O, no call is followed by an FSYNC, and all the calls above are kept, `copy_file_range` apart. In this tree only a loss not yet told makes a handle direct: the `cache: none` volume and the shared mode are design, not code, so "before and after the volume was shared" could not be tried.
- **Under load** (`TestReview452AcknowledgedWritesSurviveAKillUnderLoad`): 16 synced writes in flight by io_uring over two files, one growing, plain writes between them, killed after 3 s. Three runs of the tip answered 3,824, 4,036 and 9,456 writes and lost none; one run of 4f2baff0f lost 1,002 pages.
- **Kernels.** `fs/fuse/file.c` of v5.15, v6.1, v6.6, v6.12 and v6.18 calls `generic_write_sync` in the cached write path alone (searched); the paths themselves I read in 6.18 (`fuse_cache_write_iter`, `fuse_direct_write_iter`, `fuse_direct_IO`).

## 2. A commit or a part that fails

| Case | The caller gets | The file, on both nodes | Next `fsync` |
| --- | --- | --- | --- |
| 2 MiB past the end, 1 MiB of room, `pwrite` (run) | -1 ENOSPC | grew by the 384 KiB that fitted | 0 |
| the same by libaio (run) | ENOSPC | grew by 128 KiB | 0 |
| the same by io_uring (run) | ENOSPC | as before the call | 0 |
| the same three at 4f2baff0f, and on ext4 (run) | ENOSPC | as before the call | 0 |
| the first WRITE fails, a later one lands (run, state machine) | the call fails | grew, **with zeros where the failed part was**; without `O_DSYNC`, as before the call | 0 |
| the data landed, the commit is refused for good (run, state machine) | EIO | the bytes are there, and the next commit counts them | 0, and commits them |
| the session is fenced at any point | EIO (the branch's own test) | nothing committed | EIO |

NFS answers a direct call that failed midway with the bytes before the failure, a short write (`nfs_direct_complete`, read in 6.18; no NFS server here). ext4 leaves nothing. We answer the error and leave a part: allowed, documented, and the least tidy of the three (finding 4).

## 3. `node.acked` beside `written`

`count` alone raises it. Five places lower it with `written` (`lower`, the drain, `setattr`, `undone`, `committed`), each rightly. I undid each. `undone` is held by the branch's test. `lower`, the drain and `setattr` are held by none: undone, a handle is told `EIO` after a crash for a write that was never answered. That is a false alarm, never a silent loss. `TestReview452WhatEndsAClaimEndsItsMark` fails for each. `committed`'s reset changes nothing I could observe.

## 4. Twice committed? The cost

- **No second commit** when an FSYNC follows (run: one transaction in the log for each such call, two for a call of 8 WRITEs, two where a write past a gap also raises the allocation). On a direct handle a 1 MiB `pwrite` sends its WRITEs one by one and commits 8 times.
- **Writes in flight already share commits.** Measured on the mount: 1.00 commits a write at depth 1, 0.58 at 4, 0.21 at 16, 0.12 at 32. In the state machine 64 WRITEs that arrive together take two.
- **Rate**, 4 KiB overwrites through `O_DIRECT|O_DSYNC` by io_uring, four windows of 1.5 s each on a small shared machine, so read the ratios only: tip over base 0.52 at depth 1, 0.56 at 4, 0.64 at 16, 0.66 at 32. Without `O_DSYNC`: 0.89 to 1.02, within the noise.

So the benchmark's 55% is the price of the promise: the commit may start only once the bytes landed, so a write waits for two durable steps in a row. More sharing would help only by holding commits back.

## 5. The product changes undone, one at a time

Each ran against 561 tests of internal/fsclient; those that passed then ran the package's slower seeded tests, together and, against the mixed clients' run, one by one.

| Undone | Fails |
| --- | --- |
| `uncommitted` looks at `written` alone | `TestAResentSyncedWriteThatLosesNothingSucceeds`, one more |
| the answer is an FSYNC's | `TestConformRecallMixed` (panic: bad reply) |
| the commit goes again under a new session | `TestAFenceWhileASyncedWriteIsInHand` |
| buffered at arrival | `TestAWriteThroughODsyncThatIsLostFails`, two more |
| answered once landed (the whole fix) | 11 or more scripted tests, and the truncate run |
| buffered after its raise | `TestASyncedWriteOfEachKindIsCommittedOrFails` |
| a direct handle not seen | the same |
| `O_DIRECT` not seen | `TestAWriteThroughODsyncIsAnsweredOnceCommitted`, more |
| the commit keeps the replay record | `TestASyncedWritesCommitSentTwice`, more |
| waiting READs not woken | `TestAReadBehindASyncedWriteIsAnswered` |
| the kernel's undoing keeps `acked` | `TestAFailedCallTakenBackLeavesNoLossToReport` |
| counted as answered at landing | `TestAResentSyncedWriteThatLosesNothingSucceeds`, one more |
| `acked` never counted | `TestHandlesAreLostOnlyForWritesPastTheCommittedSize`, more |
| takes another write's loss (`!p.write` in `tellLoss`) | **the mixed clients' seeded run alone** (seed 3) |
| `lower`, the drain, `setattr` keep `acked` | **none** |
| a failed commit leaves no mark (`o.write` in `fail`) | **none** |
| the sync's arrival not traced | **none** |
| asks for a grant (`through`) | **none** |
| `!o.copy`; `o.again` kept; `committed` keeps `acked` | none; I see no wrong outcome, the second costs a read |

## 6. Beside #494

I merged origin/cloud/base-pg494a (tip d0fb197b) into the tip by hand. The mounts, adoption, mixed and loss tests pass on the merge. No loss goes untold, but the two meet in four places (finding 5).

## 7. The model

- `recall` has no synced write of its own: it is `Write`, then `Fsync`, and `Fsync` makes what it stored a floor for later opens and lock holders. That covers the promise. It cannot say "answered before committed", as `Write` already counts as acknowledged, so no negative stands for #452 itself.
- `neg-sync-no-mtime-lock` fails for the reason it names. TLC's trace (12 states): a caches the page; b opens, takes the lock, writes, syncs; b's lease ends; b is fenced; a takes the lock and reads its old page. With `SyncMtime = TRUE` and nothing else changed it passes: 1,976,686 distinct states, 7 min.

## 8. The pages

True and plain, by topic, but for finding 6.

## Findings

1. **BLOCKING, run. `internal/fsclient/runproc_test.go:176`: the mounts' and adoption's seeded runs make no synced write.** The condition is `pr.written/sim.PageSize%4 == 3`, but `pr.size` is at most 12 KiB (line 166), so no write starts on page 3. Counted: 0 in all four runs of these kinds that I counted, against 3,262 in the truncate run and 9,283 in the mixed one. The commit message and the checklist say otherwise. It matters because the adoption run is the one that restarts daemons under synced writes: with the whole fix undone, the adoption and mounts write-back runs still pass.
   - Replay: `go test ./internal/fsclient -run TestReview452TheMountsRunMakesSyncedWrites`.
   - Fix: `(pr.id+uint64(pr.written/8))%4 == 3`. It makes a quarter of the writes synced, and with the whole fix undone both runs then fail at seed 1. With the fix in place, both adoption runs and the mounts write-back run pass 300 seeds each.
   - The repair moves plants: `TestPlantedDropAtEveryRestartFailsTheAdoptionRun` no longer catches at seed 2 (77 still does) and needs a new seed. The other four tables I ran still pass, but the mounts' one then scans 165 of its 200 spare seeds. The catch rates in `writeback_test.go`, such as 31 of 59, should be measured again.
2. **MINOR, run. `writeback.go:176`: `!p.write` has no scripted test.** Undone, a synced write whose bytes are stored answers another write's `ENOSPC` and uses up the report: the next `fdatasync` says 0. `TestReview452ASyncedWriteOverABufferTheDevicesRefuse` holds it.
3. **MINOR, run. Six more lines no test of the package holds:** `acked` in `lower` (`attrs.go`), in the drain (`io.go`) and in `setattr` (`ns.go`); `o.write` in `fail` (`fsclient.go`), without which a ring's failed commit lets the kernel's truncate cut the file; `m.synced` in `syncWrite`; `!m.unsynced(o)` in `through`. My tests hold each; take them or write your own.
4. **MINOR, run. A failed synced `O_DIRECT` call past the end now leaves a part of itself, and can leave zeros before it.** That is new for calls that were already safe: past the end the kernel always sends an FSYNC on a cached handle, so those WRITEs need no commit of their own. Least change: have `guarantees.md:82` say that a part can follow zeros. Better, if it can be made certain: do not commit a WRITE that ends past every size the kernel can hold. A wrong bound there would lose data, so it wants its own change.
5. **MINOR, run. The merge with #494:**
   - `openDsync` is declared in both (`io.go`, `release.go`): it does not build until one goes.
   - #494 answers an `O_DSYNC` open beside a loss cached, only so that the kernel sends an FSYNC. With this branch a direct handle is safe too, so that rule and its reason can go.
   - They disagree on who hears. On a file with a loss nobody was told of, a buffered `O_DSYNC` write gets `EIO` from its FSYNC, which reports the loss; an io_uring `O_DIRECT|O_DSYNC` write, or `RWF_DSYNC` on a direct handle, answers success and leaves the loss to the next `fsync`. A program that only ever writes that way hears at `close`, or, through a handle opened after the loss, never. ext4 reports it to all of them (`iomap_dio_complete`, `ext4_sync_file`, read). Decide it once and say it in `lost-writes.md`. Replay on the merge: `TestReview452BesideAnUnreportedLoss`.
   - #494 moves "Errors after acknowledgment" to `lost-writes.md`; this branch's new bullet must move with it.
6. **MINOR, read. Pages.** `guarantees.md:17` names `O_SYNC` and `O_DSYNC` but not `RWF_DSYNC` and `RWF_SYNC`, which hold too. `file-frontend.md:95` says that a WRITE no FSYNC follows commits by itself; a plain `O_DIRECT|O_DSYNC` `pwrite` does as well, and a call of several WRITEs can commit more than once. That is only in the commit message and a code comment.
7. **MINOR, run. `copy_file_range` into an `O_DSYNC` file** stays an exception. The daemon could close it: the OPEN carries the flag, so the handle can keep it, and `unsynced` can ask the handle for a copy.
8. **MINOR, read. `internal/sim/fusedirect.go:45`** says that a growing call holds the inode lock; `WriteSynced` never takes it, and sends no FSYNC after a growing call, which the kernel does. Both make the runs stricter than Linux, so only the comment is wrong.

Not of this branch: `TestPlantedMountBugsFailTheMountsRun` scans 185 of its 200 spare seeds and takes 8 to 9 minutes, at 4f2baff0f too, as seven of its first seeds are stale. And `ring.do` in `lateclose_linux_test.go` can return before its write completes, when a signal ends the wait; it gave me one wrong result, so my tests use a ring of their own.

## Not checked

A power cut or the loss of a disk (I killed daemons only); a pool that is really full rather than a volume at its quota, on a mount; NFS, by running it; kernels other than 6.18, by running them; arm64; `chattr +S` and `mount -o sync`; `scripts/pathcost.sh` and lint. The slower seeded tests ran against the surviving undos together, not one by one, the mixed clients' run apart.

## The tests on this branch

`internal/fsclient/review452_test.go`, `review452b_test.go` (for the merge with #494; it only logs) and `cmd/rock-solid/review452_linux_test.go` (needs root and `RS_FUSE_DIR`; `RS_RATE=1` measures rates; `RS_PLAIN_DIR` runs the full-volume test on another file system). `TestReview452TheMountsRunMakesSyncedWrites` fails, as it should until finding 1 is fixed. The others pass.
