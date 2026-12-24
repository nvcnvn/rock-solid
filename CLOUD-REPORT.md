NOT READY: FIX FIRST. With #419 one bad sector on one of three disks makes a client read old bytes with no error, with nothing given up (F1). Three more findings in the rule "one copy wins" (F2 and F3 blocking, F4).

# Review, second round: groups whose disks all lost a log record (#419, #405)

| Commit | Verdict | Why |
|---|---|---|
| `bedaf932` #419 | **FIX first** | F1, F2 and F3: a client reads old bytes where an acknowledged write was, with no error. F4: an acknowledged write becomes unreadable though a disk has it |
| `73f73f4d` #405 | **LAND**, after #419 or rebased off it | nothing found |

Base: `cloud/base-lostrecord3`. My tests are in `internal/chunkstore/review_*_test.go` on this branch; those named below as repros fail on purpose.
Mailbox: one note found, the seed 883440314. It is not this change's fault: see [The coordinator's seed](#the-coordinators-seed).

## Findings

### F1. BLOCKING, run: a disk that lost the first part of a write says "whole"

`internal/chunkstore/store_peer.go`, `Store.unbroken`, the check `open.Kind != disklog.EntryWriter && e.First != ...`.

A write goes into the log as one entry that names its writer, then its blocks, in as many records as they need. When other writes share the
round, the writer's entry can be the last of one record and the first blocks open the next. If only that next record is lost, the log
shows the writer, then the later blocks, the last one marked as the end. The rule does not compare the first blocks it finds
with where the write began, as the writer's entry does not say it. So the disk answers "whole".

It is worse than the give-up it was written for. In every ordinary peering a disk that says "whole" is left off the refill list:

1. Three disks. A 4 MiB write over an older one is acknowledged on all of them, among other clients' writes.
2. Disk 1 restarts and cannot read one sector. Disks 2 and 3 are fine. Nobody gives anything up.
3. Disk 1 leads. Block 0 reads the older bytes, status OK. Nothing refills it.

| Repro (fails) | Shows |
|---|---|
| `TestReviewADiskThatLostPartOfAWriteIsRefilledBeforeItServes` | the order above. It **passes** on `17fb3df3`, the parent of the two commits, so this is a regression |
| `TestReviewAnAcknowledgedWriteIsNotServedInPartAfterOneGiveUp` | two disks, each past a lost record: after the first give-up the block reads old bytes while disk 2 holds the write whole |
| `TestReviewAWriteWhoseFirstBlocksAreLostIsNotWhole` | the store alone |
| `TestReviewAVersionReportedWholePastLostRecordsIsWhole` | random histories with 1 to 3 lost records; first seed 9292103696: seed 9292103798 finds it with no hint |

The cluster tests use the default log settings (1 MiB records) and 49 writes at once. They hit the split at the first try, so it is not a rare layout.
The author's case "the first part of its write" passes because the writer's entry and the first blocks share a record there.

**Suggested fix, tried:** the first blocks must lie in the writer's own record, else the disk doubts the chunk (patch below). The first three repros
pass, and so do 1,300 random histories. A finer rule, that no lost record lies between the two, keeps more proofs. The spec cannot see this: a
version is one step there. Say so beside `Unbroken`.

### F2. BLOCKING, run: once the chosen disk is gone, another disk's copy is taken without a word

`internal/chunkstore/keep.go`, `chosen`, and `replica_recover.go`, `recoveryAsked` and `startRecovery`.

`chosen` looks for the newest decision only among members that still hold the version. A member that lists the chunk also knows that a
copy was chosen, but it is not asked. `give-up.md` says "if the chosen disk dies before a refill ends, the chunk is unfound again rather than a mix". It is not:

1. Disks 1, 2 and 3 are past lost records. Disk 1 holds 11 in block 0, disks 2 and 3 hold the acknowledged 14, all under one version.
2. Disk 1 is away at the second give-up. Disk 2's copy is chosen, and block 0 reads 14.
3. Disk 2 dies before disk 3 is refilled, and disk 1 returns.
4. Block 0 reads 11. Nobody wrote, and no operator did anything in between.

| Repro (fails) | The copy comes from |
|---|---|
| `TestReviewADiskAwayAtTheChoiceIsNotTakenOnceTheChosenDiskIsGone` | a member that was away |
| `TestReviewAFormerDisksCopyIsNotTakenForTheChosenOne` | a disk the PG left (`PGEntry.Left`). This is the case the author did not test, and #498 keeps such names for longer |
| `TestReviewAFullDisksCopyIsNotTakenForTheChosenOne` | a member down for a full log |

The tests hold recovery back until disk 2 is gone, in place of a refill that has not reached the chunk yet.
Read only: the full member can also be read while the chosen disk is alive, after one failed read of it (`startRecovery` prefers a source that did not fail). Then two members differ again, as in B1.

**Suggested fix, tried, the smallest rule I see:** for a chunk kept at a version no newer than its give-up, a disk that persisted no decision
after that give-up is not a source, once anyone did. The members' replies already say it (`decided`), and a former or full disk can refuse
the read itself, from its own table and its own newest decision. No new message or field. All three repros pass.
Left open, read: a disk that persisted a choice whose interval never activated, was away for the next choice, and returns after that one's disk is gone.
The unfound chunk then needs one more give-up, which the guide already describes.

**In the spec,** read: `Unchosen` has the same hole. `ChosenCopyStays` compares only with members that hold the version *and* persisted the last decision, so
it says nothing once they are gone. `ci-giveup-mute-down` has two members and loses no disk. It needs a third member and a dead one.

### F3. BLOCKING, run: a disk that lost the list alone passes for the chosen one, so two copies differ again

`keep.go`, `chosen`. A decision goes into the log as the list, then a marker, and the two can be separate records; with one listed chunk they were here.

1. After the second give-up disk 1's copy is chosen. Disk 2 logs that it lists the chunk, then the marker.
2. Before its refill, disk 2 restarts and cannot read the record of the list. The marker reads well.
3. It now names the newest decision, lists nothing, and holds the kept version, with its own bytes. So does disk 1, and `chosen` takes both.
4. Nothing lists disk 2 again. A block reads one value or the other as the primary moves, which is B1 of the first review by another way.

It takes one bad sector in the time between the second give-up and the refill. Disk 2 does answer "lost", but `chosen` does not look at that.
Repro: `TestReviewADiskThatLostItsListingIsListedAgain` (fails): the store's own answer after such a restart, given to `keep` beside disk 1's. Not run in a whole cluster.
**Suggested fix, tried:** where a disk that does not answer lost holds the choice, one that answers lost is listed; where all answer lost, one is kept.

### F4. Should be fixed with F2, run: a given-up chunk is refilled for ever, and can become unreadable for it

`keep.go`, `chosen`: the rule has no end. The table keeps every give-up, and the rule also applies to versions written long after it, which are the same bytes on every disk that holds them.

- After each absence of a disk, every chunk ever given up is listed on it and copied whole, though it holds the kept version.
- It also takes a good copy away. Two disks, `min_live` 1: a write after the give-up is acknowledged on both. Disk 2 is away for a moment and returns. Disk 1 dies before the
  refill. The write reads as unfound, though disk 2 holds it whole. A chunk that was never given up reads fine in the same run.

Repro: `TestReviewADiskHoldingAWriteAcknowledgedAfterTheGiveUpKeepsItsCopy` (fails).
**Suggested fix, tried:** apply the rule only while the kept version is no newer than the give-up (`intervalOf(k.kept) <= given`).

### M1. MINOR, read: "bring back a disk that holds it" is the wrong advice after a first give-up

`internal/ops/peering.go:20` and `internal/ops/items.go:268`. After the first give-up of such a PG its chunks are unfound because the disks that are *up* hold
them and cannot prove them. `status` and `explain pg` still say that "no disk up holds" the chunk, and to bring back a disk that does. There may be none, so the operator searches for a disk that does not exist.
Say: "no disk up can prove its copy; if no other disk is coming back, run pg give-up again".

### M2. MINOR, read: `give-up.md` promises what F1 and F2 break

"Such a copy is a source after the first give-up" and "the others still list the chunk, so it is unfound again rather than a mix" hold only with the fixes.

### Not a finding today, read

A snapshot's freeze is an entry of its own. If its record alone is lost, `unbroken` says "whole" and the snapshot would show later writes. No client sends a snapshot epoch yet. Worth a line in the design.

## The coordinator's seed

`go test ./internal/chunkstore -run '^TestRotAmongFaultsIsRepairedOrTrulyLost$' -seed 883440314 -seeds.first=883440000`

**(1) How disk 4 comes to report 3.20 without a word (run, with prints in recovery).** A cause of its own, older than this change: neither `Store.unbroken` nor a lost record.

1. The newest record of disk 4's log, LSN 18, holds 40 entries. The last two are write 96, version 4.1. So its header is some 2,500 bytes long, over several 512-byte sectors.
2. One byte of that header, at offset 2838, rots. Disk 4 restarts. The header fails its checksum.
3. Recovery has to tell rot from a write that a crash tore. It judges by the header's first sector alone (`sectorRotted`, `internal/disklog/recovery_tail.go:243`).
   That sector is sound here, and a header that goes on past it "may be torn". So the record is taken for a write that never landed: it is erased, with nothing lost
   and nothing in doubt (`erased 1, lost 0, doubt 0`).
4. Disk 4 was up in interval 4 and answers "3.20, nothing later". The keep rule takes that as proof that 4.1 was never acknowledged, and drops it from disks 1, 2 and 3, which hold it whole.

The checklist names the gap ("a header naming its place that spans sectors is still read as torn"), but not that it costs an acknowledged write. It is what #315 fixed for headers of one sector.

**Scripted:** `TestReviewARottenByteLateInTheNewestHeaderDropsNoAcknowledgedWrite` (fails). 24 writes are acknowledged on three disks, one byte rots on one of them, and 12 writes are gone.
A newest header that cannot be read at all is not dropped in silence: the disk refuses to open (run).

**(2) The fixes for F1 to F4 do not cure it.** The seed and the scripted test fail with them as before.

**(3) Stack 7 does not cure it either.** The scripted test fails on `main`, on this base and on `cloud/base-delete7-c` alike, with the same 12 writes. The seed passes there because its events differ.

**What a fix can use.** A torn write leaves whole sectors of what lay there before, and reads the same every time. Two signs of rot follow:
- *Reads that disagree.* In the seed every read again gave other bytes, and recovery already compares them (`again`), but then forgets it. This covers a decaying sector, not one flipped bit.
- *One byte sets the checksum right.* A torn header passes that by chance about once in 4,000 times, which costs a refill. I tried it as a sketch: the seed and the scripted
  test pass, and so do the 200 seeds of `TestAMemberRestartingPastALostRecordLosesNoWrite`. It also breaks two tests of `disklog` that must stay: `TestARottedDoubtMarkIsNoLostRecord` and
  `TestACheckpointReplayingFromBeforeTheLostRecordProvesIt`. A mark in doubt has to be left out, at least. So it is a direction, not a fix.

Neither covers a sector damaged in many bytes that reads the same each time. That needs a checksum per sector in the header, which changes the format. It deserves an issue of its own; I opened none.

**Another seed, also older,** found on the way: `-seed 9292108759 -seeds.first=9292108696` of the same test, "disk 1 as primary answered no read back of [{1 7 5}]". It fails on `main`, on the parent and on this
base, and passes on `cloud/base-delete7-c`. I did not look for its cause.

## What I attacked and could not break

| Question of the brief | Result |
|---|---|
| 1. `unbroken` | besides F1 nothing: random writes, punches, lists, refills, decisions, automatic checkpoints, 1 to 3 lost records, 1 or 2 restarts. With the F1 fix 0 of 1,300 histories are wrong; with the rule replaced by "always whole" the test fails at once. Versions given back or refused (#408): read only, a refused number is never given again |
| 2. who chooses | the peering primary, from the replies. Deterministic, and every later primary chooses the same while a disk with the choice is up, but for F3. Else F2 |
| 3. a former disk with other bytes | it can be read: F2 |
| 4. `RecoverFrom` | the code refuses any read whose interval is not its own (`recoveryAsked`), and a give-up starts an interval, so it refuses at least what the spec refuses (read) |
| 4. `TookByLoss` | the wider excuse is needed only by `ci-giveup-mute-down`: without it that breaks `DropsAreSuffix`, while `-mute`, `-mute-blocks`, `-mute-proof` and `-lost-blocks` pass. A narrower one passes in all 9 configurations I ran, see below. I found nothing it hides |
| 5. #405 on a full disk | with `Plants.NoRoom` set the record is given up, and named, at each of three starts (`TestReviewAFullDiskKeepsALostRecordLost`, passes; fails with `LostReturns`). Since the first review the code of #405 changed only in its texts and in reporting dead headers found |
| 6. the merged spec | see the checks |
| 7. texts | the command's questions, `disk lost` and the guide are true but for M1, given the fixes |

The narrower excuse, which takes one source disk rather than what any disk lost, and only up to the refill's version:
`TookByLoss(e, c, S) == \E src \in Disk : S \subseteq {g.v : g \in {y \in lsrc : y.c = c /\ ~y.last /\ (y.d = e \/ (y.d = src /\ rcv[e][c].v >= y.v))}}`

**Tests of the author, each guard changed:** 12 mutants, all caught (one copy not enforced, the choice never stands, a decision after the record ignored, a
listed chunk proven, a gap in the numbers, a recovered chunk proven, a mute disk not counted, an active report with lost disks, a lost record left as it is, dead headers not
reported, the leader hiding the lost disks, a member that may return not named).

## Checks, on the tip of `cloud/base-lostrecord3`, first seed 9292103696

| Check | Result |
|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE` two commits down | passed (two earlier runs failed in `rwx-bench.py --selftest` as my job runner ignored SIGHUP; it passes with the signal restored) |
| `internal/chunkstore` whole, 10 parts | 1,185 passed, 8 skip themselves |
| `internal/node`, `disklog`, `meta`, `ops`, `loop/looptest` whole | 190, 410, 723, 241 and 166 passed; 1 skips itself in `node`, `meta` and `looptest` |
| conformance, every scripted trace | passed; `scripted-full-late` and `-next` took 633 and 681 s, past the default limit of 400 s, with `TLC_SECONDS=1500` |
| conformance, 20 seeds of the sweep and resend runs | passed |
| conformance, the scripted plants, voter, lease, recall and purge ones | passed, every plant caught that should be |
| the suggested fixes for F1 to F4 together, the give-up, lost, former, full, unfound and peering tests of `chunkstore` | passed; 1,300 histories, in both modes, pass |
| TLC, 98 configurations | below |
| seeded tests, 22, at their own count | below |

Everything shared 4 CPUs, 4 jobs at a time, one TLC worker each.

### Seeded tests

| Test | Result |
|---|---|
| `TestAnythingSubmitAcceptsDecodes` | ok, 2000 seeds, 655 s |
| `TestEveryAcceptedItemDecodes` | ok, 2000 seeds, 1363 s |
| `TestMetamorphic` | ok, 1000 seeds, 1575 s |
| `TestNoChunkOfADeletedVolumeOutlivesItsSweep` | ok, 500 seeds, 1026 s |
| `TestNoFencedSessionsWriteIsApplied` | ok, 500 seeds, 1036 s |
| `TestNoPGServesReadsFromTwoPrimaries` | ok, 500 seeds, 1070 s |
| `TestOracleCatchesReplayPastATornRound` | ok, 1000 seeds, 697 s |
| `TestOverwritesOnASmallDiskKeepTheCleanersInvariants` | ok, 800 seeds, 1078 s |
| `TestRecoveryAndRebuildEqualLiveIndex` | ok, 200 seeds, 1251 s |
| `TestReplicatedWritesSurviveFaults` | ok, 1000 seeds, 1604 s |
| `TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost` | ok, 40 seeds, 664 s |
| `TestTheDetectorMarksAFailedDiskDown` | ok, 500 seeds, 1159 s |
| `TestTheProtocolFuzzerKeepsTheChunkServersInvariants` | ok, 500 seeds, 1436 s |
| `TestWriteAdmissionHoldsAt90And95PercentFull` | ok, 4 seeds, 1057 s |
| `TestWritesPassTheWriteLimitOnlyWhereAdmitted` | ok, 200 seeds, 1261 s |
| `TestAMemberRestartingPastALostRecordLosesNoWrite` | ok, 200 seeds, 450 s |
| `TestGiveUpsUnderFaultsLoseOnlyWhatIsLost` | ok, 200 seeds, 938 s |
| `TestPeeringKeepsAcknowledgedWritesAcrossPrimaries` | ok, 500 seeds, 853 s |
| `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne` | ok, 500 seeds, 843 s |
| `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesOnTheRealGroup` | ok, 120 seeds, 436 s |
| `TestPeeringKeepsAcknowledgedWritesInTwoPools` | ok, 200 seeds, 892 s |
| `TestRotAmongFaultsIsRepairedOrTrulyLost` | ok, 200 seeds, 441 s |

### TLC

| Configuration | Result |
|---|---|
| `neg-former-forgotten` | ok: violates PrimarySource, 21s |
| `neg-former-lost-no-ask` | ok: violates PrimarySource, 24s |
| `neg-former-lost-no-source` | ok: violates NoStranded, 26s |
| `neg-unfound-former-dropped` | ok: violates FoundWhereHeld, 21s |
| `neg-lost-record-returns` | ok: violates ReadsAcked, 19s |
| `neg-every-copy-kept` | ok: violates SameCopies, 41s |
| `neg-former-no-source` | ok: violates PrimarySource, 95s |
| `neg-proof-ignored` | ok: violates GiveUpKeepsWhole, 32s |
| `ci-former-stale` | ok: depth 37, 20916 distinct states, 60s |
| `neg-settle-left-early` | ok: violates NothingCommittedDropped, 44s |
| `ci-lost-stays` | ok: depth 32, 7823 distinct states, 26s |
| `neg-former-stranded` | ok: violates NoStranded, 75s |
| `neg-former-gated` | ok: violates NoStranded, 111s |
| `neg-left-drop-beside-persist` | ok: violates ListlessHoldsKept, 133s |
| `ci-giveup-mute-blocks` | ok: depth 31, 75903 distinct states, 175s |
| `ci-giveup-mute-proof` | ok: depth 31, 37465 distinct states, 87s |
| `neg-left-drop-in-memory` | ok: violates ListlessHoldsKept, 211s |
| `neg-lost-not-stopped` | ok: violates PeeringSettles, 68s |
| `neg-copy-chosen-again` | ok: violates ChosenCopyStays, 75s |
| `ci-former-unproven` | ok: depth 43, 209846 distinct states, 734s |
| `ci-former-source` | ok: depth 34, 174458 distinct states, 497s |
| `neg-left-never-settles` | ok: violates LeftGatesSettle, 433s |
| `ci-former-left` | ok: depth 39, 189650 distinct states, 475s |
| `neg-former-late-report` | ok: violates PrimarySource, 293s |
| `ci-gates-left` | ok: depth 27, 61539 distinct states, 363s |
| `ci-giveup-mute-down` | ok: depth 35, 243346 distinct states, 435s |
| `neg-left-over-marker` | ok: violates ListlessHoldsKept, 82s |
| `ci-gates-left-back` | ok: depth 35, 532511 distinct states, 1246s |
| `ci-giveup-mute-again` | ok: depth 24, 263795 distinct states, 1301s |
| `ci-former-lost` | ok: depth 41, 892756 distinct states, 2109s |
| `ci-decided-then-left` | ok: depth 39, 134181 distinct states, 312s |
| `ci-giveup-mute` | ok: depth 27, 320511 distinct states, 2262s |
| `ci-giveup-left` | ok: depth 31, 39201 distinct states, 85s |
| `ci-left-in-flight` | ok: depth 40, 177007 distinct states, 633s |
| `neg-give-up-found` | ok: violates GiveUpOnlyLost, 6s |
| `neg-ack-on-lone-copy` | ok: violates AckedOnMinLive, 9s |
| `neg-give-up-candidate` | ok: violates GiveUpOnlyLost, 12s |
| `neg-give-way-unclean` | ok: violates PrimarySource, 18s |
| `neg-give-up-not-stopped` | ok: violates GiveUpOnlyLost, 10s |
| `neg-forget-doubt` | ok: violates NothingCommittedDropped, 31s |
| `neg-unfound-disproved` | ok: violates PrimarySource, 22s |
| `neg-restart-no-ask` | ok: violates PeeringSettles, 38s |
| `ci-sources-torn` | ok: depth 32, 9875 distinct states, 38s |
| `neg-full-no-source` | ok: violates FoundRecovered, 43s |
| `ci-full-source` | ok: depth 29, 6168 distinct states, 51s |
| `neg-lost-replay-clears` | ok: violates NothingCommittedDropped, 56s |
| `neg-lost-counts` | ok: violates NothingCommittedDropped, 52s |
| `ci-unfound-disproved` | ok: depth 36, 31390 distinct states, 115s |
| `neg-write-on-unfound` | ok: violates HeldWritesOrdered, 125s |
| `ci-unfound-doubt-beside-lost` | ok: depth 25, 77104 distinct states, 205s |
| `ci-parks` | ok: depth 30, 67024 distinct states, 181s |
| `ci-rot-every-copy` | ok: depth 28, 87195 distinct states, 261s |
| `neg-revert-non-whole` | ok: violates GiveUpKeepsImage, 150s |
| `neg-doubt-in-memory` | ok: violates NothingCommittedDropped, 241s |
| `neg-skip-past-give-up` | ok: violates NothingCommittedDropped, 370s |
| `neg-doubt-reached-only` | ok: violates NothingCommittedDropped, 449s |
| `neg-replay-forgets-drops` | ok: violates NoStranded, 278s |
| `ci-lost` | ok: depth 23, 134391 distinct states, 261s |
| `neg-source-unproven` | ok: violates ReadsAcked, 270s |
| `ci-sources-lister` | ok: depth 34, 121401 distinct states, 302s |
| `ci-sources-move` | ok: depth 28, 127849 distinct states, 303s |
| `ci-parks-lost` | ok: depth 29, 167600 distinct states, 347s |
| `ci-full-source-restart` | ok: depth 31, 198380 distinct states, 424s |
| `ci-sources` | ok: depth 26, 388242 distinct states, 850s |
| `neg-unfound-ahead` | ok: violates PrimarySource, 463s |
| `ci-lost-fill-source` | ok: depth 31, 279292 distinct states, 620s |
| `neg-replay-clears-later-list` | ok: violates ReadsAcked, 673s |
| `ci-sources-lister-one` | ok: depth 34, 289589 distinct states, 808s |
| `ci-giveup-lose-lost` | ok: depth 37, 208926 distinct states, 480s |
| `ci-lost-image-upto1` | ok: depth 36, 376386 distinct states, 916s |
| `ci-lost-image` | ok: depth 37, 261552 distinct states, 647s |
| `ci-lost-image-in1` | ok: depth 35, 289477 distinct states, 763s |
| `ci-giveup-revert` | ok: depth 32, 484026 distinct states, 929s |
| `ci-unfound-ahead` | ok: depth 32, 623626 distinct states, 1395s |
| `ci-giveup-restart` | ok: depth 38, 561295 distinct states, 1215s |
| `ci-giveup-stopped` | ok: depth 30, 856165 distinct states, 1783s |
| `neg-recover-no-source` | ok: violates MergesOnKept, 879s |
| `ci-giveup-two-chunks` | ok: depth 30, 593318 distinct states, 1648s |
| `ci-lost-two-blocks` | ok: depth 28, 903964 distinct states, 1579s |
| `neg-map-on-replay` | ok: violates NoStranded, 1246s |
| `ci-giveup-lose` | ok: depth 34, 835144 distinct states, 1796s |
| `ci-giveup-found-lost` | ok: depth 33, 268807 distinct states, 734s |
| `ci-giveup-lost` | ok: depth 36, 381117 distinct states, 823s |
| `ci-giveup-lost-blocks` | ok: depth 36, 381117 distinct states, 863s |
| `ci-giveup-removed` | ok: depth 29, 596339 distinct states, 854s |
| `ci-giveup-removed-in2` | ok: depth 29, 1334398 distinct states, 1905s |
| `ci-giveup-removed-later` | ok: depth 29, 396574 distinct states, 499s |
| `ci-giveup-restart-before` | ok: depth 36, 234063 distinct states, 525s |
| `ci-giveup-two-chunks-later` | ok: depth 26, 146131 distinct states, 326s |
| `ci-giveup-two-chunks-other-first` | ok: depth 30, 593318 distinct states, 1521s |
| `ci-giveup-window` | ok: depth 32, 262373 distinct states, 584s |
| `ci-lost-dropped-listed` | ok: depth 22, 146021 distinct states, 273s |
| `neg-give-up-keeps-activated` | ok: violates GiveUpKeepsHeld, 22s |
| `neg-give-up-skips-silent` | ok: violates GiveUpKeepsHeld, 13s |
| `neg-give-up-wipes-lost` | ok: violates GiveUpKeepsHeld, 30s |
| `neg-lost-dropped-returns` | ok: violates ReadsAcked, 167s |
| `neg-skip-past-found` | ok: violates NothingCommittedDropped, 465s |
| `ci-giveup-restart-back` | ok: depth 41, 1229182 distinct states, 2053s |

## The suggested fixes as I ran them

A sketch to show that the rules work, not reviewed code; it has no spec change and no plant.

```diff
diff --git a/internal/chunkstore/keep.go b/internal/chunkstore/keep.go
index 1fe54b44..8c02db4e 100644
--- a/internal/chunkstore/keep.go
+++ b/internal/chunkstore/keep.go
@@ -127,6 +127,8 @@ func keep(e *PGEntry, replies []peerReply, all []replyChunk, dst []keptChunk, pl
 			return j >= 0 && (leftOff(&g[j].ChunkPeer, k.kept) || isImage(&replies[i], &g[j].ChunkPeer, k.kept, replies[i].disk == own, plant))
 		}
 		one := chosen(e, replies, k, off, plant)
+		k.unfound = k.unfound || k.kept != 0 && !plant.neverUnfound && !slices.ContainsFunc(g, func(c replyChunk) bool { return upIn(e, replies[c.reply].disk, e.Interval) && off(c.reply) && one(c.reply) })
+		dst[len(dst)-1] = k
 		for i := range replies {
 			r := &replies[i]
 			if !upIn(e, r.disk, e.Interval) {
@@ -160,22 +162,24 @@ func keep(e *PGEntry, replies []peerReply, all []replyChunk, dst []keptChunk, pl
 // none is chosen yet, and the primary's is, or the first holder's in member order where the primary holds none.
 func chosen(e *PGEntry, replies []peerReply, k keptChunk, off func(int) bool, plant replicaPlants) func(int) bool {
 	given := e.unfoundGivenUp(k.chunk)
-	if given == 0 || k.kept == 0 || plant.everyCopyKept {
+	if given == 0 || k.kept == 0 || intervalOf(k.kept) > given || plant.everyCopyKept {
 		return func(int) bool { return true }
 	}
 	var newest uint32
-	first, at := -1, len(e.Members)
+	first, at, vouched := -1, len(e.Members), false
 	for i := range replies {
 		if m := slices.IndexFunc(e.Members, func(m Member) bool { return m.Disk == replies[i].disk && m.Mark == MarkUp }); m >= 0 && off(i) {
+			// A disk that answers lost may have lost the list that the decision it names gave it.
 			newest = max(newest, replies[i].decided)
+			vouched = vouched || vouches(&replies[i], plant)
 			if m < at {
 				first, at = i, m
 			}
 		}
 	}
-	stands := newest > given && !plant.copyChosenAgain
+	stands := (newest > given || slices.ContainsFunc(replies, func(r peerReply) bool { return r.decided > given })) && !plant.copyChosenAgain
 	return func(i int) bool {
-		return stands && replies[i].decided == newest || !stands && i == first
+		return stands && newest > given && replies[i].decided == newest && (vouches(&replies[i], plant) || !vouched && i == first) || !stands && i == first
 	}
 }
 
diff --git a/internal/chunkstore/replica_recover.go b/internal/chunkstore/replica_recover.go
index d1e6a73d..dfe279b3 100644
--- a/internal/chunkstore/replica_recover.go
+++ b/internal/chunkstore/replica_recover.go
@@ -699,6 +699,11 @@ func (r *Replica) recoveryAsked(ctx *core.Context, ev *core.Event, rd *Read, out
 	if r.st.Sessions().Next == 0 && r.parkSessions(ctx, ev, PoolChunk{rd.PG.PG.Pool, rd.Chunk}, 0, out) {
 		return true
 	}
+	if g := e.unfoundGivenUp(rd.Chunk); g != 0 && r.st.Decided(rd.PG.PG.Pool, rd.PG.PG.Index, uint32(len(r.table.pool(rd.PG.PG.Pool).PGs))) <= g && r.st.Newest(rd.PG.PG.Pool, rd.Chunk) < MakeVersion(g+1, 0) {
+		rp := Response{Kind: KindReadReply, Status: StatusMissing}
+		r.answer(ctx, ev.Peer, rd.ID, &rp, core.NoBuf, out)
+		return false
+	}
 	if ix := r.st.Index(); ix == nil || listedIn(ix, rd.PG.PG.Pool, rd.Chunk) != 0 || r.st.lostAfter(rd.PG.PG.Pool, rd.Chunk) && !r.plant.sourceOverGap || downIn(e, r.cfg.Disk) && (!r.st.Full() || r.st.LoggedAbove(rd.PG.PG.Pool, rd.Chunk)) {
 		rp := Response{Kind: KindReadReply, Status: StatusMissing}
 		r.answer(ctx, ev.Peer, rd.ID, &rp, core.NoBuf, out)
diff --git a/internal/chunkstore/store_peer.go b/internal/chunkstore/store_peer.go
index 901dfa76..73975846 100644
--- a/internal/chunkstore/store_peer.go
+++ b/internal/chunkstore/store_peer.go
@@ -388,8 +388,13 @@ func (s *Store) unbroken(pool core.PoolID, c core.ChunkID) bool {
 	}
 	last := max(ch.Version, MakeVersion(in, 0))
 	var open *disklog.Entry
+	var writer uint64
 	for _, i := range s.heldOf(PoolChunk{pool, c}) {
 		e := &s.held[i].entry
+		if open != nil && open.Kind == disklog.EntryWriter && s.held[i].lsn != writer {
+			return false
+		}
+		writer = s.held[i].lsn
 		switch {
 		case open == nil && (e.Kind != disklog.EntryWriter || e.Version != last+1):
 			return false
```

## Left

- Checks: none: every check listed above finished.
- The coordinator's seed needs an issue and a fix of its own, and so does the second seed named there.
- F1 to F4 are shown by Go tests, none in TLC; what I say of the spec is read.
- Not run: `cmd/rock-solid` whole, `fault-cost.sh`, `pathcost.sh`, and the author's other 50 seeded tests, which the brief does not ask for.
