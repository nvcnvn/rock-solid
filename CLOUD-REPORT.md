READY: the synced writes stand on `base-batch1225h-2`, the five findings are held by tests, truncates beside a synced write keep what the pages say, and seed 276992 was a fault of the run

# The synced writes (#452) on `base-batch1225h-2`

The branch to take is **`cloud/syncjoin-d`**: 22 commits, each of which builds, and this report. `cloud/syncjoin`, `-b` and `-c` are milestones over older bases; ignore them.
"Run" means seen here, "read" from source alone. The mailbox had two notes, both followed: the work moved to the new base, and `1da1771f3` is in. It takes the place of a commit
of mine that found the same (seed 415315878 here). The commit for the rename of `cloud/renamewait-b` is left out, as you asked.

## For the coordinator first

- **Issue #409 should be told of a new way to it** (below); I may not comment there.
- **Tests, the trace check and two pages changed beyond the brief**, each for a failure that a fixed or a fresh seed showed; see "Found by the seeds". No line of the product changed for them.

## The brief's questions

**1. Are the five findings still held? Yes**; each rule was planted out once, all run, on the first base. The code of the rules is the same here, and their tests pass.

| Finding | Planted out | What fails |
| --- | --- | --- |
| 1, the kernel's truncate after a failed ring write | only `O_DIRECT` counts | `TestAFailedRingWriteThroughADirectHandleCutsNothingAcknowledged`; on a real mount, Linux 6.18, `TestALossReportedToARingCutsNoOtherNodesBytes`: the file is cut from 12,288 bytes to 4,096 |
| 2, a failed write matched by its bytes | matched by session, as each write ends | `TestAWriteThatFailsBesideAnotherIsNotTakenForIt` |
| the same, where a write's byte is chosen | matched by session | **nothing failed**; now `TestAWriteThatLandsBesideAFailedOneKeepsItsByteAtALaterSettle` |
| 2, a write through a chunk it raised | one line for it | `TestAWriteThroughAChunkItRaisedIsOneThereToo` |
| 2, `LateCommits` | none | `purge-scripted-late-commit` is refused |
| 2, `adopted` | no such step | `recall-scripted-unanswered-sync` and `-cut-unanswered-sync` are refused |
| 2, a commit sent twice | recorded as refused | `TestATxnRefusedOverItsOwnFirstCopyIsNotRecordedAsNeverLanded`, `recall-scripted-commit-twice` |
| 3, a commit of an ended session | the old condition; no session noted | `TestTheMountsOwnCommitIsSentAgainUnderItsOwnSessionAlone`, either way |
| 4, the pages | - | text; no test |
| 5, `mustSync` tests the flag first | - | cost alone; no test, before or now |

**2. Truncates beside a synced write keep what `guarantees.md` says.** Two new tests.
- `TestATruncateAtEachStepOfASyncedWriteLeavesAnOrderOfTheTwo`: the node's own truncate and another's, after each step of the write, writing through and back.
  The file is what one order of the two gives, both nodes show its size to an open, no cut byte comes back, and a crash then owes no error.
- `TestACrashDuringASyncedWriteAfterTheNodesOwnTruncateLosesNothing`: this is what the new rule (`TruncateEndsClaim`) asked of the synced writes. The node's truncate
  must end the mark of its answered writes (`acked`) with its claim. Without that a crash gives a program `EIO` for nothing (run).

**3. Seed 276992 was the run, not the product.** It passes on `base-batch1225f` with and without this work, as the runs draw other calls now; on `syncfix15-c` it still fails. The session was alive,
not left. The kernel had the RELEASE's answer; in hand was the commit behind it, which waits for the purge of another node's truncate, as designed. The run
allows that wait to a SETATTR, WRITE, FSYNC and FLUSH, and not to a RELEASE. Fixed, with `TestAReleaseMayWaitAsLongAsThePurgeItsCommitWaitsFor`; with it the seed passes on
`syncfix15-c`.

## Found by the seeds

- **Seed 415315886**, the truncate run with extended attributes and links (fresh, on `base-batch1225f-3`): a read shows what a dead client wrote and never committed. This is **#409**, open and older,
  and a real fault. The synced writes add a way to it: one WRITE of a call fails with `EIO`, and the next commits the size over its place. The program hears `EIO`; no acknowledged byte is lost.
  The run now leaves that range out, with a test. Two pages promised zeros there and now name this. #409 itself is not fixed.
- **Trace `purge-truncate-33`** (a seed every gate checks): refused, and the daemon was right. A client settled the file for bytes of another live client that were on the disk before their writer
  heard so. The trace check had no such order; it has now, with a scripted trace and a plant (`foundUnsaid`). No synced write is needed for it, by reading.
- **Floors of `TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes`**: a process waits for each synced write, so fewer are in flight at a fence. Three floors went down by the rule of the others, the mean less
  2.5 standard deviations, over 120 seeds: 200 to 180, 150 to 110, 40 to 15. Ten scans for planted bugs start at a seed that catches again; all bugs are caught.

## Conflicts settled by judgement

- `sizeStored` (the base's) ends `acked` too.
- The trace check kept one number for "acknowledged and not committed". Under the new rule a truncate stores the size and not the `mtime`, so there are two now, `top` and `owes`:
  a drain that cuts ends the first alone. One more scripted trace and one more plant (`forgetsOwed`), each needed (run).
- A commit sent twice: the base's `twice` is kept, as it starts anew with each Txn, and ours with its trace `recall-scripted-commit-again` is dropped.
- `lost-writes.md`: the base's text on a freed file after a restart, ours on `O_SYNC`.
- `Kept` and the plant `listedLate` are not in this base; the lines that touched them are left out.
- No commit became empty. The two tests of the old size rule are the base's corrected ones. No code, spec line or test of the old rule is left.
- Starting seeds of scans that both sides had moved: measured anew.

## Findings, not changed

- **After a crash an `fsync` can fail though nothing was lost** (run on `base-batch1225f-3` without this work, with a plain `fsync`). `committed` (`internal/fsclient/io.go`) marks the state for saving only once
  every write is committed. If the commit covers all that lay past the size while another write is under way, the saved state still names a loss. The cost is one false `EIO`.
- A synced write to a file its owner freed under a fence fails, and another handle of the file hears `EIO` too, though only that write's bytes went (run). It was so on
  `syncfix15-c`; every call of that session fails from then on anyway.

## Checks

On the final code, over `base-batch1225h-2`. First fresh seed: 153055125. The machine restarted once; what it cut was run again.

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | pass, 186 s, vulnerability check included |
| `internal/fsclient` whole | pass, 904 tests |
| the 27 seeded tests of `internal/fsclient`, 300 fresh seeds each | pass, 3 to 1,258 s each |
| recall and purge conformance, seeds 0 to 39; 20 fresh | 502 of 502; 264 of 264; `expected` stays empty |
| `conform.sh plants recall`; `plants purge` | 26 caught; 23 caught |
| `internal/node`, `sim`, `frontend`, `csi`, `driver/tcp`, `trace`, the two trace tools | pass; node 219 tests |
| `cmd/rock-solid` whole | pass, 368 s |
| its 22 mount tests as root, the restore tests with them | pass, Linux 6.18; 5,696 synced writes answered before a kill, 0 lost |
| `models.sh ci recall/neg-sync-no-mtime-lock` | violates what it must, 17 s |
| `fault-cost.sh`; `pathcost.sh --check recall purge` | pass, 155 s; 17 s; no baseline changed |

## Not checked

- arm64, a kernel other than 6.18 on a real mount, latency.
- `scripts/models.sh ci` ran the one configuration this diff reaches, `neg-sync-no-mtime-lock`: `recall.tla` and `purge.tla` are not changed.
- The counts "n of 60 seeds" in the commit messages of the synced writes are of the old base; the scans that use them pass here.
- The seeded runs ran on the commit before the last, which changes only the trace check and its scripted traces.
