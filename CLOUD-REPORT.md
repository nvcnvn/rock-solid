# Fixes for the second review of the full-disk branch

All seven findings are fixed, on `cloud/flushfail-2`: twelve commits above 5b5a3237, one for each issue plus
the model, the runs and the operator's facts. This file is the last commit and is not meant to land.

## Who asks for the next checkpoint after one failed

One rule answers F1 to F3, and it is in the store. The replicas ask for nothing again, so two asks of theirs are gone.

- **Who:** the store owes the next one from the moment one fails until a due one begins in its place
  (`failed`, `chunkstore/checkpoint.go`).
- **When:** once a round is durable, or a segment is free after a failure for room, or, after another
  failure, at once if items are held behind it and no round is in flight (`disklog.Log.CheckpointRetry`).
- **For whom:** that one writes only the memtables the failed one froze, so it takes no ask. An ask made since
  stands for the one after it.

**Why a pass ends in every order.** For room, a checkpoint fails only when no segment is free. In that pass
nothing becomes durable, as a write to the disk ends in a pass of its own, so no second one begins. With a
segment free, a checkpoint has a place to write and waits for the disk, so it cannot fail in that pass. What a
failed one wrote lies past the replay floor, so it is not freed before one ends, and retries cannot feed
themselves. Items held behind the failed one are refused in the same call.

One state was in no finding. A full follower that starts again in place forgets the mark of the checkpoint it
asked for, and asked once per commit, so it stayed full for good. A failed round now has it ask again (#451).

## Findings

| | Fixed how | Test |
| --- | --- | --- |
| F1 (#481) | `CheckpointRetry`, in place of "items wait"; `failedNow` is gone. Your `Behind()` is one half of it | `TestAFailingCheckpointIsBegunOnceInAPass`, `TestAWriteBesideACheckpointThatFailsForRoomIsAnswered` |
| F2 (#450) | the store owes the next. Of your two parts, each tried alone: the first is enough, the second is not (125 Txns refused, as before). Neither is needed now | `TestAFullReplicaWhoseCheckpointFailedTakesTxnsOnceThereIsRoom` |
| F2, `beginShards` | covered by the same rule, by reading: it is the store's, whoever hosts the shard. No test of its own | |
| F3 (#470) | the same rule, and a free segment is enough to begin | `TestASnapshotWhoseCheckpointFailedIsSavedOnAnIdleDisk` |
| F4 | the walk is ours, 40 seeds in the gate and 300 in `seeds.sh`. `max_replay_bytes` is 256 KiB **on odd seeds only**, see below | `TestAnyOrderAroundAFailedCheckpointLosesNothing` |
| F5 | the table below | |
| F6 | `log_fill.failed_checkpoints` and its age, a `checkpt` line in `explain disk`, a section in the guide | `TestADiskReportsItsFailedCheckpoints`, `TestExplainDiskSaysWhatFilledAStoppedLog` |
| F7 | the sentence is rewritten with the rule above | |
| Lint, SA4006 | `rep` is declared where it is used | |
| Question 5 | the step is in the model: `InPlace`, `KeepsUnapplied`, `neg-mark-kept` | `TestAReplicaStartedAgainThatKeepsItsMarkPanics` |

**Where I did not follow the review.** 256 KiB on every seed loses #471: with its fix and the store's rule taken out,
0 of 40 seeds fail with the wide window, 24 with the small one, 11 with the two mixed.

**F5, one rule undone at a time:**

| Undone | Fails |
| --- | --- |
| a removed shard's unnamed pieces | `TestARemovedShardsPiecesOfAFailedCheckpointDie` |
| the store frees what `RemoteDead` returns; the replica replies what is dead | `TestThePiecesOfARunLeftUnfinishedGiveTheirRoomBack`, and the walk |
| no snapshot without data | `TestAReplicaStartedAgainSendsASnapshotAsLeader`, now checking the data |
| the words the guide quotes | `TestAReplicaWhoseLogDoesNotReadBackSaysSoInTheGuidesWords` |
| a hosted mark when nothing froze | `TestADueCheckpointWithNothingToFreezeCompactsAShardToItsMark` |
| the ask for one more; `retried`; its two resets | the code is gone |

**What the walk finds**, of 160 seeds with one rule undone: #449's dead pieces 8, #450 3, #480 2, #451 1, #470 1.
That is less than in your version. The store now begins the next checkpoint by itself, so the bad state lasts
only until that one ends. I added two orders that aim there. Each rule has a scripted test as well.

## Checks

On 4 CPUs, often with other runs beside them, so the times are high.

| Check | Result | Time |
| --- | --- | --- |
| `internal/chunkstore`, whole | pass | 2307 s |
| `internal/disklog`, whole | pass | 745 s |
| `internal/raftshard`, whole | pass | 85 s |
| `internal/meta`, whole | pass | 181 s |
| `internal/loop/looptest`, whole | pass | 139 s |
| `internal/lsm`, whole | pass | 946 s |
| `internal/node`, whole | pass | 861 s |
| `internal/ops`, whole | pass | 3 s |
| `internal/fsclient`, whole | pass | 1325 s |
| `cmd/rock-solid`, whole | pass | 335 s |
| `scripts/lint.sh` with MODEL_GATE_BASE=5b5a3237, on the tip | pass; govulncheck skipped, no network | 565 s |
| `scripts/fault-cost.sh` | pass, no baseline moved | 123 s |
| `scripts/models.sh ci checkpoint` | pass, 5 negatives fail as they should | 246 s |
| 300 seeds of the walk | pass | 81 and 83 s, in two halves |
| 300 seeds of `TestMetaReplicasOnADiskThatFillsRecover` | pass | 110 s |
| 300 seeds of `TestMetaReplicasOnADeviceCheckpointCompactAndRecover` | pass | 153 and 105 s, in two halves |
| the review's tests | pass, but F3's as written (below); its walk over 200 seeds | |
| each commit from #451 to the walk: `go vet ./...` and the tests of this series | pass | |

The packages ran at a fold whose program code is the tip's; only two test files and two tables of times changed
after it. `looptest`, lint and the seeds ran again on the tip.

## Left open

- **The model's `deep.cfg` has not run** with the new step. `ci.cfg` grew from 0.5 to 4.1 million states, and from 27 s to
  239 s. `deep` may now be past its budget and would then be a `heavy` one.
- **Your F3 test fails as written**, 2 of 3. It gives room back in a mail hook, outside any call of the store. On a real
  disk room comes back only in such a call, a cleaner's pass or a TRIM's end. With one call added it passes.
- After a failure that is not for room, on an idle disk with nothing held, the store still waits for the next
  durable round.
- `live.go` still holds `floorDue` and `stallCured`. I moved only what begins and ends a checkpoint.

## Range-diff against 356483c66

```
 1:  5813ef96 !  1:  0a75a701 models: what a metadata replica may claim of a checkpoint
 2:  15bce55e !  2:  13e9bf82 disklog: a test that the log frees by the manifest a header names
 3:  8c56c7b7 =  3:  687dd947 raftshard: a late reply to a failed checkpoint is not taken for the next one
 4:  7b65fe76 !  4:  c98584c6 raftshard, meta, disklog: a failed checkpoint frees no block a metadata replica still uses
 5:  6cde26c0 !  5:  47e32610 meta, chunkstore: a log compacts only to what the checkpoint after a failed one wrote
 6:  0e1f5c83 !  6:  16dbe5a2 meta, raftshard: a replica started again in place keeps the entries Raft applies again
 7:  5c147c8c !  7:  9521fe46 looptest: metadata replicas run on a disk that fills now and then
 8:  e998a76d !  8:  25ecf4c1 meta: a snapshot is acknowledged only once the checkpoint that wrote it is durable
 9:  0d560217 !  9:  6ad8ba78 chunkstore: a store that has room again after a failed checkpoint takes writes
10:  356483c6 <  -:  -------- chunkstore: a checkpoint that failed is not begun again in the same call
 -:  -------- > 10:  d9e11d4f chunkstore: a checkpoint that failed is not begun again in the same pass
 -:  -------- > 11:  d1e8a3a2 looptest: a walk of the orders around a failed checkpoint
 -:  -------- > 12:  1672479d chunkstore, node, ops: explain disk counts the checkpoints that failed
```
