READY: every point of the brief is done and each fix is folded into the commit it corrects; one fresh recording has no verdict, on the base too (Checks)

# A chunk that can't be freed holds up only its own file and volume: the review's findings (deletefix7)

cloud/deletefix7 is cloud/base-delete7-c rebuilt on 7d6a6d646: two new commits first, then the ten of the change. The code and
docs that differ from the base are what the table lists. No note in the mailbox. I disagree with no finding, but finding 1's
fix, the moved block alone, does not cure main (below).

| Point | What was done | Commit | Held by |
|---|---|---|---|
| 1, findings 2 and 6 | The words finding 6 proposes, in both places of backup.md and in safe-operations.md; the second place there, "It misses", links to the first instead of a third copy | 73ea88dc | read |
| 2, finding 1 | A run that stops before a long entry leaves its file's drain alone, and the next read starts at that entry | 670ad92b, new | `TestALongEntryGoesWhileFilesBeforeItAreDeleted` |
| 3, finding 4 | The rest after a pass is 5 minutes at most (`SweepRestMax`); troubleshoot.md says "within a few minutes" | 73ea88dc, 69ea7ff9 | `TestAChunkLeftByALongPassIsTriedAgainSoon` |
| 4, finding 5 | `heard` ignores an answer within half an `Interval` of the last it counted | 73ea88dc | `TestTwoAnswersThatWaitedForANodeGiveNoPunchUp` |
| 5, finding 7 | see "Tests that hold their line" | 67fc40c3, 73ea88dc, 69ea7ff9 | run with each line taken out |
| 6 | 9d5076be cures recall-truncate-19-2; cherry-picked first | 99c64be5, new | the recording passes; its two scripted traces |

## Finding 1: main needs more than the moved block

- **On main the moved block alone changes the symptom, not the hang** (run): the answer is no longer thrown away, but no drain is ever
  begun, as each read of the list starts over at the short file. This change's first commit made reads go on where the last run
  stopped; main has no such rule.
- So 670ad92b, at the bottom, also starts the next read at the long entry. It takes 28 turns and one drain, on 7d6a6d646 and on the tip.
- **It can land alone** (run): it applies to origin/main (ded3327a) without a conflict. The test fails there without the purger's change and passes
  with it, as do internal/meta's purge tests.
- Model: none. In models/purge `Scan` uses up the drain only of an entry it takes (`purger.drain`), and `FairTurnsSpec` gives each entry its
  turn (read). The commit's line says so and names the test.
- The run cut short by `p.most` follows the same rule, now in one condition (internal/meta/purger.go, `takeRun`).

## Finding 4: why a bound

It is one expression. Counting only the reading needs the time of each call kept, and a node that stood still in a read would count its pause.

## Tests that hold their line

I took each line out, one at a time, and ran its test: all ten fail.

- **The rule of two answers**: `TestAPunchIsGivenUpOnTheSecondAnswerAfterANodeStoodStill`, taken from the review, catches one answer, no reset after a gap and
  no look at the gap. The other test catches a second answer close behind.
- **`TestEntriesAroundAWaitingOneAreRemoved`** now also counts the punches: a removal that fails its check has both chunks punched again, 4 instead of 2.
- **`TestAFileLeftIsTriedAgainOnTheTableThatServesIt`** now deletes the files only once the table shows their groups not serving. Before, a punch had
  made the group silent, and the probe's answer hid what the table does. Both lines of `purgeTable` are needed: without either, a file waits 7.5 or 9.9 s, not 3.4.
- **A sweep's unfound and refused punch**, new, in internal/node/nodes_sweeprefused_test.go: `TestAnUnfoundChunkIsAllASweepLeaves` and
  `TestARefusedChunkIsAllASweepLeaves`. Taken for answered, the disk tries 599,859 times in 30 s and names no chunk. The stores are real, but the refusal is not: the test stops the
  punch on the network and answers it for the primary, as no run here fills a disk or loses a copy at will.
- The lines of speed alone are left, as the brief says.

## Point 6

- 9d5076be conflicted in two places, with lines of its neighbour 4fae3c1c (the traces recall-scripted-late-writer and latePeer). I left those out; it needs nothing else beside it.
- cloud/base-wait14 holds the original, so the two meet in internal/fsclient/conform_test.go and scripts/conform.sh: whichever comes second keeps both sides' lines.
- Its spec change is in `TruncateTo` and a trace rule. Only a configuration with `MaxTruncates` above 0 can take that step, so I ran those 22 and not the others.
- **recall-mixed-26-2 (#519) passes**, on the tip and on your base, with FIRST=26 and in the range from 0. I did not look into why it was refused elsewhere.

## Checks, on 63290f26

4 CPUs, 4 to 6 things at once. First fresh seed, drawn: 3133728817. pool_room_test.go was formatted in my tree only.

| Check | Result | Time |
|---|---|---|
| Lint, MODEL_GATE_BASE at 7d6a6d646 | passed | 187 s |
| internal/node whole, 6 parts | passed | 104 to 263 s |
| internal/meta whole, 3 parts | passed | 35 to 58 s |
| internal/fsclient whole, 6 parts | passed | 79 to 499 s |
| internal/chunkstore whole, 8 parts, the sweep tests among them | passed, also the test of the review's finding 3 | 322 to 2,474 s |
| Packages that import these | passed | 428 s |
| 100 fresh seeds each: `TestOnceAPurgeSettles...`, `TestEveryEntryThatCanBePurged...`, the storage nodes' purge run, the sweep run, the four truncate runs | passed | 3 to 386 s |
| Recordings, seeds 0 to 39, no FAIL_FAST, five runs in ranges of 10 | all passed | 95 to 973 s a range |
| The same in one range from 0, for the three fsclient runs, as a range that starts later draws another kernel | passed but purge-truncate-13: no verdict in 401 s, the machine overloaded. Alone it passes in 89 s, on the base too, from an identical trace | 1,336 to 2,796 s |
| Recordings, 10 fresh seeds, five runs | passed but **recall-mixed-3133728818: no verdict** | 114 to 1,492 s |
| Scripted recordings; recall and purge plants of conform.sh | passed | 41, 50 and 315 s |
| Fault cost; path cost of purge, voldel and recall | passed | 93 and 20 s |
| models/recall, the 8 ci and 14 negative configurations that truncate | passed, 1 worker each | ci 45 to 1,639 s |

**recall-mixed-3133728818** has no verdict on the base either: I stopped TLC after 1,068 s on both. It is neither accepted nor refused, so I can't say whether the spec has all its steps. Replay:
`RUN='^TestConformRecallMixed$' FIRST=3133728818 COUNT=1 TLC_SECONDS=3500 scripts/conform.sh`.

## Not checked, and what is left

- models/recall's configurations that never truncate, at the new content of the spec; `ready` may ask for a cached pass of each.
- A sweep's punch refused by a disk that is really full, or unfound because a copy is really lost.
- The commits before the tip were vetted one by one; tests ran on the tip, and internal/meta whole at the fix of finding 1.
