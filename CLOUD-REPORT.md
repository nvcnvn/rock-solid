READY: `cloud/resendfix-c`, ten commits on `cloud/base-batch1225f-3`, then reports alone. Nothing of this branch fails; the base fails `scripts/sizes.sh` and four tests of `internal/node` by itself.

**The rule:** a purge entry counts as a cut's only if the file's attributes, read once more after it, are still there, since the transaction that puts a deletion's entry deletes them.
**The cost:** nothing for a read that meets no entry; one more read beside an entry (two in all, `TestAReadPastTheSizeReadsTheAttributesOnlyBesideAPurge`). A resent truncate pays it only if the node also has a claim to end.
**What a program sees:** a read that finds the file freed fails with EIO. Its bytes would be wrong to promise: the purge may zero them at any moment.

## Which branch
- **`cloud/resendfix-c` is final.** A note was in the mailbox (01:05): move to `base-batch1225f-3`. Done.
- `cloud/resendfix` is the same work at 311089ffb; `cloud/resendfix-b` is `-c` before the correction of `recall.tla` below. Neither is for landing.
- Newer bases came meanwhile. The ten commits apply without a conflict on `-4` and `-6`; on `-6` I ran only this branch's own tests of the rule, which pass.

## The findings
| Finding | What was done | Test, seen to fail without its part |
|---|---|---|
| 1, `tookLeft` | `leftByCut` in `io.go`, which both callers share; folded into "a truncate answered from its record shows nothing it cut once it returned" | `TestADeletionsPurgeHidesNoWriteMadeAfterAResentCut` |
| 2, `served` | a commit of its own, the first of the ten. Reads, copies, and the fallocate that asks the same; a file of size 0 too | `TestAReadOfAFileFreedUnderItGivesItsNodesWriteOrFails`: frees the file at every step of a read and of a copy |
| 3 | with the plant, only the stat is expected wrong, as `served` ends the read | `TestACutAnsweredByItsRecordIsSeenOnceItReturns` |
| 4 | the review's test, taken | `TestASettlesPurgeEndsNoWriteMadeAfterAResentCut` |
| 5, the `ctime` guard | **a case exists, and it loses data:** the cut's purge ends between the two reads after the record's answer, another write is acknowledged, and without the guard that write is lost, synced or not | `TestAWriteMadeBetweenTheReadsAfterAResentCutStays` |

- The review's test of finding 1 wanted "abc" itself; mine takes "abc" or EIO.
- Finding 5's other part, the kernel's invalidation that `lower` sends, still has no test of its own.
- `lseek` does not ask `served` on this base, though the brief names seeks. It reads the attributes first and answers by the size with the node's own writes. I left it (read, not run).

**Seed 1149133001:** it needs `-kept`, which this base lacks. On `cloud/keepfix12-c` it fails, and passes with only the `served` fix put there. Here it passes in the four mounts runs.
`clientfix10` had the run's check excuse every read of a file so freed. I took that out of the check of a node's own writes, so the runs now hold the rule.

## Session 21's fence
**No fault of the product.** The run fences a session at once, with its lease still running, to have disks refuse writes in flight, and hands the owners that table as acknowledged (`evict`, `fence`, `acked` in the run's tests).
The control plane fences only once the lease ran out (`TestNoSessionIsFencedWhileItsClientsLeaseRuns` in `internal/meta`), and a mount past its lease holds its reads. So there is no issue to file, and the fix guards against a clock out of its bounds.
**What it leaves:** a node that far out may read zeros once the deletion's purge has ended, as there is no entry left to meet. Closing that would cost every read. The run avoids it since #505.

## The model
- **`purge`: `Model: none`, with the reason.** Splitting the reads would not show finding 1: there a node acts only while its session lives, and a live session's file is never freed. `purge_resend.tla` says so and names the test.
- **`recall.tla`, please look at this one.** The move to the new base merged two rules that no branch had together: its settle, and this branch's commit that lands after its node's fence. `ci-gap-settle-fence` failed. Two things were missing in the spec, and the code already does both:
  - a commit sent after a drain's flush names none of the writes its size shows, so they too count as kept once it lands;
  - a settle's purge refuses such a commit as a truncate's does, since `meta.FS.Settle` moves the `ctime` it compares (read).
  Both are in "a commit on its way when its node is fenced may still land". It passes now, 661,010 states.

## Checks
On the ten commits, 4 CPUs side by side, so times are long. The Go code is the same in `-b` and `-c`, so Go runs made on `-b` count.

| Check | Result |
|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base, `pathcost.sh --check` in it | passes, 114 s, with the base's two files over their limit cut shorter in a scratch tree: `protocol-models.md`, `scheduler.go` |
| `internal/fsclient`, `meta`, `frontend/fuse`, `driver/tcp`, `csi`, `cmd/rock-solid`, whole | pass |
| `internal/node`, whole, in 12 parts | four tests fail, the four of your note; each fails on the base too (run) |
| 300 fresh seeds from 601663839 of each of 20 runs: mounts, truncate, lapse, adoption, resent calls, mixed, sized | no failure |
| `recall`, every `ci` and negative; `purge_resend`, its `ci` and both negatives | 96 of 96 as they should |
| Traces of recall and purge: scripted, seeds 0 to 19, 10 fresh from 601663839, the plants | pass |
| `scripts/fault-cost.sh` | passes |

- After the correction of `recall.tla` I ran again what it can change: the three `ci` and negative configurations with a fence beside a split commit, and all recall traces and plants. The other recall passes are from just before it.
- The TLC runs had one worker each beside three other jobs; up to 3,182 s says nothing of the budget.
- **One failure on the first base:** `TestTheTruncateRunKeepsItsInvariantsClosingSilently`, seed 424824843, a release unanswered after the quiet period. It fails at 311089ffb without this branch, and passes here.
  Replay there: `go test ./internal/fsclient -run '^TestTheTruncateRunKeepsItsInvariantsClosingSilently$' -seed 424824843`.

## Small things
- `locks.go` went over 1,000 lines with the merge, so the plant `interruptsCalls` has its body in `fsclient.go`.
- State counts in two commit messages are of the older base: `ci-replayed-cut` now has 2,367,153 states, `ci-late-commit` 3,474,292.
- Conflicts of the move, both sides kept: `recall.tla`, `CLAUDE.md`, `scripts/lint.sh`.

## Not checked
- The deep configurations, `deep-replayed-cut` and `deep-late-commit` among them.
- The `sessions` configurations: their files are as `cloud/resendmodel2-b` ran them.
- The rule on a real mount.
