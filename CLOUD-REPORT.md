# Five recorded runs our models refuse: is the code wrong, or the model?

**None of the five shows a mistake in the code, and no data was at risk in any.** Three lacked a step in a spec, one cause
(two runs) was a step our tool put in the wrong place. All five pass on this branch. The wider seeds gave two causes more:
one step the epoch spec lacked, and one record the file client left out of its trace.

Base: 7d0285cb1. One commit per cause.

## The five runs

| Run | What happened | What said no | Whose fault | Worst case of the step | Fixed in |
| --- | --- | --- | --- | --- | --- |
| resend-123, line 219; primaries-123, line 213 | Disk 3 answered the new primary's question what it holds, and its node crashed with the answer on the network. The answer arrived 2 ms later, the node restarted with less to report, and the primary decided by the older answer. | `ReplyMatches`, `ListsMatch` of the `peer` line: after its restart the disk does not hold what it said | `tools/tracedata`: it dated an answer by its arrival. The spec has the real order, decision then restart. | None: the restarted disk refuses the list made for its earlier run, and the next interval decides again. | 254a504c |
| resend-277, line 1117 | Every member lacked a chunk. The primary read it from a disk the group had left, which shows exactly the version asked for and holds later writes, never applied and never acknowledged, beside it. | `FormerSources` in `FullLate`: the version must be the newest that disk logged | Spec (#406) | None: the bytes are that version's. Without the step an acknowledged write stays unavailable while a disk holds it. | ce877ff9 |
| recall-mixed-190, line 125 | A process let go of a file's lock with a commit in flight. Its answer left the node nothing to store. Before the lock's key was freed, a process with no lock wrote. | `MayFree`: it asks again as the key is freed | Spec | None that a lock promises to prevent: all its holder wrote is stored. | de1cd04f |
| recall-truncate-48-3, line 349 | Node A truncated a file below its own unsaved writes, node B truncated it lower, and A truncated again, comparing the size its own truncate had set. | `DSize` in `TruncateLands`: the spec has A forget that size at once | Spec | A shows a size that is no longer the file's until it is asked to drain. It cannot store it: a commit that grows the file waits for B's purge, which waits for A's drain (new test). | d4047135 |

**The two said to pass now were not cured.** Both steps are possible on main: a scripted trace of the real mount takes each,
and the old spec refuses both (`lateWriter`, `cutTwice` in `internal/fsclient/conform_test.go`).

**A replay with `FIRST=190` is another run.** A range of seeds that starts above 0 draws another simulated kernel
(`seeds.Swept`), and the nightly starts at 0. That is why recall-mixed-190 seemed to pass, at 5ef4e293c too. To replay a seed
of the nightly: `CONFORM_DIR=<dir> go test ./internal/fsclient -run TestConformRecallMixed -seeds.first 0 -seed 190`, then
`scripts/conform.sh <dir>/*.trace`. `conform.sh` has no setting for it; I left that alone.

## The wider seeds

Seeds 300 to 699 of the resend and primaries runs and 200 to 499 of the two recall runs, all of them: 3,192 traces, 6 refused,
none without a verdict. The sweep ran for hours beside the work, so it used what the branch had then: the base 7d0285cb1 for
the first third, later the tip. The refused ones were checked again on the final tip. The traces that passed were not: the spec
changes only allow more, but the change to `tools/tracedata` can move a line, so the first third is not proof for it.

| Run | Cause | On this branch |
| --- | --- | --- |
| primaries-342, line 529 | as resend-277 | passes |
| recall-truncate-307-2, line 32 | as recall-truncate-48-3, where the truncate also stores the node's earlier writes | passes |
| recall-mixed-267-3, line 282 | The code's record: a mount that took a new session kept a note, read by traces alone, that a release was under way, so the next release had no unlock in the trace. No lock is affected. Fixed in cf918c70, with a test. | a new recording of the seed passes |
| resend-543, line 996; resend-561, line 1173; resend-616, line 670 | Spec: a primary's refill of its own disk, dropped in memory at a later decision, comes back when a restart replays the log. The disk stays listed, so it serves nothing until refilled. Fixed in 29a58111. | pass |

## Checks

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE=7d0285cb1` | passes; govulncheck skipped, its host is not reachable here |
| TLC, recall: the 35 of 85 ci and negative configurations with truncates or split commits | all pass; the other 50 cannot take a changed step |
| TLC, epoch: the 13 configurations that read former disks, two of them new | all pass |
| TLC, epoch: `ci-replay-keeps-later-list` (new) and `neg-replay-clears-later-list` | both pass; the step is behind a plan flag, so no other configuration can take it |
| Scripted traces of `conform.sh` | 38 of 38 pass |
| `conform.sh plants recall` | all 14 plants still caught |
| Whole packages: chunkstore, node, fsclient, meta, ops, frontend/fuse, driver/uring, loop/looptest, chunkstore/storetest, cmd/rock-solid, tools/tracedata, recalldata, purgedata | all pass |

TLC ran with two workers and a limit of 7,000 s, on a machine with other work, so its times say nothing of the 600 s budget.
States: `ci-commit-drain` grew by 8% (410,314 to 441,986), `ci-drain-tail` by none; the other recall ones I did not compare.

## Open

- Not run: the epoch, voter, lease and purge plants, the deep configurations (`deep-unfound-disproved` and the recall ones read
  changed steps), and `scripts/seeds.sh`.
- resend-543's cause has no scripted trace, only the recorded seeds, the model configuration and the Go test of the rule
  that keeps the listing (`TestARecoveredEntryKeepsALaterPeeringsListing`).
- The three times added to `scripts/model-times.tsv` come from this machine; the gate's runner will give better ones.
- `tools/tracedata/main.go` had passed 1,000 lines, so `replayed` moved to `peer.go` in a commit of its own.
