READY: the review is whole. Part 1 (#418) can land; part 2 (#430) needs one sentence of the operator's page first.

# Review of cloud/base-delete7-b: a chunk that can't be freed holds up only its own file (#418) and its own volume (#430)

- **Part 1, the purge of deleted files (seven commits, #418): LAND.** I found no way it frees live data. Finding 1 leaves one
  case of "never freed", which is as old as the purger; I would take its 4-line move along.
- **Part 2, the sweep of deleted volumes (three commits, #430 and the test's half of #503): FIX first**, one sentence of the operator's page (finding 2). The
  code can land as it is.
- **The base has a failing test, not from this change:** cloud/base-pages5 fails
  `TestReadsAndWritesAreAnsweredThoughWritesWouldFillEveryPool` every time (finding 3). It should stop the gate.

My branch, cloud/review-delete7, is this change plus three test files. **Three of its four tests fail on purpose**, so don't
gate it. No note in the mailbox.

## Findings

| # | Part | Where | Weight | Shown by |
|---|---|---|---|---|
| 1 | 1, on main too | internal/meta/purger.go:640, 647 | MINOR here, a hang for a user | run |
| 2 | 2 | docs/operator/how-to/backup.md:162 | **BLOCKING**, text | read |
| 3 | base | af47f0f8, internal/sim | blocks the base's gate | run, bisected |
| 4 | 2 | internal/chunkstore/sweep.go:151 | MINOR | run |
| 5 | 2 | internal/node/sweep.go:56 | MINOR, very unlikely | run on the clock alone |
| 6 | 2 | docs/operator/how-to/backup.md:192, docs/design/safe-operations.md:72 | MINOR, text | read |
| 7 | both | the tests listed under "Plants" | MINOR | run |

### 1. A long truncated file is never purged while files before it go on being deleted (the brief's point 4)

A truncate's entry of over 256 chunks, of a file some node has open, must run first in its run. When it comes behind another
entry, `takeRun` first takes the answer to its drain and only then sees that the run can't have it. The answer is used up, so the
next read asks the file's mounts again. If another deletion lands before it meanwhile, the same happens again.

- **What it costs.** One more drain a time. Under a steady load of deletions in that directory, with lower inode numbers, it has no end: the
  space is not freed, and **a write that extends the file hangs**. It needs about one deletion for each run of the purger,
  so hundreds a second on fast disks, fewer where a punch is slow.
- **Repro.** `TestALongEntryGoesWhileFilesBeforeItAreDeleted`: 257 chunks, a file deleted every other turn. After 1,000
  deletions 250 drains were answered and thrown away, and the entry is still there. With 256 chunks it goes in 20 turns. The same numbers on
  cloud/base-pages5 and on main.
- **Fix, tried.** Move the block `if len(p.run) > 0 && long { p.woken = true; break }` above the call of `drained`, as
  finding C of the first report did for a halved run. The entry then goes in 28 turns with one drain. All of internal/meta passes with
  it, and so do 20 purge traces (seeds 0 to 4).
- Until then stuck-purges.md:15, "Every entry gets its turn", is not true for this case.

### 2. The operator's page still promises the smaller loss

"What a restore loses" (backup.md:162) says "At most 16 more chunks a disk for each volume ... may go after that". The commit
changed the same promise in the page's later section (line 192) and in safe-operations.md, and missed this one, which is where an operator looks for it.
Fix: the same words in both places, as in finding 6.

### 3. The base's failing test

"0 writes", and all 1,120, 100 and 52 writers without an answer after 3.5 s. It passes at 581dfeb4 and fails from the next commit, af47f0f8 ("sim: a link closes once
it has as much queued as the TCP driver allows"). I did not look into whether the test queues more than a real link would or whether real writers would hang too.

### 4. A sweep that left one chunk may rest for hours

The rest after a pass is four times as long as the pass took, "as each reads the whole index". But a pass's time is mostly its
punches. `TestAChunkLeftByALongPassIsTriedAgainSoon`: a pass of 60 minutes is followed by a rest of 240. A silent placement group's try or a new
table cuts it short. A full disk that has room again does neither (read), so there the volume stays and `sweep_stalled` with it, though
troubleshoot.md:177 says that it clears once the group takes the request. Fix: count only the time spent reading, or bound the rest at some minutes.

### 5. "The control plane answered twice" counts two old answers

Two answers that both waited for a node count as two, though both may be older than the restore
(`TestTwoAnswersThatWaitedForANodeGiveNoPunchUp`). It needs two answers under way at once, and the control plane refuses a restore for
5 s after it heard a node, so I could not build it on real stores. It would free at most 16 more chunks a disk and volume. Fix, tried: `heard` ignores an answer within half an
`Interval` of the last.

### 6. The decision: 16 chunks, and 16 more for each silent placement group

- **True?** Yes, read as the commit message has it: for each disk *and volume*. "16 more for each placement group" in the two pages can be
  read as 16 in all. The bound holds because a new try starts at the first chunks left, the ones already asked for (read).
- **The least?** Not quite, but near. A sweep could have fewer than 16 out to one group. That would slow every healthy sweep to save a few
  chunks in a rare case, so I would keep it.
- **Would an operator understand it?** Not "for each placement group that had stopped answering". Proposed for both places: "At most 16 chunks a disk
  for each deleted volume may still go after that. If some placement groups had stopped answering before you stopped the nodes, 16 more for each of them, again for each disk and volume."

## What I attacked and did not break

**Live data freed**

- *A restore while nodes stand still or are cut off*: 228 draws of the author's run `standing`, 24 suspended, 24 paused, 60 with frozen clocks, 60 restored from a
  snapshot, 60 cut off. No chunk that held data was freed. That run counts only what goes after the nodes stopped.
- *Two restores*: read only. The rule has no memory of the first, and a volume's ID is never used again.
- *A late punch after the file was written again*: an entry is left only once none of its punches is in flight, so a new punch always names a higher
  oldest request than the old one's (read). Taking `DropPunch` out fails two tests (run).
- *A purger that crashed and its successor*: covered by the author's run and by the traces.

**Never freed**

- *`gone` with a chunk left*: a pass that found a chunk can't report, whatever became of its punch. Counting a chunk left as answered still
  reports nothing (run).
- *Finding A with a steady load*: the halving works. Finding 1 is what is left of it.
- *Groups that answer reads and no punch*: they keep to a fifth of the purger's time.

**`Model: none` of the sweep**: right. In models/voldel a punch may be lost or land at any time, and a pass that found something reports nothing.

**What an operator is told**: true and short, but for findings 2, 4 and 6. `status` and troubleshoot.md say what a give-up takes and advise to leave a
deleted file nobody needs. I found no advice that makes things worse.

## Plants: is each new rule held by a test?

I took out or changed 45 lines, one at a time, and ran the tests meant for each: 29 are caught. The 16 others:

- **The rule of two answers** (sweep.go, `contact`): with one answer, with no reset after a gap, or with no look at the gap, every test passes. Only
  taking the whole rule out is caught. `TestAPunchIsGivenUpOnTheSecondAnswerAfterANodeStoodStill` on my branch passes and catches all three. Please take it.
- **Two tests no longer hold their line.** `TestEntriesAroundAWaitingOneAreRemoved` passes without the line it guards (purger.go, `stays` for an entry that waits), as the
  halving of 734c64c0 hides it. `TestAFileLeftIsTriedAgainOnTheTableThatServesIt` passes with nothing done on a new table.
- **A sweep's unfound or refused punch on a storage node**: taken for answered, no test of internal/node fails. The disk would then start pass
  after pass with no rest, and `status` would name no chunk.
- Speed alone: the doubling after a halving, the shared rest after a first wait, no punch sent to a silent group (purge and sweep), a sweep's
  new pass when a group is tried again.

## Checks, on the tip of cloud/base-delete7-b

4 CPUs, about 4 to 6 things at once, so times are high. First seeds, drawn: 3159758041 for the seeded runs, 1314579598 for the traces.

| Check | Result | Time |
|---|---|---|
| Lint, MODEL_GATE_BASE at cloud/base-pages5 | passed | 241 s |
| internal/meta whole | passed | 151 s |
| internal/node whole, 3 parts | passed | 318, 354, 484 s |
| internal/chunkstore whole, 6 parts | **one failure, the base's**: finding 3 | 499 to 1,357 s |
| internal/fsclient whole, 6 parts | passed | 85 to 611 s |
| 300 fresh seeds each: purge run of internal/meta, of internal/node, the four truncate runs, the two sweep runs | passed, 2,400 seeds | 145 to 813 s a part |
| Purge traces, seeds 0 to 39, and 40 fresh | passed, 160 each | 1,574 and 1,713 s |
| Scripted purge traces; purge plants of conform.sh | passed | 33 and 930 s |
| Fault cost; path cost of purge and voldel | passed | 120 and 20 s |
| models/purge, every ci and neg configuration | 76 of 76 passed, 1 worker each | below |

The six that had run on no later base: ci-fence 3,953 s, ci-list 3,335 s, ci-settle-cut 3,304 s, ci-hole 2,150 s, ci-runs 2,001 s, ci-grow-up 1,546 s, beside other work.
A 2,000 s gate runner has more workers. Look at ci-fence there: it is the largest, 24.2 million states.

Three failures were my own doing, and the checks pass when run properly: lint's first run, in the background, where a self-test's interrupt is ignored; and ci-skip-mark and
ci-skip-mark-fence-two, whose output a second queue of mine deleted. Both passed again in folders of their own, 591 and 403 s.

## Not checked

- Finding 5 on real stores, and a restore done twice.
- Why finding 3's writers get no answer.
- A sweep's refused punch on real stores: no test has one.
- The purge spec's changes were read and run, but I wrote no new configuration. Two writes beside both a session fence and a purger crash stay unchecked, as the author says.
