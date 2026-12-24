READY: #513 and finding 2 are fixed at their causes, findings 5, 6 and 7 are done, finding 4 is not (below). Every check passed on the final code.

# #513: a healthy disk fails a long write's copy when readers hold its memory

Land `cloud/roomcut-b`, three commits on `cloud/base-stack4-c`. `cloud/roomcut` is the same change with its history out of order: drop it. Mailbox: looked six times, no note.

## The cause and the fix

A 4 MiB copy lies in one buffer. The log takes at most 248 KiB in one record, so the disk copied the write into a buffer for each record, and freed the first one
only then. With readers holding the rest of the pool there was no room, the disk refused a copy it already had in memory, and the primary ended the interval.

A buffer can now be cut in two where it lies: `core.BufPool.Split` (`internal/core/pool.go:257`). The two parts stay in place, so it takes no room and copies nothing.

- `writeItems` (`internal/chunkstore/store.go:1088`) cuts a long write that way. It can no longer fail, and the use `UseStored` is gone.
- `memberEdges` (`store.go:870`) does so for a punch's two edges. It had the same mistake for one or two blocks of 4 KiB (found by reading, then run).
- **How far it goes:** a write or punch that a member has taken in needs no buffer from there to the log (read: `memberEdges`, `writeItems`, `Submit`; run: the test with not one free block).
  The one other place that takes buffers for a copy is a recovery's (`recover.go:305`). It has the pool's reserve, sized for it, and I left it.
- **The review's tried fix** (from the end, shrinking as it goes) still needs 248 KiB free, so an empty pool still ended the interval, and it copies every byte.
- **Cost:** a 2 MiB write takes 0.93 ms of the loop where it took 1.8 ms; no allocation in any write benchmark (`BenchmarkStoreWriteLong` is new). An entry of `docs/tech-debts.md` is resolved by it.

**Why the review's case of two disks got faster.** I rebuilt one (two disks, each a member of the other's group, 13 writers of 4 MiB each, reads holding part of the pools) and counted. Without
the fix both groups' intervals end within 0.5 s, and the test grants no next one, so nothing more is answered: 0 to 6 answers in 1 to 2 s. With it no interval ends: 40 to 42 in 1 s, 83 or 84 in 2 s. So the number shows
intervals that ended, not speed. I did not have the review's own script.

**What stays (run).** Reads that hold 12 or 14 MiB beside clients' writes at their limit leave under 4 MiB free, so no 4 MiB copy gets in, and two disks that owe each other copies stand still until
reads end; then they go on. The base ended the intervals there instead. It is now in `docs/design/modularity.md`.

## Findings

1. **Finding 2 was still so (run).** #408's fix changed which versions a failed one refuses, not the count of whole ones. A write refused before it is logged or sent (`store.go:1042`) no longer enters the chunk's list; it
   gives back its number, its snapshot epoch and its buffers. The mark `unsent` and its three checks are gone. Tests: the review's, and one that a snapshot keeps its blocks past such a write.
2. **Finding 7:** the seed test of #98 is deleted. `TestAWriteThatTakesARefusedOnesNumberIsWholeAtItsPrimary` fails when the number is not given back.
3. **Finding 5:** `TestEveryMessageKindHasItsUseOfThePool` lists every `Kind` and fails for one it does not know.
4. **Finding 6:** one seed in four of `TestMountsWriteBackUnderTheLeadersGrants` has the limits, 8 MiB for clients' writes. Seeds 3 and 7 held back 5 and 2 messages. 64 s, before 67 s.
5. **Finding 4 is not settled.** The refusal is of the second buffer, the members' (`mergedCopy`, `store.go:1127`), which this change does not touch. It would take the pool to count that buffer from the write's arrival until it is made, also while the write waits in the
   store. Then only a pool with nothing left refuses it. The price: at most 24 MiB of waiting writes get in, where it is nearly 48 now. No protocol step changes.
6. **Three tests on the base had a full pool fail a copy**, which cannot happen now. They fail it another way (a fenced session, a volume being deleted, a mark for maintenance), and each fails when its rule is taken out.

**The review's tests:** taken in are the readers' (one case of four, 60 ms simulated; fails 9 ms in without the fix), the reused number's and the pool's count against a model (20 seeds, not 300; catches six plants).
Left out: the one beside a recovery, as it measures (over 8 draws, writers with no answer after 4.5 s: 13 on the base, 11 with the review's fix, 12 with this one), and the frame cut off in the middle, whose plant four other tests catch.

#474: not seen; the simulator has no such client.

## Checks

First fresh seed 613913847. All on the final product code; the seeds and the packages other than chunkstore ran before the last edits to three tests of `internal/chunkstore`.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, base `cloud/base-stack4-c` | passed | 89 s |
| `internal/chunkstore/...`, every test, final tip | passed | 43 min |
| every other package | passed | 61 min |
| 100 fresh seeds of each of 20 tests of `internal/chunkstore` and `internal/loop/looptest` | passed, 2,000 | 38 min |
| 100 fresh seeds of each of 8 tests of `internal/node` | passed, 800 | 63 min |
| the pool's two model tests, 3,000 fresh seeds each | passed | 2 s |
| conformance, the epoch model: scripted traces, seeds 0 to 39 of both seeded runs | 86 traces passed | 41 min |
| the same, 10 fresh seeds | 13 traces passed | 7 min |
| `scripts/fault-cost.sh`, `scripts/pathcost.sh --check epoch` | passed | 40 s, 6 s |

The seeded tests were chosen by a run with a panic at the two changed places over up to 16 seeds of every seeded test of chunkstore, node, looptest and fsclient: those that reached one, and three more by judgement.
`TestWriteAdmissionHoldsAt90And95PercentFull` and `TestTheMixedClientsRunKeepsItsInvariants` ran out of that probe's 70 s, so whether they reach it is not known; both passed at their own seeds.

## Other branches

- `cloud/keepbuild-d` adds `AllocAt` beside `Split` in `internal/core/pool.go`. The only clash in the pool is text at the end of `internal/core/pool_test.go`: keep both. By reading, the two work together.
- `cloud/lostrecord2-c`, `cloud/keepbuild-*`: `scripts/sizes.sh` clashes in the line of `store.go`. Take the merged file's length.
- `cloud/purgeblock2-f` merges clean, `-g` but for this report. The other clashes of these branches are in files this one does not change.

## Left

Finding 4. Nothing here ran on a real disk or network. The limits on what writes hold still count bytes, not pieces.
