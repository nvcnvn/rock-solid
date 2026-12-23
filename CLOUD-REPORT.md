# Review: a lost write reaches the next fsync, whoever opened the file when (#494)

Tip 5844ea67c over 8d91c2418. Machine: 4 CPUs, 15 GB, Linux 6.18.44, root. "Before" is 8d91c2418, "A" is 8fb0dde9c (both commits of A), "B" is 5844ea67c.

## Verdict

- **A: LAND.** It does what Linux does for every case tried on a real mount (table below), and every check run at A passed. Its findings are MINOR (3, 4, 5, 7, 8, 9); 3 is small and best fixed before or right after landing.
- **B: FIX, and not as the default.** One of its own checks fails (1), and it turns a crash that programs recover from by themselves into one that needs a person (2).

## Checks

| Check | Result | Time | Note |
|---|---|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE=8d91c2418` | pass | 2 min 17 s |  |
| `internal/fsclient` | pass | 22 min 59 s |  |
| `internal/frontend/fuse` | pass | 0 min 01 s | two tests skip without a device; the kernel run below covers them |
| `internal/ops` | pass | 0 min 02 s |  |
| `internal/node` | **FAIL** | 7 min 51 s | finding 1 |
| `internal/sim` | pass | 0 min 40 s |  |
| `cmd/rock-solid` | pass | 5 min 07 s |  |
| `CI=true scripts/fuse-review.sh kernel` | pass | 6 min 37 s |  |
| `scripts/fault-cost.sh` | pass | 2 min 08 s | one row measured again over 72 seeds, then within its margin |
| `internal/fsclient` at 8fb0dde9c | pass | 24 min 04 s |  |
| `internal/node` at 8fb0dde9c | pass | 9 min 01 s | added, as it fails at B |

govulncheck was skipped: its host is not reachable from here, as expected.

## Findings

1. **BLOCKING for B. `internal/node` fails at the tip.** `TestAStoppedClientProcessResumesWithItsLocksLeft` and `TestMountsWriteBackUnderTheLeadersGrants`, seed 17, break "every system call succeeds, but ...". Run, twice. Seed 17 passes before the change and at A.
   Replay: `go test ./internal/node -run '^TestMountsWriteBackUnderTheLeadersGrants$' -seed 17`.
   Cause: a read of a handle opened *after* the node's new session now fails `EIO`; `mayEIO` (`internal/node/nodes_wb_test.go:694`) excuses only a session taken *since* the open. The product does what B says; the run's rule was not taught B.
   Fix: excuse a read while the machine holds an unreported loss of the file, as `lossPending` does in `internal/fsclient/runlate_test.go`.
2. **BLOCKING for B as the default. A program that must read a file before it would sync it never starts again.** `internal/fsclient/losses.go`, `unreadable`. Run, on real mounts, daemon and program killed together, program started again:
   - SQLite, WAL mode, a log with synced frames and 20 later commits not synced (`synchronous=NORMAL`): **10 of 10 databases answer "disk I/O error" at every open** until a person runs `sync` on the `-wal` file. Before and at A: 10 of 10 open at once, integrity ok. Replay: `review/untoldloss/sqlite5.py B`.
   - The same with `synchronous=FULL`, killed at a random moment: seen once in 7 runs of B (it depends on the crash falling between a write and its fsync). No commit was lost, yet the database stayed shut until the `sync`. At A such a crash gives one I/O error, then the next open works.
   - PostgreSQL 16 with `recovery_init_sync_method=syncfs`: 24 of 24 starts of one cluster, and 4 of 4 of another, end `FATAL: could not read block 0 in file "base/5/2608_vm": Input/output error`, always that page. Replay: `review/untoldloss/pg.sh B`. With the default, `fsync`, both A and B start at the first try, and `pgbench`'s balances agree with its history.
   Fix: B off by default, switched on per mount or volume; or the third way below.
3. **MINOR for A (8fb0dde9c). Listing the losses is quadratic, and every state write does it.** `internal/fsclient/losses.go`, `Unreported`: `unreportedOf` and `slices.Contains` scan the list once per lost handle. Run. On a mount, with that many files open and unsaved at the crash and not yet closed:

   | files | version | open + close | write + fsync | closing them all |
   |---|---|---|---|---|
   | 2,000 | before | 0.6 ms | 3.9 ms | 5.6 s |
   | 2,000 | A | 5.6 ms | 9.8 ms | 18.1 s |
   | 6,000 | before | 1.5 ms | 2.1 ms | 16.4 s |
   | 6,000 | B | 35.7 ms | 52.8 ms | not done after 80 s |

   One mount on a busy machine, one run each. The daemon's loop stands still for it, so every other file on the mount waits too. In memory alone: 1.3 ms at 2,000, 22 ms at 8,000, 175 ms at 20,000 per state write. Test: `TestReviewListingTheLossesIsNotQuadratic` (fails).
   Fix: a map from inode to its loss beside the ordered list.
4. **MINOR for A. A `pwritev2(RWF_DSYNC)` beside a loss is acknowledged and can still be lost.** Run: through a handle opened with plain `O_RDWR` beside an untold loss it returned 0, and after a second crash another node read the old bytes. The handle is direct, and the kernel sends no `FSYNC` after a direct write; A cures this for `O_SYNC` and `O_DSYNC` opens (confirmed on a mount: lost before, kept at A), but the flag of one write is not known at open. The same hole is there before A. An io_uring write with the flag takes the same kernel path (read, not run).
   Test: `TestReviewASynchronousWriteThroughADirectHandleIsDurable` (fails). Replay on mounts: `review/untoldloss/dsync.py A O`.
   Fix: the `WRITE` itself carries `O_DSYNC` in its flags (`fuse_write_flags`, `Request.Flags` here): on a direct handle, flush and commit before the reply.
5. **MINOR for A. No test holds the daemon's side of the hand-over.** Writing the losses to the state and taking them from it can both be deleted (`internal/frontend/fuse/state.go`, `current`; `daemon.go`, `Adopt`) and everything passes, the kernel tests included; the seeded runs hold only the machine's side. See 20 to 24 below. `TestReviewAnAdoptingDaemonWritesTheLossesOn` in this branch passes at the tip and fails with 20, 21 or 22 undone: worth taking.
6. **MINOR for B. A loss is forgotten when another node gave the file a second name.** `internal/fsclient/ns.go:336` and `rename.go:113` count `n.attr.Nlink` down from the node's own copy, which can be from before the other node's `link`. Test: `TestReviewALossOutlivesANameAnotherNodeKept/attributes_old` (fails; passes at A). Not reached on a mount in 20 tries, as the kernel looks the name up just before it unlinks: the window is that short.
   Fix: decide on the attributes the transaction was built from, `o.attr.Nlink`.
7. **MINOR. More than 65,536 losses: the oldest are dropped with no log line and no count.** Of 100,000, 34,464 would go unreported. Read, and run in memory. Fix: count and log them.
8. **MINOR. Noting many losses is slow at the restart:** 1.5 s for 65,536 and 12.6 s for 100,000 (each one past the limit moves the whole list), with the mount silent. Run in memory: `TestReviewWhatManyLossesCost`. The map of finding 3 and a ring cure it. With 65,536 losses kept, each `READ` of any file also scans the list, 42 µs (B only).
9. **MINOR for A. PostgreSQL with `recovery_init_sync_method=syncfs` recovers at A only one file at a start:** each start ends `PANIC: could not fsync file ...`, which counts as the report for that file, and the next one stops at another. One cluster needed 34 such starts and was ready at the next. Before the change such a server started at the first try, twice, with the loss untold. Run: `pg.sh A`. Fix: say in the operator pages that this setting must stay `fsync` on a mount; `syncfs` does nothing there anyway.
10. **MINOR. Text.** See question 7.

## 1. Against ext4

ext4 on a loop device whose backing file has no room, so that writes of new blocks fail (this kernel has no device mapper). ext4 says `ENOSPC` where a broken disk says `EIO`; the rules are the same. On rock-solid the loss is a `kill -9` of the daemon. fd 1 wrote the lost bytes, fd 2 was opened after the loss. All run: `review/untoldloss/scen.py`, `ext4.sh`.

| Call after the loss | ext4 | before | A | B |
|---|---|---|---|---|
| fsync fd 2 / again | error / 0 | **0** / 0 | EIO / 0 | EIO / 0 |
| then fsync fd 1 / again | error / 0 | EIO / 0 | EIO / 0 | EIO / 0 |
| a third opener's fsync, after one failed | 0 | 0 | 0 | 0 |
| fsync fd 1 first, then fd 2 (open by then) | error, error | EIO, **0** | EIO, EIO | EIO, EIO |
| fd 2 opened read-only; fdatasync | error | **0** | EIO | EIO |
| close fd 1 | 0 | EIO | EIO | EIO |
| close fd 1, then a new opener's fsync | error | **0** | EIO | EIO |
| close fd 2 | 0 | 0 | 0 | 0 |
| close of a dup, then fsync fd 1 | 0, error | EIO, **0** | EIO, EIO | EIO, EIO |
| fork, child exits, fsync fd 1 | error | **0** | EIO | EIO |
| read, fd 1 or one open at the loss | new bytes while cached, else old | EIO | EIO | EIO |
| read, fd 2 | as above | old bytes | old bytes | **EIO** |
| read, fd 2, after its fsync failed | as above | old bytes | old bytes | old bytes |
| inode dropped from the cache, new opener's fsync | **0** | 0 | EIO | EIO |
| syncfs | error, once per fd | 0 | 0 | 0 |

Two differences are deliberate and better than ext4: `close` reports, and forgetting the inode loses nothing.

## 2. Can a loss still be missed?

Run on mounts unless marked. With A and B a later fsync reports the loss after: a rename; removal of one of two names; `/proc/self/fd` reopen after unlink (A; B ends the loss there, fd 1 still hears); `ftruncate` to 100 bytes; a whole rewrite in place; `drop_caches`; `sync`; `syncfs`; `msync` (EIO from it); `fdatasync`; an `O_SYNC` or `O_DSYNC` write (EIO from the first); io_uring fsync (-5, then 0); a second crash before the late open, after it, and after another handle's fsync; a session fenced by a 25 s stop, for the reader, the writer and a closed writer; a graceful hand-over.
- **Cut to 0 bytes:** at A the next fsync still fails, as on ext4. At B it does not. Sound, as the lost bytes are in the file no more, but it is a difference from Linux.
- **Missed:** findings 4, 6 and 7; `syncfs` and `sync` say 0, which guarantees.md states; and a rollback.
- **Rollback and forward, by crash:** the old release adopts the mount and forgets the losses of closed files, as the page says. Handles still open keep theirs. After going forward again the closed file's fsync gave 0 at B and EIO at A in one run each: which it is depends on whether the old release rewrote the state meanwhile. No state was refused in either direction.

## 3. Can a loss be told wrongly?

- No false report after: an fsync that returned 0, a clean close, the close of a dup, a graceful hand-over. Run.
- **Yes, when another node repaired the file.** Another node rewrote or truncated and refilled it and synced: this node's next fsync fails (A and B), and at B its reads fail although every byte is good. Run. lost-writes.md names it for B.
- **Yes, when the program itself rewrites the whole file in place:** reads at B fail until an fsync. Run. Linux's fsync errs the same way; its reads do not.
- **Kept for ever:** a file removed on another node, up to the limit of 65,536.
- **Cost:** 16 bytes a loss in each state write, 1 MiB at the limit. Time: findings 3 and 8. A write that changes no state pays nothing. With the lost files closed, 2,000 losses cost nothing measurable.

## 4. B after one crash and no other fault

| Program | A only | A + B | Does the printed command end it? |
|---|---|---|---|
| log, never synced, new reader | reads on, one damaged line | EIO for as long as nobody syncs | yes, through a read-only open |
| log, `tail -F` from before the crash | EIO | EIO | no: it holds its old handle |
| log rotated: `gzip`, `grep` of the old one | work | **fail EIO, also once the writer has ended** | yes |
| web page being copied as the crash came | 200, half new and half old | 200 with an empty body | the copy said EIO; copying again ends it |
| web page copied before the crash | fine | fine | not needed: `close` saved it |
| git commits in a loop | no error | one commit failed; repeated, fine; fsck clean | not needed |
| SQLite, rollback journal, program alive | ok | one I/O error, then ok | not needed |
| SQLite, WAL, program alive | one I/O error, then ok | ok in that run | not needed |
| SQLite, WAL, program restarted | ok | **shut for good** (finding 2) | yes, on the `-wal` file |
| tar, cp | EIO at close; again: fine | the same | not needed |
| make -j2 | fine | fine | not needed |

The command printed by `status`, `explain mount` and the log works as it stands. It walks the whole volume to find one inode, and `find` exits 0 although the sync failed.

**My view: B should not be the default.** Files at risk are only those open and unsynced at the crash. For most, B's error passes by itself at the next copy or fsync. What is left is files whose reader comes before any fsync: logs, and databases that recover by reading their own log. Those programs expect old or missing bytes after a crash and check for them (SQLite's frame checksums), so B stops exactly the ones that were safe. PostgreSQL is the true case for B: with A alone a backend can still log an old page as whole, as the commit explains; I did not reproduce that row loss. So: A for everyone, B as a setting for volumes that hold PostgreSQL, with `recovery_init_sync_method=fsync` stated beside it. At A, `status` should still name a file with an unreported loss: today only B does.

## 5. A third way

1. Keep the buffer itself in memory the holder keeps, and the crash loses nothing: no A, no B, no stale read.
2. lost-writes.md rejects it as "would rewrite the handoff state on every buffered write". That holds for `pwrite` of the state, not for a shared mapping.
3. Map a memfd the holder keeps as the pool of the write-back buffers (32 MiB a mount). Bytes copied there outlive `kill -9`; no system call is added.
4. Each buffer gets a fixed slot: inode, handle session, start, end, sequence. A buffered write already copies its bytes; it then stores the new end, one or two 8-byte stores, before the reply.
5. My estimate of the price for each write is tens of nanoseconds against about 5 µs for the FUSE request. Not measured.
6. The successor flushes each slot it finds under the same session, then serves. A fenced session's slots are dropped and become a loss, as today.
7. Order matters: bytes, then the end, then the reply. A crash between them leaves a write nobody was told of.
8. Open: a flush in flight at the crash is sent again (the resend rules cover a write today), and writes that landed past the committed size need their size in the slot too.
9. Cheaper, if the buffer stays private: write the chunk index of a file's buffer into the state when the file turns unsaved. That state write happens already, and a buffer never leaves its 4 MiB chunk without a flush. B could then fail only reads of that chunk and of what lies past the committed size. It helps large tables, not small logs or SQLite's WAL.
10. It does not help a crash of the whole node, which loses the program too, as on any filesystem.

## 6. One rule undone at a time

42 changes, each undone alone against the scripted tests that name losses, fsyncs, reads and adoption; those nothing caught were then undone together against the whole of `internal/fsclient` and `internal/frontend/fuse`, seeded runs included, and the kernel tests of `cmd/rock-solid`, not that package's others (`review/untoldloss/mut.py`, `combo.py`). "A2" is 8fb0dde9c.

**13 are held by no test:**

| # | Undone | What it would mean |
|---|---|---|
| 8 | A dump: no unreported mark | low: a word in a dump |
| 11 | A lose: a later errno not taken | low: the errno told is the older one |
| 13 | A reported: state not marked changed | a loss told or cut away may come back after a crash, when nothing else changes the state |
| 18 | A adoptUnreported: owes on any inode | low: a guard |
| 20 | A mount: no machine, no losses in the state | a second crash before the first session forgets them too |
| 21 | A daemon: state losses not resumed | **a restart forgets every loss whose writer has closed the file** |
| 22 | A state: losses not in current() | **the same: only the mark on an open handle is handed over** |
| 23 | A state: tail not written first | a crash inside the state write can forget them: the test writes its own order, not the daemon's |
| 24 | A state: no cap on the count read | a stale count could size a huge read |
| 32 | B facts: no limit on lines | low: the length of the facts |
| 34 | B unlink of any name ends the loss | **unlinking one of two names ends the loss** |
| 36 | B rename over any name ends the loss | renaming over one of two names ends the loss |
| 38 | B any setattr of an empty file ends it | a chmod of an empty file ends the loss: harmless, there are no bytes |

`TestReviewAnAdoptingDaemonWritesTheLossesOn` in this branch catches 20, 21 and 22; `TestReviewALossOutlivesANameAnotherNodeKept/looked_up_again` catches 34 and passes at the tip. The daemon's log line for an unreadable file (`cmd/rock-solid/mount_linux.go`, `logLosses`) has no test either (read).

Held:

| # | Undone | Fails |
|---|---|---|
| 0 | A adopt: a Lost handle is no loss of the file | `TestAFailedReadHidesNoLossNobodyHeard`, `TestAFetchFromBeforeALapseLeavesTheDirectReadFetching` |
| 1 | A lost: a FLUSH takes owes too | `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt`, `TestAProgramNeverBuildsOnTheBytesFromBeforeALoss` |
| 2 | A lost: FSYNC keeps h.owes | `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt` |
| 3 | A lost: FSYNC does not end the file loss | `TestAFetchFromBeforeALapseLeavesTheDirectReadFetching`, `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt` |
| 4 | A lost: a FLUSH leaves nothing for the FSYNC | `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt` |
| 5 | A lost: errno of owes dropped (EIO always) | `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt` |
| 6 | A open: O_DSYNC direct again | `TestAnOSyncHandleOpenedBesideALossIsCached` |
| 7 | A open: owes nothing | `TestAFetchFromBeforeALapseLeavesTheDirectReadFetching`, `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt` |
| 9 | A fenced fsync does not report | `TestADirectWriteInALossWindowIsReadBackOnItsNode`, `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt` |
| 10 | A lose: state not marked changed | `TestTheLossesNoFsyncReportedAreBoundedAndWritten` |
| 12 | A lose: no bound | `TestTheLossesNoFsyncReportedAreBoundedAndWritten` |
| 14 | A dropped: a new session loses nothing | `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt`, `TestAProgramNeverBuildsOnTheBytesFromBeforeALoss` |
| 15 | A tellLoss: the file keeps no loss | `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt`, `TestAProgramNeverBuildsOnTheBytesFromBeforeALoss` |
| 16 | A Unreported: owes not handed over | `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt` |
| 17 | A Unreported: fenced or unheld handles listed | `TestTheMountsAdoptionRunKeepsItsInvariants (seed 5)` |
| 19 | A mount: losses dropped at take | `TestTheMountsAdoptionRunKeepsItsInvariants (seed 2)` |
| 25 | A2 Unreported: Told not handed over | `TestARestartBringsBackNoReportedLoss`, `TestReview2193AReaderOpenedInTheWindowReadsAfterARestart` |
| 26 | A2 Told although unsaved | `TestARestartBringsBackNoReportedLoss` |
| 27 | A2 Told although unreported | `TestALossNoFsyncReportedFailsTheFsyncOfAHandleOpenedAfterIt` |
| 28 | B read: served beside a loss | `TestAFailedReadHidesNoLossNobodyHeard`, `TestAProgramNeverBuildsOnTheBytesFromBeforeALoss` |
| 29 | B unreadable: not logged | `TestAFailedReadHidesNoLossNobodyHeard`, `TestWhatEndsTheReadsALossFails` |
| 30 | B unreadable: logged each time | `TestWhatEndsTheReadsALossFails` |
| 31 | B facts: named for ever | `TestWhatEndsTheReadsALossFails` |
| 33 | B unlink of the last name keeps the loss | `TestWhatEndsTheReadsALossFails` |
| 35 | B rename over the last name keeps the loss | `TestWhatEndsTheReadsALossFails` |
| 37 | B cut to 0 keeps the loss | `TestWhatEndsTheReadsALossFails` |
| 39 | B unheard: an Unread entry hides a loss | `TestAFailedReadHidesNoLossNobodyHeard` |
| 40 | B status: no mount_unread rule | `TestExplainMountNamesTheFilesALossMakesUnreadable` |
| 41 | B explain: no unread line | `TestExplainMountNamesTheFilesALossMakesUnreadable` |

## 7. The pages

- **True**, as far as tried, but for: lost-writes.md says SQLite "gets the error from the `fsync` of its commit, as before". Not in WAL mode with `synchronous=NORMAL`, and not once restarted (finding 2). "An `O_SYNC` or `O_DSYNC` open is answered cached" leaves out `RWF_DSYNC` (finding 4).
- **guarantees.md** should say that a cut to 0 bytes or a removal ends the failing reads too, that a program which reads before it syncs does not start until then, and that at most 65,536 files are remembered. "is told too, at its first `fsync`, until one `fsync` of the file there has failed" takes three readings; try: "The first `fsync` of the file on that node fails, whichever program calls it."
- **lost-writes.md** is by topic, but its bullets run to 300 words, with rule, reason, precedent and program list in one. Split "The loss stays with the file" in rule, what programs get, and limits.
- **status and explain:** the item is right and its command works. "unread" reads as "nobody has read it"; "unreadable" says it. The headline above it stays "Data is safe", which is about chunks; beside a lost write it misleads. `find` exits 0 and prints an error: say in the item, as troubleshoot.md does, that the error is the sign it worked. monitoring.md does not name `mount_unread`.

## Not checked

- xfs, and a device that fails with `EIO` rather than `ENOSPC`. A loss from a refused flush (full pool) on a real mount: only the scripted tests cover it.
- An io_uring write with `RWF_DSYNC`; 100,000 files on a real mount (6,000 was the most); kernels other than 6.18.44; arm64; Kubernetes.
- PostgreSQL's lost row at A: the other two sessions measure that.
- A crash "in every step": done between calls on mounts, and at every byte of a state write by the branch's own test, not inside each request.
The scripts in `review/untoldloss/` expect the binaries of the three versions in `/home/user/lab/bin` as rsO, rsA and rsB; `up.sh` starts the cluster.
