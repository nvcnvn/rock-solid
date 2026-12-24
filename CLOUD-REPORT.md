READY: both causes found and fixed. The rename's stands on main (fix on cloud/renamewait-b); the ENOSPC is the run's rule, on sync15 alone (fix here)

Two failures of `cloud/base-sync15`, two branches. No note for `renamewait` in the mailbox.

| Branch | Starts at | Holds |
| --- | --- | --- |
| `cloud/renamewait-b` | `cloud/base-batch1224e-3` (cf66fe3b7) | the fix of 1, for main |
| `cloud/renamewait` | `cloud/base-sync15` (027c63617) | the fix of 2, a rule of the run, and this report |

`rename.go` is the same file on main, the batch base and sync15, so 1 lands from `-b`; `cloud/renamewait` does not hold it, and seed 1021678630805 fails there until it does.

## 1. The rename that is not answered: a fault of the product, on main too
- **Cause** (run). A directory moved to another parent has the daemon climb from the new parent to the root: cached parents first, the others read from the store one after the other. Cached ones can be from before other nodes moved the directories, and then the climb goes in a circle. In the seed, `0x210000000001`'s cached parent is `0x320000000001`, whose parent in the store is the first. It noticed only at 4,096 directories (`maxDepth`, `internal/fsclient/rename.go`), then began again with every parent read.
- So it does not chase something that changes, nor wait for something lost: it repeats a useless read about 2,000 times, 2.7 ms each in the simulator, after the faults are over.
- **How long at worst.** One circle costs up to about 4,000 reads in a row: 1,370 with one unseen directory in it, 3,975 with 64 (run). At 0.2 to 1 ms a read that is 1 to 4 s. It ends, with the right answer, and the next rename does 2 reads (run). Beyond that a rename tries again for as long as other nodes move its ancestors between its reads and its Txn, as `docs/design/namespace-operations.md` accepts for names; no bound there, read and not measured. The kernel holds the mount's rename lock meanwhile, so other moves across directories on that mount wait (known of Linux, not run).
- **Needs** only ordinary calls: this node has `a/b`; another moves `b` to the root, makes `b/c` and moves `a` into `c`; a mkdir here in `a` learns `a`'s new parent; then `mv x b/`.
- **Fix.** The first climb starts over with every parent read as soon as it meets a directory twice: 6 reads in place of 1,370, 69 in place of 3,975 (run).
- **Test.** `TestARenameWhoseCachedAncestorsFormACircleIsAnsweredWithinAFewReads`: fails before the fix, passes after. With the fix on sync15, seed 1021678630805 passes.
- **Siblings** (read). No other loop follows cached parents: `up`, `readdir`, `link` and `setattr` take one, and the Txn checks it.

## 2. ENOSPC after lost writes: a rule of the run; the daemon is right
- **Cause** (run). A device refused the flush of the process's earlier, buffered write. The next call, an `O_DIRECT|O_DSYNC` write in several WRITEs, had its first WRITE answered ENOSPC for that; the daemon crashed; its successor answered the others EIO. The kernel returns the first error. No loss is left untold: the program hears of it from this call.
- The check (`lostCall`, `internal/fsclient/runadopt_test.go`) allowed ENOSPC only for a flush refused since that call began, and this one was refused 1.6 ms before.
- **Main** does not have it: neither the synced write of the run nor the daemon's (`mustSync`) is there or on the batch base.
- **Fix.** The check asks what the run asks of every call (`excused`): a flush refused since the handle's open or last report. It is not blind: ENOSPC with no refusal, with one from before the open or already reported, or from an fsync still fails (`TestAWriteThatSyncsAcrossAnAdoptionMayReportARefusalFromBeforeTheCall`, whose first case fails under the old rule). Seed 1021678630853 passes.

## Failures that stand on the bases, not touched here
Each was replayed on the untouched base and fails there with the same output.
1. `cloud/base-batch1224e-3`: `go test ./internal/node -run '^TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile$/^frozen$'`: a purge from before a restore frees 3 chunks of the restored file. **Main passes it**, so something in the batch broke it. Look at this one first: it is data lost, unless the test is at fault. Cause not looked for.
2. `cloud/base-batch1224e-3`: `go test ./internal/node -run '^(TestStoppedGroupsHoldUpNoOtherChunkOfASweep|TestARefusedChunkIsAllASweepLeaves|TestAnUnfoundChunkIsAllASweepLeaves)$'`: the sweep of a deleted volume leaves chunks of groups that serve. Main has none of the three tests.
3. `cloud/base-batch1224e-3`: `go test ./internal/fsclient -run '^TestALossNotedByNobodyFailsTheMountsRuns$'`: none of the 25 seeds from 9 catches the plant. Main passes it.
4. `cloud/base-sync15`: `TestPlantedMountBugsFailTheMountsRun`, the plant `handOutFirst`, as `cloud/adoptbugs` reports. Not replayed again on the base.
5. `cloud/base-sync15`: `internal/chunkstore/pool_room_test.go` is not formatted, so `scripts/lint.sh` stops there.
6. `cloud/base-batch1224e-3`: `go test ./internal/fsclient -run '^TestTheMountsAdoptionRunMakesEachNameOnce$' -seed 7369054146 -seeds.first=7369053907`: a read returns EIO where the run finds no fault to excuse it. Main passes this seed, which may be only another schedule. Cause not looked for.

## Checks
4 CPUs, no hosted runner. First fresh seed 7369053907.

| Check | `cloud/renamewait-b` (e34ee98c8) | `cloud/renamewait` (1da1771f3) |
| --- | --- | --- |
| `scripts/lint.sh` from its base | passes, 5 min | stops at failure 5; passes with that file formatted in a commit not pushed |
| `internal/fsclient` whole, 4 parts | all but failure 3; parts of 250 to 566 s | all but failure 4; parts of 348 to 615 s |
| importers | `driver/tcp`, `frontend/fuse`, `cmd/rock-solid` pass; `node` all but failures 1 and 2, 938 s | not run: only `_test.go` files change |
| 300 fresh seeds each | all 26 seeded tests of `internal/fsclient`: all pass but failure 6 | the 4 adoption runs that write back (`WritingBack`, `Copying`, `ClosingSilently`, `MakesEachNameOnce`): all pass |

## Not checked
- The two fixes together, but for seed 1021678630805 on sync15 with the new `rename.go`.
- Conformance traces, `scripts/pathcost.sh` and `scripts/fault-cost.sh`: no spec changes, and the climb is in none.
- A real kernel or a real cluster: the reads were counted in tests, the times are the simulator's or worked out from them.
- `sync15`: the 22 other seeded tests, which this rule does not reach unless they adopt a daemon while writing back.

## What is left
- Land `cloud/renamewait-b`, and take the fix of 2 into the sync15 line.
- An owner for failures 1, 2, 3 and 6 of the batch base; 1 to 3 would fail its gate.
