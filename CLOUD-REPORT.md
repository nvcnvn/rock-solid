RUNNING (the seeded runs, internal/node and the conformance traces are left; the findings are final unless one of them fails)

# Review of the synced writes (#452): origin/cloud/base-wait14..origin/cloud/base-sync15 at 027c63617

**Verdict: FIX first.** One blocking finding, a loss of another node's fsynced bytes, which this change brings in. Its fix is about ten lines, tried here.

"Run" means seen here, "read" from source alone. Machine: 4 CPUs, 15 GB, Linux 6.18.44.

## BLOCKING

**1. A loss that a synced io_uring write reports cuts what another node fsynced (run, scripted and on a real mount).** `internal/fsclient/undo.go:70` (`mayUndo`), `undo.go:60` (`mayBeUndoing`), `fsclient.go:553` and `:593` (`n.failed`).

- **Steps.** A daemon's crash loses a write. A program opens the file with `O_DSYNC`, without `O_DIRECT`; the open beside the loss is now direct (`attrs.go:557`; before this change such an open was cached). Another node writes past the end and fsyncs. The program's io_uring write past the size its kernel holds stores its bytes and answers `EIO`, the report of the loss.
- **What Linux does.** For any call that is not synchronous, `fuse_direct_write_iter` of 6.18 goes through `fuse_direct_IO`, which truncates the file to the size the kernel holds when a call past it fails. v5.15 and v6.12 do so only with `O_DIRECT` (read, file.c of the three).
- **What the daemon does.** The caller is an io_uring, so it can't be told. `mayUndo` answers such a truncate with `EIO` only for a handle with `O_DIRECT`, so here it cuts as asked.
- **Result.** The file went from 12,288 bytes to 4,096 on the mount. The other node's fsync had returned 0. The same test on base-wait14 keeps all 12,288. With `O_DIRECT` added to the open, the tip keeps them too.
- **On one node** the write that reported the loss is cut as well, though `guarantees.md` says its bytes "are then stored all the same".
- **Tests:** `TestReviewAReportedLossCutsNoOtherNodesSyncedBytes`, `TestReviewTheWriteThatReportsALossIsStored` (internal/fsclient), `TestReviewALossReportedToARingCutsNoOtherNodesBytes` (cmd; root, RS_FUSE_DIR, RS_REVIEW_BIN=bin/rock-solid).
- **Suggested fix.** Count a direct handle as one with `O_DIRECT` in `mayUndo`, `mayBeUndoing`, and where `fail` and `empty` set `n.failed`. Tried in a scratch tree: these three tests pass, and so do the scripted tests of synced, failed and undone writes. The whole package was not run with it.
- **With it, the pages:** `guarantees.md` ("On an `O_DIRECT` file, some programs' `ftruncate` can fail") and `failed-direct-writes.md` ("fails with `EIO` if its handle is `O_DIRECT`") have to name these handles too.
- **Why no seed finds it (read).** The simulated kernel always says that a write call sent its truncate (`Mount.Undoing`), and always sends `O_DIRECT` (`internal/sim/fusedirect.go`).
- A plain io_uring write that fails through a direct handle, as on a full pool, meets the same code before this change (read).

## MINOR

**2. A commit the mount starts itself is sent again under a later session (run; the base does it too).** `internal/fsclient/txn.go:41`. The branch added `!o.write` there as such a commit has no replay record. A release's, a lock's and `Quit`'s commit have none either, so after a dropped proposal they go again though the mount left their session. The comment above it says that this must not reach a restored metadata group, and that only a reservation has no session, which is not so. Test: `TestReviewAnOwnCommitOfAnEndedSessionIsNotSentAgain`. Suggested: let only the two reservations pass, by opcode. I did not show a wrong file from it.

**3. Large synchronous calls with `O_DIRECT` and `O_DSYNC` cost more than before, and the benchmark page has only the ring's row (run, counted in the state machine).** Chunk writes and Txns a call, "before" being the same call buffered and then its FSYNC:

| Call | Before | Now |
| --- | --- | --- |
| 4 KiB, inside or past the end | 1 and 1 | 1 and 1 |
| 8 WRITEs of 128 KiB past the end | 1 and 1 | 8 and 2 |
| 8 WRITEs of 1 MiB past the end | 6 and 3 | 8 and 5 |
| 16 synced 4 KiB writes at once in one file | 1 and 1 | 16 and 2 |

`file-frontend.md` says that a call can commit once for each WRITE. It does not say that its parts are no longer merged into one chunk write.

**4. `mustSync` looks the handle up in a map before it looks at the flag (read).** `internal/fsclient/io.go:384`. It runs up to four times for each WRITE of a program that never syncs. Test `openDsync` first. Such a program pays nothing else: no message, no Txn.

**5. gofmt fails `internal/chunkstore/pool_room_test.go` (run).** It is of 84a086097 or 59d364076, below this change. Lint stops there; with that line formatted it passes.

## What I looked for and did not find

- **The joins (point 1).** `n.acked` goes down or ends wherever `n.written` does: `drain`, `committed`, `setattr`, `undone`, `lower` (read). A kept entry may name the end of an unanswered synced write. That is harmless: with a crash at every step, the entry kept, with and without `O_APPEND` under a lock and beside a plain buffered write, the WRITE sent again succeeds, the bytes are there once and no loss is told (run, `TestReviewAKeptEntryOfAnUnansweredSyncedWriteIsHarmless`).
- **Answered but not durable (point 2).** None. Random kills on a mount, 8 rounds, 16 writes in flight over 4 files, half of them `O_DIRECT`, with plain writes beside and successors that adopt the mount: 60,229 answered, 0 lost, 4 answered `EIO` (`TestReviewSyncedWritesOutliveRandomKills`, seed 1798111011808251879). The kernel's source sends the flag for each way named in the brief.
- **A loss told never or for ever (point 3).** None: in those rounds at most 2 writes failed after a kill. The rule "told twice through a direct handle" holds: the kernel sends one call's WRITEs at a time under the inode lock, so two calls can't both drop the error (read).
- **Deadlock (point 4).** None (read, and the runs above). A drain waits for a WRITE's bytes alone, not for its commit, and the commit lets go of the inode while it waits for a purge.
- **The pages (point 7).** True but for what finding 1 names.

## The mailbox

One note, on `handOutFirst`: I had met it (18 minutes in, 43 seeds from 81 miss it) and leave it to you. **Why fewer seeds reach it:** a run does less. Over seeds 1000 to 1023 the tip makes 88,739 opens where base-wait14 makes 116,402, and 48 late open answers against 57, as synced writes take up the run's time. That is a part of the drop from 34 seeds to 18, not shown to be all of it.

## Checks

First fresh seed: 490560.

| Check | Result |
| --- | --- |
| internal/fsclient whole, 883 tests | pass, but `TestPlantedMountBugsFailTheMountsRun` (your note) |
| the same with `-kept` | the same. `TestPlantedWriteBackBugsFailTheMountsRun`, which the brief says fails with `-kept`, passed here |
| cmd/rock-solid whole, without the tests that need a mount | pass, 406 s |
| tools, internal/sim, internal/trace | pass, 69 s |
| cmd's two mount tests, as root | pass, 15 s each; 15,801 answered, 0 lost |
| recall: neg-sync-no-mtime-lock (the one the first commit touches) and -open | pass, 26 s |
| fault-cost.sh; pathcost.sh --check recall purge | pass, 319 s; 36 s |
| lint.sh, MODEL_GATE_BASE at base-wait14 | finding 5; else pass, 149 s |
| internal/node; conformance; 100 seeds of each run | under way |

## Not checked

- A power cut, a full pool on a mount, arm64, any kernel but 6.18, sqlite and fio (neither is on this machine; the ring test stands in for fio).
- Latency: only round trips are counted.
