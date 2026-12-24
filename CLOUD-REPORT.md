READY: the client was right and the run's rule too narrow; keepjoin's correction covers it, and this branch adds the tests of both sides.

Branch `cloud/eioread`, from `cloud/base-batch1225h-2` (f8fd1e753). No note for `eioread` in the mailbox. Only test files change.

## What happened (run: seed 7369054146 at cf66fe3b7, with the daemon's steps printed)
All of it on client node 0, file 0x937, simulated times.
1. 14298449 and after: a crash takes client 4's buffered write, which its fsync is still to report. Client 4 writes on, to 8,912 bytes.
2. 14476994: those bytes are on the disks; the file's committed size is still 0.
3. 14478531: client 4 calls fsync. The daemon takes the old loss as reported and sends the commit of the size. The run's buffer pool refuses the 267 bytes
   the commit needs, so it is not sent and the fsync returns EIO.
4. Also 14478531, after that answer: the daemon crashes. Writes past the committed size go with it, so its successor notes a loss, a new one.
5. 14478648: client 6 opens the file. 14568392: its read returns EIO, as no fsync has reported the loss of step 4.

The run looked for an fsync that had reported the loss, and took the one of step 3, as it was called at the loss's instant "or later". It had answered before the crash.

**So it is (b).** No handle is told of a loss it does not owe, and no request is given up without need. What a user can see is as promised: an fsync fails, the
daemon crashes before a later commit, and reads of the file fail EIO until an fsync reported that. Without the crash, reads work and the next fsync commits.

## Of the three corrections named
- `cloud/keepjoin`, commit 12 (`lossPending`): it is this one. Put alone on the old base, the seed passes.
- `cloud/shortread-b` and `cloud/renamewait`'s `lostCall`: other rules (short reads; ENOSPC of a synced write). Read, not run.

`cloud/base-batch1225h-2` still has the narrow rule and passes the seed only by another schedule: with the old rule put back on this branch, the scripted tests fail.

## Commits
1. 31864609c: keepjoin's 3f45c39e1, cherry-picked with no change (same patch id; `cloud/keepjoin2` has it as 51d0c59b5). Whichever lands second drops it.
2. 72002d3d6: two scripted tests.
   - `TestACrashAfterAnFsyncThatCouldNotCommitIsALossOfItsOwn` (`internal/fsclient/latefsync_test.go`): steps 3 to 5 on the mount, with and without the crash. It passes on the base's client too: it holds the promise, it found no bug.
   - `TestAReadsEIOIsExcusedOnlyByALossStillToBeReported` (`internal/fsclient/excuseclauses_test.go`): the rule still fails a read's EIO with no loss, a loss of another file, one an fsync called a tick later failed with, and one gone before the open.

Does the rule still catch a wrong client? With a client whose fsync does not end a loss, so that reads go on failing for nobody's loss, `TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack` fails at seed 1 (run, not committed).

## Siblings (read)
`lateOwed` compares the same two times the other way: it asks when a call must fail, and an fsync at the loss's instant makes it ask for nothing. That is the safe side, and stays.

## Checks
| Check | Result |
| --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base, on 72002d3d6 | passes, 184 s |
| `internal/fsclient` whole, 874 tests in 24 parts, on 72002d3d6 | passes, 20 min of test time |
| 1,000 fresh seeds each, first seed 4458354824, on 31864609c, whose rule and client the tip has unchanged | no failure in 6,000 |

The seeded tests, all in `internal/fsclient`: `TestTheMountsAdoptionRunMakesEachNameOnce`, `TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack`, `...Copying`,
`...ClosingSilently`, `TestALateCopyOfATxnChangesNothing` and `TestTheMixedClientsRunKeepsItsInvariants`. Three of them write back on half their seeds; the mixed run adopts and writes back on one in twelve, so on about 83.

## Not checked
- Packages that import `fsclient`, conformance traces, `pathcost.sh`, `fault-cost.sh`: no code outside this package's tests changes.
- How often a fresh seed meets this instant: none of the 6,000 was run with the old rule.
- Whether the fsync could try again when the pool has no room for its commit, in place of failing EIO. It fails safely today; not looked into.
