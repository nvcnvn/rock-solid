READY. Peering in pages (#466, #490) stands on cloud/base-batch1225z-2, with #541's drop fitted to it, and one further bug of #541 found and fixed.

Take `cloud/pagesjoin-c`: thirteen commits and this report. `cloud/pagesjoin` and `-b` are earlier states. The mailbox had no note.

## The rule of point 1

A disk that answers peering first drops the punches it ordered for a purger or sweeper that its session table has ended since. With pages:

1. **Each page tells of a store on which the drop is done for the session table held at that moment.** The disk looks before the first page. It looks again before a later page only if a newer table came between: the store orders no punch its table has ended, so without a new table there is nothing new to drop.
2. **A drop gives the answer a new number.** Pages from before it do not count, and the primary asks from the start.
3. **The drop is pinned by the next decision, as before.** `DropEnded` still goes through `dropAbove`.
4. **New: a disk refuses a list made from a whole answer of which it has dropped something since,** and asks for a new interval. See the finding below.

The scan runs once an answer. An answer that has to wait for its log no longer pays for it, as the disk looks only once a page can be given. I did not measure the 57 ms again. The code is `replica_ended.go`.

`TestAPunchEndedBetweenTwoPagesOfAnAnswerFreesNothing` has the table arrive between two pages, with the punched chunk in a page already given and in one to come. Each variant was run:

| Variant | Result |
| --- | --- |
| as it is | passes |
| no drop | the restored chunk loses its bytes, both cases |
| the drop before the first page only | the same |
| a drop without a new number | the chunk is unfound (the read is answered with status 5), where its page was already given |

## Findings

**1. A bug of #541 that the base has too, fixed in 7d1be7536. (run)** A primary asks a disk again when its answer is slow. If the session table arrives between the two asks, the disk drops the punch at the second one, while the primary has decided from the first answer. The disk then took a list saying it lacks nothing. The group served with two different copies that both counted as whole, so an acknowledged write was on one disk only. `TestAListMadeFromAnAnswerTakenBackIsRefused` fails on the base and with the rule planted off. It needs a restore, a machine that stood still, and an answer slower than a second. **If the pages wait, the base still needs this fix.** The commit does not apply to the base alone, as it uses the pages' code.

**2. Left as it is: a peering begun before the disk heard of the restore. (read)** If the ordering disk leads the group and has given its own whole answer when the table comes, nobody asks it again, and the punch completes. The base does the same. With pages the time until the decision is longer for a large group. An interval that starts after the restore is safe, as the control plane sends the session table ahead of the placement table. `models/voldel` assumes the same: its Decide is taken only by members that heard the restore.

## Models

- **peerpages** has the drop between two pages already (`Change`, `neg-silent-change`). It lacked a drop after the whole answer, so `TakeBack`, the rule `NotTakenBack` and `neg-taken-back` are new, with a row in `model-rules.tsv`.
- **voldel** is unchanged. It takes a peering as one step, and peerpages shows that the pages give what one step gives.

## Per commit, against the original

| Commit | Original | Changed |
| --- | --- | --- |
| e76092561 | ddfc4ae62 | nothing |
| 7b94ce90d | 2557f1435 | the drop, its test, two design pages, seeds, `sizes.sh` at 1,525 and 1,069 lines; the base's limits for `groupcommit.go` and `recovery.go` hold |
| c6386f8cd, b9470da62 | a1c83b2f3, 0bf7938b2 | nothing |
| a109ce54b | 75d6896a9 | conflicts with the drop's lines only |
| 19c0a818c | a8ecd4d85 | nothing |
| 8a7d98feb | 8ee955bde | one comment |
| f5d234704, 581990e0c | 21404a82d, 7c8da80b0 | nothing |
| 184ee5819 | 1ba96d6f2 | another first seed and a wider scan. The base's floor of 10 refused flushes stays: 20 to 62 over eight blocks of ten seeds. New message |
| 7d1be7536 | new | finding 1 |
| a23fd38b7 | new | first seeds of the planted bugs on the joined code |
| 1a95fea84 | new | three tests that rested on one schedule; no invariant broke |

The intermediate commits were not tested whole. Planted-bug seeds are right on the tip, not on every commit between.

## Planted bugs

Every one is caught, all within 2,000 seeds. The rare ones:

| Bug | Caught | Scan |
| --- | --- | --- |
| no ask after a member's restart | 10 of 2,000 | widened to that rate |
| a write held on an unfound chunk | 14 of 2,000 | widened to that rate |
| a list cleared with no source | 10 of 2,000 | the base's, the wider of the two |
| merged on a dropped version | 59 of 1,500 | as it was |
| edit keeps its interval | not counted here; its first seed, 1256, catches it | the pages' (12 of 1,160), the wider |
| restart in the old interval | first at seed 92; not counted | as it was |
| a session's end that notes no loss (fsclient) | 5 of 100 | widened to that rate |

## Checks

4 CPUs, 15 GB. First fresh seed 6889600; for the conformance traces 6894600. The code is the same in all rows. Rows marked * ran before the last changes to tests.

| Check | Result | Time |
| --- | --- | --- |
| `lint.sh`, base at cloud/base-batch1225z-2 | pass, no vulnerabilities | 481 s |
| internal/chunkstore whole, final tip | pass | 1,382 s |
| internal/fsclient whole, final tip | pass | 1,153 s |
| internal/node whole * | pass | 590 s |
| internal/meta, sim, loop, cmd/rock-solid, ops, raftshard, csi, frontend/fuse whole * | pass | 596 s |
| 24 chunkstore runs with restarts, splits, sweeps or lost records, 500 fresh seeds each * | 12,000 seeds pass | 5,070 s |
| conformance, scripted | pass | 477 s |
| epoch conformance, seeds 0 to 39 | pass | 631 s |
| epoch conformance, 20 fresh seeds | pass | 484 s |
| `models.sh ci peerpages` | 1,867,849 states in 28 s; eleven negatives break what they name | about 85 s |
| peerpages `deep` | pass, 41,398,700 states | 887 s |
| `pathcost.sh --check epoch`, `fault-cost.sh` * | pass | not timed |

The first whole runs had four failures, all in tests: the three of 1a95fea84 and the scan of 184ee5819. One lint run failed in `rwx-bench.py`'s own test because I had started it with interrupts ignored; started normally it passes.

## Not checked

- The time of the drop's scan, and the restart times and memory of the original report.
- voldel's configurations, as the model did not change; the conformance plants.
- Fresh seeds of internal/node, the kernel tests, arm64, real disks and TCP, a cluster of two builds.

## Left

- **For landing:** upgrade.md says "the builds of 2026-12-25 and later". Change the date if this lands later.
