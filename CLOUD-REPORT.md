READY: #505 and #518 are both faults of the test run, not of the product. #505 is fixed here; #518 was cured by f8cef432c, already on main, and gets its script here. Every check that fails here also fails on `cloud/base-sync15`.

No note was in the mailbox at any look. Only tests changed: 7fe07aa9 (#505) and 22c5dcea (#518).

## #505: a read of zeros after a close
- **Cause.** The run fences a session at once, with its lease still running, as long as it purges nothing. It starts its purger at the first settle of a file. In the seed the settle came 56 ms after such a fence. The purger then zeroed an unlinked file that the fenced daemon still had open and, with 936 ms of lease left, still served.
- **What a user would have seen:** nothing. The control plane fences a session only once its lease ran out, and a mount serves no read without a lease (`internal/fsclient/mount.go`, comment of `SetSession`; read, not run).
- **Stands on main and on cloud/base-sync15?** Yes, in the run: the script fails on the base (run); main's `runreps_test.go:196` is the same line (read). None of the waiting changes cures it.
- **Cure.** `fsRun.purges` (`internal/fsclient/runadopt_test.go`): the purger also waits while a daemon has yet to take the next session after such a fence. Script: `TestAFileReadUnderASessionFencedInItsLeaseKeepsItsBytes`.
- **Shown.** The script fails at b271999dd and on the base without the rule, and passes on the base with it. The issue's seed passes at b271999dd with the rule alone.

## #518: four calls that never end
- **Cause.** The daemon held four opens while no table showed its old session gone. Its lease then ran out while it was idle. The run's daemon renewed only when something woke it, and nothing did.
- **What a user would have seen:** nothing. A real node's session and heartbeat timers renew within a second (read).
- **Stands on main and on cloud/base-sync15?** No: f8cef432c, on both, cured it. With that commit alone the seed passes at b271999dd (run).
- **Test alone:** `TestAnIdleDaemonAnswersWhatItHeldOnceItsLeaseRanOut`. It fails at b271999dd and on the base with that commit's line undone, and passes on the base.

## Two more issues have the same causes (run, at b271999dd, with each issue's own replay line)
- **#507** (seed 163083407785 of the plain adoption run) is #505: it fails as reported and passes with the #505 rule alone.
- **#517** (seed 162086433424 of the closing-silently run) is #518: it fails as reported and passes with f8cef432c alone.
- The commits don't name them; close them by hand, or add `Fixes #507` and `Fixes #517` when landing.

## Siblings
- `evict` is the only way to fence at once, and the purger's one call in the mounts' runs now goes through `purges`. The metadata purge runs have no reader under a fence, and the node runs use the real control plane (read).

## Checks
4 CPUs. First fresh seed 1021678630659. Only this report changed after them, and lint ran again on the final tip.

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, base cloud/base-sync15, the known gofmt slip formatted in the tree only | passes, 134 s |
| `internal/fsclient`, whole | 1,582 s, one failure, on the base too (1 below) |
| `internal/node`, `internal/frontend/fuse`, `internal/driver/tcp`, `cmd/rock-solid`, whole | pass, 915 s |
| 1,000 fresh seeds of each of the 7 adoption runs | 6,999 of 7,000 pass, one failure, on the base too (2) |
| 300 fresh seeds of each of 12 other runs: 6 of the mounts, 1 mixed clients, 1 sized, 4 truncate | 3,599 of 3,600 pass, one failure, on the base too (3) |
| recall conformance, seeds 0 to 39 | two traces rejected, on the base too, byte for byte the same traces (4) |
| recall conformance, 10 fresh seeds | pass, 1,008 s |

The seeds took about 4 hours. One shard was killed for lack of memory, by my own GC setting; it ran again whole and passed.
`pathcost.sh` and `fault-cost.sh` did not run: no product code changed.

## Failures that stand on cloud/base-sync15, not touched here
1. `go test ./internal/fsclient -run '^TestPlantedMountBugsFailTheMountsRun$'`: none of the 43 seeds from 81 catches the plant `handOutFirst`. Over seeds 0 to 123 the base catches it on 5 (0, 11, 14, 19, 34) and this branch on 4 (the same without 19), not the 9 of 59 the table says. Suggested: first seed 0 and `seeds.For(4, 124)`. This would fail a gate.
2. `go test ./internal/fsclient -run '^TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack$' -seed 1021678630853 -seeds.first=1021678630659`: a write through a handle whose writes a crash lost returns ENOSPC, where the check allows no such errno. Cause not looked for.
3. `go test ./internal/fsclient -run '^TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther$' -seed 1021678630805 -seeds.first=1021678630659`: a rename of a directory is unanswered 7.8 s after it was sent, at step 30 with one Txn in flight. Cause not looked for; it may be a hang of the product.
4. `RUN='^TestConformRecallMixed$' SEED=22 scripts/conform.sh`: `recall-mixed-22-3`, no step for line 98 of 195. `RUN='^TestConformRecallTruncate$' SEED=34 scripts/conform.sh`: `recall-truncate-34`, no step for line 226 of 355. Causes not looked for.

## What is left
- Nothing for #505 and #518. The four failures above need an owner; 1 and 4 would stop a gate, and 3 is the one to look at first for the product.
