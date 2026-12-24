NOT READY: lint and the recall conformance check, both in the gate, fail on the branch and pass on its base; no seed and no test failed

Checked: 7a5fff4e on its base faf6c4bc, which was main's tip. Three trial commits on this branch fix both, but one fresh trace still fails (failure 4).
Drop this file and the interim reports; cherry-pick the three commits below, or fold them into the branch's own.

| Trial commit | Fixes |
| --- | --- |
| docs/checklist: the failed direct write's item is on the truncate page | failure 1 |
| fsclient, recalldata: a trace names the undoing of a failed direct write, and the recall check ends there | failure 2 |
| fsclient, recalldata: a write in a trace names its first byte, and the recall check has it in each region it covers | failure 3 |

The last two add to trace records and to `tools/recalldata`; nothing the daemon does changes.

## Failures

1. **`scripts/lint.sh`: `docs/checklist/phase-6-testing.md` is 62,106 bytes, over the limit of 61,440.** The base has 59,152 and passes; commit 3 takes
   it over. Replay: `scripts/sizes.sh`. The fix moves the item "A failed direct write leaves what other nodes wrote" unchanged to `phase-6-truncate.md`.
   Lint stops at this, so it had checked nothing after it. With the fix it passes.
2. **Conformance, recall-mixed: "no step" at a commit that leaves the size as it is.** The gate's window has it: recall-mixed-0-2, -1 and -11-3 of the
   first 15 traces checked (I stopped there). Of the fresh window, 11 of 120 traces: seeds 640108610 (two), 612, 613, 618, 619, 620, 625 (two), 628, 630.
   Replay: `RUN='TestConformRecallMixed$' FIRST=0 COUNT=2 scripts/conform.sh`. On the base all 120 traces of the fresh window pass.
   Cause: the kernel's truncate after a failed direct append lowers `n.written` (`undone` in `undo.go`, commit 2, as commit 3 left it), and no trace
   record says so. To the model the node still holds the undone writes, so its next commit, to the true size, is no step. In 612 all eight parts of a
   call are acknowledged, the call is undone to 352, and the fsync commits 352 over 352. The daemon is right and the trace lacks a line. The fix records
   `FileUndone` and ends the lines there, so such a trace checks less of its run.
3. **Conformance, recall-mixed-34: `ExtensionNeverExposes` broken.** In the gate's window, seen once failure 2 was fixed; the base passes seed 34.
   Replay with the first two trial commits: `RUN='TestConformRecallMixed$' FIRST=34 COUNT=1 scripts/conform.sh`. Cause: `recalldata` had a write only in
   the one region it ends in. A node is fenced with the parts of a direct append stored and not committed; the next holder writes 288 to 432 over them in
   one WRITE and commits, and the model still sees the lost parts at 320 to 416. The fix has the records carry a write's start.
4. **Conformance, recall-mixed-640108602-2: the same invariant, not fixed.** Replay: `RUN='TestConformRecallMixed$' FIRST=640108602 COUNT=1 scripts/conform.sh`.
   The base passes that seed, but its run is another one there, as half the appends are now direct. This file has no failed direct call: a restart loses
   a write up to 46,192, a settle for a write up to 51,944 finds its bytes up to 46,189 (record 50), and a later commit moves the size over them.
   `recalldata` drops settles, so the model does not learn that the bytes were zeroed. That reads as the check's own gap and not lost data, as the run's
   own checks pass, but I did not see it on the base: seven traces of a like shape from sixteen write-back seeds pass there. It is outside the gate's
   window, and may show in the nightly or exploring runs.
5. **Conformance, purge, on the base too, so not the branch's:** 640108625 gives no verdict in 400 s and 640108627 has no step for line 103, on both.
   640108618 fails on the base and passes here. Replay: `RUN='TestConformPurgeTruncate$' FIRST=640108627 COUNT=1 scripts/conform.sh`.

## Checks

First seeds drawn: `internal/fsclient` 779220853, `internal/node` 661429952, conformance 640108601. Times are beside other runs on 4 CPUs.

| Check of the branch as it is | Result | Time |
| --- | --- | --- |
| Fresh seeds, table below | 7,007 of 8,500 run, none failed | 2 h 55 min |
| Conformance of the recall and purge traces, 30 fresh seeds | 316 of 330; failures 2, 4 and 5 | 61 min |
| `go test -count=1 -timeout 60m`: `internal/node` | pass | 744 s |
| `internal/fsclient` | pass | 1,574 s |
| `cmd/rock-solid` | pass | 318 s |
| `internal/frontend/fuse`, `internal/sim/seeds` | pass | 2 s, 38 s |
| `CI=true scripts/fuse-review.sh kernel` | pass | 484 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE=faf6c4bc` | **fails**, failure 1 | 15 s |
| `scripts/pathcost.sh --check purge recall` | pass | 21 s |
| `scripts/fault-cost.sh` | pass | 191 s |
| `models/purge`, all 36 negatives | each fails by its own property | 829 s |
| `models/purge`, `ci-write` | pass | 1,069 s |

| Check with the trial commits | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE=faf6c4bc` | pass | 971 s |
| Recall conformance, seeds 0 to 39 (the gate's) and the scripted trace | 318 of 318 | 49 min |
| `recall-mixed`, the 30 fresh seeds | 119 of 120; failure 4 | 33 min |
| `scripts/conform.sh plants recall` | every plant caught | about 1 min |
| Purge conformance, truncate run on seeds 0 to 11 and the scripted traces | 17 of 17 | about 1 min |

No configuration of `models/purge` is added or changed: commit 3 changes `purge.tla` alone, which every one reads. It is the same file as on
cloud/dsyncone-4, whose report has all 28 `ci` configurations passing, so I ran one of those and stopped.

## Fresh seeds

Full: the undoing, mixed clients, sized and truncate runs, `TestEveryCallResent...`, `TestTheLockRun...`, `TestTheHandOnRun...` and `TestLockersRetrying...`
(300 each); the swarm, purgers, `TestTheFirstOpen...`, `TestACleanStop...`, `TestARestartedProcess...`, both `TestNodesRun...`, `TestNodesKeep...`,
`TestAuditorQuietOnPassingSeeds`, `TestStatusTells...`, `TestADiskLost...`, `TestMaintainedNode...` and `TestARollingUpgrade...` (100 each).

Cut short by the three hours, each on scattered parts of its range:

| Test | Seeds run |
| --- | --- |
| `internal/fsclient`: the truncate run recreating files, with xattrs and links | 225 of 300 each |
| the truncate run closing silently, the lapse run, the adoption run writing back, copying | 218 of 300 each |
| the adoption run | 210 of 300 |
| `...AcrossCrashes`, `...MakesEachNameOnce`, `...MovingDirectoriesAcrossEachOther` | 200 of 300 each |
| the histories copying, writing back, closing silently; the adoption run closing silently | 190 of 300 each |
| `internal/node`: `TestAuditorQuietOnAHaltedReplica` | 75 of 100 |
| `TestAStoppedClientProcess...`, `TestMountsWriteBack...` | 72 and 70 of 100 |
| `TestAResumedProcess...`, `TestAStoppedStorageProcess...`, `TestADriveThatKeepsFlickering...` | 66 of 100 each |

## Not checked

- The whole packages, the kernel tests and the seeds with the trial commits; lint, the converters' tests and conformance alone ran on them.
- The other conformance plants; another kernel; arm64. (govulncheck did run here, and found nothing.)
- Main has moved since, to b271999d. The branch and the trial commits merge onto it without a conflict, and nothing ran on that merge.
- One stale line: the checklist item "The mixed clients run under adoption and write-back" waits for "A resent append under the lock lands once (next
  item)", which commit 1 renames and ticks.
