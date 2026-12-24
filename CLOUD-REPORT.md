READY: LAND cloud/sendbound (f04eaf4c..94114714, d1b3a7e0). It ends the hang of #516; nothing found loses or reorders data. Finding 1 is a new, narrow stall of reads: file it, and correct the design's sentence on it with the landing.

# cloud/review-send16

Reviewed: `origin/cloud/base-wait14..origin/cloud/sendbound` at bba67e62. No note was in the mailbox at any look. The branch adds only tests, benchmarks and this report: `internal/chunkstore/review_send16_test.go`, `review_send16_bench_test.go`, `internal/raftshard/review_send16_test.go`. **Three of the tests fail on purpose, one for each of findings 1 to 3,** so do not land the files whole.

## Findings
**1. MINOR, a regression: reads that wait at a node hold the room of all other reads there (run).** `client_room.go:33` and `client.go:404` give a read's bytes back only once it is answered or refused, or its link is lost. The probe frees writes alone. A primary parks a read whose session floor is newer than a pending write of the same chunk (`replica_park.go:168`, `settleFirst`). 12 MiB of such reads stop every read of the mount from that storage loop, healthy placement groups included.
- Repro: `go test ./internal/chunkstore -run TestReadsThatWaitForAWriteHoldNoRoomOfAnotherPGsReads`. 14 reads of 1 MiB wait for a write that one member does not answer, and a 4 KiB read goes to a well PG beside them.

| The member | Base | Branch |
| --- | --- | --- |
| cut off | 1 ms | 2,558 ms, once: the resend after 2 s is then refused, as the read lease ran out |
| its disk hangs, its leases go on | 1 ms | no answer in 20 s, each of 5 times, when the test stopped waiting |

- Why not BLOCKING: it needs a session table newer than the pending write, 12 MiB of reads of the chunk it is to, and a silent member. The detector marks a hung disk down after `member_timeout` (1 s; read, the test has no detector). It has no end while the control plane has no leader as well.
- `docs/design/chunkstore.md`, "What has left the link holds no room, answered or not", is untrue for reads.
- Suggested: have the primary refuse a read that has waited in `settling` for some 100 ms. A refusal gives the room back, and nothing comes back later to overfill the link.

**2. An older fault, on the base too, to file: Raft closes the link once per MiB past 32 (run).** This is part 3 of the author's report. `shard.go:240` allows 256 appends of 1 MiB in flight. Repro: `go test ./internal/raftshard -run TestAFollowerFarBehindGetsItsLogWithoutBreakingItsLink` (simulator, network delay 50 us); base and branch give the same numbers:

| Behind | Level after | Link closed for a full queue |
| --- | --- | --- |
| 16 MiB | 22 ms | 0 |
| 31 MiB | 35 ms | 0 |
| 64 MiB | 3.2 s | 31 times |
| 128 MiB | 9.6 s | 95 times |

It is slow, not stuck: each round gains the one append etcd-raft probes with, about every 100 ms, and loses the rest. The leader never lost the follower's lease in the run. Each close also loses the copies on the link, which go again 10 ms later; a copy that needs over 100 ms to cross would not get through until the follower is level (read, not run). Suggested: `MaxInflightBytes` in `raftConfig`, well under the 20 MiB `LinkRoom` leaves.

**3. MINOR: a table that comes within 10 ms of a break sends waiting writes ahead of those sent before (run).** `SetTable` (`client.go:251`) sets `at = 0` for each write never sent, which undoes what `EvPeerLost` just set. Repro: `TestATableAfterABreakSendsNoWaitingWriteAheadOfThoseSentBefore`: writes 13 and 14 go first, then 1 to 10. So f04eaf4c's "writes that waited go behind those that go again" does not always hold. No harm found: a new write overtakes in the same way on the base, a file has one flush in flight (`fsclient/writeback.go:138`, read), and the oldest ID named stays 1. Suggested: leave `at` as it is for a peer whose link is gone, or drop the claim.

**4. MINOR: rules no test holds,** see Mutations. I wrote tests for four of them, which pass on the branch and fail with their rule undone. Worth taking over: `TestAnAnswerToAWriteSentAgainFreesNoRoom`, `TestASmallWriteGoesBehindOneThatWaits`, `TestAProbesTimerIsArmed`, `TestARefusedReadHoldsNoRoom`.

**5. MINOR: an image over 8 MiB (read).** The author names this limit: four images asked for at once can pass 32 MiB together. The member would then ask for the same four again, so it could repeat for ever, not only once. Not run; I did not work out how many resend records it takes.

**6. MINOR: two scans grow with the sends on a link.** `linkSends.arrived` walks all of them when the answer's send is already off the link, 1.8 us at 3,000 sends (run), and `probing` does at each pump while writes wait. The base's own scans of the client cost far more; at a primary this one is new.

## The failing seed: the run's check, not the product
`TestAMountsWritesLandOnceAcrossSplits -seed 543484433 -seeds.first=543484298` fails on the base with the same answer. The run ends with one raw read per chunk (`readNow`) that never tries again. In that seed a disk has just been marked down, and the new primary holds no read lease from the other member yet, so it rightly refuses. With the check asking again every 10 ms, the read is refused for about 0.6 s, then answered with the right bytes, and the seed passes. A real client asks again. Fix: have `mountClient.reads` retry a refused read.

## Mutations
Each rule undone alone, run against the tests aimed at the change; those that survived, but C8 and R5, then against 209 tests of chunkstore, the real-driver tests and the dump test. The rest of chunkstore was not run on them.

**Caught:** no bound on writes, on reads, on copies; no probe; no second probe; no write's answer counted; an answer frees its own bytes only; an item longer than the room never goes; room of 24 MiB; `asked` kept past a lost link; an answered read keeps its room; the client's link kept past PeerLost; waiting writes not put behind those sent again; a later copy overtakes; acks not counted; nothing sent once room comes.

**Not caught:**

| Rule undone | What it would do |
| --- | --- |
| an answer to a write sent again counts (`client.go:433`) | bytes taken as arrived that are not; my test holds it |
| a small write passes one that waits (`client_room.go:42`) | order; my test holds it. The same for reads: no test |
| the probe's timer is not armed | the next probe waits for another timer, up to 2 s; my test holds it |
| a refused read keeps its room | reads of others wait; my test holds it |
| a read sent again needs room again; a moved read keeps the old link's room; `Abandon` keeps `asked` | no test |
| **a grant frees no room, or a lease request is not put on the link** | the way out when a member parks copies, which the design relies on: no test |
| `resend` leaves `full` set; the primary's link kept past PeerLost; a held copy is timed as sent | no test; the first two only delay, as answers clear them, the third skews a member's latency |
| copies go on at any room, or only at none; `lost` ignored in `arrived` or `sendWaiting` | timing only, by reading |

## Attacked and not broken
- **Waiting for ever, writes and copies:** an answer, a lost probe, a break, a fence, a stopped PG, a write or image longer than the room, a room just short of the next item. Moved PGs, a member that leaves and a successor daemon were read, and the seeded runs with tight links cover the first two.
- **A silent node, link up:** 601 probes and no more writes in 60 s; the 613 entries kept go with the link.
- **"All before it arrived":** the driver keeps one connection per peer and delivers PeerLost when one replaces another (`driver.go:329`, read). IDs differ per send at a primary, and at a client a resent write's answer does not count, so an answer from an earlier connection matches nothing.
- **Oldest unanswered:** writes that wait have an ID and count (read, and TestAClientKeepsItsRequestIDRules).
- **Older releases:** `Replica.read` is unchanged by the branch and refuses a read of no pool without changing state (read).
- **`Model: none` is right:** a write or copy held back is one not sent yet, and the probe is a refused read that changes nothing at the replica. The rule that applies, epoch/neg-log-out-of-order, has its plant still in `replica_link.go`.
- **Cost,** ns per operation, one run each while other checks ran; 0 allocations in all:

| Client benchmark | Base | Branch |
| --- | --- | --- |
| 128 writes of 1 MiB in flight | 446,455 | 493,958 |
| 128 reads of 1 MiB in flight | 286,692 | 287,040 |
| 128 writes of 4 KiB in flight | 2,772 | 3,154 |
| 3,500 writes of 4 KiB in flight | 41,917 | 43,658 |
| one write; one read | 1,598; 1,218 | 1,772; 1,319 |

The 1 MiB write is mostly the copy into the pool. With one run on a busy machine, take differences of 10% as noise or a small cost, not as measured.

## Checks, on cloud/sendbound's tip
| Check | Result |
| --- | --- |
| internal/chunkstore whole, in 3 parts | 1,231 tests, none failed |
| internal/fsclient whole | 849 pass, 8 skipped, none failed |
| internal/driver/tcp whole, with the tests of connect's two plants | pass, 5 s |
| The real-driver tests of the change, 20 times | 20 pass, 4 at once |
| 100 fresh seeds each of 21 seeded runs, 17 of chunkstore and 4 of fsclient, from seed 367766546 | 2,100 seeds pass, 1,956 s |
| Conformance plants (resend, slow, rest1, rest2), seeds 0 to 9 | pass, 5 min 34 s, 16 min 22 s, 8 min 21 s, 8 min 18 s |
| scripts/lint.sh, KEEP_GOING=1, MODEL_GATE_BASE at the base | every check passed, 2 min 27 s. A first run in the background failed rwx-bench.py's self-test, which needs an interrupt signal such a shell ignores |
| scripts/pathcost.sh --check epoch; scripts/fault-cost.sh | pass, 6 s and 93 s |

## Not checked
- A primary's own path has no benchmark here, and no throughput was measured over a network: the author's figures stand as claims.
- Raft's catch-up beside copies on the real driver.
- The conformance traces with a small room, which the author ran; seeded runs of internal/node.
