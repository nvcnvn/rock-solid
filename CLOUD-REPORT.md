RUNNING: only the 100 fresh seeds of every seeded test of internal/fsclient are still going

# keepjoin: the three parts of the kept buffers (#497) in one branch, with the last review's findings

Take `cloud/keepjoin`, 12 commits on `cloud/base-fix12`. The report commits on top are dropped before landing. No mailbox note was there at any look. No mount keeps anything yet.

| # | Commit | From |
| --- | --- | --- |
| 1 | after a daemon restart, a call inside a file is no longer refused | `base-batch1224` (9ec91136), unchanged |
| 2 | an fsync cut by two daemon crashes in a row succeeds | `base-batch1224` (b981f4e9), unchanged |
| 3 | the state says which open files are O_DIRECT | keepbuild2, `Model:` line reworded |
| 4 | a daemon that takes over a mount goes on with the writes | keepbuild2, with the review's findings 1 and 4, `Model:` line reworded |
| 5 | buffers of a session that ended are dropped and told | keepbuild2, `Model:` line reworded |
| 6 | the mixed clients' run counts the fewest reads | keepbuild2 |
| 7 | a drain whose read failed leaves the kept entry | keepruns (d089f4808), the review's finding 2 |
| 8 | random runs kill daemons that keep their buffers | keepruns |
| 9 | each rule of a kept buffer's order of writes is planted out | keepruns, `Model:` line reworded |
| 10 | a file's size read before the lease lapsed is read again | new, a test alone: `sizeStep`, finding 3 |
| 11 | more calls over a kept buffer across crashes, and the rules no test held | the review's tests, finding 3 |
| 12 | a read may fail with a loss that an fsync called at the same instant does not report | new, a test alone: seed 93027126 |

**Left out:** e185e8ced (the scan for planted write-back bugs skipped with `-kept`). keepfix12 starts that scan at seed 5, and it passes with `-kept` here. 80b0ed210 too, as the brief says.
Commits 1 and 2 have the diffs of `base-batch1224`; in the second a neighbouring comment differs. I did not try the rebase that is to drop them.

## What the join changed

- **`internal/fsclient/kept.go`, `keepTo`:** keepfix12 has an entry of bytes hold its end always, and the plant `entryNoEnd` was written for the old condition. It now drops the end only of an entry with no bytes, which is the rule it is for. Its scan still catches it.
- **`internal/fsclient/kept_test.go`:** as in `review-keepbuild2-b`, with keepfix12's `closeFirst` and `resentFlush`.
- **`docs/checklist/phase-6-restarts.md`:** keepfix12's text, with the fourth call of the area from keepbuild2.

## The review's findings

1. **Fixed in commit 4** (`Mount.Handles`), as the review tried it. `TestALossOfAnOlderStateOutlivesTwoSuccessors` fails without it. A sentence of `kept-buffers.md` says the rule.
2. **keepruns' commit is enough:** seed 93027064 with `-seeds.first=93027049 -kept` passes. It sets the entry back to what the daemon claims, where the review's fix drops the claim. The review warns that a purge may have run by then. That is so, but the daemon keeps that
   claim in its own memory with or without the entry, as before this work, so the two only agree again (read).
3. **Its seven tests are in** (`keptrules_test.go`), and each fails with its rule taken out of the joined code (run). `TestASizeReadBeforeALapseIsReadAgain` is the one for `sizeStep`; without the second read its write is answered `ENOSPC`.
   **The crash scripts are in** (`keptcalls_test.go`), 24 s together on 4 CPUs. The second crash falls at every third step, a different third for each first crash, instead of at each. `TestReviewAVolumesSizeHoldsAcrossRestarts` is left out, as it is a random run and no crash script; it passes on the joined code (5 s).
4. **Done in commit 4,** three lines: the sum waits only for the sizes of files with kept writes. `TestTheVolumesUsageWaitsForNoSizeItDoesNotCount` fails without it.

## The two wirings of the random runs

keepruns' is kept, and both extra rules of the review's are in it:
- **A flush refused as its daemon died, or sent by a daemon already replaced, is no loss if an entry holds its bytes.** `withdraw` takes back the first kind; `refusedFlush` never counts the second.
- **The run fails if neither a state nor an entry holds the loss.** The refusal then stays counted, and the next close or fsync that answers 0 breaks the run. The review's failed at the adoption, so a bit earlier. The plant `clearedUntold`, which ends the entry with nobody told, is caught this way. For a flush of a daemon
  already replaced neither wiring counts anything: lost bytes show only when they are read.

## Seed 93027126

**The rule that missed it is `lossPending`** (`runlate_test.go`), and it was the same in the joined code, so only the schedule had moved. The run took an fsync called at the very instant of a loss for the one that reported it. Here the session ended at that instant, 12676731, with writes still buffered. The
fsync failed for an older loss, the refused flush, so the newer loss was still to be told and a later handle's read failed with `EIO`, rightly. Commit 12 corrects the run's rule. The seed passes with that one line on `c37575f66`, where it failed before. The daemon is right in it.

## Found beside this, not changed

- **`internal/fsclient/statfs.go`, `statfs`, run:** while a sum of the volume's usage is out, a waiting `statfs` asks for the volume's record again each time the last read of it ends, one after another until the sum ends. It costs small metadata reads and nothing else. The code is older than this work. With kept
  writes the sum waits for their sizes first, so it lasts longer there.

## Checks, on commit 12

4 CPUs, several side by side, so the times are long.

| Check | Result |
| --- | --- |
| `internal/fsclient` whole, 901 tests, as is and with `-kept` | 893 passed and 8 skipped each way, none failed |
| `internal/node`, `cmd/rock-solid` (443 s), `internal/frontend/fuse`, `internal/csi`, `internal/driver/tcp`, `tools/fuselayers`, `internal/core`, `internal/meta` | passed. Built at commit 11; commit 12 changes one test file of `internal/fsclient` |
| TLC, ci and neg | keepbuf 37 of 37 in 529 s, loss 15 of 15 in 36 s |
| Recall and purge recordings, seeds 0 to 39 | 361: 335 the same bytes as the base's; TLC accepts the other 26 |
| The same, 10 fresh seeds from 1124625358 | 93: 89 the same bytes; TLC accepts the other 4 |
| `scripts/pathcost.sh --check`, 7 models; `scripts/fault-cost.sh` | passed, 108 s and 111 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at `cloud/base-fix12` | passed, 867 s, over a scratch commit that formats `internal/chunkstore/pool_room_test.go`, which is not gofmt-clean on the base |
| 100 fresh seeds from 1124625358 of each of the 30 seeded tests of `internal/fsclient`, as is and with `-kept` | running |

The 30 recordings that differ are all of the mixed recall run. For keepbuild2 alone the review counted 26 of seeds 0 to 39 too.

## Not checked

- A real kernel, a real memfd, arm64, and the `deep` configurations.
- The branch on main, or on `base-batch1224`.
- **Files shared with other branches** (a trial merge of each into this one, conflicts only): `cutback` in `io.go`; `latetxn3` in `dump.go`, `fsclient.go`, `txn.go`, `run_test.go`, `runadopt_test.go`; `staleattr2-b` and `latetxn3` in `scripts/model-rules.tsv`. These trials also show conflicts that come from the bases differing.
