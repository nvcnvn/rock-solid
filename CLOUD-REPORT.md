DO NOT LAND: after the change a disk can open once and be refused at its next start, where the base opened it at every start. One line seems to repair it (below); with that line I would land both commits.

Review of 4ec3b6f49 (disk log) and 90fb358ae (chunkstore tests) on cloud/base-batch1225t, for #337. Nothing is fixed here; the branch adds tests only.
No note in the mailbox.

## Findings

### 1. BLOCKING: a disk whose loss only a mark proves is refused at the next start (run)

internal/disklog/recovery_tail.go:359, the loop at the head of `endReplay`, reached through the new drop at recovery_held.go:32.

The last acknowledged record's header fails its read, or rots past its first 512 bytes. The record behind it has data that does not check. The first
start reports the loss, drops the record behind it and leaves that record's header, marked in doubt, as the only proof of the loss. If the disk is
restarted before the log writes a round, or that start is cut once the mark is flushed, the next start passes a loss at the log's end only if the
header's first sector rotted (`rotted`), not on a mark's word. It ends with "log corrupt at LSN 3" or "a block outside any record ... failed its read".
Nothing is written then, so every later start says the same: the node reports the disk failed and never formats it (disk-recovery.md, read).

The base kept the record behind the loss, whose header went on proving it, and opened each time.

| Test (`go test ./internal/disklog -run ...`) | Shape | Under review | Base |
| --- | --- | --- | --- |
| `TestALossOnlyAMarkProvesOpensAgainBeforeTheNextRound` | the torn round of #337 | refused, 4 of 4 cases | opens, but fails this test by keeping the torn round |
| `TestARottedLastWriteBehindALostRecordOpensAtEveryStart` | no torn write: one unreadable header, one rotted block of the acknowledged write behind it | refused at start 2 | passes |

In the walk below the change alters 286 of 7,526 disks with two rounds in flight by dropping a torn round the base kept. 144 of them are refused at the next start.
They are the disks with an unreadable header or one rotted past its first sector. A header rotted in its first sector opens at every start.

A round written before the restart ends the danger, so the window is short: from the flush of the mark to the first durable round.

Candidate, tried in a scratch worktree and not pushed: `(r.rotted(g) || r.markDurable >= g) && r.fillHoles(g, g+1)` in that loop. Both tests pass, and
all the refusals the walk found go away, with no other outcome changed. internal/disklog whole passes with it (312 s)
but for the test of finding 2; that of finding 3, written after, was run alone and fails too. Both fail on the base.

docs/design/disk-recovery.md, "A lost record", says of such a mark "so every later start reports the record lost again". That is not true until the
line above is in. The sentence is older than this change, but the change is what makes the case reachable in the walk.

### 2. FOLLOW-UP, on the base too: one rotted header and one power cut refuse the disk (run)

`TestATornRaftRoundBehindALostRecordLeavesTheDiskOpen`, commit_depth 2: LSN 3 rots, LSN 4 is a Raft round whose header landed and not its data, LSN 5
landed whole. The start fails with "log corrupt at LSN 4". `take` (recovery_tail.go:35) asks only whether the first missing LSN is vouched for, then
passes LSN 4, never acknowledged, as lost too; `endReplay` finds no proof of LSN 4 and refuses. A round whose header is half landed does the same.
168 of the 7,526 disks, the same on both trees.

### 3. FOLLOW-UP, on the base too: an acknowledged write behind a rotted Raft round is gone without a word (run)

`TestAnAcknowledgedWriteBehindARottedRaftRoundStaysInDoubtOverACut`, commit_depth 2: LSN 4, a Raft round, and LSN 5, a chunk write, go out together and
are both acknowledged. A block of LSN 4's data rots. The first start drops both: it erases LSN 4's header and marks LSN 5's in doubt, in one unordered batch
(`endReplay`). The power goes with the erasure landed and the mark not. The next start finds nothing at LSN 4 and drops LSN 5 with no doubt, so the member does not
report the write to peering. It takes one rotted sector and two power cuts. The candidate line does not change it.

### 4. FOLLOW-UP, on the base too: an acknowledged write with a rotted block is kept by one start and in doubt at the next (run)

Such as at commit_depth 2: LSN 3's data rots, LSN 4's header never landed, LSN 5's did. The first start keeps LSN 3, on LSN 5's word, and erases LSN 5's header;
the second has nothing to vouch for LSN 3 and puts it in doubt. It costs a refill, not the write. Replay:
`WALK_OUT=/dev/stdout WALK_ROUNDS=2 WALK_CUTS=0 WALK_CASE='depth2/dd/hh/land[1 7]/rot3-data' go test ./internal/disklog -run TestReviewWalk -v`

### 5. NIT: more rounds go in doubt that were never acknowledged (run)

A torn round behind a lost record and a round whose header never landed was dropped without a doubt, and is now dropped with one (80 of 7,526 disks). It costs
a refill of a version nobody was told of. Replay as above with `WALK_CASE='depth4/sd/hh/land[1 6]/rot3-lsn'`.

### 6. NIT: the stand-in hears of a format even while the node that formatted is down (read)

internal/chunkstore/replica_primaries_test.go:539. A real heartbeat needs the node up and not cut off. See question 6 of the brief.

## The brief's questions

1. **An acknowledged write dropped or put in doubt that the base kept.** Yes, one kind, and by design: an acknowledged last record with a rotted block, behind
   a lost one, is now in doubt, as it already is behind a sound record. Finding 1 can then refuse the whole disk. No acknowledged write goes without a word that the base
   kept: the walk's count of such writes is equal on both trees (all are a last header rotted past its first sector with nothing behind to vouch for it,
   which reads as torn). Covered: two lost LSNs in a row, lanes apart, slot rounds, marks, the last header as the only proof.
2. **A torn round that still passes as whole.** None: 0 in every run, at commit_depth 1, 2 and 4, against 286 disks on the base with two in flight. A torn blob
   is never replayed, but see finding 2. A proof whose own data is torn proves the loss before it and is dropped.
3. **`take`.** No missing LSN passes as lost without a hole placed for it, as before: the old `!torn` was always true there, as only the next LSN in number could be torn (read).
   No first start refuses a disk the base opened. Later starts do: finding 1.
4. **Doubt over three starts.** It never doubles. It can vanish when the first start is cut (finding 3), on the base as well; the change adds no such shape in the walk. A start that is
   refused reports none (finding 1).
5. **The walk.** Below.
6. **The control plane.** I found no hang it hides (read). The new table comes 1 s after the format, from the heartbeat the real one gets, and its test passes on both. Two
   formats within the second share one table, at the later time, and it counts both disks. Finding 6 is the one difference I saw.

The changed sentence of disk-recovery.md, "That its own header proves the record before it lost says nothing of its own data", is true and fits where it stands. The
commit changes one paragraph, not two. The sentence that does not hold is the older one named in finding 1.

## The walk

`TestReviewWalk` (torn_walk_review_test.go, skipped unless `WALK_OUT` is set): three acknowledged rounds, then one to three in flight, each a chunk write, a slot
write, a Raft blob or a write whose header spans two sectors, in three lane layouts, at commit_depth 1, 2 and 4. Every subset of header (by sector for the wide one) and data
lands. LSN 1, 2, 3 or 2 and 3 has its header rotted in the first sector, in its LSN, past the first sector or unreadable, or its data rotted. Then three starts, with
a write before the third; and the first start, or the first two, cut before each write and flush with every subset of what it had written landing.
The data of a slot, or of a wide write, lands whole or not at all.

It was sampled, not run in full, for time. "Compared" counts disks, or disks at one cut, that both trees reached.

| Run | Share of the disks | Compared | Torn round kept, base / under review | Refused at a later start, base / under review |
| --- | --- | --- | --- | --- |
| two in flight, no cut | 1 in 5 | 7,526 | 286 / 0 | 0 / 144 |
| one in flight, one cut | 1 in 2 | 5,301 | 144 / 0 | 0 / 72 |
| two in flight, one cut | 1 in 53 | 2,402 | 64 / 0 | 0 / 34 |
| three in flight, no cut | 1 in 101 | 531 | 22 / 0 | 0 / 11 |
| one in flight, one cut, no header of a segment the round opened | 1 in 2 | 5,241 | 96 / 0 | 0 / 48 |
| two in flight, no cut, no header of such a segment | 1 in 31 | 1,224 | 52 / 0 | 0 / 31 |

Two cuts in a row, one in flight, 1 in 11: 2,166 outcomes, under review against the candidate, which differ only in the 64 refusals.

## Checks

| Check | Result |
| --- | --- |
| internal/disklog whole, at the tip under review | passes, 301 s |
| internal/chunkstore whole | passes, 2,010 s |
| 2,000 seeds from 2230568214 of each of the 9 seeded tests of internal/disklog that crash, fail or rot | no failure |
| TestRotAmongFaultsIsRepairedOrTrulyLost, 500 seeds from 2877583186 | no failure |
| TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost, 100 seeds from 2877583186 | no failure |
| scripts/lint.sh on this branch | every check passed |

The 9: RandomCrashesKeepAcknowledgedRecords, OracleCatchesReplayPastATornRound, QuarantinedSegmentsAreNeverReused, RandomCrashesOverChunkSlotsOpen,
DamagedSegmentHeadersNeverLoseARoundUnseen, RotAndPowerCutsAreToldApart, AFailedWriteOrFlushIsFinalForTheOpenLog, TheFirstFlushFailedOnEverySeedKeepsTheFailureRule,
ABitFlipInARecordFailsItsChecksum. None of them finds finding 1.

## Not checked

- The cases the walk's sampling left out, and slot data landing in part.
- A checkpoint between the loss and the restart, and a mark in a segment the cleaner wants.
- That a node with finding 1 reports the disk failed: read in the design, not run on a node.
- Seeds, chunkstore and conformance with the candidate line; its commit needs them.
- TLC, conformance, pathcost and fault-cost: not in the brief.
- That the stand-in hangs without 90fb358ae: the author's run, not repeated.
