READY

Branch cloud/tornfix337-c (cloud/tornfix337 and -b are older states, superseded), on cloud/base-batch1225v. No note in the mailbox.
Findings 1, 2 and 3 are repaired, finding 4 is left on purpose. One more silent loss turned up beside them and is repaired too.

## Commits

| Commit | What |
| --- | --- |
| disk log: a torn write behind a lost record is not taken for a whole one | 4ec3b6f49, with finding 1's repair folded in |
| chunkstore tests: the stand-in control plane hears of a disk formatted again | 90fb358ae, unchanged |
| disk log: an unreadable block behind a lost Raft round is not passed without a word | the extra finding |
| disk log: a torn round behind a lost record is not taken for lost too | finding 2 |
| disk log: the marks in doubt land before the erasure they depend on | finding 3 |
| disk log tests: a seeded run over torn and rotted disks, each start cut or not | the walk, as a seeded test, with its plants |

## Findings

**1. A disk whose loss only a mark proves was refused at the next start.** The two tests of the review pass on this base without a repair: the dead header of
#405 proves the loss. Two shapes still failed (run, and in the tests now):
- a power cut that lands the mark and not the dead header, as both go out before one flush;
- a lost Raft round with no second cut at all: it gets no dead header, as its own header says whose rounds are lost, so the mark is the only proof.

Repair: the review's line in `endReplay`. Is a mark ever durable for an LSN nobody lost? No (read): the header that became the mark went to disk only once that LSN was
durable, and `endReplay` refuses to end a log before an LSN that a header or a mark names durable, so such an LSN is never given out again.
Tests: `TestALossOnlyAMarkProvesOpensAgainBeforeTheNextRound` (each landing of the cut), `TestALostRaftRoundOnlyAMarkProvesOpensAtEveryStart`,
`TestARottedLastWriteBehindALostRecordOpensAtEveryStart`.

**2. `take` passed an LSN as lost that nothing vouches for.** It asked only about the first missing LSN. Rule now: each missing LSN needs its own word that it was
durable, and the first without one ends the log, as behind a sound record. Test: `TestATornRoundBehindALostRecordIsNotLostToo` (Raft round without its data, half a header).

**3. An erasure landed before the mark it depends on.** Rule now: marks and dead headers are written and flushed first, the erasures after. One more flush, only in a start that has
both. Test: `TestAnAcknowledgedWriteBehindARottedRaftRoundStaysInDoubtOverACut`, a cut at each write and flush, every subset landing.

**Extra, on the base too (run): an unreadable last header behind a lost Raft round was passed without a word.** Any lost record let every unreadable block at the log's end pass, though after a loss
of Raft entries alone the store does not call the disk lost (chunkstore/store_peer.go:420). Finding 2's repair would have made it easier to reach, so it comes first. The start now
fails over that block, as with nothing lost. Tests: `TestAnUnreadableLastHeaderBehindALostRaftRoundFailsTheStart`, `TestAnUnreadableRecordBehindALostRaftRoundFailsTheStart`.

**4. A write kept by one start and in doubt at the next: not changed.** It does not fall out of the same rule for free. The start would have to mark the dropped header that vouches for the kept
write, in place of erasing it (`markProof` for `keptRot`). That puts the dropped round's never acknowledged write in doubt, and has a checkpoint due, at every such start, to save one refill when a second restart comes before
the next round. No write is lost either way.

The sentence of disk-recovery.md on a mark and later starts is true now, and says so for a start that finds nothing after the mark.

## Still so, on both trees

- The first start can refuse a disk where the lost record's only proof is the header of a torn Raft round (header past its first sector or unread; `depth2/wb/hh/land[4 6]/rot3-second` in the review's walk). The
  document says so ("one whose blocks failed"). A dead header could now be that proof; not done.
- `lostUnknown` counts a lost record at or before the store's replay LSN as one that makes the store call the disk lost, which the store does not do for it. The disk log does not know that LSN when it judges (read, not run).

## The walk

`TestATornAndRottedDiskOpensAtEveryStart` (torn_starts_test.go) is the review's walk as a seeded test: 100 seeds by default, about 12 s, 500 in scripts/seeds.sh. It also draws an acknowledged Raft round and two
acknowledged rounds that went out together. A header rotted past its first sector is the known blind spot, not judged at the first start.
`TestTheTornDiskRunFindsPlantedBugs` finds a planted bug of each kind, at seeds 35 (torn round kept), 63 (refused later) and 30 (gone without a doubt). With finding 3's repair taken out it fails at seed 415.

The review's own walk, base / this branch. "o" is a sample of disks the review did not draw.

| Run | Compared | Torn round kept | Refused at a later start | Refused at the first start |
| --- | --- | --- | --- | --- |
| two in flight, no cut | 10,080 | 286 / 0 | 0 / 0 | 780 / 406 |
| the same, o | 2,191 | 66 / 0 | 0 / 0 | 170 / 87 |
| one in flight, one cut | 8,742 | 480 / 0 | 0 / 0 | 135 / 135 |
| the same, o | 8,742 | 384 / 0 | 0 / 0 | 135 / 135 |
| two in flight, one cut | 3,870 | 212 / 0 | 0 / 0 | 80 / 44 |
| the same, o | 3,931 | 248 / 0 | 0 / 0 | 76 / 39 |
| three in flight, no cut | 1,078 | 22 / 0 | 0 / 0 | 62 / 20 |
| the same, o | 1,078 | 20 / 0 | 0 / 0 | 67 / 17 |
| three in flight, one cut, o | 603 | 56 / 0 | 0 / 0 | 11 / 2 |
| one in flight, one cut, no header of a new segment | 8,925 | 384 / 0 | 0 / 0 | 183 / 183 |
| two in flight, no cut, no header of a new segment | 1,626 | 52 / 0 | 0 / 0 | 137 / 103 |
| one in flight, two cuts, o | 1,778 | 29 / 0 | 0 / 0 | 10 / 10 |

Acknowledged writes gone without a word are equal on both trees in every run, all with a header rotted past its first sector. No disk is refused here that the base opened.

## Checks

| Check | Result |
| --- | --- |
| scripts/lint.sh, MODEL_GATE_BASE at the base, on the final code | every check passed, the vulnerability check too |
| internal/disklog, chunkstore, raftshard, node: every test, each in a process of its own | all pass |
| the other importers: cmd/rock-solid, fsclient, lsm, meta, ops, loop, driver/uring, storetest, sim/metamorphic, sim/seeds | pass |
| 2,000 seeds from 1084352339 of each of the review's 9 seeded tests of internal/disklog and of the new one | no failure |
| TestRotAmongFaultsIsRepairedOrTrulyLost, 500 seeds from 1084352339 | no failure |
| TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost, 100 seeds from 1084352339 | no failure |
| the four seeds of #337 | pass; on the base 429554276063 and 429505082557 fail, the other two pass |
| conformance: every scripted trace, and the epoch model's sweep and resend runs on 20 seeds from 2061733000 | no failure, 590 s |
| the same two runs on seeds 0 to 39 | no failure, 413 s |
| scripts/fault-cost.sh | passes, 36 s |

After these runs only a test file and two names in it changed (they clashed with rotfix531's); its tests, vet and lint ran again.
The machine restarted once in the middle of the package tests; those without a result ran again.

## Meeting rotfix531

Functions changed in internal/disklog: `take`, `endReplay` (the head loop and two conditions), `markProof` (recovery_tail.go); `unsure`, `waits`, `passes` (new), `failedIO`, `erased` (recovery_held.go);
`lostUnknown` (new), `settle`, `eraseRest` (new), `finish`, moved here to keep recovery.go within its size (recovery_lost.go); `OnEvent`, the I/O kinds and two plant fields (recovery.go).
A trial merge with e47e31aba conflicts in recovery.go, recovery_tail.go, disk-recovery.md, scripts/seeds.sh and scripts/sizes.sh, and in files its older base changed. Both change `endReplay` and `erased`.

## Not checked

- The disks the walks' samples left out; slot data landing in part; a checkpoint between the loss and the restart.
- TLC and pathcost: no model changed. The voter model's seeded traces and the conformance plants.
- The kernel tests of the posix workflow.
- The commit of #337 says "Refs", as it did; its four seeds pass, so "Fixes" may be right.
