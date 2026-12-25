RUNNING. So far: DO NOT LAND: a disk that lost the first blocks of a write still says it holds it whole (finding 1), a one-line fix; main does not do this

# Review of the lost records and give-ups (#405, #419), last round

Base: `cloud/base-batch1225v` at `0c3fc562d`. Nothing is fixed here. The tests that show findings are in
`internal/chunkstore/review_lost6_test.go` (and `review_lost6_slots_test.go`, which passes). They fail on purpose; do not land them as they are.
The harness changed in one place: `rcluster.publish` leaves out nodes that are down, and `off` holds nodes that hear of no newer table.

Replay of any finding: `go test ./internal/chunkstore -run '<test>' -v`.

## Findings

**1. BLOCKING. A disk that lost the first blocks of a write still says it holds it whole, once the store logged the writer's entry again.**
`internal/chunkstore/store_peer.go:400` (`Store.unbroken`), `TestAWriterLoggedAgainHidesNoLostFirstBlocks`, run.
- The store logs an undecided write again, entry by entry, oldest first, once a replay window (64 MiB) of other writes followed it. The
  writer's entry goes first. If the next record, with the first blocks, has rotted, it cannot be read, so it stays where it is.
- After a restart `hold` keeps the writer's later copy. The rule asks only that the next entry lies no later than one record after the writer
  (`lsn > at+1`). The writer now lies far behind it, at LSN 77 in the test, with the lost record at 4 and the blocks found at 5. The test passes.
- What a user sees: the disk is left off the list, though two healthy disks hold the write and nobody gave anything up. When it leads, the start
  of the range reads as it was before the acknowledged write, with no error. It is the last round's F1 by another way.
- Reach: a disk that restarted, whose group stays undecided while the disk's other groups write 64 MiB, one bad sector, and a second restart. A group that
  waits for a give-up is in that state for hours.
- **Worse than main:** on `origin/main` and on `4ef702f5a` the same test passes; the disk reports the chunk in doubt and is refilled.
- A fix I tried in a scratch copy: `lsn != at && lsn != at+1`. With it this test and the tests of `unbroken` pass.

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
`internal/chunkstore/store_peer.go:621` (`Persist`), `TestADiskListedForTheChosenCopyStaysListedPastARestart` and, in a cluster,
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
- So the answer to question 6 is yes: `unbroken` leans on such a disk's answer. The disk's own report is worse than on main, which doubts the chunk (the first
  test passes there). It gives errors, never wrong data, and disk 2 keeps its bytes. Fix it with #337, or have `unbroken` refuse a last version whose record nothing later vouches for.

**5. FOLLOW-UP, known. The case the author leaves open is real: 14, then 11, with no error.**
`internal/chunkstore/keep.go:201` (`knowsChoice`), `TestAFormerDiskWhoseChoiceNeverActivatedServesNoOtherCopy`, run.
- It needs, in this order: a decision that one disk alone persisted, that disk out of the group, another copy chosen and read, and the disk with that copy gone before the
  refill ends. How often random runs meet it is under Checks.
- Nothing tells an operator: reads answer OK, and scrub checks each copy against its own checksums (read, not run).

## The six questions

1. Two members with different bytes: findings 2 (after one more give-up), 3 and 5.
2. `unbroken`: finding 1 by a record logged again, and 4. Writes over more than two records, checkpoints, refills and slot writes held in random histories.
3. The marker that ends no doubt: no lasting cost found. With and without the rule a disk doubts the chunk at each start until a checkpoint passes the lost record,
   and at none after (`TestReviewHowLongADoubtLasts`, run). That it answers lost at each start until then is older than this rule.
4. A cluster without losses: the conformance runs on seeds 0 to 39 give byte-identical traces on `4ef702f5a` and here: every message, disk write,
   decision and refill. By reading, `choosing` returns 0 for a group with no give-up, and a primary's report grows by 4 bytes for each group it leads.
5. Model against code: the spec has no log positions, so it sees neither finding 1 nor 4. `FoundWhereHeld` and `HolderStaysOff` excuse every chunk given up, and
   `ChosenCopyStays` ends at the next give-up, so finding 2 passes TLC by design. Finding 3's step is in the spec, but no plan reaches it (read, no TLC run of it).
6. Yes, see finding 4.
