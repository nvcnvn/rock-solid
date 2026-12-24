READY: every finding of review-ctl11 is dealt with; one swarm seed fails that fails on main too

# ctlfix11: a cut that comes back keeps a dead disk up (#461)

The final form is `cloud/ctlfix11-c`: 2dc45a44 (d2c0fad5 corrected) and 9f1fef9f (b2116181 corrected), on d25b7ca9, plus this report.
`cloud/ctlfix11` and `cloud/ctlfix11-b` are earlier states of the same work: ignore them.

**The cause.** The leader waited 8.5 s after its *latest* cut before it took silence for death, and each new cut started that wait again. Now it
also counts, per disk, how long in all it was in touch since the disk's last word. At 17 s the disk goes down whatever the latest cut says.

## The findings

| Finding | What was done | The test that holds it |
| --- | --- | --- |
| 1, blocking | `chunkstore.Doubt` (`internal/chunkstore/detector.go`) holds the count, `hearing` (`internal/meta/cutoff.go`) feeds it | `TestADeadDiskGoesDownInEveryStateThatLasts` (24 states, a bound each), `TestALeaderCutOffAgainAndAgainMarksADiskDownForTheTimeItWasInTouch`, `TestWritesOfADeadPrimaryGoOnThoughTheLeaderStandsStillNowAndThen` |
| 2 | The trade stays; the design page names the case, the commit has the `Trade-off:` line | `TestWritesThatOnlyLoseTheirPrimaryAsThreeOfFiveNodesDie`, bound 17 s |
| 3 | A test for each line (below) | below |
| 4 | Cuts less than a minute apart are one state in `status` | `TestALeaderSaysThatItsCutsComeBack`, `TestASilentDiskIsNamedThroughoutTheLeadersStops`, `TestStatusSaysTheLeaderWasCutOffItself` |
| 5 | The limit is named in `failure-detection.md` | none: it is a limit |
| 6 | `pool_room_test.go` not committed; lint ran with it formatted | |

**1, the clock.** Each stretch between two looks counts by the slower of the boot and the raw clock. The leader is the one that waits, like a grantor,
so a fast clock must not cut short what a live node may take. A boot clock 22.6% slow makes the 17 s 22 s. **What starts the count again:** a word from the
disk or its node, and a new leader. A new detector of the same lease goes on with it. A leader that stands still 2 s of each 3 s gets there in 54 s, a lone voter that stands still 4 s of each 5 s in 90 s.
A leader that changes more often than each 17 s in touch starts anew each time (read, not run).

**2, no row in `fault-cost.sh`.** Its cluster has four nodes and three copies, so with three dead no group keeps `min_live`. A row would need another
cluster and every other row measured again. The new test holds the figure instead: 97 runs, 12.7 s on average, 15.1 at most.

**4, how it reads.** From the second cut on the item says "again and again for 2m10s, last 3s ago", and stays until a minute after the last, whether a disk is
silent or not. The state is so steady for the chart's `for: 5m` (the alert itself was read, not run). `TestStatusTellsTheTruthAcrossFaults` failed at seed 0 with this, as it
calls an item a lie 9 s after its node's last fault. I gave this item a minute more there, as `lossy_link` has. **Please look at that choice:** it loosens a check. `rock-solid upgrade` waits for a healthy state, so it also waits out that minute.

## Finding 3: each line planted

| Line changed | Fails now |
| --- | --- |
| The voters' clause | `TestTheVotersAloneTellALeaderOfItsCut` |
| `doubtFor` without the heartbeat; either half of the wait on two clocks | `TestALeaderCutOffItselfWaitsForTheLastLiveNodeOnBothClocks` |
| `VotersOutgoing` left out | `TestALeaderIsCutOffFromEitherHalfOfAJointConfiguration` |
| The new leader does not take its voter's cut | `TestANewLeaderCutOffJustBeforeItLedWaitsAsLong` |
| `c.doubt()` in `detect` | gone: the detector gets a pointer once, and without that most tests fail |
| No window for the nodes counted | `TestAVoterForgetsNodesLongGoneWhenItTakesTheLead` |
| The count on one clock alone; no end by the count; not started again by a report or by the node's word | the two tests of finding 1 |

One plant still passes: the nodes counted over `MoveAfter` in place of `node_down_after`. By reading, it changes no outcome: a leader drops nodes silent for
`node_down_after` anyway (`internal/meta/ctlhost.go:570`), and a new one waits its longer grace. The line stays, as some window is needed.

## The states, before and after

Seconds until the dead node's disk is down, by silence alone / once a live primary reports it. "Before" is the review's measurement of b2116181.

| State | Before | Now |
| --- | --- | --- |
| Leader stands still 2 s of each 6 s | never / 5 | 27 / 5 |
| of each 8 s; of each 10 s; a lone voter, of each 8 s | never / 5 | 23 / 5 |
| of each 12 s | 11 / 5 | 11 / 5 |
| of each 3 s | not run | 54 / 6 |
| of each 8 s, every storage node dead | not run | 27 / 5 |
| of each 8 s, boot clock 22.6% fast; slow | not run | 23 / 4; 29 / 5 |
| A lone voter stands still 4 s of each 5 s | not run | 90 / 15 |
| One of three voters dead, the other's link lost 2 s of each 8 s | never / 3 | 19 / 3 |
| The same, of each 12 s | 12 / 3 | 12 / 3 |
| 8 of 12 nodes silent 3 s of each 8 s | never / 3 | 23 / 3 |
| Two nodes, the survivor silent 2 s of each 8 s; three voters, or one | never / 3 | 20 / 3 |
| A lone voter, three or four of six nodes gone for good | 13 / 3 | 13 / 3 |
| Leader paused 5 s of each 300 s | 6 / 6 | 6 / 6 |
| Nothing else wrong; one voter's link lost at times; rolling restart | 5 / 3 | 5 / 3 |
| Boot clocks 22.6% fast; slow | 4 / 2; 6 / 3 | 4 / 2; 6 / 3 |

Writes to a dead primary's groups, the leader standing still 2.2 s of each 8 s: 91 s to over 120 s before (review), now 23.5 s on average and 28.1 at most in 200 runs.

## Checks

Run on the code of 9f1fef9f; first fresh seed 96821229 unless another is named.

| Check | Result |
| --- | --- |
| `internal/meta`, `internal/node`, `internal/chunkstore` whole, in parts | passed, 327, 2,231 and about 7,900 s of one CPU. `TestStatusTellsTheTruthAcrossFaults` failed first (finding 4); after its change that quarter of `node` ran again and passed |
| `cmd/rock-solid`, `ops` and the other packages that import these, whole | passed, 3,063 s |
| Every seeded test of `meta` and `node` in `scripts/seeds.sh`, 100 fresh seeds each | passed but one seed of `TestTheSwarmRunKeepsItsInvariants` (below); 10,122 s of one CPU |
| The two live-disk runs, seeds from 58120637, 200 each | no live disk marked. Run before the `status` half was written, which changes no mark |
| The review's suspend run, seeds from 90645084, 200 | no live disk marked |
| The review's frozen-clock run, the same 200 seeds | 3 seeds mark a live disk (90645185, 90645192, 90645220): the limit of finding 5 |
| The two write runs, seeds from 58120637, 200 each | passed; figures above |
| `scripts/fault-cost.sh` | every row within its margin, 178 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at d25b7ca9, `KEEP_GOING=1` | passed on the final commits |

**The swarm seed.** `go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 96821304` fails "the calls on each name fit one order": the calls on one
name, one of them 50 s long, fit no order. It fails the same way with #461 as it was (b2116181) and also on `origin/main` at ded3327a, which lacks #461; it passes on
d25b7ca9. So it is not this change's bug, but I did not look for its cause and found no open issue that names it. The other 99 seeds passed.

## Not checked, and left

- No real network and no real alert manager. No conformance traces: no model and no trace rule changed. `Model: none` in both commits, as `models/epoch` marks any disk down at any time.
- A live node that misses two whole waits (17 s in touch) while cuts recur is marked down until its next heartbeat. That is the price of an end.
- No note was in the mailbox (looked at each milestone).
