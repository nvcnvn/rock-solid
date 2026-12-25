RUNNING: checks still run; so far LAND, with finding 1 to be settled before the stack below it lands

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
**The author's own run meets it**: `go test ./internal/disklog -run '^TestATornAndRottedDiskOpensAtEveryStart$' -seed 9426115132 -seeds.first=9426115000`, one seed in the
5,000 I ran, so the sweep will file it. With `case h.ents != nil: return 0` first in `rank`, that seed and my test pass (tried in a scratch tree, with the tests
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
Main refuses such a disk at its first start.

**6. FOLLOW-UP: the upgrade page does not tell of the format change (read).** `docs/operator/how-to/upgrade.md` says nothing; the troubleshooting page does, by the error's text.
Run both ways, each with block 0 and with the copy missing: a build from before refuses a disk of this one, and this one a disk from before. Both name the version
and write nothing. `rock-solid upgrade` waits for HEALTHY after each node, so by reading it stops at the first. Who restarts nodes by hand and does not look has every disk
refused, one node after the other. The data stays whole and the old build reads it, unless the control plane has declared a disk lost by then. log-cleaning.md
says that no disk holds data worth keeping before the first release; one line on the upgrade page would say it to operators.

**7. NIT: three rules that no test holds (run).** See "Each rule taken out".

**8. NIT, on main too (run):** a read error outside replay fails a start with a bare "I/O error", without the block (seed 472 of an earlier state of my misread run).
