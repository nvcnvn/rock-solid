READY: a mount and a primary never have more on one link than it holds, so a broken link no longer hangs writes for ever (#516).

# cloud/sendbound

Base: cloud/base-wait14 (8eff800d). No note was in the mailbox at any look. `cloud/sendbound-wip` is an early milestone, to delete.

| Commit | What |
| --- | --- |
| f04eaf4c | the client's half: bounds, probe, the line in `explain mount`, a4475e1e3's test and three beside it |
| 3a4a8634 | the storage nodes' half, the design text, "Fixes #516" |
| 94114714 | some seeds of four seeded runs get links with room for two blocks |
| d1b3a7e0 | gofmt of pool_room_test.go: lint stops at it on the base too. Drop it if the base has it by now |

## 1. The cause
The TCP driver ends a link with 32 MiB queued and loses what was on it. A sender that keeps more than that unanswered and sends all of it again at once fills every new link and loses it again. Every machine is well, and nothing gets through.

**It happens between storage nodes too, and there it needs no break.** A primary with 23 MiB of clients' copies and four images of 4 MiB for one member filled the link by itself: 190 links closed in 2 s in the simulator, 0 of 27 writes answered. So it does with reads: 40 MiB asked of one node that has them at once closed the link 273 times in 3 s, with no break.

## 2. What I built, and where it differs from the brief
The bound is on the bytes **on the link**, not on those unanswered: 12 MiB (`LinkRoom`) for a client's writes to one storage loop, for its reads from one, and for a primary's copies to one member, images included.
- What is due with no room waits, in order; it counts as unanswered, so the oldest one named stays right.
- A link keeps order, so the answer to a write sent once shows that all before it arrived.
- **Why not unanswered bytes:** a stopped placement group's primary holds up to 16 MiB of its writes with no answer. Under such a bound they would keep the room for as long as the group is stopped.
- **The probe:** when writes wait and no answer comes, the client sends a read of no pool behind them. Every replica refuses it at once, also of an older release (read: `Replica.read`). It goes again every 100 ms. A primary takes the answers to its lease requests the same way.
- **After a break** writes that waited go behind those that go again.

## 3. Who can still fill a link
| Who | How much | Shown by |
| --- | --- | --- |
| A client's writes | 12 MiB | TestAMountsUnansweredWritesAllGetThroughAfterALinkBreaks (31, 40, 100 MiB; real driver) |
| Its reads' answers | 12 MiB | TestAMountsReadsAreAllAnsweredThoughTheyPassALinksQueue (real driver) |
| A fenced session's client beside the next one | 24 MiB | TestANewSessionsWritesFitBesideTheLastOnesOnTheirLink (real driver) |
| A primary's copies, and the images the member asks for | 12 + 16 MiB | TestAPrimarysCopiesAllReachAMemberAfterTheirLinkBreaks (simulator) |
| A stopped group's writes beside another's | hold no room | TestAStoppedPGsWritesHoldNoRoomOfAnothersOnTheirLink |
| Purger's and sweeper's punches, leases, peering's pages | small; pages 1 MiB | read only, no test |
| **Raft** | not bounded | read only, see below |

With the bound off, the first four fail; with the probe off, the fifth.

**Finding, read and not run: Raft.** `internal/raftshard/shard.go:240` lets 256 appends of up to 1 MiB each be in flight to one follower. A lost link is reported to etcd-raft (`shard.go:292`), which then sends one append and waits for its answer, and after that many at once again. So a follower more than 32 MiB of log behind could fill the link again and again and take the copies on it along. By the code it gains at least an append each time, so it is slow rather than stuck. It wants its own test and, if that shows it, an issue.

**One limit:** an image is up to 16 MiB when a chunk carries very many resend records. Four asked for at once would pass 32 MiB; at the usual 4 MiB they do not.

## 4. Speed
scripts/fuse-bench.sh, "remote", on this machine's disk, base and branch in turn, 5 s a job, two runs each. Changed for it, in a scratch copy: a smaller disk file, no trace split, and jobs of 64 threads. MiB/s:

| Job | Base | Branch |
| --- | --- | --- |
| 64 threads writing 1 MiB, direct | 420, 388, 410, 408 | 427, 444, 407, 389 |
| 64 threads reading 1 MiB, direct | 586, 610 | 671, 611 |
| 1 MiB writes: buffered | 285, 287 | 321, 309 |
| direct | 384, 419 | 448, 452 |
| fsync | 255, 273 | 268, 267 |
| 4 KiB writes, direct, depth 32 | 69, 63 | 69, 71 |

No loss that shows; the runs scatter by about 10%. The disk is the limit here, not the link: on loopback a round trip is far too short to test 12 MiB. By arithmetic it fills 100 Gbit/s up to 1 ms of round trip. I did not measure 16 or 24 MiB, as 12 costs nothing here. I chose 12 because two sessions at 16 make 32; the test of that passed at 16 too, so the reason is the sum, not a failure.
The client's and the store's benchmarks allocate nothing and are within their scatter.

## 5. What an operator sees
`rock-solid explain mount` prints, among the requests in hand, `link to node 3 loop 2 has no room: 2097152 bytes wait, since 7`, in the state dump's clock, as its other lines. The links' `queue_full` and "closed N times with more to send than a link holds" stay, and should now be rare. A copy held back at a primary has no line of its own: the group's oldest write names the member it waits for, as before.

## 6. Checks
All on the final tree; only a commit message changed after them. First fresh seed 543484298.

| Check | Result |
| --- | --- |
| scripts/lint.sh, KEEP_GOING=1, MODEL_GATE_BASE at the base | every check passed |
| Every test of internal/chunkstore | 1,231 tests, 8 skipped, none failed, about 40 min in 3 processes |
| Every test of fsclient, node, meta, cmd/rock-solid | pass |
| driver/tcp, driver/uring, loop (all), storetest, ops, frontend, csi, sim (all), fuselayers, recalldata | pass |
| scripts/fault-cost.sh; scripts/pathcost.sh --check epoch | pass, 2 min 45 s and 9 s |
| Conformance traces of chunkstore, seeds 0 to 39 and 10 fresh | the 85 traces are byte for byte the base's, so not put to TLC again |
| The same with a room of 8 KiB (scratch build), seeds 0 to 39 | 43 traces differ from the base's, and TLC takes all 43. resend-20 had no verdict in 400 s and passed in 2,162 s |
| 300 fresh seeds: TestAClientKeepsItsRequestIDRules | pass, 10 s |
| 200 fresh seeds each: TestReplicatedWritesSurviveFaults, TestChunkClientsWriteAcrossPrimaryChangesAndAFence | pass, 223 s and 195 s |
| 200 fresh seeds: TestAMountsWritesLandOnceAcrossSplits | 199 pass, 1 fails as on the base, below |
| 100 fresh seeds each, chunkstore: TestReplicatedWritesSurviveFaults' InTwoPools and OnASmallMemberDisk, TestChunkClientsNextHolderOnAnOldTable, TestNoChunkOfADeletedVolumeOutlivesItsSweep, TestP7SplitsAPoolWithWritesInFlight, TestNoPGServesReadsFromTwoPrimaries, TestNoFencedSessionsWriteIsApplied, TestPeeringKeepsAcknowledgedWritesAcrossPrimaries and its OnTheRealGroup, TestARefillLeavesTheGrantsTheirRoomOnTheRealGroup, TestGiveUpsUnderFaultsLoseOnlyWhatIsLost, TestTheProtocolFuzzerKeepsTheChunkServersInvariants | pass, 93 to 931 s |
| 100 fresh seeds each, fsclient: TestAMountsHistoriesKeepTheirInvariants' AcrossCrashes and WritingBack, TestTheTruncateRunKeepsItsInvariants, TestTheMountsLapseRunKeepsItsInvariants, TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack | pass, 290 to 382 s |
| 100 fresh seeds each, node: TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles, TestMountsWriteBackUnderTheLeadersGrants, TestTheSwarmRunKeepsItsInvariants | pass; the last two in two halves of 50 |

**One seed fails, on the base too:** `go test ./internal/chunkstore -run '^TestAMountsWritesLandOnceAcrossSplits$' -seed 543484433 -seeds.first=543484298`. The run's last read is refused at the primary. Its links are not tightened. The seeds after it, up to 200 in all, were run and pass. I did not look for the cause.

## 7. Meeting points
- cloud/pgwindow-516 holds the first form of `resend_test.go`; this branch's replaces it. The storage loop in it now refuses the probe, which the first form's did not answer.
- `replica.go` lost its sends and resends to `replica_link.go`: a branch that changes `send`, `resend` or `peerLost` will conflict there. Its line in scripts/sizes.sh is 1551 now.

## 8. Left
- Raft's appends (part 3), and the seed above.
- The seeded runs of fsclient and node keep the full room, so their mounts never hold a write back; chunkstore's do.
- Not run: the conformance plants, the other models' traces, Maelstrom and posix suites.
