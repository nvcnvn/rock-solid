# Report: write-back buffers that outlive the daemon (#497), corrected after the review

**The build can start** at the plan's first commit, **The layout**. The design holds in the model with every rule the review asked for. No product code was written.

## The branch

`cloud/keepbuf-2` stands on `65539af7`, the last commit of `origin/cloud/untoldloss-3` before that lane's own report, which is not to land. Below mine lie that lane's seven commits, `3f646c05` to `65539af7`, on main's `09947567`; they are its work and I did not review them. Its report says main has moved and conflicts with it in two files, so these commits move again with it. This report is the last commit and is not to land either.

| Commit | What |
| --- | --- |
| `4667cae5` models: loss | the spec, 2 `ci`, 1 `deep`, 13 negatives |
| `5f59cef3` models: keepbuf | the spec, 11 `ci`, 3 `deep`, 26 negatives |
| `ebe36719` Add kept-buffers spike | with the arm64 run and the size rule's program |
| `c2ac47bf` docs: what a crash keeps | the design page, and what the rules for a loss leave open |
| `c6bd7704` checklist: the build plan | the plan and the review's tests |

## Finding by finding

| # | Done |
| --- | --- |
| 1, an append stored twice | `kept-buffers.md`, "An append sent again": the three rules. One addition of mine: the daemon places the next append of a file only once the last is answered, so one place per file is enough. `TestAnAppendResentToAKeptBuffersSuccessor` is in **A machine from entries**, its `twice` to become `once` |
| 2, a loss told too late | "The order of writes": the third call, which writes the state now, before the entry changes and the buffer is freed. `TestAWriteIsBufferedBeforeTheStateTellsOfARefusedFlush` is in **Buffers and entries**, to be turned round |
| 3, which handle was never told | A mark for each handle in the state's tail, in the plan's first commit, with `TestTheStateCannotTellAnUntoldHandleBesideAKeptWrite` to be turned round |
| 4, the size rule and `O_APPEND` | Text in `lost-writes.md`. The lane below already says the rest of it |
| 5, the pod's bill | "What it costs": 34 MiB more for each busy mount under a limit, and the area punched when a successor drops it. Both are in **Switched on**. The chart sets the mounter no limit today |
| 6, a daemon that dies on a buffer | "A daemon that dies on what a buffer holds": the start that finds 3 drops everything, built only with systemd's descriptor store |
| 7, missing requests | A punch, the node's own truncate, a copy into the file and a release whose commit failed are in the order test |
| 8, the spec behind the code | The leader's refusal is folded into the spec's commit |

**Cut:** the time of the last write, the end of the writes on the disks, systemd's descriptor store, and the item "A size from before a loss fails too", which the lane below built. Conformance follows **Switched on**. "Adoption" is three commits.

## The missing negatives

Each fails for its own rule: with that one constant switched back on, the same configuration passes. None turned out not to be needed.

| Negative | The rule it guards | Breaks | What the spec lacked |
| --- | --- | --- | --- |
| `keepbuf/neg-close-unsettled` | The file is closed at its owner only once the daemon owes it nothing | `NoChunkOfDeletedInode` | Nothing: a file under no lock shows it |
| `keepbuf/neg-commit-changed-clears` | A refused commit is made again, not taken as done | `NoSilentLoss` | A step: another node's chmod, which moves the ctime and cuts nothing. A third size was not needed |
| `keepbuf/neg-commit-size-unchecked` | A commit compares the size as well as the ctime | `NoSizeLowered`, new | A third size: another node's write past the end |
| `keepbuf/neg-late-ask-cuts` (the drain asked twice) | A drain cuts only writes from before its truncate, whenever it is asked | `NoSilentLoss` | A step: the owner asks again after the purge |
| `loss/neg-untold-handle-reads` | A handle not told yet fails its reads, once another was told | `NeverBuiltOnLoss` | A database whose other processes run on but open nothing anew |
| `loss/neg-untold-handle-size` | The same for its size | `NeverBuiltOnLoss` | The same |

`ci-shared` (keepbuf) and `ci-stopping` (loss) are the passing configurations with these steps. Two have plants today: `neg-late-ask-cuts` (`lateAskCuts`) and `neg-untold-handle-reads` (`reportTellsAll`). The others are open rows, on the build's item or on the new small item **The loss model's other rules have plants**.

Two corrections to `loss.tla` came with it. A handle opened between the loss and its report now fails its reads until told, as the code of the lane below does. And a database whose last process exits no longer makes the daemon forget a later loss, which `ci-stopping` found; that was the spec's mistake, not the code's.

## Runs

| Configuration | Distinct states | Time | Workers |
| --- | --- | --- | --- |
| keepbuf/ci | 976,655 | 40 s | 1 |
| keepbuf/ci-append | 602,767 | 32 s | 1 |
| keepbuf/ci-append-drop | 433,826 | 22 s | 1 |
| keepbuf/ci-beside | 166,225 | 10 s | 1 |
| keepbuf/ci-cut | 130,328 | 7 s | 1 |
| keepbuf/ci-giveup | 193,549 | 11 s | 1 |
| keepbuf/ci-nolock | 1,269,372 | 76 s | 1 |
| keepbuf/ci-older | 321,523 | 14 s | 1 |
| keepbuf/ci-refused | 291,366 | 14 s | 1 |
| keepbuf/ci-shared | 732,799 | 36 s | 1 |
| keepbuf/ci-unlink | 386,700 | 20 s | 1 |
| keepbuf/deep-older | 50,914,481 | 894 s | 3 |
| keepbuf/deep-unlink | 74,701,639 | 1,464 s | 3 |
| keepbuf/deep | 203,881,255 | 3,740 s | 3 |
| loss/ci | 57,926 | 4 s | 1 |
| loss/ci-stopping | 75,518 | 5 s | 1 |
| loss/deep | 941,150 | 36 s | 1 |

Every one of them passes, on 4 cloud CPUs with other runs beside it.

All negatives, 26 of keepbuf and 13 of loss, break the property they name, in 1 to 3 s each. Two wider mixes, not kept, pass too: appends beside a truncate, a chmod and a second ask (989,460 states), and `ci-shared` with an unlink, a refusal and no refusal by the leader (4,245,707).

- `scripts/lint.sh` with `MODEL_GATE_BASE` at `65539af7`: passed, `govulncheck` included. `scripts/sizes.sh`: passed.
- The review's tests, in `internal/fsclient/kept_test.go` and `internal/frontend/fuse/kept_test.go`: passed on the new base. The rest of `internal/frontend/fuse` passed too; the rest of `internal/fsclient` was not run, as no code changed.

## What a builder must read first

1. `docs/design/kept-buffers.md`: "The order of writes" and "An append sent again". Most of what can go wrong is there.
2. The item **Write-back buffers that outlive the daemon** in `docs/checklist/phase-6-restarts.md`. The interface with its three calls is the first commit's, though only the second uses it.
3. `internal/fsclient/kept_test.go`: what today's machine does, and what must turn round.
4. The queue `q` in `models/keepbuf/keepbuf.tla`: the order of its steps is the rule.

## For the coordinator

The lane below leaves one decision open: after a crash, PostgreSQL with a table over 1 GB needs a restart, as the file's size fails. Once this work is switched on a crash loses nothing, so only a session's end and a refused flush still lead there.

## Not checked

- The arm64 numbers are the ones the brief gave, not run here. The arm64 K1 line has no "free after" count.
- Finding 5 was tried by the review on control groups of version 1 only. Version 2 is untried.
- That the kernel sends one large `O_DIRECT` append of io_uring as several requests at once is my assumption, not tried. The rule that the next append waits is safe either way.
- No spec has the count of starts, only a successor that gives up for any reason.
- PostgreSQL on a mount, and `scripts/seeds.sh`, as no code changed.
