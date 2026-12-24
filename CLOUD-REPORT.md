READY: text and named helper scripts land with `scripts/land.sh --tidy`, and a gated batch lands rebased over them. One commit, 4aaf3723, on cloud/base-pollpages.

**Cause.** Only commits under blogs/ could go to main without making every waiting gate be rebased and run again. A fix of a page cost the same as a change of code.

## What is tidy (`scripts/tidy.sh`, the one place all scripts ask)

- `README.md`, and the `.md` files of `docs/` and `blogs/`, but the three pages below and any CLAUDE.md or AGENTS.md in there.
- In `scripts/dev/`: `README.md`, `workflow-check.md`, `cloud-push.sh`, `cloud-setup.sh`, `deeprun.sh`, `health.py`, `report.py`, `rs-test.sh`, `rs-test.yaml`, `testsum.sh`.

Nothing else, so a new file of `scripts/dev/` is not tidy until it is named. The rest of that folder decides a landing, is run by something that does, watches or cancels gate runs on the Mac, or is a self-test (lint runs those in place of a gate). `boxrun.sh`, `tryrun.sh` and `ci-supply.py` are out because `pregate.sh`, `round.sh` and `ghrun.sh` run them.

Lint runs `tidy.sh --check`: it fails when a workflow or a script that is not tidy names a listed one in a line of code. Nine lines that only print such a name, refuse it on a cloud machine or install it are excepted there by their text. It also fails when a Go test it does not know reads `docs/` or `blogs/` by a literal path.

Who reads the pages:

| Pages | Read by | In `lint.sh --full` |
| --- | --- | --- |
| `docs/operator/**`, with `reference/cli.md` | the tests of `cmd/rock-solid/docs_test.go` | yes |
| `docs/operator/reference/config.md` | `fault-cost-test.sh` too | yes |
| `docs/design/*.md` | `TestRuleReasonsResolve` | yes |
| `docs/checklist/*.md` | `model-gate.sh`, for the items `model-rules.tsv` names; `report.py` and `lane.py free` count boxes, unchecked | the first |
| `blogs/*.md` | `TestLearnAnchorsResolve` (the web UI's links) | yes, added here; it was in no lint |
| `scripts/dev/README.md` | `install-selftest.sh` | yes |
| `docs/operator/getting-started.md` | the getting-started workflow, `release.sh check` | no: not tidy |
| `docs/operator/how-to/install.md` | `release.sh check` | no: not tidy |
| `docs/operator/how-to/troubleshoot.md` | a test of `internal/loop/looptest` | no: not tidy |

## Findings

- `scripts/dev/land-after.sh`, before this change (run): it took a base as landed when main's tree differed from it only under blogs/, so a gate of posts alone looked landed from the start. With docs/ in the rule that would be common; it now also asks that main holds the base's commits.
- `git cherry` and `git diff-tree` print nothing for a merge (run): a merge's own edits would pass for tidy. `tidy.sh` names each merge as not tidy, and `land.sh` refuses to rebase a gate that holds one.
- A rebase carries an edit of a page to where main has moved that page, also into the code (run). `--tidy` checks the files again after its rebase.
- `git patch-id` leaves out white space (read), so `land.sh` compares the patches' own text, without line numbers and blob ids.
- `troubleshoot.md` (read): a gate of documents alone skips the test jobs, so nothing before main runs its test today either.
- On this machine two lint tests fail on the base as well (run): `private-check-test.sh` under mawk ("part of a host, in a file name"), and `sqlite-test.sh` under the python3 of /usr/local/bin, whose `_sqlite3` is built in. With gawk installed and /usr/bin first on PATH both pass, and the checks below ran so. `cloud-setup.sh` could do both; not changed.

## What this lets through that a gate would have caught

- **A tidy commit** misses what differs on the gate's runner: lint there is on Linux with `CI=true`, where a vulnerability check that cannot run fails. Outside CI, lint skips it with a line in the log, which `land.sh` deletes when lint passes.
- **A gated batch** is tested on its own tree and only linted on the one that lands. Worst case for `--full`: the batch adds a Go test that reads a page by a path built at run time, which `--check` does not see, and a tidy commit changes that page meanwhile. Lint passes, the batch lands, and that test fails on main and in every later gate that reaches its package.
- **Over blogs/ alone no lint runs**, as the brief asks. The batch adds a link of the web UI to a post's heading, and a post renames that heading meanwhile: main then fails `TestLearnAnchorsResolve`. This hole was there before.
- The list used is that of the checkout `land.sh` runs in. A batch that starts to run a listed script, and takes it off the list, can still land over a tidy commit that changed that script, with lint as the only check of the two together.
- None of these changes the product's code: a gated commit's patch lands as it was gated, or not at all.

## Checks

- `scripts/lint.sh --full` at 4aaf3723: passed, 7 min 13 s on 4 CPUs. The vulnerability check ran.
- `land-test.sh`: passed, 28 s. `scripts/dev/selftest.sh` with the tests of `lane.py` and `land-after.sh`: passed, 191 s, with shellcheck over `scripts/dev`. shellcheck at warning level on `land.sh` and `tidy.sh`: nothing; `land-test.sh` keeps two notes of a kind it had (SC2209).
- Each rule taken out once, the test then failing: 17 in `land-test.sh`, 3 in `ghrun-selftest.sh` for `land-after.sh`, 2 in `lane-selftest.sh` for `passed_by`. They cover every case the brief lists. "A batch that touches the same doc" is three cases: far apart lands, two lines apart is refused, the same line conflicts.
- A real `land.sh --tidy` with the real lint, in a clone of this repository with an origin on this disk: rebased over a commit, linted, pushed, local main moved, 7 min 42 s.
- No seeds, conformance traces or path costs: no Go file, model or protocol path changed.

## Not checked

- `batch-selftest.sh`: git here is 2.43 and it needs 2.45. It drives the changed `lane.py`; the gate runs it.
- Anything on macOS, bash 3.2 or BSD tools, on which `land.sh` really runs. Try `scripts/land-test.sh` there once before the first use.
- A gated landing over tidy commits against GitHub itself: only with `gh` stubbed.
- The docs site's strict build (`docs-site.sh`): a broken link in a page still shows only in the `pages` workflow after it landed, as with a gate.

## Left

- `land.sh` books 4 cpu, 4 GB and 20 minutes in the Mac's ledger for its lint: guesses, to set after the first runs.
- `lane.py` has no command for a tidy branch: the coordinator runs `land.sh --tidy` by hand.

The brief names no other branch to meet. No note in the mailbox (looked three times).
