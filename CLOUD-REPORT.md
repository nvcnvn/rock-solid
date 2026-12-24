READY: a write that waits stops only its own placement group's writes (#503). One limit stays: in a pool that was split before the mount started, it still stops that pool's writes.

# cloud/pgwindow

Base: cloud/base-stack4-c (17fb3df3). A note was in the mailbox (15:00, about #516); it is answered in part 5.

| Branch | What |
| --- | --- |
| cloud/pgwindow, first commit | commit 099a6ba0 of cloud/sweepvols-b, the swarm run's half of #503, picked (one conflict, two fields side by side) |
| cloud/pgwindow, second commit | the fix: model, code, tests, docs |
| cloud/pgwindow, third commit | the new configurations' rows in model-times.tsv, corrected |
| cloud/pgwindow-516 | one commit on the second: a test that **fails**, as it shows #516. Do not gate it before #516 is fixed |
| cloud/pgwindow-wip | the first milestone, to delete |

The fix says "Part of #503", not "Fixes", because of the limit above. Whether that closes the issue is yours to say.

## 1. The proposal, judged
The cause in cloud/sweepvols-b's report is right. Its proposal is not what I built. It counts the oldest write over the group in the client's table and has the disks stop marking
the groups that one split from. That changes what a node does with the same message: an **older node** beside a newer mount would still mark them, and after a split
the other half's waiting write would be answered `Stale` and lost with no error. It would need a new message form and a finalized upgrade.

**What I built:** the client counts over the group *as its pool was made*. Every group a disk may mark lies inside that one, so the disks' rule stays right as it is. A table with `Split` 0 gives
the count, and the client keeps it across later splits. Read: pg_count can only double (`Pool.Change`), `Split` is set only then and carried on (`compute`), and no code removes a pool.

**The limit:** a table says that a pool split, not from how many groups. A client whose first table is of a split pool counts over the whole pool, so it stalls there as today. To lift it, the table has to carry the
count the pool was made with, as a new form after the format level. That is the follow-up I propose; I did not start it.

## 2. What it must keep
- **A write lands once.** The spec already trims one write at a time and only once its client heard it, so it allows any grouping that covers no other write. New: ci-trim-split (a split among trims and resends), ci-trim-halves
  (a new primary) and ci-trim-halves-refill (a move to a disk with no trims). neg-trim-counts-half and neg-trim-counts-first are the two ways to count over too little; both break `StaleOnlyHeard`.
  My first refill plan passed over 1,849 states because its move could never happen. I found that by asking TLC for a state after the move, and replaced it; the new one reaches it.
- **Each plant loses a write in Go too** (`oldestInHalf`, `madeAsFound`): in the scripted tests and within 20 seeds of the new run TestAMountsWritesLandOnceAcrossSplits (the real client on real disks, two splits, one disk and the mount learning of a split late, lost sends, late copies).
- **Client and primary with tables from either side of a split:** the group as made is the same in both. Run, in that seeded test.
- **Memory (read).** A disk keeps at most 4,096 entries for each session and group it is a member of, and one mark, as before, so a chunk still fits its recovery frame. With thousands of groups the bound for each does not move.
- **What else counts by `Oldest` (read).** The purger's and the sweep's clients are the same `Client` and gain the same. A new session, a restarted or adopted mount has a new incarnation or higher numbers, so new keys.
  A fence removes a session's entries by session. The metadata client's own `Oldest` has no window, so it cannot stall this way.

## 3. Mixed versions
No message, disk record or rule of a node changes: in `resend.go` and `wire.go` only comments do. An old mount beside a new node names an older write than it needs to, which is safe. A new mount beside an old node names one the old node's wide mark is right for.
Run as evidence: all 118 epoch conformance traces (seeds 0 to 39, and 10 from 360670682) are byte for byte the same on the base and on this branch.

## 4. Checks
All Go runs are on the final Go code. After them only a TLA+ definition was laid out anew, the refill configuration made smaller and time rows added.

| Check | Result |
| --- | --- |
| The report's test, now TestAWriteThatWaitsHoldsUpNoOtherPGsWrites | passes; the same client run past the window asserts both halves: other groups go on, the stopped one still waits at 4,096 |
| heldDraw(5) and heldDraw(6), seeds 0 to 23 | 48 of 48 pass. On the base's client, with the run's half in: node 6 seeds 7, 9, 10, 19 fail; 0 and 11, run beside them, pass |
| scripts/lint.sh, MODEL_GATE_BASE at the base | passes on the last commit before this report, 6 min 9 s; the vulnerability check: ran |
| Every test of the packages that import chunkstore | pass: chunkstore 3,417 s (2 CPUs), storetest 18 s, fsclient 1,359 s, node 855 s, cmd/rock-solid 420 s, meta 167 s, driver/uring 102 s, loop/looptest 80 s, ops, frontend/fuse, and sim/seeds |
| 200 fresh seeds each from 886694900 | pass: TestReplicatedWritesSurviveFaults, its InTwoPools and OnASmallMemberDisk, TestAClientKeepsItsRequestIDRules, TestAMountsWritesLandOnceAcrossSplits, TestP7SplitsAPoolWithWritesInFlight |
| 100 fresh seeds each from 886694900 | pass: TestChunkClientsWriteAcrossPrimaryChangesAndAFence, TestChunkClientsNextHolderOnAnOldTable, TestNoChunkOfADeletedVolumeOutlivesItsSweep, TestTheSwarmRunKeepsItsInvariants, TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles, TestMountsWriteBackUnderTheLeadersGrants, TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes, TestTheTruncateRunKeepsItsInvariants |
| Resend conformance | passes: seeds 0 to 39, and 20 from 489540300 |
| Resend plants, 20 seeds from 489540300 | 7 of 8 caught. `noWatermark` is not, on any of them; 3 seeds compared give the same traces on the base, so that is not this change. TestATrimmedWriteSentAgainIsStale catches it |
| The other epoch traces | not put to TLC: they equal the base's (part 3) |
| New configurations | ci-trim-split 713,478 states, ci-trim-halves 239,787, ci-trim-halves-refill 1,099,797 (1,424 s with 2 workers beside other runs); both negatives fail as they must in 13 and 7 s |
| Older trim configurations on the new text | pass: ci-resend-trim and ci-resend-fence-trim, each with its -in2 and -after2, and ci-split; neg-resend-no-watermark, -trim-on-answer and -fence fail as they must. The other epoch configurations were not run: the gate will, as epoch.tla changed |
| scripts/pathcost.sh --check epoch; scripts/fault-cost.sh | pass, no row out of its margin, no write lost |
| Allocations | none in the client's write and read. The write benchmark reads 1,380 ns on the base and 2,008 here, and by its profile that is the simulated pool's fill (80% of it), not the client: the new step is 0.5% |

## 5. #516: it happens, with the real client
internal/driver/tcp/resend_test.go on cloud/pgwindow-516: the real client and the real TCP driver on loopback, the link broken once. With 31 MiB out, every write is answered within 30 ms.
With 34, 40, 64 and 100 MiB out, none was in 15 s (the committed test takes 31 and 40, and looks for 3 s). Each new link ended with `queue_full`, and the storage node took nothing again.
Its commit message says such writes hang until the mount is restarted; that is what I conclude, the run shows 15 s.

**Where a bound goes:** numbering (`Client.number`) is now apart from `pump`'s send loop. A bound on the bytes on their way to one node belongs in that loop: a write that is due and does not fit stays unsent. It already counts as unanswered, so the oldest one named stays right.

## 6. Meeting points
Tried with git merge-tree, against the base's own conflicts:
- **cloud/sweepvols-b:** `client.go` merges, and the merged tree passes the client, sweep and punch tests (75 s). Only the picked commit's two fields in swarm_jobs_test.go conflict; drop one of the two copies. `DropPunch` stays right: the punch sent after a dropped one is of the same chunk, so of the same group.
- **cloud/keepbuild:** the same two fields, nothing else of mine.
- **cloud/base-lostrecord3, review-lostrecord3, roomcut:** no conflict.

## 7. Left
- The pool's made count in the table (part 1), and #516's fix.
- `scripts/model-times.tsv`: the new configurations' times are scaled from this machine's by ci-resend-trim's row, not a hosted runner's. ci-trim-halves-refill, at about 920 s of the hosted 2,000, is the one to watch; its 600 s on the M4 Pro were not measured.
- The client still walks its writes in flight for each write it numbers or sends, fine for dozens. With thousands waiting in many stopped groups it would cost time; I did not measure that.
- Not run: the other seeded tests of fsclient and node on fresh seeds, beyond their packages' own.
