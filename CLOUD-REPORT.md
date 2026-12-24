# Last checks of the full-disk branch, on 3e36e12a

**Verdict: LAND.** Nothing blocking. The new rule for the next checkpoint holds: I found no order on one log in which it is never
begun again though it could end, or begun over and over without the disk in between. One fresh seed of a new test failed, for a
bug that c0d61f53 has too. This file, PROGRESS.md and the "review:" commits are not meant to land.

## Checks

On 4 CPUs and 15 GB, mostly with other runs beside them, so the times are high.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE=c0d61f53e (govulncheck skipped, no network) | PASSED | 782 s |
| `internal/disklog`, whole | PASSED | 841 s |
| `internal/raftshard`, whole | PASSED | 48 s |
| `internal/meta`, whole | PASSED | 216 s |
| `internal/loop/looptest`, whole | PASSED | 75 s |
| `internal/lsm`, whole | PASSED | 1,679 s |
| `internal/chunkstore`, whole, 10.4 GB | PASSED | 2,161 s |
| `internal/node`, whole, 8.1 GB | PASSED, second run (1) | 520 s |
| `internal/ops`, whole | PASSED | 8 s |
| `internal/fsclient`, whole | PASSED | 1,807 s |
| `cmd/rock-solid`, whole | PASSED | 321 s |
| other importers: `chunkstore/storetest`, `csi`, `driver/...`, `frontend/fuse`, `loop`, `loop/nettest`, `sim/metamorphic`, `tools/{fuselayers,maelstrom,recalldata}` | PASSED | 149 s |
| `scripts/fault-cost.sh` | PASSED | 297 s |
| `scripts/models.sh ci checkpoint` | PASSED, second run (2) | 198 s |
| `models/checkpoint/deep.cfg`, 4 workers | **NOT FINISHED** in 90 minutes, no violation so far (3) | 5,403 s |
| Conformance, the scripted traces | PASSED | 836 s |
| Conformance, seeds 0 to 9 | PASSED | 891 s |
| 1,000 seeds from 940000: `TestAnyOrderAroundAFailedCheckpointLosesNothing` | PASSED | 273 s |
| the same: `TestMetaReplicasOnADiskThatFillsRecover` | **FAILED**, seed 940258; the other 999 pass | 158 s and a rerun |
| the same: `TestMetaReplicasOnADeviceCheckpointCompactAndRecover` | PASSED | 483 s |
| the same: `TestShardsOnTheRoundDriverCheckpointCompactAndRecover` (its helper changed) | PASSED | 998 s |
| the same: `TestShardsOnTheRoundDriverRetainAtMostTheirShare` (its helper changed) | PASSED | 142 s |

1. The kernel killed the first run for memory, as I had started a part of `chunkstore` beside it. The second ran with no other
   Go suite beside it, only light conformance traces.
2. The first run hit the 600 s limit on `ci.cfg`, with 2 workers on a busy machine. With 4 workers and nothing beside it, all passes.
3. It reached depth 32, with 450.4 million states generated, 77.2 million distinct and 9.3 million still in the queue. The queue
   stopped growing at depth 31. `ci.cfg`'s queue peaked with a little over half of its states found, so I guess 120 to 140 million here and
   about 2.5 hours on this machine. That would fit a GitHub runner's 19,800 s if one is about as fast, and may miss the 8,100 s
   of an M4 Pro. Give it one full run before you decide whether it is a heavy one.

## Findings

None is BLOCKING. F1 and F2 are in the branch's area; F3 and F4 are older bugs that its new test led to. I ran all four tests.

**F1, MINOR, older than the branch. A store whose index was rebuilt waits for a durable round on a log where nothing failed.**
`resume`, `internal/chunkstore/store.go:550`. A run check fails in a checkpoint, the store rebuilds its index, and closing the old log fails
that checkpoint. `retryAfter` stays set for the new log. On an idle disk the owed checkpoint is then never begun: none in 100 s,
with 4,094 segments free. Until one ends, `rebuilt` stays set, so a second failed check **stops the disk** and
does not rebuild. Test: `TestAStoreRebuiltOnAnIdleDiskTakesTheCheckpointItOwes` fails here and at the base.
Fix, tried: `resume` also sets `retryAfter` to false. The test then passes, with the other checkpoint and rebuild tests I ran.

**F2, MINOR, new. `explain disk` counts a checkpoint cut by a rebuild as failed.** `internal/chunkstore/store.go:1768`. The operator's
guide takes that count for a full disk. Test: `TestACheckpointCutByARebuildIsNotCountedAsFailed` fails.
Fix, tried, the test then passes: count it only if its error is not `disklog.ErrClosed`.

**F3, MINOR for this branch, older. Replicas without a leader can write a disk full by themselves.** This is seed 940258.
`Rounds.Rewrite`, `internal/raftshard/rounds.go`, and `hosted.rewrite`, `host.go:1063`. After a checkpoint, a replica
whose oldest round holds an entry past its commit writes its whole log again. If two replicas' logs each take about
`max_replay_bytes`, one's rewrite makes the next checkpoint due, after which the other writes, and so on without end. The branch
does not touch this code. Test: `TestFollowersWithUncommittedTailsLetTheDiskRest` fails here and at the base with
the same numbers: 6,808 checkpoints with nothing asked of the disk.
- *How likely:* the test uses a 32 KiB window. With the default 64 MiB, the replicas on a disk must hold about 128 MiB of
  uncommitted entries together, near all they may keep. Small disks have smaller windows.
- *At the gate:* `main` lacks this test, so `seeds-fresh.sh` would blame the branch if a fresh seed hits it. I saw 1 in 1,000.
- *Fix, not tried:* leave the bytes of such a rewrite out of what makes a checkpoint due, as a checkpoint's own are.

**F4, MINOR for this branch, older. A replica that holds no blob in the log still holds the replay floor.** `Rounds.ReplayLSN`,
`internal/raftshard/rounds.go`, says nothing when no blob is left, so the store keeps the LSN it was last told. The
replica is a new one whose boot rounds died with a checkpoint, and whose group never had a leader. Test:
`TestAReplicaWithoutBlobsHoldsNoReplayFloor` fails here and at the base: the floor stays at LSN 2, and the disk refuses the
24,975th overwrite of a single block. It ends once the group elects a leader.
Fix, not tried: with no blob left and no round in flight, tell the durable LSN.

**Only read, MINOR.** `beginCheckpoint` clears `failed` before the log takes the checkpoint (`checkpoint.go:29`). If
`log.BeginCheckpoint` refuses it (line 53), the store forgets that it owes one and says nothing. I found no way to get there.

## The rule, looked at afresh

**Orders I tried.**
- *A disk full of live data for long:* a really full disk, reserve of one segment, no fault planted. 3 checkpoints failed over 3,000 refused
  writes, never two begun at one durable LSN (`TestADiskFullOfLiveDataBeginsNoCheckpointWithoutADurableRound`, passes).
  With the reserve the formula gives, none failed.
- *A retry that eats the last free segments:* with a reserve far too small, a disk ends with none free. Waiting for more free
  segments before a retry ends the same way, so the rule is not the cause.
- *An I/O error on one segment:* a failed write or flush stops the log and the store, so nothing is retried (read).
- *A check that fails:* a store with Raft shards stops; one without rebuilds, which is F1.
- *A shard removed or added meanwhile:* the full-disk runs do both, over the 1,000 seeds.

**The question the report left open.** Only two causes are not for room. One is a manifest too large, which takes tens of GB of
manifest (read). The other is the rebuild. So the wait costs what F1 says: no write is refused and nothing is lost, but until the next
write a second failed check stops the disk, and a restart replays up to the window. It lasts as long as the disk
is idle. With F1's fix it is gone.

**Each condition undone, one at a time.** "Branch" is the branch's own tests that touch checkpoints, room and failures.

| Undone | Noticed by |
| --- | --- |
| no wait after a failure | branch: passes that never end, in `chunkstore` and `looptest` |
| for room, no free segment needed | branch: the same |
| for room, a free segment is not enough | branch: 3 tests, one of them `TestASnapshotWhoseCheckpointFailedIsSavedOnAnIdleDisk` |
| `CheckpointRetry` always false | branch: 10 tests, the walk too |
| a durable round does not end the wait | branch: 5 tests, the walk too |
| the store does not owe the next one | branch: 2 tests |
| `failed` never cleared | branch: 3 tests |
| the cause (`cpNoSpace`) outlives the next begin | branch: 2 tests |
| `stallCured` begins no due checkpoint | branch: `TestAStoreWithRoomAgainTakesWrites` |
| `stallCured` begins one that is not due | older `chunkstore` tests, 7 of them |
| a failed round keeps the replica's ask as made | branch: 1 test |
| `stallCured` needs no free segment | **nothing in the branch**; my full-disk test does |
| not for room: the whole second rule | **nothing in the branch**; my `TestAStoreRebuiltBehindItsManifestTakesWrites` does: a write is never answered |
| not for room: its three parts, each alone | nothing. Each only makes a try come sooner |

The second rule is needed today, for a store rebuilt far behind its manifest. With F1's fix, that test passes without the rule too,
so it could go.
