# Second review of issue #494's fix: the size (74267657c) and the window (eae4e9f39)

**Verdicts**

| Commit | Verdict | Why |
|---|---|---|
| 74267657c, the size | **FIX** | On a table over 1 GB PostgreSQL's checkpoints fail for good before they reach the `fsync` that would report the loss (finding 1) |
| eae4e9f39, the window | **FIX** | A handle still open on a removed or replaced file reads the old bytes and its `fsync` returns 0 (finding 2); seed 145 of a per-commit seeded test fails (finding 4) |

The branch as a whole fails `internal/node` (finding 3), from 5849657a on, a commit of the other review.
The core rule holds: apart from finding 2, the private-mapping gap the design names and the sizes it says cannot fail, no system call tried on kernel 6.18 returned old bytes or an old size before the report.

## Checks

| Check | Result |
|---|---|
| `internal/fsclient`, whole | pass, 977 s |
| `internal/frontend/fuse`, `internal/ops`, `cmd/rock-solid`, whole | pass, 12 s, 4 s and 319 s |
| `internal/node`, whole | **FAIL**, 422 s: `TestAStoppedClientProcessResumesWithItsLocksLeft` and `TestMountsWriteBackUnderTheLeadersGrants`, seed 17 of each |
| `CI=true scripts/fuse-review.sh kernel` | pass, 387 s, nothing skipped |
| `scripts/lint.sh`, `MODEL_GATE_BASE=8d91c2418` | pass; govulncheck's host is refused on this machine |
| 300 seeds of each of the 21 seeded tests of `internal/fsclient` | 17 pass, **4 FAIL** (below). A failing test stops the part of its seeds it is in, so those four did not run all 300 |

| Seeded test that fails | Seed | Fails from | Cause |
|---|---|---|---|
| `TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther` | 145 | eae4e9f39 | finding 4 |
| `TestTheMountsSizedRunKeepsItsInvariants` | 51 | 5849657a | finding 4 |
| `TestTheTruncateRunKeepsItsInvariantsClosingSilently` | 173 | eae4e9f39 | the check: the mount ended 1 ms before the refused flush the check counts as its loss |
| `TestTheTruncateRunKeepsItsInvariantsRecreatingFiles` | 108 | eae4e9f39 | the check: a `close` of a handle that was open at the loss fails `EIO`, as designed, and `excused` allows it for an `fsync` only (read) |

At 8d91c2418 all four pass the same 300 seeds. Seed 145 is among the 150 that `scripts/seeds.sh` runs for each commit, so the gate fails at the tip. The other three are past the per-commit counts, where a sweep finds them.

## Findings

Every one was run, unless it says read. The tests are in `internal/fsclient/review494_test.go`, the scripts in `review494/` (its README says how to run them).

### 1. BLOCKING, 74267657c: a table over 1 GB never recovers by itself

`internal/fsclient/losses.go:99` (`sizeless`), called at `attrs.go:371`.

PostgreSQL keeps a table in files of 1 GB. Before it writes a block of the second file it asks the first one's size (`_mdfd_getseg` calls `lseek(SEEK_END)`). If the first file lost writes, that now fails with `EIO`. The checkpointer gets the error while it writes its buffers, before its first `fsync`. It tries again each second and fails the same way each time. So nothing reports the loss, the reads keep failing, no checkpoint completes and the log is never recycled.

Repro: `review494/pg1g.sh`, PostgreSQL 16.16, `checkpoint_timeout` 30 s, a lost write in the first file and a changed page of the second in memory.

| Client daemon built at | What PostgreSQL did |
|---|---|
| 5849657a | `PANIC: could not fsync file` 35 s after the crash, recovered by itself |
| 74267657c | `ERROR: could not seek to end of file "base/5/16387"`, `writing block 142000`, every second for the 100 s watched, over three times `checkpoint_timeout` |
| eae4e9f39 | the same, until PostgreSQL was restarted |

A restart does end it, with every committed row there: the shutdown's checkpoint fails too, so the next start recovers and syncs every file.

Suggested fix: fail the size only where it may be wrong. The handoff state is already rewritten when a file first holds a write past its committed size (`count`, `writeback.go`), so it can carry one more bit for that, and a file that lost only writes inside its committed size keeps answering `lseek`. A full 1 GB file is of that kind. One case stays: a first file that had just grown to 1 GB and was not synced. There PostgreSQL refuses a short first file as well (read), so the guide should say: if the log repeats `could not seek to end of file` from the checkpointer, restart PostgreSQL. The fix was not built; the 5849657a row shows that PostgreSQL recovers when `lseek` answers.

### 2. BLOCKING, eae4e9f39 and 5849657a: a removed or replaced file gives its old bytes to who has it open

`internal/fsclient/ns.go:337`, `internal/fsclient/rename.go:114`.

The code takes the removal of the last name as the end of the loss, "what was lost is not in it any more". That is true of a cut to 0 bytes, but not of a removal: the file lives on for every handle open on it. After an `unlink`, or a rename of a new file over it, those handles read the bytes from before the lost write with no error. Since eae4e9f39 their `fsync` returns 0 as well, so nobody is ever told; at 74267657c it still failed. The same happens to the writer's own handle once any copy of its descriptor was closed.

It also happens to a file that still has a name. The code counts names in the node's cached attributes. If another node gave the file a second name, the removal of the first here drops the loss, and a handle opened by the other name reads the old bytes and syncs clean. This part is in 5849657a.

Repro: `TestReviewARemovedFilesOpenHandleReadsNoOldBytes`, `TestReviewANameRemovedOfTwoKeepsTheLoss` (both fail at the tip), and `review494/m2.py` on the kernel for the first.

Suggested fix, tried in `review494/trial-fix.diff.txt`: on a removal, let go of the loss only when no handle is open and the count the transaction itself read (`o.attr.Nlink`) was 1. Both tests then pass. `TestWhatEndsTheReadsALossFails` and `TestAReportEndsNoReadsFailingOfTheOtherHandles` assert today's rule for a removal and must change with it, and `lostGone` in `runlate_test.go` excuses it in the seeded runs.

### 3. BLOCKING for the branch, 5849657a: `internal/node` fails

`internal/node/nodes_wb_test.go:45` (`invWbErrno`).

The check says every read succeeds. Since 5849657a a read of a file with an unreported loss fails `EIO`, as designed, and two tests stop on it. They pass at 8d91c2418 and d7599103 and fail at 5849657a, 74267657c and eae4e9f39. The product looks right and the test out of date (read). Suggested fix: excuse a read's `EIO` where the node lost writes of that file and no `fsync` has reported them, as `lateOwed` does in `internal/fsclient`, and no wider.

Replay: `go test ./internal/node -run '^TestMountsWriteBackUnderTheLeadersGrants$' -seed 17`.

### 4. BLOCKING for the gate, 5849657a: an `fsync` in flight as the session ends reports nothing

`internal/fsclient/fsclient.go:536` (`fail`).

If the mount's session ends while an `fsync` is in flight, that call returns `EIO` to its program, but the machine still counts the loss as reported to nobody. So the file goes on failing until a second `fsync`. No data is at risk and PostgreSQL's restart gives that second one. The seeded runs count the first call as the report, and fail on seeds 51 and 145. 5849657a brings it in; at eae4e9f39 the timing of seed 145 reaches it.

Suggested fix, tried: in `fail`, an `FSYNC` that ends with `EIO` calls `m.reported(o.req.NodeID)`, as `refusedSync` does for one that arrives later. Seeds 51 and 145 then pass; nothing else was run with it.

Replay: `go test ./internal/fsclient -run '^TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther$' -seed 145`.

### 5. BLOCKING for the guide: how long PostgreSQL waits

`docs/operator/how-to/troubleshoot.md:239` says about twice `checkpoint_timeout`. Two cases have no bound:

- **A table over 1 GB**, finding 1.
- **An idle server.** PostgreSQL skips a checkpoint when nothing was logged since the last one. A read can still change pages (hint bits), and those writes can be lost. `review494/idle.sh`: four times `checkpoint_timeout` after the crash no checkpoint had started and the table still failed.

Suggested words: "On a busy server that takes up to about twice `checkpoint_timeout`. On an idle one, or when the log repeats `could not seek to end of file`, it does not end by itself: restart PostgreSQL."

### 6. MINOR, eae4e9f39: a told writer goes on failing while a late reader stays open

`internal/fsclient/io.go:467`, by `untold` (`attrs.go:525`).

A writer whose own `fsync` reported the loss still gets `EIO` from its reads while any program that opened the file between the crash and the report keeps it open and never syncs, such as `tail -f`. At 74267657c the writer read on. The guide says the errors last "until its own `fsync` has failed too" (`guarantees.md:79`), which is not so here. Reopening the file helps.

Repro: `TestReviewAToldWriterReadsBesideALateReader` (fails at the tip, passes at 5849657a and 74267657c).

Suggested fix, in the same trial diff: a late handle reads around the page cache, so it need not stop a cached one. The test then passes. The plant's scan in `TestAReportThatTellsEveryHandleFailsTheMountsRun` needs another first seed with it. Otherwise correct the guide.

### 7. MINOR, 5849657a and eae4e9f39: SQLite's `-shm` file is never synced

If the program and the daemon die together, SQLite's `-shm` file can hold a loss, and SQLite never syncs that file. Every later open of the database on that node then fails (`SQLITE_IOERR_SHMMAP`), after a restart of the program too, until somebody runs `sync` on the `-shm` file. With the daemon of 8d91c2418 the database opened; with 5849657a and 74267657c SQLite died of `SIGBUS`. Repro: `review494/shm.py`.

Suggested fix: name it in the guide. With no program using the database, `sync` the `-shm` file or delete it; SQLite builds it again.

### 8. MINOR, the guide: `data_sync_retry=on` loses rows with no error left

With this setting, off by default, PostgreSQL does not stop at the failed `fsync` but tries again. The second try returns 0 and the checkpoint completes. In `review494/retry.sh` 400 of 400 committed updates were gone afterwards, with the server up. Suggested words: "Keep `data_sync_retry` at its default, `off`."

### 9. MINOR, `docs/design/lost-writes.md:9`: what SQLite does

The page says SQLite gets the error from the `fsync` of its commit. In WAL mode with `synchronous=NORMAL` a commit does not sync; the next checkpoint does. In `review494/sq.py` that checkpoint failed once, the next one succeeded, and 8 of 400 rows were back at an older value. SQLite ignores the error of a checkpoint it starts by itself (read). The daemon of 8d91c2418 does the same, so this is not new. Suggested fix: say that a program that got this error must be restarted, and that SQLite needs `synchronous=FULL` to be told at its commit.

### 10. MINOR, tests: four rules had no test in what was run

See question 7. The tests that catch them are in `review494_test.go` and pass at the tip.

### 11. MINOR, cost when many losses are kept

`losses.go:63` (`unreportedOf`) searches a list, twice or more for a request, whatever file it is for. With 1,000 losses kept that adds 1 µs to a request, with the full 65,536 about 100 µs, and taking that many over at a restart needs 1.5 s. Losses of files deleted on other nodes stay until the unmount. A map beside the list would do (`review494/lossbench_test.go.txt`).

## The questions

1. **Old bytes or an old size with no error?** Tried on the kernel through the writer's handle, a reader's from before the crash, one opened after it, and one opened after the report: `read`, `mmap` shared and private, a page already mapped, `O_DIRECT`, `readahead`, `splice`, `sendfile`, `copy_file_range`, `lseek` to the end, to data and to a hole, `/proc/self/fd`, a `dup`, a forked child, a bind mount, `O_TRUNC`, a cut to 4096 and to 0. All fail until told, but for:
   - finding 2;
   - a private mapping made through a handle opened after the report, which fills the page cache, so that an untold mapping then gave the old byte. Design and guide name this gap;
   - `stat` and `fstat`, as both say. An `O_APPEND` write after a `stat` landed at the old end; the guide names only programs that use `fstat`, and logs append this way.
   - A second daemon on the same machine counts as another node and was not tried. One daemon serves one volume, and the CSI driver binds its mount.
2. **Failing for good?** The ways out:

   | What a program does | Effect |
   |---|---|
   | `fsync`, `fdatasync` | fails once, ends it for that handle and for later opens |
   | `sync`, `syncfs` | return with no error and change nothing |
   | `close` | does not end it |
   | open anew | ends it only after a report |
   | restart of the daemon | keeps it |
   | cut to 0 bytes, `O_TRUNC` | ends it |
   | cut to another size, a write | does not end it |
   | `unlink`, a rename over it | ends it, wrongly for open handles (finding 2) |
   | unmount | ends it (read) |

   Stuck without a person's help: findings 1, 5 and 7. The guide's `find … -exec sync` works.
3. **A told handle** reads the old bytes as if they were good, as after any `fsync` error on Linux. PostgreSQL stops at the error and recovers. A program that retries `fsync` gets 0 (finding 8). SQLite: finding 9.
4. **A second crash.** Before the report, during it with three `fsync`s in flight, and right after it, each handle that had to be told was told once. 300 late handles that synced while the daemon was killed, over 6 crashes: none missed, none told twice.
5. **The ordinary path.** No allocation, and no difference beyond the noise of three runs against 8d91c2418 (attributes, read and write through the daemon at about 4.1 to 4.4 µs, a buffered write at 0.26 µs). No extra request for a file that lost nothing (read). With many losses kept: finding 11.
6. **The guide's three claims.** Twice `checkpoint_timeout`: true of a busy server and small tables, else not (finding 5). A restart ends it: true, in each case tried. `syncfs` reports nothing: true, two starts in a row failed on the same file and one with `fsync` recovered. Also true: a crash during the replay stops PostgreSQL and the next start succeeds.
7. **Each rule undone**, 16 of them. Twelve fail a test of the branch at once. The other four:
all of `internal/fsclient` still passes, and the added test named here fails:

   | Rule undone | Test that now catches it |
   |---|---|
   | no cache time while a loss is unreported and no handle is open (`attrs.go:641`) | `TestReviewAStatWithNoHandleOpenLeavesNoSizeToLseek` |
   | a refused size is logged and named in `status` (`losses.go:104`) | `TestReviewARefusedSizeNamesTheFile` |
   | no size for the writer once another handle reported the loss (`losses.go:102`) | `TestReviewAnothersReportGivesTheWriterNoSize` |
   | a cut to 0 that ends what a handle owes is written to the state (`losses.go:143`) | `TestReviewACutToZeroOutlivesACrash` |

## Limits

One machine with 4 CPUs, kernel 6.18, PostgreSQL 16.16, one replica. A refused flush and a session's end were tried in the machine's tests only, not on the kernel. The machine was busy with the seeds during the benchmarks. The trial fixes ran against the tests of this subject, not the whole package.

