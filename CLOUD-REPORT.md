# Second review of cloud/base-flushfail at dfda5f3ae

**FIX: two BLOCKING findings, in dfda5f3ae (#481) and f36dc3d6 (#450).** No order I walked lost an
acknowledged entry or kept a replica from starting. Both findings are about writes that stop.

Everything here is on `cloud/review-flushfail`; its commits never land. They add counters to
`internal/raftshard`, `internal/meta` and `internal/disklog` for the review's runs. "Run" means I ran
it, "read" that I only read it. Line numbers are of dfda5f3ae.

| Commit | | Verdict |
| --- | --- | --- |
| 9b662811 | models/checkpoint | LAND |
| be696a28 | freed by the named manifest | LAND |
| 59ee297d | #480 own numbers | LAND |
| 5aae5aa2 | #449 the tree says which pieces are dead | LAND, two rules without a test (F5) |
| f36dc3d6 | #450 the log compacts to the mark written | **FIX** (F2) |
| b04c6814 | #451 started again in place | LAND, one test too weak (F5) |
| 524b9d28 | full-disk run | LAND, it misses more than its message says (F4) |
| 1313c87c | #470 snapshot acknowledged once saved | LAND, one rule without a test (F5) |
| 8e227211 | #471 room again | LAND, two rules without a test (F5) |
| dfda5f3ae | #481 not begun again in the same call | **FIX** (F1) |

## Findings

**F1. BLOCKING, run. The loop still never returns when a metadata replica is on the disk's own loop**
(`internal/chunkstore/live.go:174`, `internal/loop/round.go:825`). `failedNow` ends with the call of the
store, but `loop.Log.drain` calls the store again, in the same pass, as long as a shard on its loop
replies. Each failed try mails the replica an ask and a failure, it replies, and so the next try begins.
The log is held until the pass ends, so the waiting write never goes out. The loop hangs with all it
serves, and memory grows until the process is killed.
What it takes: a disk with no free segment, a checkpoint due, and two chunk writes that overlap.
- `go test ./internal/loop/looptest -run TestReviewOverlappingWritesOnAFullDevice`: on a real
  `node.Device`, 20 of 32 runs never leave a pass (stopped at the 1,000th try at one LSN).
- `-run TestReviewAFailedCheckpointIsBegunOnceInAPass`: the smallest script, 4 of 24.
- The author's test calls the store once per pass and has no replica, so it cannot see it.

Suggested fix, tried: after a failure, begin again only if the waiting items wait *for a checkpoint*,
not merely for the pass to end. In `nextCheckpoint`, `s.log.Queued() == 0` becomes `!s.log.Behind()`, with
`func (l *Log) Behind() bool { return l.behind() && l.Queued() > 0 }`. Both tests pass, the walk below has 0
failures, and `TestWritesAfterARebuildThatFailedACheckpointAreAnswered` (b8a3bfe91) still passes.
Two tests of the branch then fail because the retry they set up no longer happens, not because a write
is lost: `TestAWriteBesideACheckpointThatFailsForRoomIsAnswered` and
`TestALateReplyToAFailedCheckpointLosesNothing` need another way to get there. Tying the retry to
`ctx.Now` instead does not work: it breaks the b8a3bfe91 test.

**F2. BLOCKING, run; new with f36dc3d6. A replica that is full when a checkpoint fails refuses every
Txn after the disk has room** (`internal/meta/roundshard.go:584` and `:441`). The replica asks for a
checkpoint once per commit it applies. That one fails. The next one ends but writes the older memtable,
so the log compacts only to the old mark and the replica stays full. Its commit cannot move, as it takes
no entry, so nobody asks for one more. It waits until other writes on the disk fill `max_replay_bytes`
(64 MiB), or for a restart; on an idle disk, for ever.
- `-run TestReviewAFullReplicaWhoseCheckpointFailedTakesTxnsOnceThereIsRoom`: 125 Txns refused over 125
  chunk writes, with 4,072 segments free and `max_replay_bytes` 1 MiB.
- `-run TestReviewBefore450AFullReplicaWaitedForNoSecondCheckpoint`: with `PlantMarkNewest` it takes the
  first Txn at once. So the wait came with the rule of #450, which is itself right.
- The test mails a small share by hand, to stand for a disk with many replicas.

Suggested fix, tried, the test passes: in `beginFlush`, when it writes a memtable a failed flush left
(`!froze && tree.Frozen()`) and `a.rs.Full()`, reply `ReplyFull`, as is done for a snapshot; and on
`MailFlushFailed` ask again if `a.rs.Full()`. I did not try each alone; the second alone is not enough.
`beginShards` (`chunkstore/raft.go:289`) has the same shape for hosted shards (read), which nothing but
tests adds today.

**F3. MINOR, run; older than the branch. A snapshot whose checkpoint failed is not saved on an idle disk**
(`live.go:174`). `retryAfter` waits for a durable round. The follower writes none until its snapshot is
saved. `-run TestReviewASnapshotWhoseCheckpointFailedIsSavedOnAnIdleDisk`: 3 of 3 still wait after 200 s with
room; one chunk write on that disk ends it.

**F4. MINOR, run. The full-disk run cannot meet F1, #450 or #470 as it is set up**
(`looptest/meta_full_test.go:13`). See answer 6. Suggested: raise its `max_replay_bytes`, add a run on larger
segments with overlapping writes, and take over the walk below, which finds #450, #451, #470 and #480.

**F5. MINOR, run. Rules no test holds** (answer 4): `host.go:324`, `chunkstore/raft.go:159`, `shard.go:226`,
`roundshard.go:447` (what is dead after a failure), `:588` (the ask for one more), `:175` (the text the guide quotes), `raft.go:289` (a hosted shard with nothing to freeze), `live.go:199` (`retried`), `store.go:1760` (its reset). For
`shard.go:226`, `TestAReplicaStartedAgainSendsASnapshotAsLeader` ends at any `MsgSnap`: have it check that the
snapshot carries data (tried: it then fails without the rule and passes with it).

**F6. MINOR, read. An operator is not told that checkpoints fail** (answer 7).

**F7. MINOR, read.** `docs/design/on-disk-format.md:152` says a checkpoint is never begun again "in the call in
which one failed". `stallCured` may do so once, and with F1 the promise that the pass ends is not true.

## Answers

**1. Lost or refused?** No. `TestReviewAnyOrderAroundAFailedCheckpointLosesNothing` walks random orders over
the real store, log, host and two replicas: one that takes Txns on another loop, and a follower of three
on the disk's loop. The steps are: a checkpoint asked for, room gone and back, entries, snapshots, chunk
writes, mail and replies held back, crashes. Any number of scheduler steps goes between two of them, so
crashes and failures fall anywhere. Replicas start again in place where a round fails for room. After
each crash it checks what was acknowledged and answered, the newest snapshot's key, and that both run;
with room back, that a checkpoint ends and both go on, and that no run piece leaks.

It is seeded, not exhaustive. Over 300 seeds with F1 fixed: 27,802 flush asks, 2,086 failed (1,156 with
the memtable gone from the tree), 1,413 snapshots, 148 of them behind a frozen memtable, 160 starts in
place, 3,120 crashes, 384 on a full disk, 658 after a failure. **0 failures.**

| Taken out | Seeds that fail | How |
| --- | --- | --- |
| nothing, branch as it is | 27 of 300 | all F1 |
| nothing, F1 fixed | 0 of 300 | |
| #449, the owner guesses | 2 of 300 | the log counts no piece where a tree keeps one |
| #449, a piece that lands late | 5 of 200 | pieces leak |
| #450 | 26 of 300 | 18 replicas refuse to start, 8 lost acknowledged entries |
| #451, the mark | 7 of 300 | Raft panics |
| #451, the snapshot data | 0 of 300 | not reached: replica 0 has no peer, replica 1 never leads |
| #470 | 21 of 300 | 13 refuse to start, 8 lost what they acknowledged |
| #471 | 0 of 300 | not reached; the branch's own tests do |
| #480 (F1 not fixed) | 1 more than the 27 | the node panics |
| #481 (F1 not fixed) | 40 of 300 | endless, 20 of them within one call |

With F1 fixed, #480 taken out fails 0 of 300: two checkpoints at one LSN become rare. Keep the rule.
Replay a seed: `WALK_FIRST=<n> WALK_SEEDS=1 go test ./internal/loop/looptest -run TestReviewAnyOrder`;
`WALK_SAY=1` prints the order. The two halves were seeds 0 and 10,000 on, the second with `WALK_PROMPT=1`.

**2. #480.** A number is not used twice (read, and run for the first case).
- *Failure at one LSN:* `max(base, last+1)` always grows.
- *Restart:* the counter starts again, but the mail and the replicas die with the process, and a device is
  opened once per process.
- *Wrap:* 64 bits. *Two replicas on one disk:* they share the number, and each reply names its owner. *Log
  cleaned meanwhile:* the number is only compared for equality, never used as an LSN.
- *A reply with no checkpoint pending* is dropped, as `h.cp` is 0. `ReplyDead` carries no number; it is safe
  because mail and replies keep their order.
- *Mixed versions:* the number is only in mail between loops of one process. Nothing is written or sent.
- `max(base, …)` does nothing a plain counter would not: `h.lastCP + 1` passes every test I ran.

**3. #481.** Yes to both, F1 and F2. Who tries again otherwise: the next durable round; or, with items
waiting, the next call of the store, at the latest the scrub's timer after 1 s (read; no such timer if
scrubbing is off). With nothing waiting and nothing written there is no latest time (F3).

**4. One line undone at a time**, 33 lines. First the tests of the files the branch changed; then, for
those marked *, all of `raftshard`, `looptest` and `meta` but tests over 6 s, and the checkpoint, stall and
Raft tests of `chunkstore` and `disklog`.

| Undone | Test that fails |
| --- | --- |
| #480 number is the base | `TestALateReplyToAFailedCheckpointIsNotTakenForTheNext`, `…LosesNothing` |
| #480 plain counter | none; does the same |
| #449 failed pieces kept as unnamed; dead at once; owner guesses | `TestAFailedCheckpointKeepsTheRunsAShardsTreeKeeps` |
| #449 pieces in flight cleared | `TestRemoteShardsPiecesGoOutWithTheOrdinaryPoolHeld`, `TestMetaReplicasOnADiskThatFillsRecover` |
| #449 unnamed become ordinary pieces | none; I found no order where it matters |
| #449 a removed shard's unnamed pieces are dead* | **none**; they would leak until a restart (read) |
| #449 the store frees what `RemoteDead` returns* | **none**; the walk leaks in 6 of 200 |
| #449 the replica replies what is dead* | **none**; the walk leaks in 6 of 200 |
| #449 late piece dropped; dropped only after all are added | `TestAPieceThatLandsAfterItsCheckpointFailedIsDead` |
| #449 a drained piece's ticket forgotten | none; only a list that grows |
| #450 mark, either way | `TestACheckpointAfterAFailedOneKeepsTheEntriesItDoesNotWrite`, `TestALogCompactedPast…` |
| #450 hosted mark is the newest | `TestADueCheckpointAfterAFailedOneCompactsAShardToWhatItWrites` |
| #450 hosted mark when nothing froze* | **none** |
| #450 the error text the operator's guide quotes* | **none** |
| #451 mark forgotten | `TestMetaReplicasOnADiskThatFillsRecover` |
| #451 no data past the applied index | `TestAReplicaStartedAgainSendsASnapshotAsLeader` |
| #451 no snapshot without data* | **none**; with the check of F5 added, that test fails |
| #470 only a memtable frozen since | `TestASnapshotAfterAFailedCheckpointIsAcknowledgedOnlyOnceSaved` |
| #470 asks for one more* | **none** |
| #470 `snapFrozen` reset | none; the begin before always reset it (read) |
| #471 tries on a stall | `TestAStoreWithRoomAgainTakesWrites`, the full-disk run |
| #471 `retried` reset once the items fail | `TestMetaReplicasOnADiskThatFillsRecover` |
| #471 `retried` honoured* | **none** |
| #471 `retried` reset once one ends* | **none**; one batch refused that need not be (read) |
| #471 only with a segment free | none; one try more |
| #481 `failedNow` honoured; reset | `TestAWriteBesideACheckpointThatFailsForRoomIsAnswered`; eight tests |
| freed by the newest manifest | `TestNoSegmentIsCleanableByAManifestNoHeaderNames` and others |

**5. The model** says what the code does for `whole`, `Idle`, `Landed`, `TakeLate`, `Freed`, `OwnNumbers` and
`FreedByNamed` (read against `roundshard.go`, `host_checkpoint.go`, `tree.go`, `cleaning.go`). I ran the four
negatives and read their traces: each breaks the property it names for the reason in its comment. The
shortest trace of `neg-late-reply` is a snapshot acknowledged by the late word. With snapshots
constrained away it still breaks, by the compaction and step checkpoint that 5aae5aa2 describes.
*Left out, and it matters:* a replica that starts again in place while a checkpoint runs (#451): Raft goes
back to the log's base while the state stays, and the code panics if the log compacted meanwhile. It is
also a safety model only: who asks for the next checkpoint, which is F1 to F3, is in no spec.

**6. The full-disk run** over 40 seeds (`-run TestReviewWhatTheFullDiskRunReaches`): the disk was full 2,067
times; 986 of 5,775 checkpoints failed; 1,107 replies came late, only **2** of them while another
checkpoint ran; 114 snapshots were sent and 20 seen taken, **none** on a full disk and none behind a frozen
memtable; 3,167 Txns were answered applied after a run's first failure, 2,172 dropped.
So yes, it can be green for the wrong reason:
- `max_replay_bytes` is 8 blocks, so a due checkpoint repairs the damage before a crash shows it. #450
  needs a *step* checkpoint last.
- Room is only taken away outside `tick`, where the Raft timers that bring snapshots run.
- Segments of 4 blocks never have room for a second write, so F1 cannot happen.

The smallest change that finds #450 is `max_replay_bytes` 256 KiB in place of 32: 1 of 40 seeds, against 0.
I found no small change for #470, also not with the learner cut off and the crash aimed (0 of 40).
The walk finds both in 7 to 9 % of seeds.

**7. The operator** (read). `explain disk` shows free segments and the reserve, "items wait for room", and
"last failed writes for want of a free segment at …", but the last only once a write failed. A failed
checkpoint leaves no count, no time and no log line: `store.go:1763` drops its error. Nor is a replica
that started again in place shown. `docs/operator` is true in what it says about a stopped replica. It has
nothing on a disk whose log has no free segment. With F1 the disk just goes silent. Suggested: count
failed checkpoints and when the last was in the disk's facts, show them in `explain disk`, and add a
paragraph on what frees room.

**8. Files.** All are under the limit or on the shrinking allowlist. By topic (MINOR): `live.go`, on what counts
as live, now also decides when a checkpoint begins (`nextCheckpoint`, `stallCured`, `floorDue`). With
`beginCheckpoint`, `nextPiece` and `endCheckpoint` of `store.go` that is a file of its own.
`isManifestKind` and `isCheckpointKind` went to `pieces.go`, where they fit. `meta_room_test.go` holds the
follower's helpers that `meta_snapshot_test.go` uses; a helper file would be clearer.

## Not checked

- Lint, whole packages, `scripts/seeds.sh` and `ci.cfg`'s verdict: the other session's. My own run of six
  packages lost `chunkstore` (killed for memory) and `node` (10-minute timeout), so I have no verdict on those.
- The orders exhaustively; more than two replicas; merges beyond those the walk's small trees make;
  removing a replica while pieces of a failed checkpoint are unnamed.
- Real disks: "full" is `SetNoRoom`, as in the branch's tests.
- Seen, not chased: with `max_replay_bytes` 32 KiB, two replicas that each keep an uncommitted 8 KiB entry
  rewrite it at every checkpoint, which makes the next one due. The disk filled that way with replicas
  that never got to elect a leader. It needs settings no operator has, and I saw no part of this branch in it.
