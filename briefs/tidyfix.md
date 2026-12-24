# The lane for tidy commits: close the holes its review found
Read briefs/common.md on origin/cloud/briefs first (`git show origin/cloud/briefs:briefs/common.md`): it holds the rules for every session. Your NAME is tidyfix. Start your branch cloud/tidyfix at 4aaf3723d (cloud/tidylane without its report), rebased onto origin/cloud/base-batch1224, and fold every fix into its one commit. Read both reports: `git show origin/cloud/review-tidylane:CLOUD-REPORT.md` (findings 1 to 8 and the mutations) and `git show origin/cloud/tidylane:CLOUD-REPORT.md`.
Decided, take these: 
1. Over blogs/ alone: drop the exception; every landing over tidy commits is linted, one rule.
2. A gated commit is dropped only when main holds one with equal `patches` output that no later commit of main takes back; else refuse. If the simplest safe form is to refuse whenever a commit up to `base` is not main's by `patches`, take that.
3. The helper scripts listed as tidy shrink to those that nothing runs unattended and that no runner starts through: health.py, rs-test.sh and rs-test.yaml leave the list, with their excepted lines. If the exceptions for the others outweigh their use, let only text be tidy in scripts/dev/ and say so: fewer rules are worth more than a faster landing of deeprun.sh.
4. Only plain files: a mode other than 100644 (100755 for a listed script) is not tidy; so links, submodules and mode changes are not.
5. A path with a component that starts with a dot, and agents' instruction files in any case (CLAUDE.md, AGENTS.md, GEMINI.md, SKILL.md), are not tidy; names are compared without case.
6. `--tidy origin/x` fetches x first; land.sh prints each commit it is about to land.
7. A commit with no file, and `[skip ci]` in its forms, are refused.
8. `docs-site.sh` runs in lint_tip when a published page changed, if the tools for it are there; else it says it did not.
9. The mutations the review lists as unnoticed that matter: a test for each. The `exit 2` of tidy.sh first.
10. The sentences of CLAUDE.md, testing-clusters.md and tidy.sh's head that the review calls false: true ones, short.
It must run on macOS with bash 3.2 and BSD tools: no `mapfile`, no `${x,,}`, no GNU-only option of sed, grep or stat; a case in `$(...)` needs `(pattern)`.
CHECKS: scripts/lint.sh --full; land-test.sh; selftest.sh of scripts/dev; shellcheck; the review's repros of findings 1 to 7, each now refused or whole.
REPORT: READY first; per finding what was done and its test; the final list of what is tidy; lines added and removed against tidylane; what you did not check.
