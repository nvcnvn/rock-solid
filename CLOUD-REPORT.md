READY: #461, a leader that was cut off itself marks no live disk down

Branch `cloud/leadercut-c`, two commits over `cloud/base-stack2-b` (fc769c17), and this report. `cloud/leadercut` and
`cloud/leadercut-b` are older states of the same work: drop them. No note was in the mailbox (looked four times, the last just before this report).

## Cause

The leader took a disk as dead after 5 s of silence and never asked whether it was the one cut off. A voter that takes the lead over has asked since #425.

## The rule, one for both leaders

`internal/meta/cutoff.go`, `CtlHost.hearing`. A voter was cut off itself while it lost touch with a majority of the voters, heard
fewer than half of the storage nodes it had heard within 5 s, or stood still for 2 s (or was resumed). A leader, old or new, then
marks nobody down for silence until 8.5 s later on both its clocks. A voter that takes over claims nobody silent it did not hear since.

This changes #425's rule for the new leader too, which is worth a look in review: half of the nodes silent is no longer a cut when the
other voters are in touch. #425 had rejected that, as a voter beside one of two nodes cannot tell a dead peer from a cut network. The
other voters can tell it. `TestOneSilentNodeOfTwoIsNotClaimed` held the old choice and is gone.

## Numbers (run; simulated, three voters, connections take up to 6 s to fail)

Live disks marked down, no writes running:

| Fault | Before | After |
| --- | --- | --- |
| Whole network stops for 3 to 7 s, the old leader stays | 174 in 64 runs, some in every run | 0 |
| The same, all runs | 182 in 100 | 0 in 400 |
| The leader stands still and loses its connections | 107 in 80 (2 and 3 s) | 0 in 400 (2 to 5 s) |

With writes running, a primary's report still marks a live disk now and then after a cut: 8 in 65 runs where the old leader stays, 193 in 70 before.
A new leader's own marks by that path did not change beyond noise (15 in 30 before, 20 in 35 after). I left the path as it is: it keeps writes at 2 to 3 s when a member dies.

Seconds until the last dead node's disks are down, mean / most, 40 seeds each:

| Dead | Before | After |
| --- | --- | --- |
| 1 of 3; with the leader | 2.2 / 2.4; 4.7 / 6.1 | 2.2 / 2.4; 4.6 / 6.1 |
| 1 of 2; with the leader | 3.2 / 5.2; 10.4 / 22.1 | 3.2 / 5.2; 4.8 / 6.2 |
| 2 of 4; with the leader | 2.8 / 5.0; 7.5 / 19.9 | 2.8 / 5.0; 4.9 / 6.1 |
| 2 of 6, a rack; with the leader | 2.5 / 5.0; 4.9 / 6.1 | the same |
| 1 of 3, the leader paused for 3 s, connections kept | 4.1 / 4.3 | the same |
| 3 of 4 | 3.6 / 5.8 | 8.0 / 14.6 |
| 3 of 3 | 4.9 / 6.2 | 13.5 / 16.4 |

Only the death of more than half of the storage nodes gets slower. No row of `fault-cost` got worse past its margin, so there is no `Trade-off:` line.

A lone voter goes by the storage nodes alone (scripted tests, 1 voter). With two hosts under one voter, one silent host is still marked
after 5 s, so a stop of the network between just those two still marks a live disk there.

## What an operator sees

`status` has a new item, `leader_cut_off` (DEGRADED): which leader, until when it was cut off, how long it still waits, which disks are silent.
`explain disk` says it of the disk; the exporter has the rule. It shows only while a silent disk is kept up. No new record in the
timeline: from reading, the leader's node records its lost links there already.

## Models

None changed: `models/epoch` marks any disk down at any time, and `model-gate.sh for` lists no rule for these files.

## Findings

- **An older bug, not fixed here** (run): flap damping holds a disk down for 10 minutes though its node runs, and a PG that needs it, for a chunk's
  only clean copy or to start, serves no call. 16 of 291 runs of `heldDraw(firstStore+1)` end so on the base, 19 of 310 here, with the same
  causes in `status` (unfound chunks, or PGs with no active primary). To replay on the base: seed 56, 75 or 82 in the list of
  `TestTheSwarmRunWaitsOutADiskHeldDown` (`internal/node/swarm_held_test.go`). That test moved from seed 4 to 8, as the leader's timers now fall elsewhere and seed 4 meets this.
- Sessions (read only, `docs/design/sessions.md`): a leader gives every session a full lease each time its own starts and after a stall, so it does not make the same mistake there.

## Checks

First fresh seed 15967652. The seeded runs, the gate tests and the traces ran one small step before the final tip; what changed after is an allocation in
`internal/node/facts.go`, the seed list of one test and a commit message. Lint and the last row ran on the final tip.

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, base fc769c17, with govulncheck and `pathcost.sh --check` | passed, about 4 min |
| `scripts/seeds.sh`, all 24 seeded tests of `internal/node`, 100 fresh seeds each | passed, 3,039 s |
| The same, all 20 of `internal/meta`, 300 fresh seeds each | passed, 202 s |
| `scripts/gate-test.sh`, the changed packages and those that import them | two failures in `internal/node`, both settled (next line); all else passed, 45 min |
| - | `TestLeaderFactsAllocateNothing`: mine, fixed. `TestTheSwarmRunWaitsOutADiskHeldDown` seed 4: the older bug above |
| `scripts/fault-cost.sh` | every row within its margin |
| Conformance traces of chunkstore, meta and fsclient, seeds 0 to 39 and 10 fresh | 635 files, byte for byte those of the base; TLC not run on them |
| Final tip: `internal/ops`, `node`, `meta`, `sim/seeds`, `cmd/rock-solid` | passed, 696 s for `node` |

The two scripted tests in `internal/meta/cutoff_test.go` that need no new function, and both seeded runs in `internal/node`, fail on the base.

## Other branches

- `cloud/formerdisk2-b`: no conflict (`git merge-tree`).
- `cloud/roomlean`: conflicts in `internal/sim/seeds/liveness_test.go` and `cmd/rock-solid/loops_linux_test.go`; this work touches only the first, in one table (keep both sides' rows).

## Left

- No run on a real network: the simulator's connection failures stand in for TCP's.
- An issue for the older bug above, if none exists. I did not look.
