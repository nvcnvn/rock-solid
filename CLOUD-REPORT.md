READY

# review-seedround: FIX first

Reviewed: `cloud/base-seedround..ea1edcc8f`, four commits. Nothing in it was changed. No note was in the mailbox (looked three times).
The gate's side is sound: it runs the same fixed seeds as before. The round's side is not yet a check to rely on: it runs far fewer seeds
of the touched packages than the gate did, and records a pass in cases where the change failed or the seeds did not run.

"Run" means shown by a run. Those runs use `round.sh` and `lane.py` as they are, in their own self-tests' scratch checkouts with stubbed runners, unless said.

## BLOCKING

**B1. The round looks less hard at the touched packages than the gate it replaces (run: both plans over the same change).**
`round.sh:26,111` runs twice each test's own count. The gate's fresh seeds went by time: 600 s of each touched test, at least its own count.

| Change to | touched tests | of them with more than twice their count before | median and most of those | seeds before | seeds in the round |
| --- | --- | --- | --- | --- | --- |
| `internal/chunkstore` | 51 | 23 | 5x, 300x | 6,070,773 | 80,840 |
| `internal/fsclient` | 26 | 12 | 33x, 86x | 510,489 | 25,540 |

`TestADiskCutOffBrieflyRejoinsAfterTheHeal` had 900 random seeds and now has 12; `TestCrashBetweenRunAndManifest` 600, now 8. A bug at one seed in 100 was found
by 900 seeds almost surely, by 12 in 11% of rounds. The slow tests gain (1x to 2x), and so do tests of packages only reached (none to 2x).
`testing-clusters.md:48` dropped the reason for going by time, "a bug one seed in 4,000 hits is found by time spent, not by a count", and still names that bug as why random seeds are run.
Fix: for tests of touched packages take the larger of `--scale` times the count and 600 s by `seed-times.tsv`. Or decide for fewer, and say so in `automation.md`.

**B2. Run it again until it passes (run).** `round.sh:221` keeps no trace of a failed round. A round that found a failure of the change's own (main passes the seed) exits 1; the next, at the
same commit with no `--range`, draws other seeds, passes and is recorded, and `lane.py` takes it. A rare failure is hidden by simply running the command again. The gate's fresh seeds came from the commit, so a rerun met them again.
Fix: write `failed, commit, range, scale` to the same file, and record no pass at that commit until that range passed there; or draw the range from the commit.

**B3. Seeds that main fails too leave the rest unrun, and the round still counts (run).** `round.sh:204-222`. With all 4 processes of a test stopped at a seed main also fails, the round says "0 failures of the change's own, 4 of main's" and is recorded, though most of that test's
seeds never ran. The more often main fails a test, the less of it is checked. The head comment admits "a twelfth" for one failure; nothing bounds or prints the sum. The gate's judge (`seeds-fresh.sh`) ran the rest of the part, gave up after 3, and
opened a sweep issue; the round does none of it. A bug of the change that shows at a seed main fails for another reason is also called main's, as it was in the gate: only the test's name is compared (`round.sh:197`).
Fix: run the rest of each stopped part (`UNITS="pkg test 0/1 first count"` exists for it). At least print the seeds left unrun, and refuse the record past some share of a test. Compare the failure's message too, or print both.

## MINOR

- **M1. A commit made while the round runs (run).** `round.sh:41,51` records the commit of the start, but each `tryrun.sh` sends HEAD as it is when it starts. On a cloud machine, where groups go in turn, group 2 ran the later commit; on the Mac a group run again after "no result" did. Both were recorded for the first commit. Fix: compare tryrun's `at <sha>` line with `$head`, or stop when HEAD moved.
- **M2. A smaller or old round counts (run).** `--scale 1 --range 5` is recorded, and `ready` takes it: `lane.py:524` reads the commit alone, not the range or scale in the same line. Range 5 is in the sweep's band. With `--on mac`, `SEEDS=1` or `SHARDS=50` left in the environment also passes and is recorded, with 2 seeds a test, or a fiftieth of them. Fix: record only at scale 2 or more and a range from 2^31 up, and unset `SEEDS SEEDS_FIRST SHARD SHARDS UNITS TIMEOUT`.
- **M3. Changes that reach seeded tests and need no round (run).** `lane.py:548` looks for `.go`, `go.mod` and `go.sum`. A change of testdata alone, of an embedded file or of the list in `scripts/seeds.sh` passes `ready` with no pregate and no round. For testdata the gate ran fresh seeds before (`cmd/rock-solid/testdata`: 1 test), so nothing random runs before main now. Fix: ask when `gate-plan.sh --seeds` plans a test, or add `testdata/`, non-Go files under `internal/`, `cmd/`, `tools/`, and `scripts/seeds.sh`.
- **M4. Rebase over other Go code (run).** A lane rebased by hand onto a main with new Go code is ready with the round of its old commit; a rebase by `ship` is the same by design. A batch of Go lanes needs no round of the whole (read). So the code that lands may never have met a random seed, which the gate's fresh seeds covered at the landing commit. Say it under "What it costs" in `automation.md`.
- **M5. Go code only in a merge commit (run).** `files_of` (`lane.py:683`) lists nothing for a merge, so Go edited in the merge itself was shipped with neither pregate nor round. Older than this change, which widens it. Fix: `diff-tree -m`, or refuse merges as `batch` does.
- **M6. A good lane refused (run).** After the round, a commit of documents on top, or an amended message with the same tree, asks for a new round (and pregate). For a wide change that is 5 or 6 groups of 45 minutes, and will make `--unchecked` a habit. Fix: accept a round when no path that makes a round necessary differs between the two commits.
- **M7. A lane with an older `seeds.sh` (run).** `lane.py` names the main checkout's `round.sh`, which runs the lane's own `scripts/seeds.sh`. One without the new "named no seed" line lets a killed process pass beside a seed main fails too. It ends as lanes rebase. Fix: refuse a tree whose `seeds.sh` lacks the line.
- **M8. Two claims no self-test guards (run).** `lane.py:548` can stop asking for a round of `go.mod` and `go.sum`, and `lane-selftest.sh` stays green: add a lane that changes only `go.mod`. And taking the new line of M7 out of `seeds.sh:299` leaves `round-selftest.sh` green: its killed process is of a test with no other failure. Add the case of M7: one process at main's seed, one killed, same test, `--on mac`.
- **M9. The gate's one answer has a condition (read).** `gate-changes.sh:44` falls back to range 0 when the ledger can't be fetched, and passes with a line in the summary only; `seeds-main` can move the ledger while main stands still. Old behaviour, but `automation.md` now says "one commit against one main has one answer"; `testing-clusters.md` says "and ledger", which is right.

## The questions of the brief
1. **What no longer runs.** The gate's (test, range) pairs, old plan against new with today's ledger, are the same for all seven changes (run):

| Change | tests, fixed range | tests with random seeds in the gate before | round asked by `lane.py` |
| --- | --- | --- | --- |
| `internal/chunkstore` | 130 | 51 | yes |
| `internal/fsclient` | 50 | 26 | yes |
| `internal/core` | 161 | 1 | yes |
| `go.mod` | 161 | 0 | yes |
| a chunkstore test file | 51 | 51 | yes |
| testdata alone | 1 | 1 | **no** (M3) |
| a line of the `seeds.sh` list alone | 51 | 0 | **no** (M3) |

   A new seeded test comes with a `.go` file, so it is asked. Moved code counts as changed on both sides (read: neither script follows renames).
2. **False passes:** B2, B3, M1, M2, M7. These did not pass (run): a job cut short, a run lost three times, a killed process, a test that is not there, a failure with no seed, a plan that fails, uncommitted changes. An untracked file is let through, but it is not sent. Two rounds of one worktree cancel each other's runs, which ends in "lost", not in a pass (read).
3. **`lane.py`:** M3 to M6. Refused as they should be (run): a stack or a batch whose lower lane has no round, documents over a stopped Go lane, documents over a Go branch that is no lane. Documents over a Go lane still open are `ready`, but `ship` refuses until that lane is shipped. A good round held over `ship`'s own rebase (its self-test).
4. **Hiding behind main's seed:** yes, B3.
5. **Same plan, same verdict:** the seeds do not depend on the commit any more (`gate-branch-test.sh`, run). They depend on the ledger: M9. The round does not read the ledger.
6. **Cost** (`--dry`, its own estimates): `cmd/rock-solid` 1 test, 1 job, 1 min; `internal/fsclient` 50 tests, 6 jobs of 37 min; `internal/chunkstore` 130 tests, 15 jobs of 44 min; `internal/core` all 161, 18 jobs of 45 min. For chunkstore that is about 11 job-hours, against 2.3 for the gate's fresh seeds. It starts no job while a gate has one queued, and at most 15 while a gate is about to come; but 18 jobs that started before a gate stay once they are 15 minutes old, so that gate has 22 of 40 runners for up to half an hour (read).
7. **Plants:** 30 of 32 caught, in the table below; the two missed are M8.

## Checks, on ea1edcc8f
| Check | Result |
| --- | --- |
| `round-selftest.sh` | passed, 6 s |
| `lane-selftest.sh` | passed, 111 s |
| `gate-stages-test.sh` | passed, 67 s |
| `gate-branch-test.sh` | passed, 280 s |
| `land-test.sh` | passed, 33 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | passed, 561 s beside other runs, no known vulnerability. A first run failed at once in `rwx-bench.py`'s Ctrl-C test: I had started it in the background with that signal ignored |
| 23 plants in `round.sh` and `seeds.sh` against `round-selftest.sh` | 22 caught, 1 missed (M8) |
| 6 plants in `lane.py` against `lane-selftest.sh` | 5 caught, 1 missed (M8) |
| 3 plants in `gate-plan.sh` against `gate-stages-test.sh` | 3 caught (a unit in both stages, untouched packages lost from stage 2, a random unit by the commit) |
| One hosted round, from `try/cloud-review-seedround-r1`: three short tests, SEEDS_RANGE=2147812901, scale 2, run 51565733310 | passed, 24,080 seeds, a job of 3 min 23 s (2 estimated); not recorded, as the tests were named |

## Not checked
- A whole round, groups side by side and `preempt.py` on hosted; `--on mac` on macOS; `lane.py` on the Mac's real table.
- `batch-selftest.sh`: this machine's git 2.43 is too old, so no batch was built here; only its checks ran (`--dry`).
- The gate workflow itself on GitHub.
- No Go package tests, fresh seeds, conformance traces or path costs: the change has no Go code and no model.

## Left
`try/cloud-review-seedround-r1` stays at GitHub: `git push origin --delete try/cloud-review-seedround-r1`.
