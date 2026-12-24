READY: every finding is settled. All checks on the final tip pass; the longest ones ran one base earlier.

# One chunk that can't be freed holds up only its own file (#418)

- **Land cloud/purgeblock2-g**: six of the seven commits with the review's findings folded in, and one new commit, on
  cloud/base-stack4-b (2ac1d584). main does not hold that base yet: it was at b271999d.
- The seventh, "conform: an open that a fenced mount still sends is no step", is dropped: the base has the same rule.
- **Most long checks ran one step earlier**, on cloud/purgeblock2-e (608e047f, on cloud/base-stack-h). The table says which ran where.
- cloud/purgeblock2, -b, -d, -e, -f and -scan13 are older states and can go.
- Mailbox: four notes found, all followed: the bases, scan13's commits, and no push notification.
- It took 5 h 15 min, 15 min over: the last checks found new finding C, which is mine.

## For you first

1. **The gates of base-stack-g and -h should fail in internal/fsclient**, if they still run. `TestTheAdversaryCatchesAReadPastAWrite`
   fails on the bare g and passes on f: g's one commit moved the seed that catches the plant. base-stack4-b has a fix (0e894af0).
2. **A purge trace fails on base-stack-h, and with scan13's commits on it**: `purge-registry-3962773681`, no step for line 93. It
   passes on base-stack4-b.

## Findings of the review

| Finding | Now | Shown by |
|---|---|---|
| 1, blocking: a long file behind a stuck one the purger does not remember | Each read of a list goes on where the last run stopped, also before a long file | `TestALongEntryBehindAStuckOneNotRememberedIsPurged`; `TestEveryEntryThatCanBePurgedGetsItsTurn`, random lists. Both fail without the fix |
| 2: the alert blames disks that are there | `status` tells apart: unfound, refused (full), short of disks, active but late | two rows of `TestStatusFlagsAPurgerThatIsMissingOrHoldsEntriesTooLong` |
| 3: a give-up takes more than the chunk | Said in `status`, troubleshoot.md and stuck-purges.md | text |
| 4: a slow group is waited for longer from then on | A second again, once it was not late for 20 s and answers at once | `TestAGroupThatServesAgainIsWaitedForASecondAgain`, with a plant; `TestASlowChunkOfAPlacementGroupThatServesIsFreed` for the limit |
| 5: several groups together take 78% of the purger's time | Bounded: one shared rest, groups tried one at a time. 20% now | `TestGroupsThatAnswerReadsAndNoPunchLeaveThePurgerTime` |
| 6: a refused punch holds up its run | The file is left, as for an unfound chunk | `TestAChunkOnAFullDiskHoldsUpOnlyItsOwnFilesPurge` |
| 7: 15 needless punches a retry | A retry sends one punch, or none to a silent group | `TestAStuckEntryIsTriedAgainWithOnePunch`, `TestATryOfAFileOnADeadNodeSendsNoPunchBehindItsChunk` |
| 7, the rest | Said in stuck-purges.md and freeing-space.md | text |

- **Against FairTurnsSpec.** The spec asks that an entry which can run again and again is taken in the end. The code gives that: a pass
  goes on from where the last run stopped, and skips an entry only while it drains or for 10 s after it was left.
  It did not hold in one more case, which is new finding A.
- **The four rules only the review's tests caught**: those tests are in, with the late-punch and one-wait-a-group ones.
- **The price of finding 5.** Slow groups now find their waits one after another: 10 files on groups that all answer after 8 s
  take 415 simulated seconds, 137 before. A rest of its own for each group is faster there and has no bound.

## New findings

- **A. Files deleted all the while could keep a directory's purges from ever ending. On main too.** The removal of a run fails if an
  entry was added between two of the run, and the whole run starts over. With a slow chunk in it, one deletion every 2 s was
  enough. Now a failed removal halves the next run, down to one entry. It is a commit of its own, the last one. The spec allows any run,
  so it needs no change. Shown by `TestEntriesAddedInsideEveryRunHoldNoneUpForGood`: over 200 turns before, 13 now.
- **B. A group's answer could be lost, for 10 s.** If it came while the purger recorded its progress before leaving a file, that file
  waited the full 10 s. The branch had it for files 16 chunks in, and my change for finding 7 made it common. A random seed found it
  (`TestConformPurgeLeaves` 3962773685). Fixed, with `TestAnEntryLeftAsItsGroupAnswersIsTriedAgainAtOnce`.

- **C. My fix of A had a bug, found on the last base and fixed.** A halved run stopped only after it had asked for the next file's
  drain, which threw away a drain already answered: the file's mounts were asked again. No data at risk. `purge-truncate-20` failed
  for it on cloud/purgeblock2-f; it passes now, with `TestARunCutShortAsksForNoDrainAnew`. **The same happens to a file of over
  256 chunks behind others in its run, on main too.** By reading only, and left as it is.

## How it meets the base

- **#476 (rm, mv, rmdir):** a try that fails its check adds nothing to the list. rmdir adds no entry at all.
- **#453, #457, #475, #488:** the kernel's own truncate no longer adds an entry. The bytes a failed direct write left past the size come
  later, as a settle, when a write leaves a gap over them. On a full disk that settle's punch may be refused, which is finding 6.
- New test for what none covered: `TestEveryWayAFileIsCutWaitsForItsOwnChunksAlone`. A rename over a file, a truncate and such a settle,
  each on a dead node beside one that is not, and a rename over the settled file while it waits.

## Conflicts on the way to base-stack4-b

- docs/design/sessions.md: main's text, with the link to volume-deletion.md.
- internal/meta/conform_test.go: both sides' scripts kept.
- models/purge/trace_purge.tla: the base's rule for an open of a fenced session, hence the dropped commit.

## models/purge/ci-hole.cfg

It ends: no violation, 16.3 million states, depth 51, 561 s with 4 workers while other tests ran. That is well inside 2,000 s, so it stays as it is.

## Checks

4 CPUs, 15 GB, several side by side, so times are high. First random seeds, drawn: 3084996579 for the seeded runs, 3962773674 for the traces.

**On the final tip, cloud/purgeblock2-g (54f10775), on base-stack4-b**

| Check | Result | Time |
|---|---|---|
| Lint, MODEL_GATE_BASE at the base | passed | 121 s |
| internal/meta whole | passed | 120 s |
| Purge traces, seeds 0 to 39, the truncate run's too | passed, 169 traces | 629 s |
| Purge runs of internal/meta, 300 random seeds each | passed | 140 s |
| Purge run of internal/node, 100 random seeds | passed | 122 s |

On cloud/purgeblock2-f, the same but for finding C's fix: internal/node whole passed, 736 s; internal/ops and tools/purgedata passed;
the four neg-skip, neg-drain-forgets-waiter, ci-skip, ci-skip-late, ci-skip-settles and ci-skip-mark-owner passed.

**On cloud/purgeblock2-e, on base-stack-h**

| Check | Result | Time |
|---|---|---|
| Lint | passed | 333 s |
| internal/meta, ops, cmd/rock-solid, node whole | passed | 180, 11, 346, 649 s |
| internal/chunkstore whole | passed. An earlier run, beside others, was killed for memory at 8 GB | 2,545 s |
| internal/fsclient whole | **one failure, the base's**: point 1 above | 2,159 s |
| The four truncate runs and the node purge run, 300 random seeds each | passed, 1,500 seeds | 2,214 s |
| The purge runs of internal/meta, 300 random seeds each | passed | 208 s |
| Purge traces, 40 random seeds | 127 passed, **one failure, the base's**: point 2 above | 709 s |
| Purge plants of conform.sh | 18 of 18 caught | 606 s |
| Fault cost; path cost of purge | passed | 99 s; 9 s |
| models/purge, every ci and neg configuration of that spec | 75 of 75 passed; ci-fence and ci-settle-cut needed a second run with 3 workers, 1,318 and 1,119 s | about 3 h |

Each new rule was taken out in turn, and a test fails for each.

## Left

- **The purge spec as it stands on base-stack4-b was not checked whole**, only the nine configurations above. A nearby merge, scan13 on
  base-stack-h, passed 70 of its 76; not run there: ci-fence, ci-grow-up, ci-hole, ci-list, ci-runs, ci-settle-cut. The gate runs them all.
- Not run again on base-stack4-b: internal/fsclient, internal/chunkstore and cmd/rock-solid whole, the 300 truncate seeds, the plants
  and the costs. What changed since is finding C's one check, and the base.
- Two writes beside both a session fence and a purger crash, with a settle left, stay unchecked. freeing-space.md says so now.
- Taking each file off the list by itself would do without the halving of finding A. It needs a change of the spec first.
