READY: every check passes but two purge traces, which fail on the base too. The random round got through 1,100 to 1,200 of the 1,500 seeds in the four hours.

# The lost writes no fsync reported (#494): the last look

Branch `cloud/untoldloss4-h`: seven commits on `cloud/base-stack-g` (cc95dc5f8). This report is the last commit and is not to land.
R2 is `cloud/review-untoldloss-2`.

**Mailbox:** two notes. The first named base-stack-e, the second base-stack-g and no notifications to the phone. I started on base-stack-d and
moved to e and then to g, both times with no conflict.

**What you should know first**

- I found two silent losses that the seven commits still had, and fixed both. Each had a test that failed before the fix (findings 1 and 2).
- The seeded runs passed over a planted silent loss in two cases. They fail on both now (findings 3 and 4).
- The open point of the last report stays as decided: a table over 1 GB needs a restart of PostgreSQL.

## The meeting points

| Where the base meets the change | How it is settled | Test |
|---|---|---|
| unlink, rename-over going again (#476) | The loss that ends is that of the file the applied Txn removed. The file and its link count are read again at each try, so the code was right as it stood. The first file keeps its loss. If the answer was lost and a replay record answers, neither loss ends, which is the safe side | `TestARemovalThatWentAgainLetsGoOfTheRemovedFilesLossAlone` |
| rmdir | Reads no attributes and ends no loss: a directory has none | |
| failed direct writes and their undoing (#453, #457, #475, #488) | Bytes undone are no loss after a crash or a new session. What another call wrote and lost still is one. The kernel's truncate ends no loss, even one to 0 bytes. Where the caller can't be told, it did: finding 2 | `TestAnUndoneDirectWriteIsNoLoss`, `TestTheKernelsUndoingEndsNoLoss` |
| CREATE going again (#495) | The handle owes the loss of the file it opened in the end, or none if it made a new one or its `O_TRUNC` cut the file. The file that was gone by then keeps its loss | `TestAnOpenThatMayCreateOwesTheLossOfTheFileItOpened` |
| state of a daemon without these fields | Its list of handles that lost writes is enough: the successor holds a loss of each such file | `TestAPredecessorWithNoListOfLossesLeavesThem` |
| the base's new state version 10 (appends in hand) | The losses follow it and the sleep, as before | `TestReadStateKeepsTheLossesNoFsyncReported`, two new cases |
| the base's swarm run of `internal/node` | It did not know the new rules and failed (seeds 10 and 14). It hands the losses to a successor now. A process whose read fails beside a loss calls `fsync` next, and the read at the end does so first. Beside its older excuses it lets a read or fsync fail while the mount holds that loss. All its `EIO` excuses together: 63 of 517,000 calls over 40 seeds | `TestTheSwarmRunKeepsItsInvariants` |

Text conflicts beyond the two you named: `state.go`, `daemon.go`, `attrs.go`, `locks_test.go`, `runadopt_test.go` (both sides stay), `truncrun_test.go`
(the base's floor stays, the run meets it) and three design pages. The base's line on failed direct writes moved to `lost-writes.md`, "What is no loss".

## Findings

| # | What | State |
|---|---|---|
| 1 | **Silent loss.** After a daemon crash, an open was under way as an unlink or a rename took the file's last name. The loss was let go of, as no handle was open yet. The open then got a handle that read the old bytes, and its `fsync` returned 0 | Fixed: an open under way counts as a handle. `TestALossOutlivesTheLastNameWhileAnOpenIsUnderWay` |
| 2 | **Silent loss.** A new file's first write was lost, so its committed size is 0. A failed `O_DIRECT` write then made the kernel truncate it to 0. If the daemon can't tell the caller (io_uring, `ptrace_scope` 3, a 32-bit program), it took this for a program's cut, which ends a loss | Fixed: such a cut ends no loss. The price: a program that empties a lost file that way has to `fsync` it once. On the design page. `TestTheKernelsUndoingEndsNoLoss` |
| 3 | The mounts' runs noted no loss when a session ended, and took the removal of a name for the end of a loss though the reader had the file open. With either bug planted they passed | Fixed. `TestALossNotedByNobodyFailsTheMountsRuns` plants both |
| 4 | The write-back run of `internal/node` also passed with the loss at a session's end planted away. Its excuse for a late handle's `fsync` was missing too: a false alarm, seed 67715006 of `TestAStoppedClientProcessResumesWithItsLocksLeft` | Fixed. `TestASessionsEndThatNotesNoLossFailsTheWriteBackRun`, `TestALossHeldExcusesAReadAndAnFsyncBesideItAlone` |

What else I looked at and found right: an `fsync` under way as the session ends (reported once, also when it is resent after a crash), and a told writer beside a late reader.
Other silent losses I planted, each caught by a seeded run: a crash's loss not noted, a refused flush's not noted, a `close` that counts as the report,
a state that leaves the losses out, any cut that ends a loss. A loss that never ends is caught as well.

**One more false error that stays.** A daemon that crashes after part of a direct write landed, and before the kernel took it back, lists the file as
one that lost writes, though nobody was told those bytes are stored. The next `fsync` ends it. The state can't tell the two apart.

## Checks

On `cloud/untoldloss4-f` (base-stack-g). The tip differs from it by one sentence of a design page and one of a commit message.

| Check | Result | Time |
|---|---|---|
| `internal/node`, alone | pass | 227 s |
| `internal/fsclient` | pass | 340 s |
| `cmd/rock-solid` | pass | 237 s |
| `internal/meta` | pass | 66 s |
| `internal/frontend/fuse` | pass | 1 s |
| `CI=true scripts/fuse-review.sh kernel` | pass, nothing skipped | 474 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE=cc95dc5f8` | pass, govulncheck skipped (its host is not reachable here) | 160 s |
| `scripts/fault-cost.sh` | pass; `node-reboot` was measured again over 72 seeds and is within its margin | 108 s |
| `scripts/pathcost.sh --check` | pass: recall and purge here, sessions, voters and epoch as well on base-stack-e | 78 s for the five |
| Each of the seven commits, on base-stack-d | builds, passes `go vet` and the scripted loss tests of `internal/fsclient` | |

**Conformance, on base-stack-e, `FIRST=706690 COUNT=30`: 240 of 240 recall traces, 58 of 60 purge traces and 30 of 30 lease traces pass, 2,366 s.** The two that fail:

| Trace | base-stack-e | origin/main (faf6c4bcf) |
|---|---|---|
| `purge-truncate-706700`, line 245 | fails the same way | fails the same way |
| `purge-truncate-706719`, line 376 | fails the same way | **passes**, so it comes in with the base stack, not with this change |

No test makes a trace of the sessions model, so I ran the session lease's (`TestConformLease`) for "session traces".

**The fresh random round, first seed 67714920.** The first 93 parts of 100 or 25 seeds ran on base-stack-d with the same product code of `internal/fsclient`, the rest on base-stack-g.

| Test | Seeds passed | Asked |
|---|---|---|
| `TestTheTruncateRunKeepsItsInvariants` | 1,200 | 1,500 |
| `TestTheMountsAdoptionRunKeepsItsInvariants` | 1,200 | 1,500 |
| `TestTheMixedClientsRunKeepsItsInvariants` | 1,200 | 1,500 |
| `TestAMountsHistoriesKeepTheirInvariantsWritingBack` | 1,100 | 1,500 |
| 14 other seeded tests of `internal/fsclient`, the adoption run writing back among them | 300 each | 300 |
| The runs with xattrs and links, moving directories, and the sized run | 200 each | 300 |
| The truncate run closing silently and recreating files, the adoption run closing silently, making each name once and saving over a name, and the undoing of direct calls | 100 each | 300 |
| 19 seeded tests of `internal/node` | 100 each | 100 |

One seed failed, 67715006 of `TestAStoppedClientProcessResumesWithItsLocksLeft`: finding 4, a false alarm of this change's own check. It passes on the base and on main.
With the fix its 25 seeds pass.

**One failure I could not repeat.** `TestASessionOutlivesAStoppedCtl` of `cmd/rock-solid` failed once, "no voter led within 15.48 s", while I ran six other heavy
processes on the four CPUs. It passed in the five runs of it after that, and in three on the base. It starts no mount, and #80 is open with the same message.

## Slips

- I once tried to push a rewritten state to `cloud/untoldloss4`. GitHub refused it, nothing was forced. Each rewritten state has its own name since.
- One of my own measurements ran the machine out of memory. Only that measurement was killed, and no check was running in it.

## What is left

- The rest of the 1,500 seeds, if you want them: from 67716120, for the write-back run from 67716020.
- `purge-truncate-706719`, for whoever owns the purge traces of the base stack.
- The planted `forgets-locks` bug of the swarm run is rare to catch: its scan starts at seed 103 now, where it started at 10.
- PostgreSQL and SQLite on a real mount: not run here.
- `cloud/untoldloss4`, `-b`, `-c`, `-d`, `-e`, `-f` and `-g` are earlier states and can go.

## Commits

| Commit | What | Changed in this round |
|---|---|---|
| 1ff7b253 | the tests of two planted bugs | no |
| 8a6aa9b5 | the next `fsync` reports | meets the appends in the state; two more state tests |
| 9d1c69ce | a restart brings back no reported loss | no |
| cfcbbd41 | reads fail until then | findings 1 and 2, the meeting tests, the swarm run |
| b0d2b4a3 | the size too | no |
| 50cfb87d | the other open handles | findings 3 and 4 |
| 3a506715 | the pages | the rules above |
