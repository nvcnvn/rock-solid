READY

# seedround: random seeds leave the gate; a longer round before it is required

Base: `cloud/base-seedround` (ded3327a). Four commits, one per item of the brief, then this report. No note was in the mailbox.

## What there is now
1. `scripts/dev/round.sh`: every seeded test the change reaches, by the gate's own plan, over a drawn or given range at `--scale` 2, in even groups through `tryrun.sh` or `--on mac`, past every failure. It ends with each failing seed, its replay and main's verdict, and records a clean round in `runs/pregate/<branch>.tsv`.
2. `lane.py` `ready`, `ship` and `batch` refuse Go changes with no round at the reviewed commit or the lane's tip. `--unchecked` goes past it.
3. The gate plans no fresh seeds. Stage 1 has the regression ranges of the packages the change touches, stage 2 those of the others.
4. The design pages and the tools' README.

## Decisions to look at
- **Stage 1's seeds.** Without fresh seeds stage 1 would have had none, so I gave it the touched packages' ranges. For internal/chunkstore that is 86 minutes of hosted jobs, against 58 before; for internal/node and internal/meta less than before. No job is planned past 5 minutes. How many failures it catches there is not measured.
- **"A round of a stack's top counts for that stack alone"** is read as: it counts at the commit it ran at, as the full pregate does. A lane under the top needs its own round, also when both go in one batch.
- **Which lanes:** those that change a `.go` file, `go.mod` or `go.sum`. A lane of documents on top of a Go lane still needs a full pregate, but no round.
- **A seed main fails too** does not hold the round. The rest of that process's seeds (a twelfth of the test's) stay unrun, and the round opens no issue.
- **A branch behind main:** when main fixed the bug after the branch started, the round blames the change and says that this may be why. Rebase, then run it again.
- **Largest scale.** A test must fit one group, so `--scale` goes to 3 for the whole list; past that the script names the test and the largest scale. Run a second round for more.
- `scripts/seeds.sh` prints one new line when a process fails and names no seed. Without it, such a failure beside a seed main fails too would have passed the round.
- The "Test health" row for fresh seeds in gates would have gone LOW for good; it now counts the gate's own seeds.

## The line I would change in CLAUDE.md
Under "Gate", in "Agents' runs go through the tools in `scripts/dev/`": after "`pregate.sh` once before review," add "`round.sh` once before the gate of a Go change (every seeded test it reaches over random seeds, which the gate does not run; `lane.py` asks for its record),".

## Checks
All on ea1edcc8, this report's parent, unless said:

| Check | Result |
| --- | --- |
| `MODEL_GATE_BASE=origin/cloud/base-seedround scripts/lint.sh` | passed, 5 min 55 s, no known vulnerability; it ran the tools' self-tests (210 s, `round-selftest.sh` among them), `gate-branch-test.sh` (277 s), `gate-stages-test.sh` (78 s), `land-test.sh` and `seeds-full-due-test.sh` |
| `batch-selftest.sh`, which lint skips here for an old git | passed in 74 s with a git 2.46 built for it |
| `scripts/sweep-test.sh`, `scripts/workflow-scripts-test.sh`, which lint did not queue | passed |
| `go test ./tools/sweep` | passed (it reads `test-health.tsv`) |
| 4 plants in `round.sh` (a cut-short job, main's verdict twice, a failure with no seed) | each fails `round-selftest.sh` (on the first commit) |

## The trial on hosted (run)
`round.sh` over 5 named tests, SEEDS_RANGE=2148071568, scale 2, run 51561432481, 2 jobs of 8 and 10 minutes (the script had said about 25). A scratch commit on `try/seedround-plant-r1` planted two failures. The round
- named both failing seeds of TestPoolIsFirstFit (21480715680077 and 21480715690077) with their replays, and found that main passes them;
- caught the lease test's processes that exited with no seed named;
- ran the other three tests to their end, and recorded nothing, as it should.

The two replays at main ran on this machine through `boxrun.sh`, not on hosted.

## Not run
- A round of all 161 tests, and groups side by side on hosted: only `--dry` (6 groups of about 45 minutes by its estimate) and the self-test. A cloud machine runs groups one after another.
- `--on mac` under the Mac's real `res`, `lane.py` on the Mac's own table, and the poller's file: only through the self-tests. The scripts keep to bash 3.2 and BSD awk as far as I can read; none of it ran on macOS.
- The changed gate itself, on GitHub: its plan was checked by `gate-stages-test.sh` and `gate-branch-test.sh`.
- No Go test, conformance trace, path cost or fault cost was run for the change beyond what lint runs and `tools/sweep`: no Go code and no model changes.

## Left
- `try/seedround-plant-r1` stays at GitHub, as a cloud session cannot delete it: `git push origin --delete try/seedround-plant-r1`. Its commit is not to land.
- `scripts/seeds.sh` and `seeds-fresh.sh` can still judge a unit of fresh seeds, which no gate plans now. The code for reruns shares that path, so I left it.
- Lanes ready before this lands have no round: `ship` and `batch` will ask for one, or for `--unchecked`.
