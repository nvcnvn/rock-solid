LAND

Review of issue #556: the last two commits of `cloud/base-cutanswer`, `9c07aa929` (models/recall) and `76bb8e83e` (internal/fsclient). Branch `cloud/review-cutanswer`. No note was in the mailbox at any look.

The fix does what it says: a truncate answered after its node's session ended has its purge waited for. I found no case where it is worse than main. Two other ways lose a synced write on main and still do; they need an issue of their own.

## Findings

**1. FOLLOW-UP, loses synced writes, no worse than main (run on both).** `op.cuts` is not always true at the answer. It is set again each time the call builds its Txn, under the same replay ID, and an earlier copy may be the one that landed.
- The order: a truncate goes out as a cut and its answer is lost. The copy sent after it fails a check, because another node's purge is pending. That node's drain drops the writes, so the call is built again, as a growth. The first copy, read late from an old connection, lands before the growth and leaves a purge. Its record answers the growth. The node notes no purge, and the purge zeroes the next write, which an fsync covered.
- Where: `internal/fsclient/ns.go:533` sets `o.cuts` over the earlier value, `ns.go:574` reads it. `foreign` (`nodes.go:422`) reports only an answer to a Txn an earlier process sent.
- Replay: `go test ./internal/fsclient -run TestAWriteWaitsForThePurgeOfATruncateWhoseFirstCopyLandedLate` reads three zero bytes.

**2. FOLLOW-UP, loses synced writes, no worse than main (run on both).** A close's or an fsync's commit has the same cause, with a worse result.
- The order: the commit is built again over a later write of the node's, then the first copy lands with the smaller size, and its record answers. `committed` (`io.go:941`) ends the claim on the later write. The next fsync returns 0 and commits nothing.
- Replay: `go test ./internal/fsclient -run TestAnFsyncCoversAWriteBesideACloseWhoseFirstCopyLandedLate`. Another node reads "newer5" of "newer56789".
- A cure for both, tried but not reviewed: let `foreign` also be true for an answer from a record once the call was built again (`o.replayed && o.again`). Both tests pass with it, and so do the tests of resent calls and of calls on names. I did not run the seeds with it.
- Both need three things at once: a lost answer, another node's truncate between two reads, and a copy that lands late. No seeded run reached one.
- A write's raise of the allocation (`io.go:325`) asks `foreign` too, so it may have the same fault. Only read.

**3. FOLLOW-UP: no seeded run reaches #556.** I built the tests with a line printed wherever the old rule and the new one differ at an answer. It printed for the scripted test, and for none of the 5,760 seeds below. So the scripted test and the model alone guard the fix.

**4. NIT:** the scripted test accepts an EIO from the `O_TRUNC` open in all six of its cases (`truncsession_test.go:48`). Only the cases whose session ended should allow it.

**5. NIT:** `docs/design/file-frontend.md:121` says a truncate notes its purge "by what it sent". Finding 1 is the exception until it is fixed.

## The six questions

1. **Is `op.cuts` still true at the answer?**
   - Another node's truncate or append: yes. The Txn checks all the attributes, so it fails and the call is built again.
   - The Txn sent again as it was, or after a new session: yes.
   - A successor daemon: yes. It reads the attributes again and marks the change, also when the dead daemon's cut lands after the successor built a growth (run, with a test I did not keep).
   - The record of an earlier attempt: no, finding 1.
   - A growth taken for a cut costs a wait for a purge and nothing else: with every size change taken for a cut, 1,500 random orders passed.
2. **A growth that no longer cuts claims:** I found no case that leaves bytes past the end or brings a size back. A growth is never below what the node shows as it is built, and a write that extends the file waits for the call.
3. **`O_TRUNC` and adopted calls are right without the fix** (run): also with chunks another node allocated since, and with sizes inside the first and the second chunk. After `O_TRUNC` no chunk is allocated, so the next write raises the allocation, and that Txn checks that no purge is pending.
4. **Other places that judge by what the node shows:** fallocate, punch hole, zero range, mtime with size, rename over a file and the settle are right (read; fallocate and mtime with size also run). The commit is not, finding 2.
5. **The model:**
   - `TruncateLand` and `TruncateAnswer` say what the code does.
   - `CommitLost` stands for what matters here: the end of the session drops the claims and tells the handles. It leaves the node's open registered, where the code has the program open the file again. That does not matter with one truncate.
   - `neg-truncate-answer` fails for its reason: write, `TruncateLand`, `CommitLost`, `TruncateAnswer`, write, commit, purge. With `MaxLost = 0` it passes (298,057 states).
   - The change to `LateAfter` is not behind the switch, but only the two new configurations have both `LateAttrs` and `MaxLost` above 0.
   - Older configurations keep their states: ten of them and `ci-late-attrs` have the same count of distinct states on the commit below the two. `ci-lock` first showed 1,130,075 against 1,131,619: TLC's count under symmetry varied with 2 workers, and with 1 worker both specs give 1,131,619 (5,545,160 generated).
   - The model has no copy of a truncate that lands late, so it cannot show finding 1.
6. **The 18 cases** start from valid states and assert what another node reads. What fails with parts of the fix taken out:

| Taken out | Cases that fail |
| --- | --- |
| the whole fix | 4: both truncates, "answered in the next" and "sent again, answered in the next" |
| the mark that a purge is pending | 8: both truncates, each case but the adopted ones |
| the cut of the node's claims | the cases answered in their session never end, as the test's `serve` answers a poll for ever; the process ran out of memory, so no case is named |
| `o.attr.Size == s.Size` | none; I found no order that needs it |
| `cuts` true for every size change | none, and no order needs it for safety |

No `O_TRUNC` case and no adopted case fails with the fix out, as the commit says of `O_TRUNC`.

## A test you may keep
`cutorders_test.go` runs a call that sets the size (truncate, ftruncate, truncate with mtime, `O_TRUNC`, fallocate) in random orders of answers, lost answers, session ends, restarts and another node's truncates and appends. 12,000 orders passed. With the fix out, 1 in 1,500 failed (seed 884). It has no late copies, so it does not reach finding 1.

## Checks
All on `76bb8e83e` without my tests, on 4 CPUs shared by several checks, so the times are long.

| Check | Result |
| --- | --- |
| `internal/fsclient` whole | passed, 1,006 s |
| its dependents: `frontend/fuse`, `driver/tcp`, `node`, `cmd/rock-solid` | passed, 0.4, 5, 591 and 394 s |
| 300 fresh seeds of each of 19 mount, truncate and late-copy runs, first seed 1046870, with the printed line of finding 3 built in | passed, 5,700 seeds, 450 to 1,320 s per 150; the two plain truncate runs also over 30 more from 1046840 |
| the lock, hand-on and undo runs, and the runs of resent calls and calls on names | their default seeds only, within the package run |
| recall: 32 `ci` and 61 negative configurations | passed; `ci-truncate-answer` 2,036,719 distinct states in 286 s with 2 workers, `neg-truncate-answer` violates `NeverDeletesNewer` |
| purge: 37 `ci` and 44 negative configurations | passed; the two commits leave `models/purge` as it was |
| conformance, scripted recall and purge, and the recall plants | passed |
| conformance, recall and purge truncate and recall mixed runs, seeds 0 to 9 and 731840 to 731849; recall truncate also 10 to 39 | passed but for `recall-truncate-2-3`, expected (#550), and `purge-truncate-731846`, which had no verdict in 400 s and passed in 1,090 s when given more time |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at `17ba59fb5` | passed |

The model runs had a limit of 5,400 or 7,200 s each, not the 600 s of an M4 Pro, so they say nothing about the budget.

## Not checked
No round, no deep TLC, no hosted runner, no real kernel mount. `pathcost.sh` and `fault-cost.sh` not run.

The two tests of findings 1 and 2 fail on this branch on purpose. Leave them out of the landing, or land them with their fix.

Tokens: session=b28fc65c-38d1-57c0-9813-c6eb0bd0b86a fresh=288632 cached=22026500 out=63272
