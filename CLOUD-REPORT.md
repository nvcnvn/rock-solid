READY: attrfix, all six items and the mailbox's one more, on origin/cloud/base-batch1225h-2. The branch is cloud/attrfix-b, ten commits. cloud/attrfix is the first state, on base-batch1225f-3: drop it.

One mailbox note was found, that of 02:35, and followed: the move to the newer base, and the small write during the node's own truncate.

# Per finding

| | Done | Held by |
| --- | --- | --- |
| 1, MAJOR | Fixed. What a read brought since the file was made stays, and the call answers with it; a CREATE also answers with what the registration of its open read. No round trip. mkdir and symlink go the same way | `TestACallThatMadeItsFileShowsTheCloseALookupBrought` (create, mknod: it appends as the kernel would, and without the fix the other node's bytes are gone), `TestAMkdirShowsWhatALookupBroughtOfItsDirectory` |
| 2 and 3 | One cause, one fix: the handoff state names the files whose loss every handle heard of or is to hear of (`Heard`). An older release skips the entry. Better than the fix tried, which misses the case where every handle was told before the restart | `TestAHandleHearsOnceOfALossThroughRestarts` (4 new orders), `TestALossCountedAtACloseIsCountedOnce`, `TestAWriteAfterAToldLossChangesTheState` |
| 4 | Done: `Create` and `Recreate` take the attributes always | `TestAnOldCreatesAttributesAreTaken` |
| 5 | The test taken as `TestACreateThatReadsItsAttributesAgainKeepsItsOpen`. Both other mutations matter to a user and are held | `TestAChangeWhoseSecondReadFailsShowsTheCloseAnOpenBrought`; `TestALossCountedAtACloseIsCountedOnce` |
| 6 | Still there on base-batch1225f-3: both scripts were refused, though seed 18 passes there. Two causes, below | `cutPastCommit`, `cutToCut` |
| Mailbox | The same fix as 6 | `TestASmallWriteBesideTheNodesOwnTruncateClaimsNoSize` |

**1, siblings** (read): setattr, link, fallocate, setxattr, a commit, a raise and a settle ask for later attributes already (`passed`). unlink and a rename over a name can lower a link count that a read had lowered already; no answer carries it, and the store refuses a change built on it. O_TMPFILE is not served.

**4, no run finds finding 1.** With its fix taken out and the new kernel, 150 fresh seeds each of the truncate, recreating and make-each-name runs and 42 of the swarm pass (run, on the old base). It needs a file that another node writes under a new name before its maker's CREATE is answered. No run has one:
the swarm's processes that make and rename files write none, and `Recreate` opens a file that is there. On Linux it also takes a second directory, and the simulated kernel has one.

**6, the stale claim was the code's fault, and a user could see it.** A write acknowledged while a commit was on its way left the node claiming the whole size the commit had just stored. After another node's truncate and close, an open there showed the old size until the drain. The spec kept a part of that claim too, so the rule went there first
(`CommitEndsClaim`, `ci-commit-own`, `neg-commit-keeps-claim`). **The same-size truncate was the spec's:** it had no truncate to the size the file has, below the node's own writes (`ci-truncate-same`).

# Found on the way, both older than this branch

- **After a drain a node claimed a write that ended inside the size it had just read** (`io.go`, `drain`), so it could show too large a size in the same way. The test fails on base-batch1225h-2 too (run). Recall trace 21-2 led to it. Fixed.
- **The trace check took "no answer" to mean that a truncate had landed by then or never would.** Trace 343317288, of 60 extra fresh seeds, has one that landed after its mount gave up. Settled in `trace_recall.tla`, with a script (`lateCut`). A commit with no answer has the same rule and was not changed.

# What stays open

A LOOKUP that has not read its name when the CREATE is answered can still lose its fresh size for up to 1 s, and an append under no lock can then write over the end of what the other node left. `guarantees.md` did not say so; it does now.

# Checks

On a772bb7b1, or on 8ccd4c2ef where marked *: after that only the trace check, a script and a test changed. 4 CPUs, several at once.

| Check | Result |
| --- | --- |
| `lint.sh`, `MODEL_GATE_BASE` at base-batch1225h-2 | every check passes |
| `internal/fsclient` whole * | pass, 513 s in 4 parts |
| `internal/sim`, `node`, `frontend/fuse`, `driver/tcp`, `trace`, `cmd/rock-solid`, `tools/recalldata` | pass; node 892 s, cmd 329 s |
| 500 fresh seeds of each of the 27 seeded tests of `internal/fsclient`, first seed 690171948 * | 13,500 pass |
| The review's two drawn tests, 5,000 each, first 415936949 * | pass: none untold, none told twice |
| Recall traces, truncate run: seeds 0 to 39, 20 fresh from 343316237, 60 more from 343317237 * | 160, 78 and 239 pass; the one refused is 343317288 above, which passes now |
| Recall traces, mixed run and scripts: seeds 0 to 39, 20 fresh | 170 and 80 pass (0 to 39 with `TLC_SECONDS=3000`; at 1,200 one of them ran out of time on the loaded machine) |
| Purge traces, seeds 0 to 39 and 20 fresh | 171 and 80 pass |
| `conform.sh plants recall` | 25 of 25 caught, `commitKeepsClaim` too |
| `pathcost.sh --check recall`, `fault-cost.sh` * | pass |
| `models.sh ci`: the 11 recall configurations with `SplitCommit`, `ci-truncate-own`, all 61 negative ones | pass; `ci-commit-own` 4,696,382 states |
| `ci-truncate-same` | pass, 5,581,432 states, run before the move to the new base, whose `recall.tla` is the same |

Purge-truncate-753427062 finds no step at line 165 on base-batch1225f-3, with and without this branch (run). It passes on this tip, whose base moved its history or holds the fix. Replay there: `RUN='^TestConformPurgeTruncate$' FIRST=753427062 COUNT=1 scripts/conform.sh`.

base-batch1225f-3 failed lint on two files over the size limit (`protocol-models.md`, `scheduler.go`); base-batch1225h-2 does not.

# Not checked

- Nothing ran on a real kernel. What is said of Linux is read, in the review and in the simulator's comments, not tried.
- A rollback to an older release with a `Heard` entry in the state: read, not run.
- The recall configurations without `SplitCommit` but for `ci-truncate-own` and `ci-truncate-same`: the change to `TruncateTo`'s guard is the same for them (read; `ci-truncate-own` keeps its 7,113,986 states). No deep configuration.
- The times in `model-times.tsv` for the two new `ci` configurations are estimates from their state counts.
