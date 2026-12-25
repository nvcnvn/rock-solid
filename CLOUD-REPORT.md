READY: a write no longer fails for room while the header that lets the cleaner free dead segments is on its way. Fixes #543

Branch `cloud/cleaner543`, base `origin/cloud/base-batch1225m` (ccfa85b7b). One commit, 0b7f90d58, and this report. No note was in the mailbox.

## The cause
A disk's log lends two segments of its reserve to ordinary records. One use is to name the newest manifest in a segment header, which lets
the replay floor pass dead segments, so that the cleaner may free them. When writes stall and the cleaner has no victim, the store asks for that naming. If one
segment was lent already, the naming takes the second. The log then reported the records still queued as out of room, although the
header was in flight, and the store failed them with NoSpace. One disk write later there was space to free.

Now such a record waits for that header (`place` in internal/disklog/groupcommit.go, `namingOnItsWay` in reserve.go). Once it is durable the cleaner
looks again; with still no victim the write fails as before.

## The brief's questions
1. **Which landing?** None of d9af85a15..3cec43761: the seed fails the same way at d9af85a15, at 3cec43761 and on the base (run, both flags). It is older;
   I did not look for the commit that brought it in. The new store test needs no seed.
2. **Is the invariant right?** Yes, the product was wrong. The invariant is also narrower than the bug: it sees a victim that exists at that moment, not segments that become
   victims once the header is durable. In the new test's workload, 9 of 306 overwrites of 20 blocks failed with every segment dead and the invariant quiet (run).
3. **Who gets the error?** Read, not run: no program sees ENOSPC. `Replica.fail` (replica.go) answers StatusRefused for a version its own disk or a member's failed, and the client
   sends again. But the PG's interval ends, so its writes stop for a round of peering. StatusNoSpace goes to a client only from the write limit's check.
4. **Can the daemon reach it?** The daemon holds the log for the length of a pass. The harness with the log held that way failed the same writes before the fix and none after (run, a probe, not kept).

## Tests, both failing before the fix and passing after
- internal/disklog `TestARecordWaitsForTheHeaderNamedFromTheLastLentSegment`
- internal/chunkstore `TestAWriteWaitsForTheHeaderThatLetsTheCleanerFreeDeadSegments`

## Findings
- Rejected fix, run: the store asking the cleaner again before it fails the records cures the seed, not the new store test.
- internal/chunkstore/store.go, `housekeep` (read): the store looks for a victim, then `admitHeld` may submit writes that close a segment, then the stall is judged on the earlier look. In the daemon
  no round starts within a pass, so I see no way to it there; in the harness, which holds no log, it looks possible. No seed below hit it. Not changed.

## Checks, on 0b7f90d58
| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | passed, 242 s |
| the issue's seed, both flags | passes |
| TestCleanerSurvivesCrashes | 5,000 seeds from 1619716100000, passed |
| TestOverwritesOnASmallDiskKeepTheCleanersInvariants | 1,000 seeds from 1619716100000, passed |
| TestWritesPassTheWriteLimitOnlyWhereAdmitted | 1,000 seeds from 1619716100000, passed |
| TestWriteAdmissionHoldsAt90And95PercentFull | **4 seeds only**, from 1619716100000, passed; one takes over 5 minutes |
| the other seeded tests of disklog, chunkstore, storetest, raftshard, looptest and node | 100 seeds each from 1619716100000, or the list's own count where that is lower, passed |
| internal/chunkstore whole | passed, 2,269 s. An earlier run beside three seed jobs hit my 60-minute limit with no test failed |
| internal/disklog whole | passed, 783 s |
| the 12 other packages that import disklog | passed; node 1,535 s, fsclient 1,891 s |
| `scripts/fault-cost.sh` | passed, 139 s |
| write-path benchmarks (group commit round, store write of a block, long, whole chunk), 6 runs each of base and tip | 0 allocations; medians no slower than the base, on a noisy machine beside another test run |

## Not checked
- 1,000 seeds of TestWriteAdmissionHoldsAt90And95PercentFull (about a day of this machine).
- Fresh seeds of meta's and fsclient's seeded tests; their packages ran whole, with their default seeds.
- Conformance traces and `pathcost.sh --check`: no model or traced step changed; the commit has a `Model: none` line.
- No real cluster or disk ran the scenario.

Files that may meet another branch: internal/disklog/groupcommit.go, internal/disklog/reserve.go, docs/design/log-cleaning.md. Nothing is left to do.
