READY

# roundfix: the random round before the gate

Final form: `cloud/roundfix-b`, four commits on `ded3327aa`, each fix folded into the commit it corrects. `cloud/roundfix` holds an earlier state. No note was in the mailbox (looked four times).

## In plain words
The round ran far fewer seeds of the touched packages than the gate it replaces, and could record a pass where the change had failed or seeds had not run. It now goes by time for the touched packages, goes on past each failing seed, writes down what it found, and runs that first the next time. I disagree with no finding.

## Per finding
| Finding | What was done | Held by |
| --- | --- | --- |
| B1 | A test of a touched package runs for 600 s by `seed-times.tsv` or `--scale` times its count, whichever is more; others `--scale` times. Past about 18 jobs the 600 s fall by quarters, and the plan says so. The reason is back in `testing-clusters.md` | round: "the floor", "its seeds", "the floor cut to the round's cap" |
| B2 | A failed round is written (`round-failed`), with a `round-owes` line for each failure of the change's own. Later rounds of the branch, and of the same commit on any branch, run those first and stop if one still fails. A failure that named no seed runs its test again over its range. Such a line also takes back earlier passes of the branch in `lane.py` | round: "the same commit again", "a later commit with no fix", "a fixed seed", "a failure of no seed, over its range"; lane: "a round counts after a later one failed" |
| B3 | A process goes on after a failing seed, up to 10 of them (`SEEDS_PAST` in `seeds.sh`); the rest is printed as `LEFT`. Over a tenth of a test unrun: no record. Main's message must match but for its numbers, else the failure is the change's and both messages are printed | round: "not every failing seed of a process found", "seeds unrun", "another failure at main", "another panic than main's" |
| Coordinator's (groups) | Each group is judged by itself | round: "a group that names nothing beside one of main's failures" |
| M1 | The round runs in a checkout of its own at the commit it began at | round: "a group ran at another commit" |
| M2 | Recorded only at scale 2 or more and a range from 2^31 up to 2^32; the seven variables of `seeds.sh` are unset | round: "a round of scale 1 is recorded", "range ... is recorded", the `--on mac` case |
| M3 | testdata, embedded files and `scripts/seeds.sh` ask for a round when the gate's plan has a seeded test for them | lane: "goes with no round", "testdata of no seeded test" |
| M4 | A rebase onto a main with new Go code in a package the lane touches asks for a new round, any other does not; what stays open is in `automation.md` | lane: "ship's rebase over it", "a batch over new Go code", "a rebase by hand over another package" |
| M5 | `ready` and `ship` refuse a lane with a merge, as `batch` did, `--unchecked` or not | lane: "a merge is ready", "a merge shipped" |
| M6 | A round counts for a later commit of the branch while no path a seeded test may read differs | lane: "a commit of documents after the round", "Go code after the round" |
| M7 | A tree whose `seeds.sh` lacks the line, or `SEEDS_PAST`, is refused | round: "a tree with an older seeds.sh" |
| M8 | Both cases added: a lane of `go.mod` alone; a killed process beside main's seed, same test, `--on mac` | lane: "go.mod alone"; round: "a killed process beside a seed main fails too" |
| M9 | A sentence in `automation.md` | none, a document |

## The plan's size
`round.sh --dry` for a one-line change, on a main that already has these scripts:

| Change to | tests | of them touched | seeds | jobs |
| --- | --- | --- | --- | --- |
| `internal/chunkstore` | 130 | 51, at least 600 s each | 6,289,182 | 16, about 45 min |
| `internal/fsclient` | 50 | 26, at least 600 s each | 541,000 | 6, about 45 min |
| `internal/core` | 161 | 1, at least 600 s | 6,398,444 | 18, about 45 min |

Minutes are the script's own estimate, twice the table's seconds.

## Choices to look at
- **A gate in flight does not count as main** (`lane.py`, `no_round`). The brief says "a main"; counting gates would make every second lane of one package wait for a new round. So a lane shipped onto a gate that touches its package lands without a random seed on the two together.
- **The message compared is the last `file.go:N:` line before the replay**, not the first `_test.go` line: a process prints the lines of all its earlier seeds first, while main's replay runs one seed. Failures raised in a helper that is no `_test.go` file are compared as well.
- After `ship` stopped for main's new code, the branch stays rebased, so the round can run there.
- Main's own bugs can hold a change (the tenth of B3). The way out is main's fix, or `--unchecked`.
- A failure in a round of tests named by hand is written as owed too, though its pass counts for nothing.
- A round on a cloud machine now leaves `try/cloud-<commit>-<machine>-r1` in place of `try/<branch>-r1`.

## Checks, on the final tip unless said
| Check | Result |
| --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE=ded3327aa` | passed, 428 s; it includes `lane-selftest.sh` |
| `round-selftest.sh` | passed, 11 s beside other runs, 10 s alone (it was 6 s) |
| `gate-stages-test.sh`, `gate-branch-test.sh`, `land-test.sh` | passed, 113, 397 and 37 s side by side |
| `batch-selftest.sh` | passed, 114 s, before the last fix in `seeds.sh`, which it does not run; with a small stand-in for `cherry-pick --empty=drop`, which this machine's git lacks. The gate's machine runs the real one |
| `round-selftest.sh` and `lane-selftest.sh` with bash 3.2.57 and BWK awk, on Linux | passed, 11 and 131 s, the second before that same fix |
| Plants in `round.sh` and `seeds.sh` | 47 of 47 caught; 2 were missed at first and got a case. The 6 in `seeds.sh` were run again on the final tip |
| Plants in `lane.py` | 16 of 16 caught |
| Plants in `gate-plan.sh`, the review's three | 3 of 3 caught |
| `go test` of `internal/sim/seeds`, `tools/sweep`, `tools/gomut`, `tools/fleet`, which read `seeds.sh` | passed, 12 s, before that same fix |
| `scripts/seeds.sh` over all 161 tests, a few seeds each (2 to 200), SEEDS_RANGE=2147998508, before that same fix | passed: 2 parts by time with `PACKAGE:TEST=COUNT`, and the rest at 6 seeds each. That last run ended with 1 failure, `TestWriteAdmissionHoldsAt90And95PercentFull`, because I killed a process of it by hand; the test then passed at 2 seeds |
| One hosted round: three short tests, scale 2, SEEDS_RANGE=2148076971, one made to fail at one seed in 5,000 | as it should: all 4 failing seeds found, each replayed at main and judged the change's, exit 1, not recorded |

The review does not list its 32 plants, so mine are written anew from its findings and its text.

## Found on the way
- The shell that waits for a test's process could itself be killed and leave no line, so the loss could hide beside a seed main fails too (run: a self-test case that failed first). `seeds.sh` now names that test as well.

## Not checked
- macOS itself: BSD `sed` and `date` were only read for.
- On hosted: a whole round, groups side by side, a seed that main fails too, and owed seeds run first. Those ran with stubs alone.
- Fresh seeds at 100 to 300 a test, conformance traces and path costs: no Go code and no model changes here.

## Left
- `try/cloud-278e5e7c-765299e7-r1` stays at GitHub, with the test made to fail: `git push origin --delete try/cloud-278e5e7c-765299e7-r1`.
- `cloud/roundfix` can go too: `cloud/roundfix-b` replaces it.
