READY: the eight commits are on cloud/base-stack-e, every check asked for passes, and all 8,300 fresh seeds do. **But the base under them fails a test of
internal/fsclient without them, which can stop the gate:** `TestTheTruncateRunKeepsItsInvariants`, since fe8a08354 of the stack (first item of "Left").

# Issues #425 and #438 on cloud/base-stack-e

Eight commits on `origin/cloud/base-stack-e` (9f6e50987). They are the **first parent** of this report commit. Its second parent only
keeps the tips pushed before the later rebases reachable, because the push may not force. To land, take this commit's first parent:
`git log --first-parent origin/cloud/base-stack-e..cloud/leaderstall3~1`. Machine: 4 CPUs, 15 GB, amd64, 2026-12-24 UTC.

`notes/leaderstall3.md` was there. I followed its three versions: onto base-stack-c, then d, then e.

## Checks

| Check | At | Result | Seconds |
| --- | --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | **base-stack-e, the final tip** | PASSED, govulncheck too | 279 |
| the same | base-stack-c, then d | PASSED, PASSED | 539, 333 |
| internal/meta, internal/sim/seeds, internal/trace, tools/recalldata; the tests of node and fsclient these commits add or change | **the final tip** | PASSED | 160 |
| internal/node | base-stack-c, then d, final code | PASSED, PASSED | 512, 491 |
| the same, first run | base-stack-b | **FAILED**, one swarm test, settled below | 508 |
| internal/chunkstore | base-stack-b | PASSED | 1698 |
| internal/meta, internal/sim/..., internal/driver/... | base-stack-b | PASSED | 237 |
| cmd/rock-solid | base-stack-c | PASSED | 430 |
| internal/fsclient, not asked for | base-stack-d | **FAILED**, one test, and the base fails it alike: see "Left" | 1078 |
| `scripts/fault-cost.sh` | base-stack-c | PASSED, no row out of margin; `leader-and-primary-die` 8.2 s stopped, 0 lost | 64 |
| fresh seeds, internal/node: 23 tests, 100 each, first 873522151317 | base-stack-c | PASSED, 2,300 of 2,300 | 2000 |
| fresh seeds, internal/meta: 20 tests, 300 each, first 873522151317 | base-stack-c | PASSED, 6,000 of 6,000 | 266 |

Between the tips, only these files differ. From base-stack-b to c: two checklist pages, one sentence of
`metastore-sharding.md`, one test comment, and the swarm test below. From c to d to e: the base's own two trace
commits; `git range-diff` of my eight commits is `=` for all, both times. So what the table shows at an older base was not repeated on e, as your note says it stands. Runs shared the CPUs, so
the seconds are no measure of the branch.

## The range-diff against base-leaderstall2-2

| Commit | Difference and why |
| --- | --- |
| 1, #425 | `newNodesRunOf` holds the base's pools, jitter and `slowed` beside `failAfter`; a node with no disk draws no slow one. The operator fixtures and examples are generated again: another leader, times 1 s later. New: `TestASilentNodesDiskWaitsForTheBootClockToo` (finding 2). The swarm test below. The message says so |
| 2, restart wait | Finding 1: `TestAVoterWhoseOpenFailsWithoutFormatExits`. Finding 4: the operator's row. New: `TestADriveThatShowedNoBlocksIsBackAtTheNextStart`, which holds what that row promises |
| 3, 4, 6 | None |
| 5, #438 | The comment of `meta.Client.send` merges both sides. Message, design page and a test comment corrected: see below |
| 7 | The message alone: the lane it spoke of as coming is on main |
| 8, read-back | Finding 3: the message names b1eff8021. Finding 5: a run that an invariant stopped reports that invariant. New: `TestAReadThatHangsFailsTheReadBack` (finding 2) and `TestARunStoppedInTheReadBackSaysWhy` |

"Fixes #425" and "Fixes #438" are kept.

## What I decided

- **A node with no disk** has a pool of 32 MiB and no reserve, as the base gives a client-only node.
- **Schedules.** The change to the shared run moves no seed: with it alone on the base, the 16 default seeds of the swarm run end at the
  same time after the same number of steps. The product change of commit 1 does move them, since each node now reports to every voter.
- **The swarm run's bounds stay.** They rest on the 20 s until a dead session ends, not on how fast a disk is marked down. Over 40 seeds, the calls
  left after the quiet time ended within 1.0 s here and 1.1 s on the base, of 20 s allowed.
- **`TestTheSwarmRunWaitsOutADiskHeldDown` failed at commit 1** and now runs seeds 0, 4 and 5 in place of 1. The disk is held down at the same moments
  as before, but at seed 1 no call was left at one of its PGs once 20 s had passed. One of the three seeds has to show it.
- **#438's text was out of date.** 156ac1b87, on main, has the mount hold such a read. So
  `TestAReadAskedForBeforeAnyLoopIsNamedReachesTheOwner` now passes without this commit; it fails only with both guards undone. Loop 0's answer is held by
  `TestTheFirstLoopRefusesAReadOfAGroupItDoesNotHost`, which fails without it (run). The commit is now a second guard, for any sender that does not hold.
- **Of checks-i's other tests** I left the three on failed commits, as `TestADetectorStartedAgainGivesASilentNodeAHeartbeat` holds their rule, and the
  hang planted between the kernel and the mount: the read-back sees the same as with lost chunk reads, which I kept.
- With the `max` in `internal/meta/diskrecord.go` taken out, the new boot-clock test fails (101.2 s for 102 s).

## Left

- **`TestTheTruncateRunKeepsItsInvariants` fails on the stack, not through this work.** No invariant breaks: the test wants its 10 seeds to show 1,400 truncates or more, and
  they show 1,389 (`internal/fsclient/truncrun_test.go:587`). It fails at base-stack-c, d and e without my commits, with the same counts, and passes on origin/main and on efab8465a. The
  first commit that fails is fe8a08354, "an rm or mv of a name another node just replaced goes on with the new file". I left it, as it belongs to that commit: either its author
  finds why the run makes fewer truncates, or the floor goes down there with that reason. Replay: `go test -count=1 -run '^TestTheTruncateRunKeepsItsInvariants$' ./internal/fsclient`.
- **A stall main has too, not looked into further.** With a node's disks held down by flap damping (`heldDraw`), a call on a file whose own PG is
  active can hang beside calls on the stopped PGs, and the swarm run then fails: "a call had not returned 20 s after the faults' quiet time".
  `heldDraw(6)` at seed 7 fails so at base-stack-c and here, with `log` (PG 7) and `c2` (PG 5) waiting though both PGs are active. Here
  6 of 48 such runs failed (seeds 0 to 23, nodes 5 and 6; all six with node 6). On the base 5 of 25 did, before that probe ran out of memory. Either the mount holds
  one file's calls behind another's, or the run should excuse them. No default or fresh seed of the swarm test showed it. On origin/main it fails too, at node 6 with seeds 7 and 10.
- The numbers in the commit messages from before the rebase (averages over 100 to 300 seeds) were not measured again; the tests' bounds were, over 100 fresh seeds each.
- Not checked: arm64 and a real cluster.
