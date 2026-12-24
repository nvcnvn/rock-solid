READY: all five findings, and the advice of `purge_stalled`, are fixed and folded into the three commits of #501. No failure found comes from them; the base itself fails four node tests and lint's size limits (below).

**The final form is `cloud/emptyfix-d`**: the three commits on `cloud/base-batch1225f-3`, then this report. They also rebase onto `base-batch1225g` with no conflict (tried, not built or tested there).
Drop the others: `cloud/emptyfix` has one TLA+ bullet out of line, `-c` is the form on the brief's base, `-b` the one on `base-batch1225f`.
The mailbox had a note, twice: the move to `base-batch1225f`, then to `-3`. Both were followed.

## The findings

| Finding | What was done | Its test, seen to fail |
| --- | --- | --- |
| 1. `OwnGapReadsZeros` relaxed too far, wrong message, no configuration reaches the case | The property excuses a byte only for a node that holds the attributes of a cut the pending entry covers. New `ci-own-gap-cut`; the message is corrected | `ci-own-gap-cut` fails the property of before #501 at depth 10, and with the rule of #509 taken out (`ReadAsksNot`) at depth 10 |
| 2. Unread entries take the room of left ones | A list of their own, of 256 | `TestEntriesThatCannotBeReadCrowdOutNoFileLeftForAChunk` fails on c53d743f3: the file is not named, its punch went out 7 times within `PurgeRetry` |
| 3. An entry replaced is named by what it was | The same list does it: an entry is dropped from one list when it is read as the other kind | `TestAnEntryReplacedIsNamedByWhatItIsNow`, both ways, fails on c53d743f3, and with either drop taken out. On c53d743f3 an entry unread first and left later also kept its old age |
| 4. The fsclient test does not guard the settle's rule | It checks each purge entry as the call sends it, and another call of the node reads the cut's attributes under the look | `TestAFileCutToNothingUnderALookIsNotStuck` fails in all three calls with the guard of `FS.Settle` out |
| 5. No test from the purger to the facts | `TestTheLeadersFactsNameAnEntryItsPurgerCannotRead` (internal/node) | Fails with the line that raises `Pending` out, and with `Unread` out |
| The advice of `purge_stalled` | It names an entry that can't be read and what to do | No test: it is a text |

**The review's form of finding 1 is not the one taken, as it is a false alarm too.** It excuses a node whose attributes are the newest (`Held = Current`). `ci-own-gap-cut` fails that at depth 11: a second
cut follows the one the node took, so the node holds the first cut's attributes, not the newest. The code is right there: the node still asks for the entry, finds it and ends the read at the size (`served`,
internal/fsclient/io.go; read). The review's two-write configuration did not reach it, as only one of its two truncates cuts.
So the spec notes which version the first cut in the pending entry left (`ghost.since`), only where nodes act on the attributes they hold; the other configurations keep their states.

`ci-own-gap-cut`: 1,486,577 states, depth 49, 98 s with 2 workers here, 145 to 156 s with 1. The review's two-write one took 1,449 s with 1.

## What the base fails, on `base-batch1225f-3` without these commits

- **Lint stops at the size limits:** `docs/design/protocol-models.md` is 61,737 bytes (limit 61,440) and `internal/sim/scheduler.go` 1,003 lines (limit 1,000). `base-batch1225g` has both too, the second at 1,007.
  With the two limits raised in a scratch copy, and nothing else changed, `scripts/lint.sh` passes.
- **Four tests of `internal/node`**, the ones your note gives to `cloud/drivetests`: `TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile`, `TestARefusedChunkIsAllASweepLeaves`,
  `TestAnUnfoundChunkIsAllASweepLeaves`, `TestStoppedGroupsHoldUpNoOtherChunkOfASweep`. Run on `base-batch1225f` alone: the same four fail.
- **ed470ffb9 is still in `base-batch1225f`**: it is 9d5076bef, taken over under another hash. Its two tests failed there and `-3` corrects them; its spec is replaced, as `models/recall` was that of `clientfix10-c`.

On the brief's own base, d25b7ca96, one purge recording is refused: `purge-truncate-470021445`, "no step for line 90 of 542". The trace is the same, byte for byte, with and without these commits. It passes on `base-batch1225f`.
Replay: `FIRST=470021445 COUNT=1 RUN=TestConformPurgeTruncate scripts/conform.sh`.

## Checks

First fresh seed, drawn: 4142118125 (470021444 for the runs on the brief's base). 4 CPUs shared by all of it, up to four runs at once, so the times are long.

**Where they ran.** `-d` differs from `-b` by the base alone: `cmd/rock-solid/metarestore.go` and its test, and two test files of `internal/fsclient`. So what those files do not reach ran on `-b`.

| Check | On | Result |
| --- | --- | --- |
| `internal/fsclient` whole, 869 tests | `-d` | passes, longest of 8 shards 613 s |
| `cmd/rock-solid` whole | `-d` | passes, 358 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | `-d` | stops at the base's sizes; with those raised passes, 116 s |
| `internal/meta`, `internal/ops` whole | `-b` | pass, longest shard 86 s |
| `internal/node` whole | `-b` | passes but for the base's four, longest shard 279 s |
| `internal/csi`, `driver/tcp`, `frontend/fuse`, `loop/...`, `tools/...` | `-b` | pass, 113 s |
| The four truncate runs, 100 fresh seeds each | `-b` | pass, up to 204 s for 50 seeds |
| The purge run of `internal/meta`, 300 fresh; of `internal/node`, 100 fresh | `-b` | pass, 66 s and 153 s |
| Purge traces, scripted and seeds 0 to 19 | `-b` | all pass, 1,472 s |
| Purge traces, 10 fresh seeds, and 470021445 | `-b` | all pass, 514 s and 40 s |
| `scripts/conform.sh plants purge` | `-b` | every plant caught, 847 s |
| The 13 ci configurations of purge where nodes hold attributes, `ci-drain`, `ci-drain-owner`, `ci-settle-cut` | `-b` | pass, 16 to 2,359 s with 1 worker, which says nothing about the budgets |
| All 44 negative configurations of purge | `-b` | fail as they must |

The same checks, but for `ci-drain`, `ci-drain-owner` and `ci-settle-cut`, passed on the brief's base too, except the recording above; lint there needed the base's `pool_room_test.go` formatted.

## Where this meets other branches

- `cloud/clientfix10-b`: conflicts in two lists only, `scripts/model-rules.tsv` and `docs/checklist/phase-6-truncate.md`; both sides are kept.

## Not checked

- The other ci configurations of purge: in them every node sees the newest attributes, so `ghost.since` stays 0 and the property says what it said on c53d743f3 (by reading, not run).
- `deep` and `heavy` configurations, fresh seeds on `-d` itself, real kernels, a rolling upgrade with an older node, `scripts/fault-cost.sh` and `scripts/pathcost.sh --check` other than as lint runs them.
- `status` counts at most 256 files with an entry that can't be read, so past that it says too few.
