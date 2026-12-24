# Last round on #476, and #495

Drop this commit before landing. Two commits above 099475670: the fix of #476 with findings 1 to 7, and #495.

## Findings

| # | Fixed how | Held by |
| --- | --- | --- |
| 1 A directory replaced during `rmdir` or `mv` | `ESTALE` when a try finds another directory than the one before, at the source or the target, a target now gone included. The kernel looks up again and the calls still return 0. The older one-second window is an open limit in the design page | On the real kernel `TestAnRmdirOfAReplacedDirectoryLeavesTheMovedOneUsable`, `TestARenameOfAReplacedDirectoryNamesTheOneItMoved`, `TestARenameOverAReplacedDirectoryLeavesTheMovedOneUsable`; scripted, the table of `TestACallOnANameAnotherNodeReplacedGoesOnWithWhatItNamesNow` |
| 2 Sticky directory | `ESTALE` when a retry finds a file that is not the caller's, in a sticky directory that is not either, unless the caller is root. It compares with the caller, not with the old owner: a rename never reads its source's attributes. One more read per retry of a rename there | `TestAStickyDirectorysFileOfAnotherUserStays` (kernel: now `EPERM`), `TestACallInAStickyDirectoryTakesNoFileTheKernelDidNotCheck` |
| 3 Retries that a kill does not end | The interrupt is noted on the request, and `EINTR` takes the place of the next try | `TestAKilledRmOfANameReplacedAtEveryTryEnds` (kernel), `TestAnInterruptedCallOnANameEndsOnceItsTryFails` |
| 4 Work done after an `ENOENT` | The review's fix: a call whose `Txn` went twice records its failure before it answers | `TestACallThatFailedDoesNotDoItsWorkLater`, the three interleaving runs |
| 5 `mv f g`, both one file | Test taken over | `TestARenameOntoAnotherLinkOfTheFileSeesTheNameReplaced` |
| 6 Docs | `docs/design/namespace-operations.md`; the section left `file-frontend.md`, which links it, as do the restart and key pages | |
| 7 `op.cached` | A local | |
| #495 | Without `O_EXCL` the check that the name is absent is not final, so the create goes again under one ID for as long as needed. Final once its `Txn` went twice, or a late copy would make the file after the open answered | `TestAnOpenThatMayCreateNeverAnswersThatTheFileExists`, `TestAnOpenThatFoundTheFileDoesNotMakeItLater`, `TestAnInterruptedOpenThatMayCreateEndsOnceItsTryFails`, `TestAnOpenWithNoReplayIDLeftForItsCreateAnswersESTALE` |

Taking out each rule, one at a time, fails a test (one makes the test loop until memory runs out). Of the reviewer's tests, two were
not taken: the wait measurement, which holds no rule, and the replacement before the call, which is the open limit.
The three interleaving runs are in `scripts/seeds.sh`, the five kernel tests in `scripts/fuse-review.sh`.

## To look at

- **The check of finalness is set in `fsclient` (`sendTxn`), not in `(*FS).create`** as the review suggested, since
  it also depends on whether the `Txn` went twice.
- **`EINTR` for any handled signal.** The kernel sends an interrupt for a `SIGCHLD` or `SIGALRM` with a handler too,
  so in such a race an `rm` can answer `EINTR` for one. The daemon cannot tell them from a kill. In the design page.
- **An answer to a test changed:** an open with `O_TRUNC` that cut the file, lost its daemon and finds the file
  removed makes it anew, where it answered `ESTALE` and the kernel's next request made it.
- **A bug of this round, found by the kernel test and fixed:** a `mv` answered `ESTALE` with a read still out, whose
  answer went to the next request. The test mount now checks after every step that no ended request is owed an answer.
- **The seeded runs' checks read only the first 256 KiB of the state** and took later files for freed (seed 900160 of
  `TestTheMountsAdoptionRunMakesEachNameOnce`). Fixed in the first commit.

## Left

- **A failure that main has too:** `TestTheTruncateRunKeepsItsInvariantsRecreatingFiles` seed 900220 fails with an `EIO`
  outside any fault, with the same error at 099475670. No issue filed, as the brief forbids it. Replay:
  `go test ./internal/fsclient -run '^TestTheTruncateRunKeepsItsInvariantsRecreatingFiles$' -seed 900220 -seeds.first=900000`
- **Read, not run:** a late copy whose own failed check is final can be recorded while a rebuilt rename of another shape
  is out; its index would then be read against the wrong `Txn`. It needs a lost connection and two replacements
  within one call, and was possible before for a replaced target.
- The older window of finding 1.

## Checks

4 CPUs, three seeded runs side by side, so the times are long.

| Check | Result | Time |
| --- | --- | --- |
| `internal/fsclient`, whole | pass | 29 min |
| `internal/meta`, `internal/node`, `internal/frontend/fuse`, `cmd/rock-solid`, whole | pass | 2, 10, under 1 and 5 min |
| `CI=true scripts/fuse-review.sh kernel` | pass, 66 tests; the replaced-target and sticky ones 100 times more, the other three 15 | 7 min |
| `scripts/lint.sh`, `MODEL_GATE_BASE=099475670` | pass, govulncheck skipped (its host is blocked here) | 7 min |
| `scripts/pathcost.sh --check recall purge sessions` | pass | 28 s |
| The three interleaving runs, 20,000 seeds each | pass | 259, 279 and 318 s |
| `TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther`, 300 seeds from 900000 | pass | 20 min |
| `TestTheMountsAdoptionRunNeverMissesANameOthersSaveOver`, 300 | pass (a) | 27 min |
| `TestTheMountsAdoptionRunMakesEachNameOnce`, 300 | pass, after the fix of its check | 28 min |
| `TestEveryCallResentAfterARestartAnswersAsItsFirstSendDid`, 5,000 | pass | 1 to 3 min |
| `TestTheMountsAdoptionRunKeepsItsInvariants` and its `WritingBack`, `Copying` and `ClosingSilently`, 300 each | pass (a) | 21 to 23 min each |
| `TestAMountsHistoriesKeepTheirInvariants…`: `AcrossCrashes` (a), `Copying`, `WritingBack`, `ClosingSilently`, 300 each | pass | 19 to 23 min each |
| `TestTheMountsLapseRunKeepsItsInvariants`, `TestTheMountsSizedRunKeepsItsInvariants`, `TestTheMixedClientsRunKeepsItsInvariants` (a), 300 each | pass | 19 to 27 min each |
| `TestTheTruncateRunKeepsItsInvariants` and its `ClosingSilently` and `WithXattrsAndLinks` (a), 300 each | pass | 19 to 28 min each |
| `TestTheTruncateRunKeepsItsInvariantsRecreatingFiles`, 300 | 299 pass, seed 900220 fails as on main | 18 min |

(a) Run, or begun, before the last fix, of the read left out at an `ESTALE`. That fix changes only a `mv` of a directory over one
that another node replaced during the call. Everything else ran on the final product code.

The lock runs of `internal/fsclient` were not run at 300 seeds, only their own seeds in the whole package: `interrupt` now
looks a request up by number alone and handles a lock request as before.
