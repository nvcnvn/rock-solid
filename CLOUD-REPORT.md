READY: LAND cloud/sendfix16-c (087409ea..efd90d09). All six points of the brief are done; #516's fix no longer brings a new stall, and #528 is fixed beside it.

# cloud/sendfix16-c

**Base: 2244b721, the last code commit of cloud/waitfix14-b**, as the one mailbox note asked. `cloud/sendfix16` and `cloud/sendfix16-b` are earlier states on cloud/base-wait14, not to land.

| Commit | What |
| --- | --- |
| 087409ea | new: a bound in bytes on Raft's appends in flight, "Fixes #528" |
| b7a5bb01 | was f04eaf4c, the client's half, with findings 1, 3 and four tests of 4 |
| 085a7a64 | was 3a4a8634, the storage nodes' half, with finding 5, the fifth test of 4 and the design's text, "Fixes #516" |
| 767db660 | was 94114714, unchanged |
| 473f4e1e | new, test only: the failing seed |
| efd90d09 | was d1b3a7e0, gofmt, unchanged |

## Per finding
**1. Waiting reads hold others' room: fixed.** A primary refuses a read that waited 50 ms (`settleFor`) for an older write of its chunk. The client asks again after 100 ms, doubling to 3.2 s, so there is no busy loop.
- Never refused for ever: a write ordered once the primary holds the read's session table does not hold the read up, so the writes it waits for only get fewer.
- Against the models: `Read` of models/sessions is a step that need not happen, and a refused read changes nothing at the replica (read). Its plant, `readUnsettled`, is still caught.
- `TestReadsThatWaitForAWriteHoldNoRoomOfAnotherPGsReads`: the read of the healthy group takes 50 ms at most, where it had no answer in 20 s.
- **The price**, one read behind a slow write (simulator, run before the rebase):

| The write takes | Read before | Read now |
| --- | --- | --- |
| 5, 20, 45 ms | 6, 21, 46 ms | the same |
| 60 ms | 61 ms | 151 ms |
| 100 ms | 101 ms | 151 ms |
| 160 ms | 161 ms | 161 ms |
| 300 ms | 301 ms | 401 ms |
| 1 s | 1.0 s | 1.7 s |

- Only a read whose session table is newer than the pending write pays this. I took 50 ms and not the review's 100, as the wait is also what healthy groups' reads can lose.
- With many such reads the healthy read queues behind them: 12 MiB of them go per 50 ms (by arithmetic, not run).
- `TestNoFencedHoldersWriteCommitsAfterAReadAtItsFloorMissedIt` sent one read and wanted it answered. It now asks again when refused, and ends its 2 s message delay once the write is answered, as that delay outlasts the read lease. What it checks is unchanged.
- The design's sentence in chunkstore.md now speaks of writes and copies, with a paragraph on reads.

**2. Raft closes the link: fixed.** `MaxInflightBytes` 2 MiB; etcd-raft sends one append past it, so 3 MiB at most per group and follower. That fits in the 4 MiB left beside 12 MiB of copies and four images of 4 MiB, and the test gives its link just that.

| Behind | Before (the review) | Now |
| --- | --- | --- |
| 64 MiB | 3.2 s, link closed 31 times | 114 ms, 0 |
| 128 MiB | 9.6 s, 95 times | 198 ms, 0 |

- **On origin/main:** the fix applies as it is. Its test does not build there: it needs `LinkQueue` and `LinksFull` of the simulator, from 59d36407 on this branch.
- Several groups that catch up over one link at once have 3 MiB each. Not run.

**3. Order after a break: the claim is dropped.** The message now says that the order holds unless a new table comes within the 10 ms. The code is as it was, and the review's test of it is not taken over.

**4. Tests:** the review's four, and `TestCopiesAMemberParksHoldNoRoomOfOthersOnTheirLink` for the grants. Undone one at a time on the final tree, each of these fails its test: a grant frees no room; a lease request is not on the link; a resent write's answer counts; a small write passes; the probe's timer is not armed; a refused read keeps its room; the 50 ms; the one image at a time.

**5. Four images over 8 MiB: they can repeat, so fixed.** With the link scaled down to three images of 4 MiB, the same four were asked for every second and the link closed 14 times before a change of timing let them through. Now, once a link broke with several images asked of a member, the primary asks it for one at a time until one came: one close, and all writes answered within 5 s (`TestImagesThatTogetherPassALinksQueueAllArrive`).
- It is rare: an image passes 8 MiB only with some 4 MiB of resend records of one chunk, which takes many mounts with thousands of open writes to it each (read).
- After any break with several images out, the first goes alone, so the others start one image later.

**6. The seed:** `mountClient.reads` asks again every 100 ms, for up to 30 s. It fails on 2244b721 and passes here.

## The client's benchmark
Base 2244b721 and this branch in turn, 5 runs each, machine idle. ns per operation, median (lowest to highest); 0 allocations in all.

| | Base | Branch |
| --- | --- | --- |
| 128 writes of 1 MiB in flight | 747,133 (740,432 to 782,035) | 753,907 (728,086 to 771,490) |
| 128 reads of 1 MiB in flight | 714,809 (710,117 to 718,809) | 718,333 (694,214 to 849,604) |
| 128 writes of 4 KiB in flight | 4,415 (4,381 to 4,457) | 4,380 (4,311 to 4,430) |
| 3,500 writes of 4 KiB in flight | 44,593 (42,360 to 52,052) | 43,721 (42,675 to 47,600) |
| one write of 4 KiB | 3,113 (3,041 to 3,127) | 3,085 (2,986 to 3,254) |

No difference shows; the review's 10% was one run each on a busy machine.

## Checks, on the final tree
| Check | Result |
| --- | --- |
| scripts/lint.sh, KEEP_GOING=1, MODEL_GATE_BASE=2244b721 | every check passed, 108 s |
| Every test of chunkstore, raftshard, fsclient, driver/tcp, node, and of the others that import the two changed packages: storetest, driver/uring, frontend/fuse, looptest, meta, ops, cmd/rock-solid, tools/maelstrom | 4,078 pass, 54 skipped, none failed |
| 100 fresh seeds, from 782194106, of each of the 87 seeded tests scripts/seeds.sh lists for chunkstore, raftshard and fsclient | all pass, 4.4 cpu-hours without the next row's |
| of these, TestWriteAdmissionHoldsAt90And95PercentFull, 2 minutes a seed | its two runs of 50 hit my limit of 100 minutes in the 46th seed, none failed; the last 5 of each then passed apart |
| Conformance traces of chunkstore and raftshard, seeds 0 to 39 and 10 fresh from 782195000 | all 282 byte for byte the base's, so not put to TLC again |
| scripts/conform.sh plants resend, slow, rest1, rest2, seeds 0 to 9 | pass, 939, 1,814, 843 and 847 s |
| scripts/pathcost.sh --check epoch; scripts/fault-cost.sh | pass, 6 s and 76 s |

Before the rebase, on cloud/base-wait14, the same whole-package tests passed too.

## Where it meets cloud/waitfix14-b
Only `internal/chunkstore/client.go` conflicted: the fields of `clientOp` and `Client`, `Abandon`, a lost peer, `recv` and `pump`. `SetTable` merged by itself.

## Not checked
- The two new rules on the real driver: finding 1's and 5's tests, and Raft's, run in the simulator.
- An image that is really over 8 MiB, and throughput over a network.
- The seeded runs of internal/node on fresh seeds; its whole package passed with its own.
- The posix, Maelstrom and getting-started suites.
- The review's finding 6, scans that grow with the sends on a link: left as it is.
