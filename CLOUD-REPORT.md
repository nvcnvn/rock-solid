READY: the review's findings 1 to 8 are closed, and in `scripts/dev/` only the README is tidy now. One commit, f5218712, on cloud/base-batch1224.

"Run" means done here; "read" means only read. `gh` is always a stub.

## What is tidy, whole

`README.md`, `scripts/dev/README.md`, and the `.md` files of `docs/` and `blogs/`, as plain files (mode 100644). But not:

- a path with a part that starts with a dot;
- a name that starts with `CLAUDE`, `AGENTS`, `GEMINI` or `SKILL` and ends in `.md`, in any case;
- `docs/operator/getting-started.md`, `how-to/install.md` and `how-to/troubleshoot.md`, in any case.

**No script is tidy.** You left this to me. Without `health.py` and `rs-test.*`, five were left. `cloud-setup.sh` runs unattended, as root, as an environment's setup script. The other four (`cloud-push.sh`, `deeprun.sh`, `report.py`, `testsum.sh`) needed the list of excepted lines, a search for callers and a mode of their own. All of that is gone. `workflow-check.md` left the list too: it is the brief of an agent's session.

## Per point of the brief

| Point | Done | Test in `land-test.sh`, unless named |
| --- | --- | --- |
| 1 blogs/ alone | the exception is gone: every gate landed rebased is linted | "a gate over a blog commit" is linted |
| 2 dropped commits | see below | h1 lands whole; h2 (reverted), h3 (undone by hand with an edit beside it) and h4 (white space) are refused |
| 3 helpers | see above | the list of what is not tidy |
| 4 plain files | `tidy.sh` reads modes, old and new | m1 to m4: a new link, a page turned into a link, a submodule, an executable page |
| 5 agents' files | above | the list, in several spellings |
| 6 origin/x | fetched first; both ways print `about to land on main:` and each commit | t3, pushed again from another clone |
| 7 messages | a commit of no file is refused, and GitHub's five skip words and `skip-checks: true`, in any case, in any commit of the branch | n1, n2 |
| 8 docs site | built before lint when `docs/`, `blogs/` or `README.md` change and its tools are installed; else land.sh says it was NOT built | s1 to s3 |
| 9 mutations | below | below |
| 10 sentences | CLAUDE.md, testing-clusters.md, tidy.sh's head and the README's row rewritten | |

**Point 2 is not by `patches`, but stricter.** A gate is refused unless merging the commits up to `base` into main changes nothing (`git merge-tree`). Equal patches alone would miss a revert, and looking for the reverse patch would miss one made by hand (h3). The cost: a gate stacked on another is also refused when a tidy commit has since edited the same lines, or any line of a page the lower gate added. That is a gate more, never a change less. It needs git 2.38; with an older one every such landing is refused.

**`docs-site.sh --installed`** is new: it says whether the tools are there. On the Mac, run `scripts/docs-site.sh` once, or each landing of a page only says that the site was not built.

## Mutations

23, one at a time, all noticed (run): 21 by `land-test.sh`, one each by the two self-tests below. The 21 ran on the commit before the last amend, which moved a line break in a comment of `land.sh` and one `rm` into a self-test. They cover the review's list:

- `exit 2` of `tidy.sh`, the first `untidy "$sha"`, `install.md` and `troubleshoot.md`;
- line numbers and `--binary` in `patches`;
- both lines of `lint.sh`: the test runs the real `lint.sh` with every script and `go` stubbed;
- a reader that reads no page any more, and `sweep_gates` after `--tidy`.

Three were handled differently:

- The `commit` separator is gone, not tested: I found no landing it changes.
- "A listed script that is gone" went with the list.
- `tidy.sh` that can't tell has a case in `ghrun-selftest.sh` (`land-after.sh` waits on) and one in `lane-selftest.sh` (`lane.py` stops).

## The review's repros

- **1**, on the real tree with the real lint: `gate/ui` links to a heading of post 04 that main's post renames; each passes the test alone. `land.sh ui` built the site, ran the lint and refused: `Learn link 04-one-log-per-disk.md#the-options names no heading of the post`; main did not move (run, 11 min 19 s beside another lint).
- **2, 4, 5, 6, 7**: the cases above, each refused, or landed whole for `origin/x`.
- **3**: those files are not tidy.
- **8**: a page with a space in its name and a link to a missing page each fail the real `docs-site.sh` (run); so `land.sh` refuses them where its tools are installed.

## Checks, at f5218712

- `scripts/lint.sh --full`, `MODEL_GATE_BASE` at the base: passed, 467 s, with the vulnerability check, `land-test.sh` and `scripts/dev/selftest.sh` (all but `batch-selftest.sh`).
- `land-test.sh` (36 s) and `ghrun-selftest.sh` with GNU bash 3.2.57, built from source, in the place of `/bin/bash`: passed. That covers `land.sh`, `tidy.sh` and `land-after.sh` under it, with GNU tools.
- shellcheck at warning level: nothing on `land.sh`, `tidy.sh`, `docs-site.sh` and `scripts/dev/*.sh`; `land-test.sh` keeps the two notes (SC2209) it had.

## Not checked

- macOS itself and BSD `sed`, `grep` and `mktemp`. I used no option of GNU alone that I know of (read). Run `scripts/land-test.sh` on the Mac once before the first landing.
- GitHub itself, and what it does with each skip word (read).
- `batch-selftest.sh`: git here is 2.43, it needs 2.45; the gate runs it.
- No seeds, traces, path or fault costs: no Go file, model or protocol path changed.

## Left

- Two names that differ only in case (`docs/Glossary.md` beside `docs/glossary.md`) are still tidy and would leave the Mac's checkout unclean (review, finding 8; read).
- `Fixes #N` in a tidy commit that has files still closes the issue. Only the commit's subject is printed.
- `private-check-test.sh` fails under this image's mawk, and `sqlite-test.sh` under `/usr/local/bin/python3`, as both earlier reports say. I installed gawk and put `/usr/bin` first on PATH; `cloud-setup.sh` is unchanged.

**Lines** against tidylane (4aaf3723), in the files of the commit: 179 added, 100 removed. `tidy.sh` went from 87 lines to 65; `land-test.sh` has 66 more.

The brief names no other branch to meet. No note in the mailbox (looked three times).
