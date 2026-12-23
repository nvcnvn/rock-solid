# Checks and a review of a model: a disk a placement group left, with faults during the move and past a lost record
You are alone on a cloud machine with 4 CPUs and 15 GB, as root. The project is rock-solid, a distributed file system in Go. You fix nothing. A coordinator reads your result; nobody answers questions meanwhile.
THE BRANCH: origin/cloud/base-modelgaps2, tip 0060fc415, one commit on 7d0285cb1 (which is at the gate now). It adds steps and configurations to models/epoch and scripted Go tests (internal/chunkstore/former_lost_test.go). It found issue #498, which it names in an excuse of the invariant PrimarySource; another session fixes that.
FIRST: `git fetch origin "+refs/heads/main:refs/remotes/origin/main" "+refs/heads/cloud/*:refs/remotes/origin/cloud/*"` (with --unshallow if the clone is shallow). Our tools for a cloud machine are on origin/cloud/base-devmac-3: make a worktree of it and run its scripts/dev/cloud-setup.sh once (as root). Read CLAUDE.md. Start long programs without nohup. internal/node and internal/chunkstore take 8 to 9 GB each as one process, so run those alone. One TLC run takes about 4 GB.
CHECKS (say PASSED or FAILED for each, with time and states)
1. scripts/lint.sh with MODEL_GATE_BASE=7d0285cb1 (govulncheck is skipped here: fine).
2. scripts/models.sh ci with, of models/epoch: ci-former-lost, ci-former-left, ci-former-stale, ci-former-source, neg-former-forgotten, neg-former-gated, neg-former-no-source, neg-former-stranded, neg-former-lost-no-ask, neg-former-lost-no-source, every ci-unfound-* and neg-unfound-*, ci-giveup-left.
3. Whole (`go test -count=1 -timeout 60m`): internal/chunkstore and every package that imports it, tests included.
4. scripts/conform.sh for epoch: the scripted traces, seeds 0 to 9.
REVIEW
- The excuse in PrimarySource: does it let through more than the two orders its comment names? Try to make it narrower; count the states it excuses. An excuse too wide hides the next bug.
- What SpecFormerLost fixes of the order so that the run ends: which real orders does that leave out, and does a deep configuration have them?
- Does each negative break for the reason it names? Take out each new conjunct and see what notices.
- Do the Go tests play what the model has, valid state in and state out; does each fail when its rule is undone?
- Words: true, plain, no more than needed.
FINDINGS: file and line, a repro, a suggested fix, BLOCKING or MINOR, run or only read. A verdict LAND or FIX.
PUSH only one new branch `cloud/checks-j`, from the tip: your changes in commits that start with "review:", interim results in PROGRESS.md, and at the very end CLOUD-REPORT.md in the last commit: the verdict first, then the table of checks, the findings. No force, no other branch, never main, delete nothing, start no workflow, open no issue, pull request or comment. Set the git author to the one of the newest commit on origin/main. No tokens, keys or addresses in what you push. Keep the session busy while runs go on: this machine is paused when you are idle.
LAST MESSAGE: verdict, checks, blocking findings, in under 12 lines. Take up to five hours.
