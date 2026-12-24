READY: the review is done, and its verdict is FIX first (one BLOCKING finding)

# Review of #461 (cloud/base-ctl11, d2c0fad5 and b2116181): FIX first

One BLOCKING finding: **a cut that comes back within 8.5 s keeps a dead disk up for as long as it does.** Everything else is MINOR.
Tests are on this branch (`cloud/review-ctl11`); two of them fail on purpose, and a third (finding 5) from seed 92 on. A sketch of a fix is on `cloud/review-ctl11-b`.

## 1. BLOCKING (run): the doubt has no end when its reason recurs

`internal/meta/cutoff.go:47` sets `cut` to now at each reason, and `check` (`internal/chunkstore/detector.go`) waits 8.5 s from the
latest. A leader that is cut off or stands still for 2 s of each 6 to 10 s so never marks a disk down for its silence. Before the
change the same disk was down after 5 s. `docs/design/failure-detection.md:63` says that no doubt lasts for ever; that is wrong.

A storage node dies, then ten simulated minutes in each state (`TestADeadDiskGoesDownInEveryStateThatLasts`, `internal/meta`).
Seconds until the dead node's disk is down:

| State | Before | Now | Now, a live primary reports it | `status` names it, of 600 s |
| --- | --- | --- | --- | --- |
| Leader's loop stands still 2 s of each 6 s | 5 | **never** | 5 | 399 |
| The same, of each 8 s | 5 | **never** | 5 | 449 |
| The same, of each 10 s | 5 | **never** | 5 | 479 |
| The same, of each 12 s | 5 | 11 | 5 | 7 |
| A lone voter stands still 2 s of each 8 s | 5 | **never** | 5 | 449 |
| One of three voters dead, the other's link lost 2 s of each 8 s | 5 | **never** | 3 | 597 |
| The same, of each 12 s | 5 | 12 | 3 | 8 |
| 8 of 12 storage nodes silent 3 s of each 8 s | 5 | **never** | 3 | 597 |
| Two storage nodes, the survivor silent 2 s of each 8 s; three voters, or one | 5 | **never** | 3 | 597 |
| All three voters alive, one's link lost 2 s of each 8 s | 5 | 5 | 3 | 0 |
| Leader's machine paused 5 s of each 300 s | 6 | 6 | 6 | 0 |
| Rolling restart, one of 12 at a time for 7 s | 5 | 5 | 3 | 0 |
| A lone voter, three or four of six nodes gone for good | 5 | 13 | 3 | 9 |
| Voters' boot clocks 22.6% fast (nodes report each 1.29 s), or slow | 4, 6 | 4, 6 | 2, 3 | 0 |

What a user sees: the way out is a live primary's report, so it is missing where it matters most. With the leader standing still 2.2 s of
each 8 s and a storage node dead that was the primary of every group written to
(`TestWritesOfADeadPrimaryGoOnThoughTheLeaderStandsStillNowAndThen`, `internal/node`, seeds 0 to 3), writes waited 4.1 to 4.8 s before.
Now they waited until the run ended at 120 s in three seeds, and 91 s in the fourth. With no writes at all the disk is never marked, so its
groups are never refilled and stay a copy short.

Suggested fix: count the time in touch instead of starting it again. A disk of which the leader, in touch, has heard nothing for 17 s in all
goes down whatever the latest cut says. The sketch (about 25 lines) ends every state above in 19 to 27 s and the writes in 21 to 23 s; both
of the author's seeded runs still pass, 100 seeds each. It does not yet count on the raw clock too, and no full run was made on it.

## 2. MINOR (run): more than half of the nodes dead costs writes that could go on

`docs/design/failure-detection.md:63` says that most groups are below `min_live` then. With three of five nodes dead and three copies, a group
that lost only its primary has the two members it needs. In 19 of 40 seeds there was such a group, and its writes waited 12.6 s on average and 14.9 at
most, where they waited 4.3 and 4.9 before (`TestWritesThatOnlyLoseTheirPrimaryAsThreeOfFiveNodesDie`). By reading, reads wait as
long, as they go to the primary too. The trade may be right, but the design page should name this case; `scripts/fault-cost.sh` has no row
for it, so nothing asked for a `Trade-off:` line.

## 3. MINOR (run): no test holds the voters' half of the rule

With `!h.inTouch(ctx)` taken out of `cutoff.go:47`, every test of the change passes, 40 seeds of both seeded runs included. The clause is needed: with two storage
nodes, one on the leader's machine, it alone keeps the live one up. `TestTheVotersAloneTellALeaderOfItsCut` on this branch passes now and
fails without the clause: take it over.

Every plant, each in turn (`internal/meta`, `internal/chunkstore`, and 40 seeds of both runs in `internal/node`):

| Line changed | A test fails |
| --- | --- |
| Standing still; fewer than half of the nodes; "fewer than half" made "half"; `Resumed`; `hearing` in the step timer; the new leader's silent nodes after a cut; `Grace.end` on the raw clock | yes |
| `doubtFor` 5 s; `heardWithin` 3 s | yes |
| The voters' clause | **no** |
| `doubtFor` 7.5 s, without the heartbeat | no |
| The nodes counted over `MoveAfter`, not `node_down_after` | no |
| `VotersOutgoing` left out of `inTouch` | no |
| `c.cut = h.cut` in `lead`; `c.doubt()` in `detect` | no |
| The raw half of `Control.doubt` | no |

Not settled: a plant that has a probe's mark wait for the doubt too made a detector test spin, and I stopped it.

## 4. MINOR (run): `leader_cut_off` when the cut recurs

- It is true and short, and in the states above the leader named a disk only while it kept a dead one up.
- While the leader stands still again and again it comes and goes (449 of 600 s), because `wake` sets each disk's last word to 4 s ago after each stop, and
  between two showings `status` has nothing to say of the dead disk. The chart's alerts wait `for: 5m`, so by reading they would never fire.
- It promises "for another 5.5s" each time. Once finding 1 is fixed, both are small.
- "Wait it out" in `troubleshoot.md` is right only once finding 1 is fixed.

## 5. MINOR (run): a pause with frozen clocks and no `Resumed` still marks a live disk now and then

A leader whose clocks stood still with it (`clock.PauseFrozen`, a QEMU guest) cannot see its stop. In 140 runs of 2 to 8 s with lost connections, 3 marked a live
disk, 7 before the change (`TestALeaderSuspendedOrFrozenMarksNoLiveDiskDown`; seed 92, 162 or 175). It is better than it was, and the
message's "none" holds for the two kinds of stop it ran. 140 runs with a suspend marked none. Name the limit in the design page.

## The other points

- **2 s, 5 s and 8.5 s on the two clocks:** right. `heardWithin` on the boot clock alone leaves 1.58 s between a slow node's reports as a fast leader counts them, under the 2 s, so one
  report may be 0.4 s late (arithmetic; the slew rows above were run). The other voters answer the leader's own ask each second, which leaves more. After a suspend the boot
  clock jumps, which counts as standing still. The wait after the cut runs on both clocks, and a plant shows that the detector's test holds it.
- **The primary's path:** works after a cut and while cuts recur (table above). It is missing with no writes and with a dead primary, which then
  have only the silence rule: fine for one cut, finding 1 for many.
- **A machine that dies with all its groups' primaries, the leader well:** within `MoveAfter`, 100 seeds.

## Checks

First fresh seed 41891460, run on b2116181.

| Check | Result |
| --- | --- |
| 24 seeded tests of `internal/node`, 100 fresh seeds each | passed; 85 min beside the other checks |
| 20 seeded tests of `internal/meta`, 300 fresh seeds each | passed, 1,072 s |
| `internal/meta`, `ops`, `node`, `chunkstore` whole | passed: 219, 2, 742 and 2,021 s. `chunkstore` first ran into Go's 10 min limit beside other work, with no test failed, and passed with a longer one |
| `scripts/fault-cost.sh` | every row within its margin |
| `scripts/lint.sh`, base `cloud/base-client10` | **fails** on `gofmt`: `internal/chunkstore/pool_room_test.go`, from 59d36407 in the base, not this change. With that file formatted, every check passes |
| Ten minutes of each state of point 1, before and after the change | finding 1 |
| Mine alone, not the whole suites: the sketch on `cloud/review-ctl11-b` | the review's tests, the cut-off tests of `internal/meta`, both seeded runs over 100 seeds |

## Not checked

- No real network, no real swapping machine: how often a leader stands still for 2 s of each 10 s in the field is not known.
- Nodes drained or client-only: read only. Clients do not count (`len(n.loops) > 0`), and a draining node counts while it reports.
- TLC and conformance traces: no model and no trace rule changed.
- No note was in the mailbox (looked four times).
