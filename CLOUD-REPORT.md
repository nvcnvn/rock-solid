LAND: the four commits lose, bring back or refuse nothing that main does not. Before the stack lands, look at finding 1 (from #405 below) and finding 3 (makes the sweep red)

# Review of the disk log's rebuilt header and of what one start forgets of the last (#531, #559)

Branch `cloud/review-logjoin`, on `cloud/base-logjoin` (66983feba). It adds tests only; nothing is fixed. No note was in the mailbox.

I found no case where the four commits lose, bring back or refuse something at a number of faults at which main does not. Finding 1 is worse
than main, but comes from 410a61f05 (#405), a commit of the stack below. I read the author's report after the diff and my own first runs.

## Findings

**1. FOLLOW-UP for this lane, worse than main: an acknowledged write is gone with no word (run). The coordinator should decide whether the stack waits for it.**
`PassLost`, `internal/disklog/recovery_lost.go`. From 410a61f05: the test passes at its parent and on main, and fails at it, at the base and here.
Two record headers of one lane fail their reads for longer than the 2.1 s of a start, a link error say. One of the two records is proven durable and is called
lost. As either place may have held it, the start writes a dead header *with that one LSN* over both. The power goes and only the write over the other place
landed. Now everything reads well: the next start replays the first record, finds behind it a dead header of a record that is not lost, and ends the log there.
The write whose place it was is neither lost nor in doubt, so peering takes the member's silence as proof that it was never acknowledged.
`TestReviewAWriteOverTwoPlacesCutShortDropsNoAcknowledgedWrite` fails. A direction, not tried: a start that finds a dead header whose LSN it replays takes
the place for one that hid an unknown record. The LSN may also have been given out again (`TestANewRecordIsReplayedBesideADeadHeaderOfItsLSN`), which such a rule has to allow.

**2. FOLLOW-UP, new in 5095b67e2, not worse than main: the write over a lost record is no longer one sector (run).**
`deadHeader`, `internal/disklog/recovery_lost.go:51`. Its last sector is now the parity of the dead header. In a header longer than a block, a chunk slot's
say, that sector holds checksums of the record. A power cut that lands it alone breaks the proof that the record landed (`provenLSN`), and the next
start takes the record for a torn round and drops it with no word, though it was acknowledged. disk-recovery.md says that no cut does this ("its fields lie in
one sector"). It takes two damaged sectors in the newest header, the LSN's and the parity's, and the cut. Main drops a write with two such damaged sectors
at once, with no cut (run), so nothing is lost here that main keeps. `TestReviewATornWriteOverALostRecordLeavesItLost` fails; it passes on the base and on main, where one damaged sector is enough to have the record called lost.

**3. FOLLOW-UP, on main too: a disk is refused though every loss on it is proven and has a place of its own (run).**
`fillHoles` and `rank`, `internal/disklog/recovery_tail.go`. A Raft round with a rotted block has a hole of its own, with its entries. `rank` does not prefer it, so
the round may take the hole of a record in the other lane whose header does not read. That record then has none: "log corrupt", or "a block outside any record".
Two damaged records in two lanes are enough. `TestReviewALostRaftRoundLeavesTheOtherLanesHoleToTheRecordItHid` fails, on main and the base as well.
**The author's own run meets it**: `go test ./internal/disklog -run '^TestATornAndRottedDiskOpensAtEveryStart$' -seed 9426115132 -seeds.first=9426115000`, and seed 9426115241, two in the
5,000 I ran, so the sweep will file it. With `case h.ents != nil: return 0` first in `rank`, both seeds and my test pass (tried in a scratch tree, with the tests
whose names hold Lost, Rot, Vouch or Mark; not proven further).

**4. FOLLOW-UP, worse than main: a start reads every bad block of a chunk slot (run).** `checkKept`, `internal/disklog/recovery_proof.go`, through `checkSlots`.
A slot kept on the word of a header past the end is read now. When its window fails, it is read again a block at a time to its end, though the first bad block
settles it. With 1,022 of the slot's 1,024 blocks bad, one start makes 1,023 failing reads; the base makes none. At some seconds a failed read, as a hard drive
takes, that is an hour or more before the disk serves, outside the 2.1 s limit. The next start does not repeat it, as the mark stands by then.
`TestReviewAStartDoesNotReadEveryBadBlockOfASlot` fails, and passes on the base. Without bad blocks it costs little: a round holds one slot write (`groupcommit.go:1672`), so
at most `commit_depth` times 4 MiB, whatever the size of the disk, and `commit_depth` is 1 unless set.

**5. FOLLOW-UP, a loud refusal, not worse than main (run).** `go test ./internal/disklog -run '^TestReviewStartsCutThreeTimesOverTornAndRottedRecordsSayTheSame$' -seed 9426117288 -seeds.first=9426117000`.
Three damaged records at `commit_depth` 1: one lost, an acknowledged Raft round with a rotted block, and a header that does not read. The start marks the Raft round's header as the
proof of the loss. It is cut, and the third header reads well after that. It names the marked LSN durable, and a mark is no record and no hole, so every later start says "log corrupt at LSN 2".
By reading, main refuses such a disk at its first start already, as only a damaged Raft round proves the loss.

**6. FOLLOW-UP: the upgrade page does not tell of the format change (read).** `docs/operator/how-to/upgrade.md` says nothing; the troubleshooting page does, by the error's text.
Run both ways, each with block 0 and with the copy missing: a build from before refuses a disk of this one, and this one a disk from before. Both name the version
and write nothing. `rock-solid upgrade` waits for HEALTHY after each node, so by reading it stops at the first. Who restarts nodes by hand and does not look has every disk
refused, one node after the other. The data stays whole and the old build reads it, unless the control plane has declared a disk lost by then. log-cleaning.md
says that no disk holds data worth keeping before the first release; one line on the upgrade page would say it to operators.

**7. NIT: three rules that no test holds (run).** See "Each rule taken out".

**8. NIT, not from these commits:** a read error outside replay (a manifest's block, the second header block of a segment's first record) fails a start with a bare "I/O error" that names no block (seen in my misread run, which passes over it).

## The brief's questions

1. **The meeting table, in pairs.** Every choice held in what I ran. `TestReviewEveryTripleOfDamagedRecordsSaysTheSameAtEveryStart` damages each of the last three records in one of six ways
   (sound, first sector gone, unreadable, data, two sectors, LSN), behind six power cuts, in two layouts of the lanes, at `commit_depth` 2 and 4. The first start is cut at each write and flush, all or
   nothing of it landing, and the second at its first. I ran 6 of 16 shards (`REVIEW_SHARD=i/16`), 202,558 starts: ten disks refused, by finding 3, and nothing else.
   With any sectors landing and up to three starts cut in a row (`TestReviewStartsCutThreeTimes...`), it found 1, 3 and 5.
2. **A header rebuilt wrongly.** Never in 200,000 headers with two damaged sectors: same bits, copied, swapped, zeros, a stale header mixed in (`TestReviewTwoDamagedSectorsAreNeverSetRightToAnotherHeader`). It came out as the
   stale header only where all of that but one sector lay there. A misdirected write fails the place. A block misread at one start and sound at the next: 3,000 fresh seeds of
   `TestReviewManyLivesWithOneMisreadBlockForgetNothing`, nothing unseen.
3. **Marks.** `settleMarks` never dropped one still needed, at `commit_depth` 1 to 4, with LSNs given out again and checkpoints between the starts: 6,300 logs of 2 to 6 power cuts with at most one rotted sector
   (`TestReviewManyLivesWithOneRottedSectorForgetNothing`). A cleaned segment between two starts ran only in the chunkstore's own runs.
4. **The refusal that is gone.** Right by the runs and by reading: each later start says the same, a store halts the one replica, a control-plane voter still refuses the log (`internal/meta/ctlhost.go:736`).
5. **The judge.** `excused` is no wider than disk-recovery.md: I checked each of its clauses against the page (read). The faults it lets through are the ones the page names. The rules I took out that
   the run does not see in 100 seeds are held by scripted tests, but for finding 7.
6. **Version 2:** finding 6.
7. **Slots read at each start:** finding 4.

## Each rule taken out

28 changes, each run against the recovery tests of internal/disklog but the four slowest. 24 fail 1 to 15 tests. Four survive:

| Taken out | What it means |
|---|---|
| a rebuilt header behind a mark does not settle it (`recovery.go`, `if !rebuilt`) | no test holds it |
| a rebuilt header with an LSN not above its lane's last is what lay there before (`recovery.go`, `rebuilt && h.Record.LSN <= st.lastLSN`) | no test holds it |
| a slot block that fails its read makes the record rotted (`checkKept`, `unread`) | matters only for a block of zeros, as it reads as zeros |
| the order of write-backs and dead headers | no rule: one flush covers both |

The first three also survive the slow tests and 200 seeds of my many-lives run.

## Checks

Commit 66983feba plus tests. 4 CPUs shared by several runs, so times are upper bounds. First fresh seed 9426113000.

| Check | Result |
|---|---|
| internal/disklog whole, without my tests | passes, 1,063 s |
| internal/chunkstore whole | passes, 1,892 s |
| loop, lsm, meta, raftshard, fsclient, ops, uring, sim | pass, 1,397 s |
| internal/node whole | passes, 688.025s |
| cmd/rock-solid | passes, 606 s |
| 5,000 fresh seeds of each of 9 runs of internal/disklog that crash, fail or rot | no failure but seeds 9426115132 and 9426115241 of `TestATornAndRottedDiskOpensAtEveryStart` (finding 3) |
| `TestSlotRoundsKeepTheTraceRules`, no crash in it | 500 seeds, passes |
| 300 fresh seeds of each of 6 rot, lost-record and cleaner runs of chunkstore | pass, 2,512 s |
| the two rot runs on slot disks, 300 each | one failure, seed 9426113215, below |
| all 16 fuzzers of disklog and chunkstore, 5 minutes each | pass |
| conformance: scripted; epoch (resend, lease) and voters, seeds 0 to 39 | all 241 traces pass |
| scripts/fault-cost.sh; scripts/pathcost.sh --check epoch voters | pass |
| benchmarks, best of 5, base then here, in ns | append header 800, 767; append record 3,016, 2,569; decode header 1,515, 1,535; decode record 3,496, 2,706; round 16,588, 18,193; no allocation. The machine was not idle: no change shown |
| scripts/lint.sh, `MODEL_GATE_BASE` at the base | passes, 435 s |

`go test ./internal/chunkstore -run '^TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost$' -seed 9426113215 -seeds.first=9426113000`: disk 5 refuses to open, "a segment read in full ... failed its read:
block 6739". It fails on the base in the same words, so it is not from these commits; main passes that seed, which may draw other events there. The run's excuse knows only the refusal over a block outside any record.

My tests: `TestReviewAWriteOverTwoPlaces...`, `TestReviewATornWriteOver...`, `TestReviewALostRaftRound...` and `TestReviewAStartDoesNotRead...` fail and show findings 1 to 4. The other five pass over their default seeds or shards.

## Not checked

- 10 of 16 shards of the triples; TLC; a round; the conformance plants; a real node on such a disk; an upgrade of a running cluster.
- What the cluster does with finding 1: I stopped at the disk's answer.
- The directions for findings 1, 2 and 4: none is tried.

Tokens: session=58fdec98-297f-56fa-ae7e-1dc6c1ee6cc3 fresh=396565 cached=34240094 out=109753
