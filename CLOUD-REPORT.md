LAND

No finding blocks. The rule drops nothing that anybody was answered for. One sentence of the design is untrue (finding 1); correct it with this change or right after.

Reviewed: d07d937f2, the last commit of cloud/base-batch1225t-2. The tests are in `internal/chunkstore/zz_review541_test.go`, not to land as they are: four of its six fail, on purpose, and show findings 1 and 2.

# Findings

**1. FOLLOW-UP: a restart of the primary loses the chunk for much longer than "within that second".** `docs/design/safe-operations.md`, "What this leaves", and the commit message say that the second failure must fall within the second before the node hears. In fact the punch stays in the log until the group's next *decision* on that disk (`store_peer.go:293` drops it in memory; only `Persist` pins the drop). Until then a restart brings the punch back as one that replay holds, and the group completes it. Run, all three read zeros:
- `TestReview541APrimaryRestartedLongAfterItHeardOfTheRestoreKeepsTheChunk`: 0, 4 and 60 s after it heard, the other copy away but not yet marked down.
- `TestReview541APrimaryThatAnsweredPeeringAndRestartsBeforeTheDecisionKeepsTheChunk`: it had dropped the punch, answered itself and refused the purger, then restarted.
- `TestReview541AGroupBelowMinLiveKeepsTheChunkPastARestart`: three copies, min_live 2, only the primary up for 10 minutes. With no restart the chunk is kept; with one it is lost. This is the long case, as such a group cannot peer, and restarting the node is what an operator would try.

It takes the same second failure the design accepts, so it does not block. On whole nodes I did not reach it: 500 probe runs that restart the woken nodes 0.3 to 5.3 s after the wake freed nothing. Say "until its group next peers", or pin the drop when the session table is heard.

**2. FOLLOW-UP: the second open case is told too narrowly.** The design says "every other copy was already marked down as its last node stood still". With three copies, one marked down and the *two* others standing still, the punch is committed and answered before either hears. Run: `TestReview541TwoOfThreeCopiesThatStoodStillKeepTheChunk` reads zeros. True wording: every copy not marked down is on nodes that stood still.

**3. FOLLOW-UP: the operator's restore page tells none of the three cases** (`docs/operator/how-to/backup.md`, read).
- Step 1 says to stop every node and power off one you cannot reach. It never says that a paused or suspended VM is not stopped. The only mention is under Limits, for older versions. Add: power a paused machine off, do not resume it, and start it fresh in step 6. As it then orders nothing after the restore, that avoids the second and third case.
- "At most 16 chunks a disk may still go after that" speaks of deleted *volumes* alone. A stopped node can also have logged the punches of deleted *files*, up to 16 in flight for a purge entry (`PurgeWindow`, `internal/meta/purger.go:19`). That is the first open case.

**4. FOLLOW-UP: the scan runs in full on every retry** (`replica_peer.go:212`). `PeerState` stops at the first unresolved chunk; `DropEnded` runs before it, on each event, for each waiting group. Benchmark for 256 groups, on a busy machine: 57 ms with 10,000 chunks under way and about 660 to 780 ms with 100,000, against 1 to 2 ms for `PeerState` refusing; 6 ms with 1,000. No allocation. A disk with few operations under way will not notice. Calling it only once `PeerState` would answer removes the repeats; testing for a punch before hashing the chunk did not clearly help.

**5. FOLLOW-UP: models/epoch has no such step.** The commit message says that to models/epoch this is "a primary that loses its own record of an unanswered version, which it has". There, that comes only with `Restart` or `Reboot` (`epoch.tla:3111`, `3134`), which also start a new run. A disk that disowns a version and runs on is in models/voldel alone. With drops forced at random, 2 of 3 epoch traces are rejected at the `peer` line ("no step"; `TestConformSweepSeeds`, seeds 333 and 387423). No normal trace holds an ended punch, so conformance does not cover the rule. The Go invariants held (below), so this is a gap in the evidence, not a known fault.

**6. NIT: four guards of `DropEnded` have no test that fails without them**: `!o.committed`, the marked check (`markedBelow`), `commit` false and `keep` at `prevVer` rather than 0. So does `Version == 0`, but that one is redundant: an op from replay carries no session. Run by hand with the author's test, two of mine, the purger and sweeper tests and 40 sweep seeds. Taking out `sweepEnded` fails, as it should.

**7. NIT: the model has no write behind a gated punch** (`Write` needs `~Waits(c)`), though the code drops such writes too. Only Go tests hold that.

# The seven questions

1. **Can it drop what somebody was answered for? No case found.** I made the rule drop two thirds of *all* uncommitted client writes and punches at peering, not only ended punches, and ran the seeded tests: 45,000 forced drops, no acknowledged write lost. "Nobody was answered" is not quite true: another primary may have completed the punch and answered since. That is harmless, as its interval outranks this disk's (`TestReview541ADiskBackFromAwayTakesWhatAnotherPrimaryAnswered`, passes, either disk leading). A copy from recovery is safe: a primary orders nothing on a chunk an up member lists (read).
2. **Later versions: none is acknowledged.** A version is answered only once mapped, and maps only after the punch before it. None spans two intervals, as a group activates only once all is settled (read; the forced drops ran it).
3. **As after a crash: yes, but for the pin (finding 1).** A write behind the punch, sent again to the member that had logged both and now leads, is ordered anew and not answered from its old entry (`TestReview541AWriteBehindADroppedPunchIsOrderedAgain`, passes).
4. **Silent returns: no hole (read).** `PeerState` refuses in each of those states, so the disk does not answer: store not serving, a list being persisted, records unresolved (the only error thrown away). A disk that never persisted a decision would skip the drop, but such a disk was never an active primary.
5. **Ordinary purge and sweep: nothing leaked or stuck.** A purger replaced within its group is not "ended", so its punches stay. Cost: finding 4.
6. **The model catches the rule broken by hand** in: purgers only, sweepers only, a drop that is not pinned, and an answer before the disk heard. "Only if the orderer alone logged it" passes `ci-restore-old` (two disks) and fails `ci-restore-purge`. What `ci-restore-faults` leaves out hides nothing I could find: with these punches back in, two chunks (one write, two punches) pass, 3.75 M states, and so do three disks with a crash, 0.1 M states.
7. **Not told truly enough:** findings 1 to 3.

# Checks

On d07d937f2 unless it says otherwise; 4 CPUs shared, so times are long.

| Check | Result |
| --- | --- |
| `scripts/models.sh ci voldel` | all pass, each configuration run by itself: ci-restore 2,755 s, ci-restore-faults 1,978 s, ci-sweep 1,522 s, ci-copylate 1,043 s, ci-restore-purge 448 s, ci-restore-old 145 s, every negative 159 s in all |
| internal/chunkstore whole, in 12 parts | pass, 213 to 1,329 s each |
| internal/node whole | pass, 1,802 s |
| The author's probe, 2,000 fresh runs: `TestZZOldInterval` with ZSTAND=2, 1,000 from 912100000; `TestZZOneStands`, 500 from 912200000; `TestZZPurgeStanding`, 300 from 912300000; `TestZZSweepStanding`, 200 from 912400000 | no chunk freed; 2,717 punches ordered after the wake, only 17 of them with one node standing. Some runs ended in the set-up ("no punch"). 6 broke the invariant "a purger's punch leaves a device only under its term's lease": the three with two nodes standing (912100319, 912100474, 912100696) do so on the parent commit too, the other three (912200285, 912200328, 912200471) I did not replay there |
| The probe with the woken nodes restarted: 200 runs from 912500000, 300 from 912600000 | no chunk freed |
| 500 fresh seeds each from 48213000: `TestNoChunkOfADeletedVolumeOutlivesItsSweep`, `TestADiskLostMidCopyLeavesNoChunkOfADeletedVolume` | pass |
| `TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles`, 160 from 48213000 | pass |
| Drops forced at random, from 7731000: 300 seeds of three runs, 100 of eleven more | pass, 45,277 drops; one of the eleven made no drop |
| Conformance, epoch and purge traces, seeds 0 to 39 | 264 of 265 pass; purge-truncate-28 gave no verdict within 400 s beside the other jobs, and passes alone in 105 s |
| The same, 10 fresh seeds from 618200 | 56 pass |
| `scripts/lint.sh` with these tests, MODEL_GATE_BASE at the reviewed commit | pass |

# Not checked

- `ci-restore-faults` at its full size with these punches in; a real guest paused by QEMU; clusters of mixed versions; the conformance plants.
- The two commits before this one (the refused purger, the order of the tables), which I took as given.
- The forced-drop run on the real control group finished only 25 seeds; its 300 hit my time limit, being slow (5 s a seed on the base too).
- One run of the whole chunkstore package was killed for lack of memory beside my other jobs; its result is the 12 parts above.

No note was in the mailbox.
