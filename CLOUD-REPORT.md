READY: the lost middle part of #551 is noticed, and so is a second way to the same wrong data. But the base itself fails four tests that main passes, below

Branch `cloud/midpart551`, two commits over `cloud/base-batch1225y-2` (`8666aa4e3`): the fix, and two more tests of it (`chunkstore tests: a disk past a lost record still
reports what it holds whole`), pushed after a first report commit. Squash them if you like. Mailbox: no note found, last looked for before this report.

## The fault

An undecided write lies in several log records. The disk logs its parts again one at a time, so that the old records stop holding the log. When the new
record of one part rots and the disk restarts, that part is gone. Only chunks named after the lost record were doubted, and here the parts left lie before
it. The disk said "whole", was not refilled, and the range read as it was before the write, with no error.

**Found beside it, not in the review:** the same when the group had decided to keep the write before the restart. Replaying the decision settles the parts left
and forgets that one was missing. `TestAMiddlePartLostBeforeTheDecisionThatKeptItIsNotWhole` fails on the base and on main (run). A check at the end of replay alone,
as the review's direction reads, does not see it.

## The rule (`Store.noteGaps`, `Store.unbroken` in `internal/chunkstore/store_peer.go`)

Past a lost record the disk asks `unbroken` of every chunk its replay holds entries of: at its start, and before a replayed decision settles them. A gap in block or
version numbers puts the chunk in doubt. So does a writer's entry that lies past the first blocks found, unless those start at block 0. For a chunk with no entry
after the record the writer may lie before its blocks in another record. This rests on the order in which entries are logged again, the writer first
(`relogHeld`, `oldestHeld`): I argued it by reading, and the random histories below never broke it.

Rejected:
- `unbroken` as it was, asked of all: it wants the writer and the first blocks in one record, which a write logged again rarely has.
- Looking for the gap where the version is put together (taking it for torn): that keeps no doubt. Once the parts left are logged again and a checkpoint passed the
  lost record, missing first blocks no longer show (by reasoning, not run).

**Please review one thing with care:** two changes also loosen the rule for chunks named after the record, which `973e6682b` had just tightened. Versions that the
checkpoint's index maps whole no longer count, and first blocks from block 0 on need no proof. Without the first, a sound chunk with a checkpoint in its middle was doubted.

## Cost: copies reported whole past a lost record, 300 random histories each (seeds 0 to 299, base against this)

| Histories | Base | Now |
|---|---|---|
| nothing logged again | 324 | 346 |
| the same, other copies chosen | 339 | 360 |
| writes logged again in part, the worst case | 73, of them 8 wrong | 57, none wrong |

In the last row 24 of the 65 sound copies are doubted now and were not before; 15 that were doubted are now proven. With `unbroken` as it was, asked of all, the row reads 44.
A doubt costs a refill. Where every copy left is past a lost record, the chunk reads as an error until a second give-up.

## The random run

`TestAWriteLoggedAgainAndLostInPartIsNotWhole` (400 seeds in `scripts/seeds.sh`) loses the entry logged again last half of the time, stalls checkpoints or lets them
pass, and decides in between. Without the fix about 3 in 100 histories fail (53 of 1,632, with the two loosenings in place), the first at seed 44; the review's run found 1 in 4,000.
Each part of the rule taken out alone fails a scripted test (run).

`TestAChunkStaysInDoubtPastADecisionWhoseListIsLost` now plants `gapsUnseen` beside `markerEndsDoubt`: the new check catches its case by itself.

## Checks

The store's code did not change after these runs; the second commit adds tests alone, run 30 times each, and lint ran on it.

| Check | Result |
|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | passed |
| `internal/chunkstore` whole, in 24 parts | passed but one test, below |
| `internal/node`, `internal/disklog` whole | passed, 785 and 485 s |
| the other importers: ops, meta, loop, storetest, both drivers, fuse, `cmd/rock-solid` | passed |
| `internal/fsclient` whole | passed but two tests, below |
| 1,000 seeds from 299709780 of each of the 17 runs with restarts, rot, lost records or give-ups | passed but one seed, below |
| 2,000 more of the new run from 55100000 | passed (before its last rename) |
| conformance: scripted, then primary-change and resend on seeds 0 to 39 and 20 from 299709780 | passed: 80 and 40 seeded traces |
| `pathcost.sh --check epoch`, `fault-cost.sh` | passed |

The 17 runs: the two of reported-whole versions, give-ups, rot and sticky regions (each on slot disks too), a member past a lost record, held writes of PGs decided apart, replay past
pending writes, replay builds, cleaner crashes, recovery and rebuild, the crash oracle, replicated writes, and primary changes (also at min_live 1).

## Four failures of the base, not of this change

Each gives the same output on `8666aa4e3`. All four pass on `origin/main` (`e90a94864`), so commits of the batch brought them in, found by bisection over its 19 commits. Not repaired here.
**The first three run on default seeds and will fail a gate of this base.**

| Test | First fails at |
|---|---|
| `internal/chunkstore` `TestEveryFreedChunkIsInAStoppedDisksList`: "0 chunks read zeros and 40 data: the runs prove nothing" | `8666aa4e3` a missing list that waited is not logged behind the PG's writes |
| `internal/fsclient` `TestReviewDumpsCutLineReachesAFailureDump`: no failure dump names the cut pass | `88a357763` a drive is formatted only if its first 64 MiB read as zeros |
| `internal/fsclient` `TestTheTruncateRunKeepsItsInvariants`, at `truncrun_test.go:602` | `88a357763` |
| `go test ./internal/chunkstore -run '^TestRotAmongFaultsIsRepairedOrTrulyLost$' -seed 299710387`: disk 5 "holds no valid superblock but is not blank" | `88a357763` |

The first two look like runs whose schedule moved, so that they no longer reach their case (read, not proven). The last may be a real fault of `88a357763`: a store refuses to open where the run says it must not. The seeds after
it in its part were run apart and passed.

## Not checked, and left

- Why the base's four tests fail, beyond the commit.
- No TLC run: no spec changed. The conformance plants, `posix`, `maelstrom` and `round.sh` were not run. Lint's vulnerability check only as this network allows.
- The review's findings 2 to 5, as the brief says.
- `scripts/seed-times.tsv` has 20 s for the new run, an estimate from this machine.
- Outside the checkout this machine keeps `/basewt`, `/newwt`, `/st`, `/msg` and two test binaries in `/`: scratch of mine, whose removal the session's safety check refused. The first two are git worktrees.
