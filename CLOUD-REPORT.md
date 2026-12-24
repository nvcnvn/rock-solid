READY: LAND the four commits of `cloud/base-room13`; first format one line in the layer below, or lint fails the gate (finding 1).

# Review of #513's fix: a disk never fails a copy it took in for want of memory

Reviewed: `origin/cloud/base-keep12-b..origin/cloud/base-room13`. Mailbox: looked four times, no note. I found no panic, no lost or doubly freed buffer, and no
two writes under one version. `REVIEW-KEEP.patch` holds the two planted runs below, to apply on `cloud/base-room13`; it is not for landing, nor is the test file.

## Findings

1. **BLOCKING for the gate, not of this change (run).** `internal/chunkstore/pool_room_test.go:61` is not gofmt-formatted, so `scripts/lint.sh` stops there with "gofmt needed".
   `59d36407` (the simulator's link limit) brought the line; `cloud/base-keep12-b` fails as well, `cloud/roomcut-b` does not. Fix: `gofmt -w` on that file, in the layer that added
   it. With only that done, in a throwaway commit, every lint check passed.
2. **MINOR, older than this change (run).** Two disks that owe each other copies can stand still for as long as answers to reads hold the memory.
   `TestReviewTwoDisksThatOweEachOtherCopies`: with 30 MiB of answers held on both disks, no write was answered in 2 s, and none was refused; 25 were in the 500 ms after they were let go. The base does the same.
   With 14 MiB held the base asked for 4 new intervals in 500 ms, this change for none, with 85 answers in 2 s. (The base had 3, but the test starts no next interval, so that count says little.)
   `docs/design/modularity.md:215` says that 12 MiB of reads leave no room for a copy. Held at 12 to 22 MiB, about 40 writes a second still went on: "may leave no room" is nearer. See question 5 for the bound.

## The questions

1. **A panic in `Split`: none found.** By reading: only sends keep a buffer (`tcp/hold.go:75`, `:124`, `loop.go:305`), and what a primary sends is `mergedCopy`'s own buffer or a recovery's
   image, never the buffer a write came in. Each received frame has a new buffer. A write given back (`ErrCounter`) goes back before it is cut or sent. A loop never sends to itself; the purger's
   loopback carries no data. io_uring takes no reference: it quarantines, which `Split` handles. A size that is no whole block cannot come in: `DecodeUpdate` and `admit` check a write's length, and
   `memberEdges` a punch's, before the cut.
   By run: the simulator kept every sent buffer for 8 s, or until they held an eighth of the pool. 60 fresh seeds of each of 6 tests: about 900,000 kept sends, and about 57,000 cuts in the three of them that write long: no panic.
   This simulates what the drivers keep; it did not use a real socket under load.
2. **Ownership: right (run).** `TestReviewALongWriteWithAFailedPartGivesEveryBufferBack` fails each of the first 8 disk writes after a 600-block write, a member's and a primary's: the pool's bytes and
   buffers are back where they were each time. A log that refuses at `Submit`, a fence between two parts and a stop were only read: each part has one owner, its item, and the paths that free items did not change. The cap on buffers can be passed by cuts, but
   every pool in production has none (`NewPool(..., 0)`).
3. **The number given back: no order found that gives two writes one version.** By reading, it is taken and returned inside one call of `submit` (`internal/chunkstore/store.go`), before `Ordered` is filled, so no
   other write, member, peering answer or recovery can see it. By run: one buffer for the members in five was refused at random, 6 tests, 60 fresh seeds each: about 28,000 refusals, 6,000 of them
   behind a write still waiting, with crashes, primary changes and recoveries. No invariant broke. Without the number's return two of the author's tests fail, without the epoch's one.
4. **The log: right.** The records are as before; only where their bytes lie differs, and `accept` still checks each part's length. The whole-chunk slot path is unchanged (read). The tests of a crash at every action, with and without slots, pass.
5. **The standstill.** It ends once reads' answers leave. Readers that never stop did not cause it: 256 readers of 128 KiB a disk for 6 s left 50 writes a second, the slowest 3 s, every writer answered; 32 readers of
   1 MiB for 3 s left 51 a second, with 2 of 52 writers not yet answered at the end. A client that stops reading is cut off after 10 s, and a link held for want of room closes after 8 s. A client that reads slowly
   but steadily has no bound (read). The operator sees `buffer_pool_full` in status, as the pool is over nine tenths full (read).
6. **The three tests still show what their names say (run).** Each fails when its rule is taken out: the store forgetting the failed version, the replica forgetting it, the primary forgetting held writes.
   The burst still overflows the pools: 7, 14 and 14 refusals for room.

## Checks

On `cloud/base-room13` itself, but for lint's second run.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, base `cloud/base-keep12-b` | FAILED, finding 1; passed with that line formatted | 169 s, 302 s |
| `internal/chunkstore`, all 1,218 tests in 3 parts | passed, but those that skip without a flag | 32 min |
| `internal/core`, `internal/loop/...`, `internal/raftshard`, `internal/driver/...`, `internal/chunkstore/storetest` | passed | 5 min |
| 100 fresh seeds from 876615139 of 21 tests of chunkstore, 6 of looptest, 7 of node | passed, 3,400 | 73 min |
| epoch conformance: scripted traces, seeds 0 to 39 (with them the scripted ones of the other models) | passed | 42 min |
| the same, 10 fresh seeds from 876615139 | passed | 5 min |
| `scripts/fault-cost.sh`, `scripts/pathcost.sh --check epoch` | passed | 109 s, 8 s |
| write benchmarks | 0 allocations; 2 MiB in 0.92 ms; a block costs what it did on the base, within noise | |

The planted runs: first seed 211101693. Seeds 211101695 and 211101731 of `TestReplicatedWritesSurviveFaultsInTwoPools` left calls unanswered under the keeping patch. That is the patch, not the change: these seeds let
writes hold little of the pool, and the kept buffers count as writes'. Both pass on the tip and the base unpatched. The first passed once a keep ended after 8 s, the second after 1 s. The seeds after
211101731 were then run with 1 s keeps.

## Not checked

- A real disk with real sockets under load. The simulator drops a link at once when a pool is empty, where the TCP driver holds it for up to 8 s, so the times under 5 are the simulator's.
- The packages that import these beyond those above: only their seeded runs and conformance, not every test. The author ran them on `cloud/roomcut-b`.
- The 13 readers of 4 MiB: my run was killed for memory after 2 s, with writes still going at 50 a second.
- `TestWriteAdmissionHoldsAt90And95PercentFull`: skipped without its flag in the package run, and it ran out of my 25 s probe.
