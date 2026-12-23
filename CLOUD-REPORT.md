# Peering in small steps (#490): checks and review of 5d17cb77e

**Verdict: FIX.** The rule itself holds: no step was lost, no old step ran, and 100 seeds of crashes, pauses, rebuilds and writes under slow loops, and 60 more with scrubs, kept every invariant. Three things stop it from landing:

1. It turns the gate red: 23 tests that pass on its parent fail, and lint refuses it.
2. One step is much longer than the documents say when the returning disk missed overwrites: a decision scans a list for each chunk. 16,000 such chunks a PG take 0.7 s and 100,000 take 24 s. The documents say half a second at 70,000.
3. What the documents call "at most one step" leaves out the work when lists become durable.

The machine has 4 CPUs and 15 GB. Times are its own, mostly with other runs beside. "Parent" is 171c4c468.

## Checks at 5d17cb77e

| Check | Result | Time |
| --- | --- | --- |
| internal/chunkstore | **FAIL**: 18 of 1,134 tests, 14 from this branch (B1) and 4 from #466. From a second run in two halves; the first, one process with other runs beside it, reached 12 GB and was killed before its end | 2,378 s and 3,321 s |
| internal/node | **FAIL**, 9 tests, all from this branch (B1) | 398 s |
| internal/loop/looptest | pass | 74 s |
| internal/sim | pass | 47 s |
| internal/chunkstore/storetest | pass | 15 s |
| internal/csi | pass | 6 s |
| cmd/rock-solid | pass | 314 s |
| scripts/lint.sh, MODEL_GATE_BASE=171c4c468 | **FAIL**: no row for the new seeded test in scripts/seed-times.tsv (B2). With a row added in a copy: pass | 16 s; 1,410 s |
| scripts/fault-cost.sh | pass, no row out of margin | 205 s |
| scripts/conform.sh, epoch seeds 0 to 5 (primaries, resend, replacement, lease) | pass | 589 s |
| scripts/conform.sh, scripted | **FAIL**: TestConformScriptedMarker makes no trace (B1). The other scripted traces pass; the marker's traces pass too once its helper waits for the list | 1,483 s; 101 s |

Plants no longer caught where their tests look, over seeds 0 to 299:

| Plant (test) | Its first seed | Caught at the tip, first seeds | Caught at the parent, first seeds |
| --- | --- | --- | --- |
| leftNeverSettles (TestALeftPGNeverSettled…) | 8 | 39: 3, 16, 17 | 32: 8, 29, 32 |
| activateEarly (…BreakTheFaultRun) | 5 | 66: 1, 12, 20 | 53: 5, 9, 12 |
| writeOnUnfound (…BreakTheFaultRun) | 184 | 1: 193 | 2: 184, 194 |
| clearNoSource (…BreakTheOracle) | 46 | **0** | 2: 46, 83 |
| mergeOnDropped (…BreakTheOracle) | 18 | 12: 2, 53, 63 | 11: 18, 24, 27 |
| editKeepsInterval (…BreakTheOracle) | 977 | 4: 69, 125, 225 | 2: 65, 76 |
| peerInOldInterval, min_live 1 (…BreakTheOracle) | 182 | 9: 33, 57, 70 | 6: 56, 57, 72 |
| fenceOnArrival (…BreakTheReadRun) | 283 | 1: 40 | 5: 31, 51, 118 |

Not plants, but seeds a test looks for: a chunk freed as every node dies (TestEveryFreedChunk…, seeds 1 to 5) in 154 from seed 6 at the tip, 152 from 2 at the parent; the peering run fills a disk (TestTheRunsDrawFullDisks, seeds 0 to 29) in 13 from 42 and 17 from 24. The rare ones, clearNoSource, writeOnUnfound and fenceOnArrival, moved by no more than chance could; clearNoSource needs a scan past seed 299 or a scripted test. memberNoAsk is still caught, at seed 919 from its first, 824.

## Findings

### B1. 23 tests of the branch's parent fail. BLOCKING, run
No product fault was found behind any of them. They assumed that a decision, its list and the activation come in one pass.

- **internal/node, 9 tests:** TestAFailedDeviceSaysWhetherItHeldData, TestOnlyTheAnswerToItsFetchSettlesAWaitingWrite, TestALostTableFetchIsMadeUpBeforeAWriteIsAcknowledged, TestThePoolsWriteLimitReachesTheReplica, TestADeviceKeepsWritingPastItsFreeSegments, TestAnIdleDiskWithAFewRunsDoesNotLookStuck, TestADeviceReportsItsDiskMembersAndReplicas, TestADeviceReportsARoundDroppedUnderNoHeader, TestDeviceFactsAllocateNothing. Their harness (internal/node/device_test.go:108) throws every timer away and its clock stands still, so the second step never comes and no PG activates. Fix: have it fire PeerTimer once nothing else is left. Tried: 8 of 9 pass; TestADeviceReportsItsDiskMembersAndReplicas then compares an age that is 1 µs more.
- **internal/chunkstore, 5 tests:** TestAWriteDroppedAfterAnUnactivatedDecisionKeptItStaysDropped, TestAWriteDroppedAfterAnUnactivatedDecisionStaysDroppedBeforeItsRefill, TestImageOverMarkerRevivesTheDroppedWrite, TestAPGThatLeavesWithTheDecisionInFlightLeavesTheWriteDropped, TestConformScriptedMarker. Their helpers (marked_test.go:33, marked_left_test.go:153) go on once disk 1 has decided; its list now goes to the log one pass later, so they end the interval before it does. Fix: wait for `Persisting() > 0` as well. Tried: all 5 pass.
- **TestABlockThePrimaryMapsDuringItsBaseReadIsNotListedLost** (repair_check_test.go:149): a PeerTimer from peering's one-second retry stays armed after the activation, `settle` waits for it, and the first scrub has then passed before the test damages the block. Suggested, not tried: damage it before the first scrub.
- **TestRotOnAnotherChunksEarlierRecordExcusesTheVersionDroppedBehindIt** (rot_faults_test.go:780): disk 2 still holds the write whole after its replay, and the decision rightly keeps it. The run no longer damages what it means to.
- **TestPGsPeerThoughTheirAnswersOrListsTogetherPassALinksQueue**, its case "replaced disk, lists whole" (peer_link_test.go:73): the case must stay stopped, to show that lists have to go in parts. One decision a pass now spreads the lists, no link closes and every PG activates. Suggested, not tried: fewer PGs with longer lists.
- **Seeds to move, 6 tests:** TestALeftPGNeverSettledBreaksItsInvariant, TestEveryFreedChunkIsInAStoppedDisksList, TestTheRunsDrawFullDisks, TestPlantedPeeringBugsBreakTheFaultRun, TestPlantedPeeringBugsBreakTheOracle and TestPlantedReadBugsBreakTheReadRun. The table above has the seeds.

Replay: `go test -count=1 -run '^<name>$' ./internal/node` or `./internal/chunkstore`.

**Not from this branch:** TestAMemberDeadAcrossAFailoverIsMarkedDownOnItsPrimarysReport, TestARecoveryAckCarriesAFreshFill, TestARefillOnADiskTwoPoolsShareCompletesWhileBothAsk and TestHeldWritesAreOrderedAgainOnlyIfNoOtherPrimaryLed fail on 171c4c468 too and pass on f5511486, so they come from #466.

### B2. Lint refuses the branch. BLOCKING, run
scripts/seed-times.tsv has no row for TestPeeringOnASlowNodeEndsAfterARestart. The file is sorted: a row at its end fails gate-branch-test.sh.

### B3. A decision takes time with the square of the overwritten chunks. BLOCKING for what the documents promise, run
`isImage` (keep.go:165) searches the member's whole image list for each chunk whose newest version the member lacks, and that list has an entry for each chunk it holds clean. The activation does the same with the primary's own list (replica_peer.go:617). Both scans are older than this branch, but its limit of one step rests on them. The longest pass, one PG, three copies, one disk back (up to 100,000 with nothing else running; the decision's pass also reads the last page):

| Chunks a PG | Overwritten while away | Decide | Decide, both scans replaced by a lookup | Activate |
| --- | --- | --- | --- | --- |
| 16,000 | all | 0.67 s | 0.06 s | 0.04 s |
| 100,000 | none | 0.21 s | 0.23 s | 0.06 s |
| 100,000 | one in 10 | 2.6 s | 0.30 s | 0.16 s |
| 100,000 | all | 24 s | 0.37 s | 0.31 s |
| 100,000 | half, the returning disk leads | 30 s | 0.36 s | 4.1 s (0.30 s with the lookup) |
| 500,000 | none | 1.4 s | 1.5 s | 0.46 s |
| 500,000 | one in 100 | 9.5 s | | 0.77 s |
| 500,000 | all | not run, about 10 min by the square | 1.9 s | 1.9 s with the lookup |

So half a second is reached near 14,000 chunks a PG if all were overwritten or deleted, not 70,000, and #490's endless peering is back above that. Chunks created while the disk was away cost nothing extra. The branch's own test cannot see it: `slowPeering` charges a decision a fixed cost a chunk.

- Failing test: TestReviewADecisionGrowsWithItsChunks (8 times the chunks, 60 times as long). It passes with the lookup.
- Table: `REVIEW_N=100000 REVIEW_EVERY=1 REVIEW_AWAY=3 go test -v -run TestReviewLongestPass ./internal/chunkstore`.
- Fix: look images up in a map or with a cursor (both lists come in the same order), search `own` by halves (it is sorted), and measure the limit in epochs.md and #496 again with overwritten chunks.

### B4. The time spent when lists become durable is not a step. MINOR, run
A list's completion has the index take the whole list and settles each of its chunks (store.go:1437 to 1477), for every list whose last record the round held. 5 to 8 lists of 1,000 chunks, or 2 of 5,000, ended in one pass; at 100,000 chunks one alone took 0.17 to 0.25 s, beside the pass's own step. The bound of two steps in `member_timeout` leaves it out. Test: TestReviewListsDurableInOnePass (fails). Fix: count it as a step, or say in epochs.md that a pass can hold it too.

### B5. Settling comes before the step is asked for. MINOR, the scan's cost run, the rest read
`tryActivate` settles every decided PG's gated chunks in one pass, before `r.step` (replica_peer.go:595 to 608), and `copies` (keep.go:214) searches each list for each such chunk: 1,000 gated chunks beside a list of 100,000 take 0.12 s. A primary that restarted has every write since its last decision gated. Fix: a binary search, and settle after the step is granted.

### B6. The simulator's slow loop differs from loop.Loop in two cases. MINOR, run
- **An I/O longer than the pass finishes early:** a flush of 5 ms issued as a pass of 1 ms begins is done at 1 ms (busy.go:53: `finish` holds it to the pass's end though its own end is later). Test: TestReviewAnIOLongerThanThePassFinishesAtItsOwnTime.
- **Every pass of 200 ms or more counts as a stop** (busy.go:32). The real loop counts from the first deadline it missed, unless other work waited: a timer due 50 ms before a pass of 1.5 s ends is no stop, as the branch's own looptest shows. So the simulator restarts a hung flush's age where the loop does not. Test: TestReviewAHungFlushKeepsItsAgeOverALongPass.

Nothing in internal/sim tests Spend. TestReviewAPassHoldsWhatItAsksUntilItEnds and TestReviewWhatAPassAsksLeavesAtItsEnd pass and could stay.

## Answers

**1. Is one step all?** For peering's four steps yes. Other work on a PG's chunks in a pass:

| Work | Where | Bound |
| --- | --- | --- |
| Lists that became durable | store.go:1437 | B4 |
| Settling before activation | replica_peer.go:595 | B5 |
| A new table while recoveries wait: every PG's list is uncovered | replica_recover.go:939 | 13 ms for about 33,000 chunks; run |
| A give-up that drops chunks: all PGs' chunks listed, then all reverted | giveup.go:105 to 145 | none; by an operator only; read |
| A split | replica.go:720 | the leads, no chunk; read |
| A disk that left the PG | left.go:10 | its gated chunks; read |
| Recovery's start | replica_recover.go:281 | in the activation's time above |
| A checkpoint's start | store.go:2123 | not measured |

**2. Fairness.** No starvation found. Each PG has a fixed number of steps an interval, page requests go in order, and a request replaced keeps its place. 256 PGs (a PG count is a power of two, so not 300) under crashes, pauses, rebuilds and writes all came back in 4 seeds with scrubs on. A client's request waits for the pass under way. A small cluster, 3 disks, 32 PGs of 1,000 chunks, from the table to all active, in simulated time without the work's own: 29 ms before and 43 ms now with nothing missed, 47 and 57 ms with every chunk missed.

**3. Between two steps.** Dropped or checked again in every case tried. A new interval replaces the lead's peering and drops its lists; a rebuild clears both; a list for a run before is refused as it comes. TestReviewWaitingStepsEndWithTheirInterval and TestReviewEachWaitingListHasAPass script it. TestReviewStepsWhileThingsChange checks after every event that a step that is ready has a pass coming at once: 100 seeds pass, and 60 with scrubs on.

**4. Order.** A disk counts as having its list only once the store says it is durable (`persisted`), and activation needs that of every up member. Client writes stay held until the PG is active. A primary that led without a break goes on serving reads while it peers, as before; that time is now longer. Read, and the seeded histories stay linearizable.

**5. The simulator:** B6. When messages leave, and what a crash in a pass loses, match the loop.

**6. Lines undone.** "Author's" is the branch's test and the other direct tests of pages and lists, not the whole package.

| Undone | Author's tests | Tests of this review |
| --- | --- | --- |
| Activation takes no step | TestPeeringOnASlowNode… | |
| Decision takes no step | TestPeeringOnASlowNode… | |
| A member's list takes no step | TestPeeringOnASlowNode… | |
| A page takes no step | TestPeeringOnASlowNode… | |
| Decides as the answer comes | TestPeeringOnASlowNode… | |
| A list persists as it comes | TestPeeringOnASlowNode… | |
| Lists outlive a rebuild | TestListsWaitingForTheirPass… | |
| Lists outlive their interval | none | TestReviewWaitingSteps… |
| A refused step arms no pass | none | TestReviewStepsWhile… |
| Page requests left arm no pass | none | TestReviewStepsWhile… |
| More lists arm no pass | none | TestReviewEachWaitingList… |
| The primary's own list takes no step | none | none |
| A list that waits is taken twice | none | none (wasted work only) |
| Activation does not look for unsettled chunks | none | none (Activate checks again) |
| No second send in a pass | none | none (one pass later) |
| Simulator: a long pass is no stop; an I/O taken in the pass; a pass sends at once | none | TestReviewAPass…, TestReviewWhatAPass… |

The six step rules were caught by the bound on one pass (slow_loops_test.go:49). Whether the time bound alone would catch each was not checked.

**7. #496, what I would take:**
1. First B3: it moves the limit several times for a few lines.
2. Then the longer bound for a disk wrongly marked down, for the probe and `node_down_after` both: it is the only way that also covers lists, B4 and slow machines nobody measured.
3. No fixed cap: double it while the disk comes back without a restart, or a large enough PG is stuck again.
4. Then a decision over several passes, as its answers are already in memory and unchanged; not a list in parts, for the reason the issue gives.
5. Peering only what changed is the real end of it, but needs the model first.

**8. The documents.**
- epochs.md:80 "at most one step": true for the four steps, not for B4 and B5.
- epochs.md:82 "about 70,000 chunks … 7 µs a chunk" and "about 9 million small files": wrong when chunks were overwritten (B3).
- Both paragraphs are by topic, but the second packs the limit, its simulation, the file count and three alternatives into one; a short list would read better.
- performance.md:51 "up to a minute on a slow processor": not for a PG past the limit, which may never finish. Say so, and that more PGs help. `pg_peering` under `now` is right.

## Seen beside the task
A member's scrub never found a rotten block in 60 s of passes when its first pass came before the damage, in the set-up of TestABlockThePrimaryMaps… (the primary's drive hangs, one link cut). The parent does the same with that set-up half a second later. Not looked into.

## Not checked
- Any real slow machine, or an index that does not fit in memory: chunks were put into the index directly.
- 500,000 chunks all overwritten, without the lookup.
- What a checkpoint's start costs with a large index.
- Where the first chunkstore run's 12 GB went; the halves stayed under 6.5 GB.
- The undone lines against the whole package.
- govulncheck: its host is not reachable here.
