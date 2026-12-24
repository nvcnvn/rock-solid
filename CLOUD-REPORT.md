READY

# #497, buffers that outlive the daemon: **A machine from entries** and **Leaving a session**

Take `cloud/keepbuild2`. The report commit on top is dropped before landing. Base: `origin/cloud/base-keep12-b`. `cloud/keepbuild2-runs` is not for landing: a start
for the next step (below). Two mailbox notes were there: the plants' scan with `-kept`, done in commit 4, and the review's findings, below.

## The review of the commits under this (`review-keep12`)

Its findings are left to `keepfix12`, as you asked. What they mean here:
- **Finding 1** (a write made again gets no entry) is still in this branch, and I did not need the line. It has to be in before **Switched on**.
- **Finding 4** is what commit 5 does: a handle called lost is one only with a mark (`Untold`, `Unkept`) or an entry that can't be read.
- **Findings 3 and 5** are not touched here.
- **Joining, tried in a scratch copy:** the review's three test commits and the line of finding 1 over this branch. One conflict, `kept_test.go`, where `keptSuccessor` lost its `ino` here and `resentFsync` became `resentFlush` there. All the kept tests then pass
  but the review's own three that show findings 3, 4 and 5. `TestTheStateBesideAnEndedEntryCallsNothingLost` asks the state itself for more than you settled: drop or turn it.
- Commit 4 here and the review's 49de8f4a (first seed 5) settle the same thing. Theirs keeps the scan with `-kept`: take it and drop commit 4.

| # | Commit | What |
| --- | --- | --- |
| 1 | fsclient, fuse: the state says which open files are O_DIRECT | What you asked to settle first |
| 2 | fsclient: after a daemon restart, a call inside a file is no longer refused | A bug of the base, without kept buffers |
| 3 | fsclient: an fsync cut by two daemon crashes in a row succeeds | A bug of the base, without kept buffers |
| 4 | fsclient tests: the scan for planted write-back bugs | The coordinator's note |
| 5 | fsclient: a daemon that takes over a mount goes on with the writes | **A machine from entries** |
| 6 | fsclient, fuse: buffers of a session that ended are dropped and told | **Leaving a session** |
| 7 | fsclient tests: the mixed clients' run counts the fewest reads | A coverage floor that commit 3 moved |

Both sub-items are ticked. No mount keeps anything yet.

## Settled first: yes, a kept append was still cut, in silence, and in two ways

Both were run, each with errno 0, 8,192 bytes left of 12,288 and the next fsync answering 0 (`internal/fsclient/keptundo_test.go`).

1. **Where nobody can say who sent the kernel's undoing**, the successor took it for a program's truncate. `mayBeUndoing` counting an adopted handle does not help: it only keeps the note of an
   older loss. The state now carries two more marks per handle: the open file is `O_DIRECT` (`Handle.ODirect`), and a direct write of its file failed (`Handle.Undoes`). Both are needed: with the first alone, a stat between the crash and the
   undoing lets the cut through.
2. **Where the caller is known.** A direct call in two parts, the first failed by the dead daemon, the second by its successor: the second reset how far the last append had been moved (`node.moved`), and the undoing cut that append.
   A successor's first append lowers it no more.

## Bugs of the base, worth their own look

- **`statfs.go`, `fits`:** a successor holds no file sizes, so a write at 80 KiB of a 90 KiB file in a volume of 100 KiB failed with ENOSPC, as did a truncate that shrinks the file and an fallocate inside it, until something read the
  attributes. Any restart does it, on a volume with a size. Run before the fix; the code is on main too (read).
- **`io.go`, `commit`; `ns.go`, `setattr`:** an fsync, or a utimes that carries writes, whose commit landed under two daemons that died before answering, failed with EIO at the third. Nothing was lost. Run before the fix; the code is on main too (read).
- `internal/chunkstore/pool_room_test.go` is not gofmt-clean on the base, and `scripts/lint.sh` stops there. Left as it is; lint was run over a scratch commit that formats it. `gofmt -l internal/chunkstore/pool_room_test.go`.

## Checks

On commit 6, unless named; commit 7 changes one test alone. Run side by side on 4 CPUs, so the times are long.

| Check | Result |
| --- | --- |
| `internal/fsclient`, 867 tests | 858 passed, 1 failed, 889 s: the coverage floor of `TestTheMixedClientsRunKeepsItsInvariants`, which commit 7 settles; it passed there, run alone. The other 8 did not report a pass or a failure: skips, and fuzz targets listed with them |
| The same with `-kept` | None failed, 910 s; after commit 5 too, 747 s |
| After commit 1, without `-kept` | None failed, 790 s. Commits 2 and 3 were not run whole by themselves |
| Fresh seeds, first 613907: the 27 seeded tests of `internal/fsclient` that `scripts/seeds.sh` lists, 100 each | 2,700 passed, 1,736 s |
| Every package that imports a changed one: `internal/node` (724 s), `cmd/rock-solid` (358 s), `internal/frontend/fuse`, `internal/csi`, `internal/driver/tcp`, `tools/fuselayers` | Passed |
| Conformance, recall and purge traces of `internal/fsclient`, seeds 0 to 39 and 10 from 48211 | 449 traces: 419 are the same bytes as the base's, so not checked again (the review found two of the base's rejected); TLC accepts the 30 that differ |
| TLC, `keepbuf`, ci and neg (its comment changed alone) | Passed, 156 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base, on commit 7 | Passed, over the formatted file named above |
| `scripts/pathcost.sh --check` (6 models), `scripts/fault-cost.sh` | Passed |
| Benchmarks, no allocation in any | A buffered write 320 ns, 414 ns with its entry; `BenchmarkSetEntry` 45 ns; `BenchmarkFUSEWritePath` 3.5 us. On a busy machine and not beside the base |
| Rules taken out by hand, 10 in `adopt.go` | Each caught by a test but the count of buffered blocks, for which a check was added |

Not checked: nothing ran on a real kernel, a real memfd or arm64. The reader of an area is not written, so the tests hand the entries over themselves. The deep configurations of the models were not run.

## Handoff for **The mounts' random runs**

`cloud/keepbuild2-runs` has the wiring: with `-kept`, the adoption runs' successors take their predecessors' entries. Over seeds 7000 to 7059 the write-back run took 682 entries, 433 with bytes, and passed; the silent-close run took 243 and
passed. Dropping the entries in silence fails at the first seed. What is left there:
- **The run's rule for a refused flush does not know a crash that eats the refusal.** Mixed clients, `-kept -seed 7038` on that branch: the disks refuse a flush at the instant the daemon dies, the successor sends it again and it lands, and the rule wants an
  error from the next close. The refusal counts only if the daemon lived to take it.
- An `Untold` handle is no new loss of its file; the wiring says so by adding a `Told` for it (`resume`).
- A crash between two stores: `crashAt` in `keptadopt_test.go` does it for scripts, by a panic at a numbered point.
- `neg-leave-keeps-generation` has its plant and test. The other open `keepbuf/neg-*` rows stay owed.

## Handoff for **Switched on**

The order, in `Daemon.Adopt` and before the first `SetSession`: lock the memfd, read the state, read the index, make the `Kept` with `Config.Kept` set, then `Mount.ResumeKept(state.Pool, entries)`.

Traps:
- **`ResumeKept` is called whenever the state names a generation, with no entries too,** and never otherwise. It is what tells the mount that a handle called lost with no entry lost nothing.
- **It comes before `SetGrants`,** which every pass calls: the first call counts the blocks for the first heartbeat.
- **The state's pool must not become 0.** The mount's own `cfg.Pool` stays 0 until the volume's record is read, so that the record is read at all; the machine's has the state's. A state written in between has to name that one, or a second successor flushes to pool 0.
- **The entry's `Buf` is the live one `AllocAt` gave,** with its `Gen`. Where `AllocAt` refuses, or the entry can't be trusted but its file is known, hand over `Entry{Index, Ino}` alone: it is dropped and told.
- **`NewKept` over old memory loses writes.** It numbers entries from 1, and a copy left from before with a higher number wins, void as it is. Take each place's last number from the area, whatever its generation, also when the state names none.
- **Every state written names `Kept.Generation()`,** `NewGeneration` having moved it on. A daemon that makes the area draws its start time, `node.Incarnation`.
- **`adoptedLosses` in `cmd/rock-solid/adopt_linux.go` counts handles called lost** and would log kept writes as lost at each restart.
- `WriteState` comes in the middle of a machine's step, from within `Mount.SetSession` too. It must not call into the mount but to read its state.
- From the last handoff and still true: a read of the whole index through the mapping gives the memfd its 2 MiB of pages; a larger buffer needs the old one beside it.

What the plan had wrong or did not say (page and checklist are corrected):
- The generation at a session left needs no clock: one more than the last stays below any later start's time.
- The volume's usage: a kept write counts by its file's size, which has to be read first, or one append to a large file fills the volume.
- The machine reaches the area by four calls, not three.

What a run on a real kernel has to prove, beside the tests the checklist names:
- The kernel's undoing after a crash, both ways above: a failed `O_DIRECT` append through io_uring, the daemon killed before the truncate, and an earlier append from under a lock still there.
- `/proc/<pid>/syscall` read by a successor for a thread that began its call under the dead daemon.
- Resent requests against kept bytes: a write answered, one in hand and an fsync, killed at random, on amd64 and arm64.
- That the holder's memfd has no page left after a session's end, as the drop frees buffers but punches nothing.

## Files shared with other branches

`cloud/latetxn3`: `dump.go`, `fsclient.go`, `fsclient_test.go`. `cloud/cutback`: `fsclient.go`, `io.go`, `ns.go`. `cloud/staleattr2-b`: `dump.go`, `fsclient.go`, `io.go`, `ns.go`. All in `internal/fsclient`; all three `scripts/model-rules.tsv`.
