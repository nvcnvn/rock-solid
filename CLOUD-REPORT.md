# A synced file that gets shorter: the test was wrong, not the product

**The cause in plain words.** A truncate returns before the other nodes know of it. Until a node has been told, what it
writes past the new size is cut together with the older bytes; the design says so, and the test excuses it. In seed
1102 the owner asked daemon 1 to take the truncate, and the run's fault injection answered daemon 1's read with an
error, so it learned nothing. The test saw only that the attempt (the drain) had ended, noted that daemon 1 knew of the
truncate, and so called the write that followed lost.

No request carried an old size. The size 358424 is that of client 138's own truncate.

## What happened, step by step (inode 0x343; daemon 0 has session 46, daemon 1 session 47)

1. 29529752: client 138 on daemon 0 truncates the file to 358424. The truncate returns at 29530835. The owner begins drain 48.
2. 29533168: daemon 1's answer to the drain, a read of the attributes, gets the injected error "too large"
   (`answerErr`, 1 read in 200). It never reached the owner's registry. `Machine.failed` ends the drain; daemon 1 still holds size
   2244552 and the old ctime. The test's `noteDrains` records the cut as taken: the error.
3. 29538299: client 141 on daemon 1 writes up to 500720 (write 930), sent under the old ctime, then closes. The close
   finds the size changed and waits for the purge.
4. About 100 ms after the first ask, the owner asks again. Daemon 1 drops its claim on what it wrote under the old ctime, as designed.
5. 29661761: the close returns 0 with the size at 358424, and `checkSynced` fails the run.

Independent evidence: the same run, traced, is accepted by `models/purge` (613 lines) and `models/recall` (all 38 files).

## The fix (tests only)

A daemon counts as having taken a cut once the attributes it holds have the cut's ctime or a later one, the rule the
product itself cuts by (`noteTaken` in `internal/fsclient/truncrun_test.go`). `TestADrainWhoseReadFailedTookNoCut` drives a real
client through a failed drain and then a good one; it fails under the old rule.

The run still catches a real loss. With `lateAskCuts` planted (a drain ask that also drops writes made since the
truncate), over seeds 0 to 39, `checkSynced` fails:

| Mode | Old rule | New rule |
| --- | --- | --- |
| Writing through | 37 of 40 | 37 of 40 |
| Writing back | 32 of 40 | 33 of 40 |

## An issue to file

> **Truncate run: a drain that failed counts as the node having taken the truncate**
>
> `go test ./internal/fsclient -run '^TestTheTruncateRunKeepsItsInvariants$' -seed 1102` fails on main (099475670):
> "inode 0x343 holds size 358424 once write 930, to 500720, was synced". No data the design promises is lost. The run's
> fault injection fails the read by which a node takes another node's truncate; the client gives the drain up and the
> owner asks again. `noteDrains` records the cut as taken when the drain ends, however it ended, so a write in the
> window before the second ask, which the design cuts, is reported as a loss. The test should go by the ctime the node holds.

## Which request could carry an old size (by reading the code, no run aimed at it)

| Request | Transaction | What stops an old size |
| --- | --- | --- |
| Commit at close, fsync or release, size grows | `Extend` | checks size, allocation and ctime, and that no purge is pending |
| The same, size unchanged | `Touch` | sets no size; checks it |
| Raise of the allocation | `Extend` | as above |
| Settle of a gap | `Settle`, through `Extend` | as above; sets no size |
| setattr or fallocate, size grows | `Extend` | as above, or the whole attributes when others change too |
| setattr, size shrinks | `Truncate` | checks the whole attributes |
| Open or create with O_TRUNC | `Truncate` or `SetAttr` | checks the whole attributes |
| Drain answer, the release's deregistration | a read | sets nothing |

Every truncate that leaves a purge entry moves the ctime, so a request built before one fails its check.

## Models and conformance

No protocol file changed, so no model did. The specs allow this order on purpose: `WriteStale` in `models/recall` is a
write acknowledged and then cut, and `TruncateSeen` ("a truncate is seen at once") is named there as not holding.
Conformance checks saw nothing because there was nothing to see.

## Other branches

`cloud/base-dsyncone-3`, `cloud/base-staleattr` and `cloud/base-untoldloss-2` hold `noteDrains` unchanged, so none of them fixes this.
There is no `cloud/base-staleattr-2`. A trial merge of `cloud/base-staleattr` conflicts, in `excuseclauses_test.go` among
others; the other two merge cleanly.

## For you to decide

The window itself is real for users: a program on node B can write, fsync with success, and have those bytes cut by a
truncate that had already returned on node A, if B had the file open. The design records it as open ("A truncate seen at
once where other mounts have the file open", phase 7). Nothing here changes it.

## Checks

| Check | Result | Time |
| --- | --- | --- |
| `TestTheTruncateRunKeepsItsInvariants`, seeds 0 to 2999 (1102 among them) | pass, 0 failed | about 78 min for all 6,000 seeds |
| its variants `RecreatingFiles`, `WithXattrsAndLinks` and `ClosingSilently`, seeds 0 to 999 each | pass, 0 failed | in the same |
| `internal/fsclient` whole | pass | 1,280 s beside the seeds |
| `internal/meta` whole | pass | 139 s beside the seeds |
| `scripts/lint.sh`, `MODEL_GATE_BASE=origin/main` | pass; govulncheck skipped, its host is not reachable here | 146 s |
| `scripts/pathcost.sh --check purge recall` | pass | 16 s |
| `scripts/conform.sh` on seed 1102's own traces | pass, 39 traces | under 2 min |

The seeds ran on the change before its last edit of comments and case names; the packages and lint ran on the commit itself.
