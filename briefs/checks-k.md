# Last checks of the full-disk branch: a checkpoint that failed, and what a metadata replica then may do
You are alone on a cloud machine with 4 CPUs and 15 GB, as root. The project is rock-solid, a distributed file system in Go. You fix nothing. A coordinator reads your result; nobody answers questions meanwhile.
THE BRANCH: origin/cloud/base-flushfail-3, tip 3e36e12a7b020e678f459935dfe989fc7e473803, twelve commits on c0d61f53e (at the gate now). It was reviewed twice; its report is `git show origin/cloud/flushfail-2:CLOUD-REPORT.md`. It was moved to a new base since, without a conflict.
FIRST: `git fetch origin "+refs/heads/main:refs/remotes/origin/main" "+refs/heads/cloud/*:refs/remotes/origin/cloud/*"` (with --unshallow if the clone is shallow). Our tools for a cloud machine are on origin/cloud/base-devmac-3: make a worktree of it and run its scripts/dev/cloud-setup.sh once (as root). Read CLAUDE.md. Start long programs without nohup. internal/node and internal/chunkstore take 8 to 9 GB each as one process, so run those alone.
CHECKS (PASSED or FAILED for each, with its time)
1. scripts/lint.sh with MODEL_GATE_BASE=c0d61f53e (govulncheck is skipped here: fine).
2. Whole (`go test -count=1 -timeout 60m`): internal/disklog, raftshard, meta, loop/looptest, lsm, chunkstore, node, ops, fsclient, cmd/rock-solid, and any other package that imports a changed one.
3. scripts/fault-cost.sh. scripts/models.sh ci checkpoint.
4. models/checkpoint's deep.cfg with the new step, 4 workers, up to 90 minutes: states, depth, time. Past that say how far it got: it may have to become a heavy one.
5. Conformance: scripts/conform.sh for the traces the changed files reach (scripts/conform-paths), scripted and seeds 0 to 9.
6. The seeded tests the branch adds or touches: 1,000 fresh seeds each, from 940000, in pieces beside the rest.
A FRESH LOOK at one part only, as it was redesigned in the last round: who begins the next checkpoint after one failed (nextCheckpoint in internal/chunkstore/checkpoint.go, failed and retryAfter in store.go, CheckpointRetry in internal/disklog/room.go, stallCured in live.go).
- Find an order in which it is never begun again though it could end, or begun again and again without the disk in between (a busy loop on a full disk). Causes other than a full disk too: an I/O error on one segment, a check that fails, a shard removed or started meanwhile, a disk full of live data for hours.
- The report leaves one open: after a failure not for room, on an idle disk with nothing held, the store waits for the next durable round. What does that cost an operator, and for how long?
- Undo each condition, one at a time: what notices?
FINDINGS: file and line, a repro as a failing test (valid state in, state out), a suggested fix, BLOCKING or MINOR, run or only read. A verdict LAND or FIX.
PUSH only one new branch `cloud/checks-k`, from the tip: your tests in commits that start with "review:", interim results in PROGRESS.md, and at the very end CLOUD-REPORT.md in the last commit: the verdict first, then the table of checks, the findings. No force, no other branch, never main, delete nothing, start no workflow, open no issue, pull request or comment. Set the git author to the one of the newest commit on origin/main. No tokens, keys or addresses in what you push. Keep the session busy while runs go on: this machine is paused when you are idle.
LAST MESSAGE: verdict, checks, blocking findings, in under 12 lines. Take up to five hours.
