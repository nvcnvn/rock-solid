READY: FIX. No way was found to land product code without a gate, but five small holes should be closed first (1 to 5). Reviewed: 4aaf3723 on cloud/tidylane.

"Run" means done here with `land.sh` and `tidy.sh` of that commit, an origin on this disk and `gh` stubbed as in `land-test.sh`. "Read" means only read.

## Findings, by severity

**1. Medium. A post landed as tidy can break main under a gated change of the web UI** (`scripts/land.sh:164`; run, on the real tree). When main's commits touch only `blogs/`, nothing runs on the rebased tree. The commit adds `TestLearnAnchorsResolve` to lint because posts now land without a gate, but not here.
- Repro: `gate/ui` adds a Learn link in `cmd/rock-solid/ui/app.js` to a heading of post 04, and the test passes. Main renames that heading, and the test passes. `land.sh ui` lands it with no lint, and on what landed the test fails: "names no heading of the post". Every later gate that runs `cmd/rock-solid`'s tests fails until someone fixes it.
- The hole is older than this commit and the author's report names it, as the brief's choice.
- Fix: over `blogs/` alone run that one Go test (under a second once built) in the rebased worktree, or drop the exception and lint.

**2. Medium. A gated commit can be dropped without a word** (`land.sh:151-153`; run). `base` is picked with `git cherry`, and commits up to `base` are never compared by `patches`, which looks only at those after it.
- *Reverted on main.* A gate holds a page's commit, then code. Main took the page's commit as tidy and reverted it. The gate lands with exit 0, and the page's change is gone. With the code first and the page second the same gate is refused ("changed a patch"), so the outcome hangs on the order.
- *White space.* The gate's `health.py` has `d()` outside the `if`; main's tidy commit has `    d()`. `git cherry` calls them one patch, the gate's commit is dropped, and main keeps the other meaning. The commit message rejects `git patch-id` for this very reason, but `git cherry` compares the same way.
- Only tidy files can be hit: code that differs fails the `--trees` test before.
- CLAUDE.md's "its patches unchanged" and the author's "lands as it was gated, or not at all" are false in these cases.
- Fix (not tried): for each commit of `merge-base..base`, require one of main's with equal `patches` output and no later commit of main that takes it back; else refuse. At the least print the commits left out.

**3. Medium. Three listed helpers do more than the text says** (`scripts/tidy.sh:14-25`; read).
- `health.py` runs under launchd on the Mac four times a day, from the main checkout (`install.py:56`), with the user's `gh` login and ssh keys. A tidy commit is therefore run unattended within 6 hours. `--check` exempts that line as one that "names a tidy one and does not run it" (`tidy.sh:55`), which is wrong.
- `rs-test.yaml` writes `~/runs/capped`, the wrapper through which `boxrun.sh` starts every run in that VM (`rs-test.yaml:29`, `boxrun.sh:328`). `pregate.sh:60` names every `vm` machine, rs-test included, for tests and seeds, and writes the passes to `runs/pregate`, which `lane.py` reads before it ships. A wrapper that swallows the exit code gives false passes there. It takes effect only when the VM is created anew, and `land.sh` itself still needs GitHub's gate.
- Fix: take `health.py`, `rs-test.yaml` and `rs-test.sh` off the list, with the `named` lines that go with them.

**4. Low to medium. File modes are not looked at** (`tidy.sh:40` and `:79`, `--name-only`; run, real tree). A link `docs/link.md` to a Go file, a page turned into a link out of the tree, `testsum.sh` turned into a link to `land.sh`, and a submodule at `docs/sub.md` without `.gitmodules` all land as tidy.
- `scripts/lint.sh` over a commit with a link, a submodule and the names of 5 and 8 passed. The whole `lint.sh --full` stopped at two tests that fail on this machine anyway (below), so its later part was run without `--full`.
- `docs-site.sh` follows a link: a page that links to a file outside the checkout was built with that file's text in it, and the `pages` workflow publishes what it builds from main.
- A gate of documents runs the same lint and would not stop this either; it is worth closing where nobody looks after it.
- Fix: read `git diff-tree --raw` and call every entry not tidy whose new mode is 120000 or 160000.

**5. Low to medium. Instructions to an agent are let through** (`tidy.sh:29`; run). The rule means "instructions to an agent, wherever they lie", but these are tidy: `docs/.claude/skills/x/SKILL.md`, `docs/.claude/commands/x.md`, `docs/.claude/agents/x.md`, `blogs/.claude/rules/x.md`, `docs/claude.md`, `docs/Claude.md`, `docs/agents.md`, `docs/GEMINI.md`. Claude Code reads nested `.claude/` folders, and on the Mac's file system, which ignores case, `docs/claude.md` is `docs/CLAUDE.md` (both read).
- Fix: refuse any path with a component that starts with a dot, and compare the names without case.

**6. Low. `--tidy origin/<branch>` can land an old tip** (`land.sh:115-118`; run). Only main is fetched. After `st` was pushed again from another clone, `land.sh --tidy origin/st` landed the older commit and said nothing. Fix: fetch the branch when the name starts with `origin/`, and print the commit and its subject before lint.

**7. Low. Messages** (run that they land; what GitHub does with them is read). `Model:` and `Trade-off:` lines do no harm: both checks look only at commits that touch their files.
- An empty commit with `Fixes #1` lands, which closes the issue with no change and no gate.
- `[skip ci]` in the newest message keeps `release` and `pages` from running for that push.
- Fix: refuse a commit with no file, and `[skip ci]` with its variants; a `Fixes #` line in a tidy commit deserves a printed line.

**8. Low. The site can stop building, and nothing says so before landing** (run). A page with a space in its name (`mkdocs_hooks.py` splits `git ls-files` on white space) and a link to a page that is not there both pass the docs tests, and both fail `docs-site.sh`. No gate runs it either, but tidy commits are what the `pages` workflow now mostly sees. Fix: run `docs-site.sh` in `lint_tip` when a published page changed, or accept it in writing. Two names that differ only in case (`docs/Glossary.md`) also pass, and would leave the Mac's main checkout unclean (read).

## 1. Attacks that were refused (run)

A submodule at `docs/sub`; `docs/.gitattributes`; `docs/x.md/evil.go`; names with a newline; non-ASCII names (with `core.quotePath=false` they pass, harmless); a merge, clean or with its own edits, whether or not main moved; a revert of code; code main holds under another id, before and after main reverted it; code brought back over that revert; code that is main's but for white space. A rename to or from a tidy path is refused by `land-test.sh`'s own cases.

## 2. A gate rebased over tidy commits (run)

- Main moving by a page or by code, just before `worktree add`, `rebase`, `cherry`, `diff-tree`, `ls-tree`, `worktree list`, `rev-parse origin/main` and the push: 26 cases set up over both ways to land. Main moved in 24, all refused, main left as the mover made it. In the other two, `--tidy` before a rebase, the branch needed no rebase, so nothing moved.
- Two `--tidy` landers and a gate at once: one landed, two were told to run again.
- Two stacked gates with a tidy commit before each: both landed whole, in order.
- Landed whole: a gate with an empty commit, a mode change, a binary page and a CRLF page; a `fixup!` commit under `rebase.autoSquash`; a page renamed by the gate.
- Refused: edits two lines apart under `diff.context=0`, `diff.noprefix` and `rebase.rebaseMerges`; a commit whose page half main already has; a page main renamed; a folder the gate renamed while main added to it.
- What landed differed from what was gated only in the two cases of finding 2.

## 3. The ten helpers (read)

| File | Evidence of a landing | Pushes to origin | Mac, launchd |
| --- | --- | --- | --- |
| `README.md`, `workflow-check.md` | no | no | no |
| `cloud-push.sh` | no | a `cloud/` branch, never forced | no |
| `cloud-setup.sh` | no; sets up a cloud machine, lint's tools too | no | refuses there |
| `deeprun.sh` | no; deep runs are no part of a gate | `try/<worktree>-deep`, forced, then deleted; starts `models` | by hand |
| `health.py` | no; writes `pipeline-health.tsv`, which `waits.py` reads and `loops.sh` checks for age | no | **yes** |
| `report.py` | no; runs `health.py --dry` | no | by hand |
| `rs-test.sh`, `rs-test.yaml` | **indirectly**, finding 3 | no | by hand; holds 16 GB of the ledger |
| `testsum.sh` | no; people judge a log by it | no | by hand |

None writes `lanes.json`, `github.json` or `runs/pregate` itself.

## 4. The three documents (read against the code)

- CLAUDE.md: "its patches unchanged" fails in finding 2. The rest holds.
- `testing-clusters.md:40`: "only while nothing that decides a landing and no workflow runs it, which lint checks" leaves out launchd and `rs-test.yaml`. Lint looks at names in `scripts/`, `.github/` and `tools/` only, so a name put together from a variable is not seen.
- `testing-clusters.md`: "one of its patches differs from the gated one in more than line numbers" is not checked for commits up to `base`. "A push to main runs only the release" leaves out `pages`; that was so before.
- `tidy.sh:2`: "a file no build, workflow or landing decision reads" is too strong. `pages.yml` builds the pages, `fault-cost.sh` takes defaults from `reference/config.md`, and `model-gate.sh` reads the checklist. Lint reruns the last two.
- `scripts/dev/README.md`: true.

## 5. Mutations (run: 47, one at a time)

27 were noticed. These rules can go without a test noticing, and matter:
- `tidy.sh:84`, `esac || exit 2`: without it a git failure reads as "all tidy", exit 0 (run). The most important one to test.
- `land.sh:124`, the first `untidy "$sha"`: without it, a branch whose merge has its own edits lands with those edits dropped once main has moved (run). The test's merge case has main unmoved, where the second check catches it.
- `install.md` and `troubleshoot.md` as not tidy: only `getting-started.md` is tested.
- `patches` without line numbers: no test has a tidy commit that shifts lines. Losing it refuses good gates.
- `--binary` and the `commit` separator in `patches`.
- In lint: the line that runs `tidy.sh --check`, and the one that runs `TestLearnAnchorsResolve`.
- `--check` for a listed script that is gone and for a reader that reads no page any more.
- `passed_by` in `lane.py` and `passedby` in `land-after.sh` when `tidy.sh` cannot tell (exit 2).
- `sweep_gates` after `--tidy`.

Survived with no or little effect: `--no-renames` in `--trees`, `--root`, `MODEL_GATE_BASE`, the first `still`, `rebase --abort`, `rebase.updateRefs=false`. The refusal on a cloud machine also survived `land-test.sh`, but `cloud-selftest.sh` notices it (run).

## Checks

- At 4aaf3723: `land-test.sh` passed, 30 s; `lane-selftest.sh` passed, 100 s; `ghrun-selftest.sh` passed, 40 s, with the cloud sign off, and fails its `land-after.sh` cases with it on; `tidy.sh --check` passed.
- A real `land.sh --tidy` with the real lint, 4 min 54 s: refused, as `private-check-test.sh` and `sqlite-test.sh` fail here. The author reports both on the base too, from this image's awk and python3; both scripts are the same on the base.
- No seeds, traces or path costs: this branch holds only this report.
- Mailbox: looked twice, no note.

## Not checked

macOS, bash 3.2 and BSD tools, on which `land.sh` really runs; GitHub itself; a full `lint.sh --full` that passes; `batch-selftest.sh`, which needs git 2.45; the suggested fixes. The author's report was read only after the attacks and mutations were done.
