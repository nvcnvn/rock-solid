LAND, as on cloud/base-batch1225x, whose repair of finding 1 holds; not as on cloud/base-batch1225v
rule: LAND

# Review of the lost records and give-ups (#405, #419), last round

Base: `cloud/base-batch1225v` at `0c3fc562d`. There finding 1 blocks. It is repaired on `cloud/base-batch1225x`, where the code of the
other three commits is the same (compared). Findings 2, 3 and 5 go to a lane of their own and 4 to #337's, as the mailbox says. **Finding 6 is new
to the coordinator, is on main too, and has no owner.**

Mailbox: one note found (11:25). It asked for the judgement below and to end long checks that cannot change a verdict. I did both.

## The repair, `973e6682b` "a disk that lost the first blocks of a write says so", against its parent

The rule is now `lsn != at`: the first blocks lie in the writer's own record.
- **Sound for every way an entry is logged again.** The store logs one entry again at a time and sends the next only once that one is durable
  (`relogHeld`, `relogResolved`), so a writer and its blocks never meet in a new record. They share one only if they did at first, and then nothing lay between them. A
  later gap shows in the block numbers, and a missing version in the version numbers (read).
- Run: 4,000 random histories of undecided writes logged again, with records lost, stalled checkpoints and one to three restarts, first seed 77410000
  (`TestReviewWhatIsWholeAfterEntriesLoggedAgainIsWhole`). 63 copies were reported whole past a lost record. One was wrong, by finding 6, where this rule is not asked.
  On the old rule the scripted test and 1 seed in each of two thousands fail.
- Run: the commit's own tests, and on its own tip and on the base's every test of the package named for a loss, a give-up, a doubt or a proof; the random histories of
  `TestAVersionReportedWholePastLostRecordsIsWhole`, 1,000 from 733120000. All passed.
- **Nothing rests on the looser rule.** No test or row of `model-rules.tsv` asks for the next record. The spec takes a version as one step.
- NIT, the price: at the default settings a write of 4 MiB sent alone is never proven, as its writer's entry fills a record of its own; 2 MiB and less still are
  (`TestReviewWhichSizesOfWriteAreProven`, run). When every disk is past a lost record, a whole chunk written after it is unfound after the first give-up though a copy is
  sound, and the second takes the primary's. `give-up.md` could say so where it says that no second give-up is needed.

Nothing is fixed here. The tests that show findings are in
`internal/chunkstore/review_lost6*_test.go`: nine scripted tests that fail on this base on purpose, and random runs. Do not land them as they are.
The harness changed in one place: `rcluster.publish` leaves out nodes that are down, and `off` holds nodes that hear of no newer table.

Replay of any finding: `go test ./internal/chunkstore -run '<test>' -v`.

## Findings

**1. BLOCKING on `1225v`, repaired on `1225x`. A disk that lost the first blocks of a write still says it holds it whole, once the store logged the writer's entry again.**
`internal/chunkstore/store_peer.go:399` (`Store.unbroken`), `TestAWriterLoggedAgainHidesNoLostFirstBlocks`, run.
- The store logs an undecided write again, entry by entry, oldest first, once a replay window (64 MiB) of other writes followed it. The
  writer's entry goes first. If the next record, with the first blocks, has rotted, it cannot be read, so it stays where it is.
- After a restart `hold` keeps the writer's later copy. The rule asks only that the next entry lies no later than one record after the writer
  (`lsn > at+1`). The writer now lies far behind it, at LSN 77 in the test, with the lost record at 4 and the blocks found at 5. The test passes.
- What a user sees: the disk is left off the list, though two healthy disks hold the write and nobody gave anything up. When it leads, the start
  of the range reads as it was before the acknowledged write, with no error. It is the last round's F1 by another way.
- Reach: a disk that restarted, whose group stays undecided while the disk's other groups write 64 MiB, one bad sector, and a second restart. A group that
  waits for a give-up is in that state for hours.
- **Worse than main:** on `origin/main` and on `4ef702f5a` the same test passes; the disk reports the chunk in doubt and is refilled.

**2. FOLLOW-UP. An ordinary restart makes a chosen copy unfound with every disk up, and the next give-up may take the other copy.**
`internal/chunkstore/keep.go:192` (`chosen`), `TestTheChosenCopySurvivesADecisionOnlyOthersPersisted` and
`TestHealthyChosenCopiesCountThoughOnlyAnotherDiskPersistedTheLastDecision`, run.
- Disk 2's copy is chosen and read as 14; disks 1 and 3 are not refilled yet. An interval starts, disks 1 and 3 persist its decision, and disk 2 restarts
  before its own is durable. The newest decision is then one that only listed disks know, so disk 2 no longer counts. The chunk is unfound, though
  no disk is off and none lost anything.
- One more give-up takes the primary's copy. If disk 1 leads, the block reads 11 after clients read 14, though nobody wrote.
- The same rule drops two healthy, refilled copies when only a new member, or a disk now past a lost record, persisted the last decision.
- `docs/design/give-up.md` says the next give-up "takes that same copy". That is not so. The operator's guide says to bring a disk back that is off; none is.
- A decision whose interval never activated was never served, so it need not outrank one that was.
- Not worse than main, which cannot give such a group up at all.

**3. FOLLOW-UP. A disk listed for the chosen copy drops off the list at a restart, and two different copies stay.**
`internal/chunkstore/store_peer.go:622` (`Persist`), `TestADiskListedForTheChosenCopyStaysListedPastARestart` and, in a cluster,
`TestAReturnedDiskListedAheadServesNoOtherCopy`, run.
- Disk 3 went off with a write that only it held, and left the group. Disks 1 and 2 lost records, and two give-ups chose disk 1's copy. Disk 3 comes back
  as a member. It is listed, because its copy was not chosen, but the list is written as an "ahead" entry, since it holds a later write.
- An ahead listing ends at the next restart, once replay dropped the later write. If that comes before the refill, disk 3 lists nothing and names the newest decision,
  so it counts as a holder of the chosen copy. The block reads 11, 14 or 11 as the primary moves, with no error and for good.
- The spec has the same step (`Ahead` in `epoch.tla`), and no give-up plan has a disk with a later write, so TLC does not meet it.
- Not worse than main.

**4. FOLLOW-UP, with #337. A torn write behind a lost record is now "proven" whole, and hides an acknowledged copy that no give-up brings back.**
`Store.unbroken` and the revert, `TestATornWriteBehindALostRecordIsNotProvenWhole` and `TestAGiveUpPrefersAProvenAcknowledgedCopyToATornOne`, run.
- Disk 1 has a torn, never acknowledged version 2 behind a lost record. Disk 2 holds the acknowledged version 1 whole and proves it. Peering keeps
  version 2, whose block fails its checksum. The block stays unfound after one, two and three give-ups, also with disk 2 leading.
- So the answer to question 6 is yes, in two places. `unbroken` calls the torn version whole, where main doubts it (the first test passes there). The revert keeps
  it too: with the plant `proofIgnored` the block stays unfound all the same, so a change of `unbroken` alone does not help. It gives errors, never wrong
  data, and disk 2 keeps its bytes. Fix it with #337.

**5. FOLLOW-UP, known. The case the author leaves open is real: 14, then 11, with no error.**
`internal/chunkstore/keep.go:200` (`knowsChoice`), `TestAFormerDiskWhoseChoiceNeverActivatedServesNoOtherCopy`, run.
- It needs, in this order: a decision that one disk alone persisted, that disk out of the group, another copy chosen and read, and the disk with that copy gone before the
  refill ends. How often random runs meet it is under Checks.
- Nothing tells an operator: reads answer OK, and scrub checks each copy against its own checksums (read, not run).

**6. FOLLOW-UP, new, on main too. A middle part of a write that was logged again and then lost goes unseen, and the disk reports the write whole.**
`internal/chunkstore/store_peer.go:469` (`noteLost`) and `store.go`, `gateHeld`; `TestAMiddlePartLoggedAgainAndLostIsNotWhole`, run on `1225v`, `1225x`, `4ef702f5a` and `origin/main`: it
fails on all four.
- An undecided write lies in several records. The store logged the writer's entry and the first parts again, a checkpoint passed their first records, and the last part has not had its
  turn. The new record of a middle part rots, and the disk restarts.
- Only a chunk named after the lost record is doubted. Here nothing after it names the chunk, as the last part lies far before it. `gateHeld` takes a version as whole
  once it finds its last entry, and does not look for a gap.
- What a user sees: the disk says "whole", so it is not refilled, and once decided the middle of the range reads as it was before the acknowledged write, with no error.
- A direction, not tried: past a lost record, ask `unbroken` of every chunk replay still holds entries of, not only of those named after the record.

## The six questions

1. Two members with different bytes: findings 2 (after one more give-up), 3 and 5.
2. `unbroken`: finding 1 by a record logged again, and 4; beside it finding 6. Writes over more than two records, checkpoints, refills and slot writes held in random histories.
3. The marker that ends no doubt: no lasting cost found. With and without the rule a disk doubts the chunk at each start until a checkpoint passes the lost record,
   and at none after (`TestReviewHowLongADoubtLasts`, run). That it answers lost at each start until then is older than this rule.
4. A cluster without losses: the traces of 100 resend runs and 63 primary-change runs (seeds 0 to 39 and 60 from 45100000) are byte-identical on `4ef702f5a` and here: every
   message, disk write, decision and refill. By reading, `choosing` returns 0 for a group with no give-up, and a primary's report grows by 4 bytes for each group it leads.
5. Model against code: the spec has no log positions, so it sees neither finding 1 nor 4. `FoundWhereHeld` and `HolderStaysOff` excuse every chunk given up, and
   `ChosenCopyStays` ends at the next give-up, so finding 2 passes TLC by design. Finding 3's step is in the spec, but no plan reaches it (read, no TLC run of it).
6. Yes, see finding 4.

## Checks

On `0c3fc562d` with my tests added, unless said. 4 shared CPUs, so times are upper bounds.

| Check | Result |
|---|---|
| `internal/ops`, `disklog`, `chunkstore`, `node` whole, before my tests were added | passed: 1, 479, 2,970 and 755 s |
| TLC, the give-up, former, full, lost, unfound and doubt configurations | 70 of 92 passed; 22 not finished, below |
| TLC, 20 others drawn at random | 16 passed; 4 not finished: `neg-resend-fence`, `ci-edits-reorder`, `ci-resend`, `ci-maint-return-primary-live` |
| conformance: scripted, resend and primary-change runs, seeds 0 to 39 | passed, 1,761 and 710 s |
| the same, 20 fresh from 918273000 | 19 of 20 of each passed. Seed 918273017 fails in both, "no step for line 8", `persisted`. **It fails the same on `4ef702f5a`** |
| `TestAVersionReportedWholePastLostRecordsIsWhole`, 1,000 from 730512000 | passed, 283 s |
| `TestGiveUpsUnderFaultsLoseOnlyWhatIsLost`, 1,000 from 611407000 | passed, 1,666 s |
| `TestRotAmongFaultsIsRepairedOrTrulyLost`, 1,000 from 588213000 | passed, 612 s |
| `TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost`, 1,000 from 402977000 | passed, 448 s |
| `TestAMemberRestartingPastALostRecordLosesNoWrite`, 1,000 from 377145000 | passed, 954 s |
| `disklog`'s `TestDamagedSegmentHeadersNeverLoseARoundUnseen` and `TestRotAndPowerCutsAreToldApart`, 1,000 each from 295011000 and 281044000 | passed |
| `TestStickyBadRegionsOnSlotDisksAreRepaired`, 200 from 266031000 | passed |
| random intervals after a choice, no write: 3,000 from 640500000 | the block never changed: finding 5 is rare. 1,031 left it unfound at some point, disks being off |
| the same with writes, full logs and lost records: 1,500 from 812300000 | the block never changed; 541 left it unfound at some point |
| histories on a slot disk, a quarter of the writes whole chunks: 1,000 from 730900000 | no wrong copy. At seed 730900937 the store refuses to open ("log corrupt at LSN 30"), and so on `4ef702f5a` |
| `scripts/lint.sh` on the final tests | passed (vulnerability check as this network allows) |

Replay of the conformance failure: `RUN='TestConformResendSeeds' FIRST=918273017 COUNT=1 scripts/conform.sh`. It wants an owner, as it is the base's.

## Not checked

- 22 give-up and lost configurations, ended as the note allows: `ci-former-lost`, `ci-giveup-found-lost`, `-left`, `-lose`, `-lost-blocks`, `-lost`, `-mute-away`, `-mute`,
  `-removed-in2`, `-removed-later`, `-removed`, `-restart-back`, `-restart-before`, `-two-chunks-later`, `-two-chunks-other-first`, `-window`, `ci-lost-dropped-listed`,
  `neg-give-up-keeps-activated`, `neg-give-up-skips-silent`, `neg-give-up-wipes-lost`, `neg-lost-dropped-returns`, `neg-skip-past-found`. The author reports these groups passed on the same spec.
- `TestRotAmongFaultsOnSlotDisksIsRepairedOrTrulyLost` was stopped before its end, and `TestAVoterHaltedOnALostLogIsReplacedAcrossFailovers` not started.
- On `cloud/base-batch1225x` only what the section on the repair names. The rest of that base I did not review.
- `pathcost.sh` and `fault-cost.sh`; whether a scrub would show two different copies (read only).
