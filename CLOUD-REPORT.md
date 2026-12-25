LAND
swarm: LAND

Review of the last seven commits of cloud/base-batch1225z, `309bbc6ba` to `3cd312a49` (#337, #549), and, below, of `59c1721a0` and `77beac9e6` (#552).
**The batch cannot pass the gate as it stands, for a commit below these.** `TestEveryFreedChunkIsInAStoppedDisksList` (internal/chunkstore) fails each time with "0 chunks read zeros and 40 data: the runs prove nothing". It passes on
`origin/main` and fails on `10cbfe827`; a bisect names `172596cdf` (a missing list that waited is not logged behind the PG's writes). Its five default seeds no longer meet the case they are for. 60 seeds from 1 break no rule,
so the test has gone hollow and wants other seeds; no bug showed. `go test ./internal/chunkstore -run '^TestEveryFreedChunkIsInAStoppedDisksList$'`

Nothing is fixed here. No note in the mailbox. No finding blocks. Finding 2 is worse than main; finding 1 is on main too, and is the one I would repair next.

## Findings

### 1. FOLLOW-UP, on main too: what one start replays or calls lost, the next forgets without a word (run)

`internal/disklog/recovery_tail.go`, `endReplay`; `TestReviewRaftEntriesOneStartReplayedAreNotForgottenByTheNext`, `TestReviewAWriteOneStartCalledLostIsNotForgottenByTheNext`.

- commit_depth 2. LSN 3 and 4 went out together and are acknowledged. The power goes, and of the rounds behind them only the header of LSN 6 lands. A block of LSN 3's data rots.
- The first start keeps LSN 3 on the word of LSN 6's header, delivers LSN 4, and erases LSN 6's header. If the disk restarts before the log writes a round, nothing vouches for LSN 3. It is
  dropped, and LSN 4 with it.
- When LSN 4 holds Raft entries, nobody is told: a replica that started on acknowledged entries has forgotten them. When LSN 4 is a write whose header rotted, the first start calls it lost and the second says nothing.
- It takes one bad sector (two in the second form) and two restarts. Same result on `origin/main` and on `10cbfe827`.
- This is finding 4 of the first review. That review and the author both say that no write is lost by it. **That is not so**, so the reason for leaving it does not hold.
- A direction, tried and not pushed: before the erasures, when a record is kept with a rotted block and only a header past the end names it durable, mark that header in doubt in place of
  erasing it (`later` in `foundHeader` holds the block). Both tests then pass, and so do the four random seeds that found it and 500 more. The package was not run whole with it.

### 2. FOLLOW-UP, worse than main: a whole acknowledged round behind two rotted ones goes without a word, where main refused the disk (run)

`internal/disklog/recovery_tail.go`, the loop at the head of `take`; `TestReviewAWholeRaftRoundIsNotCutOffBehindALostOne` (passes on main and on the base).

- commit_depth 2. LSN 2, Raft entries, has a rotted block. LSN 3's header rots past its first sector. LSN 4, entries of another shard, went out with LSN 3 and is whole. LSN 4 proves LSN 2 lost and says nothing of LSN 3.
- The new rule ends the log at LSN 3 and drops LSN 4 silently. Main says "log corrupt at LSN 3".
- Why it does not block: with LSN 2 sound the same disk drops LSN 3 and 4 silently on main as well (run). It is the blind spot disk-recovery.md names, a header rotted past its first sector, now
  reached with one more bad sector in front. When a lost record may have named chunks, the disk is called lost, which covers its chunk writes.
- 1 of 6,500 random disks with several damages.

### 3. FOLLOW-UP: the seeded walk does not notice two of the five rules, and hardly a third (run)

Each rule taken out, the walk over the 500 seeds `scripts/seeds.sh` runs:

| Rule taken out | Walk, seeds 1 to 500 | A scripted test of these commits fails |
| --- | --- | --- |
| a torn round behind a lost record is asked for its data | fails, seed 35 | yes |
| a mark's word counts at the log's end | fails, seed 63 | yes |
| marks land before erasures | **passes**; found at seeds 1803 and 2076 | yes |
| each missing LSN needs its own word | **passes** | yes |
| an unreadable block behind a lost Raft round refuses the start | **passes** | yes |

What `judge` (torn_starts_test.go) excuses and should not:
- an acknowledged Raft round that is gone (`d.acked[i] == 'b'`), also when an earlier start replayed it. That hides finding 1;
- any refusal at the first start, so "each missing LSN" goes unseen;
- a round called lost that never was durable: nothing asks.

Also, all damaged records of a disk share one kind of damage, so a rotted Raft round with an unreadable header behind it is never drawn. The author's report has the third rule fail at seed 415; my way of taking it out does not fail there.

### 4. FOLLOW-UP, on main too: `lostUnknown` also trusts a lost record that the store does not count (read)

`recovery_lost.go:30` against `internal/chunkstore/store_peer.go:453`. A lost record of Raft entries and chunk writes together, at or before the store's replay LSN, makes the log pass an unreadable last header, while the store does not
call the disk lost. The author names it too. I have no test for it.

### 5. NIT: one change that no commit names (read)

`markProof` no longer puts a header's writes in doubt twice when it already carries a mark (`recovery_tail.go`, in `1ec044dc1`). It is right.

## The questions

1. **A mark durable for an LSN nobody lost: I could not make one.** By reading: a mark names only what its header named, and no start ends the log before an LSN that a header or mark it sees names durable. By running: 5,800 random disks
   whose starts were cut at any write or flush, with rounds, torn rounds and restarts after, and 1,900 more with checkpoints, segments named and reused, and formats over the old marks. No start called an LSN lost that never was durable.
   Left by reading: a mark that rots and then reads well again after its LSN was given out anew. It costs a refill.
2. **An acknowledged round cut off that the base kept: none** in 6,500 disks (commit_depth 1, 2 and 4, Raft, chunk, slot and wide rounds, any set of them damaged, each its own way). What is cut now and was not before was refused there: finding 2.
3. **Marks, a flush, then erasures.** Holds. Each of the four I/Os failing, with 8 landings each: the start is refused by `RuleErase`, and the next one has the doubt (`TestReviewAFailedMarkFlushOrErasureKeepsTheDoubt`). Cuts at every step are in the random runs, starts with nothing to
   mark or nothing to erase too. The states a cut can now leave are a part of those it could leave before (read).
4. **A disk that no longer opens.** Yes, for as long as the sector fails: 9 of 6,500 disks. In all 9 the base had dropped an acknowledged round without a word, so the refusal is right. The message ends in "failed its read: block N", which
   troubleshoot.md lists under "A dead disk". That is the advice for the same block with nothing lost. No disk that opened once was refused later without new damage; on the base one was (seed 41157).
5. **Moved code.** `finish` is unchanged; `settle` and `eraseRest` are the old loop in two parts, as the commit says. Only finding 5 is unnamed.
6. Finding 3.
7. **`TestATornWriteBehindALostRecordIsNotProvenWhole` passes** once the harness's own check of LSN order is off: the log gives the dropped round's LSN out again, which that check calls out of order. As written it fails on that check alone.
   **`TestAGiveUpPrefersAProvenAcknowledgedCopyToATornOne` still fails, at the first give-up only.** Disk 1 now has the torn version in doubt, so the block stays unfound once; the second and third give-up read the acknowledged 7. On the base all three fail.
   What is left is the rule of give-up.md that a version in doubt is kept unfound until a second give-up. It belongs there, if anywhere, not to the disk log.

The RAID commit reads true. On a loop device held with `O_EXCL`, as a node holds a drive, `wipefs -a` fails with "Device or resource busy" and `dd` works; once released, `wipefs -a` clears it. That a node keeps a refused drive open I took from its author.

### Two trees compared

6,500 random disks, two starts each. main and the base gave the same counts where I ran both (5,000).

| | Disks |
| --- | --- |
| a torn round kept, on the base only | 73 |
| refused on the base, opens here | 96, one of them finding 2 |
| opens on the base, refused here | 9, question 4 |
| an acknowledged round newly gone where the base kept it | 0 |

## The swarm commits: LAND

Planted in the run: from one read of the log on, a record with a later one behind it reads as zeros (branch `cloud/review-torn337b-b`, `SWARM_HOLE`).

| What really was lost | Seeds where it came up | The run |
| --- | --- | --- |
| a record readers had found | 5 | fails, all 5 |
| a record let go of with success | 5 | fails, all 5 |
| a record nobody was told of, on a mount that lost nothing | 1 | fails |
| a record whose writer heard an error for another reason | 1 of 46 | **passes** |

- **FOLLOW-UP. The last row** (seed 5512018): the record's own handle lost nothing. Its writer's read and `fsync` failed with EIO for an earlier loss of the file, and its unlock succeeded. `failed` takes any failed call of the hold, so a real loss there passes, and by reading also one that a later `fsync` of the hold
  answered with success. Before the change such a record could already be missing, but not leave zeros. Taking `failed` only from the append and from the let-go would still cover #552. Rare, and the program was told EIO, so it does not block.
- A record synced with success and let go of with success is `certain`, so it is the second row. The log job calls `fsync` only after a failed read.
- With `r.lost()` taken out of the check, "nobody told" fails as it should. The three scripted tests of the two commits pass.
- **The claim about lost-writes.md is true** (read). It promises EIO on the node that lost the write, to each open handle and at the first `fsync`. It says that a program which extends the file leaves the lost range as a hole. It promises a reader on another node nothing after a crash;
  its "no node reads zeros nobody announced" is about a refused flush with no writer left. The new row of the table says no less than that.

## Checks, on `3cd312a49`

4 shared CPUs with several runs side by side, so times are upper bounds.

| Check | Result |
| --- | --- |
| internal/disklog whole | passes, 614 s |
| internal/raftshard whole | passes, 72 s |
| internal/node whole | passes, 2,361 s |
| internal/chunkstore whole, in 12 parts | 1,246 tests, all pass but the one named at the top; 4,622 s of run time in all |
| 2,000 seeds from 7318200451 of each of the 10 seeded tests of internal/disklog that crash, fail or rot, the new walk among them | no failure |
| TestRotAmongFaultsIsRepairedOrTrulyLost, 500 seeds from 7318200451 | no failure |
| TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost, 100 seeds from 7318200451 | no failure |
| conformance: the scripted traces | passes, 1,382 s |
| conformance: the epoch model's sweep and resend runs, seeds 0 to 39 | passes, 1,260 s |
| conformance: the voter model's runs, seeds 0 to 39 | passes, 363 s |
| scripts/fault-cost.sh | passes, 201 s |
| scripts/lint.sh on this branch, its base at cloud/base-batch1225z | every check passed |
| my random disks: 4,200 seeds from 40000 and 2,000 from 90000 with cuts; 2,000 from 80000 with checkpoints and formats | finding 1 in 4 seeds, and in 1 a documented blind spot that my judge did not excuse |

Replay: `go test ./internal/disklog -run 'TestReview' -v`; one random disk: `-run ThroughCuts -seed 91460`. The three tests of findings 1 and 2 and the give-up test fail on purpose: do not land this branch.

## Not checked

- Finding 4 by a run; the direction of finding 1 on whole packages, seeds and chunkstore.
- Slot data landing in part, and more than one bad sector in one record.
- A real node with a disk that question 4 refuses: the page and the message were read.
- TLC, `scripts/pathcost.sh`, the conformance plants, and fresh conformance seeds. No model changed.
- `internal/node` whole on the swarm branch: only its three new tests and the planted runs.
