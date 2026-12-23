# Checks of a branch, and a review of its newest commit
You are alone on a cloud machine with 4 CPUs and 15 GB. You change nothing that lands. A coordinator reads your result; nobody answers questions meanwhile. The project is rock-solid, a distributed file system in Go, mounted through FUSE.

THE BRANCH: origin/cloud/base-dsyncone-2, tip 4f2baff0f: three commits above 1f9e72fc7. 5157502ec (issue #453) and b08a0e270 (#457, #475) were reviewed; **4f2baff0f (#488, a possible data loss) nobody but its author has seen.**

FIRST: `git fetch origin '+refs/heads/main:refs/remotes/origin/main' '+refs/heads/cloud/*:refs/remotes/origin/cloud/*'` (with --unshallow if the clone is shallow). Read CLAUDE.md. Our tools for a cloud machine are on origin/cloud/devcloud: make a worktree of it and run its scripts/dev/cloud-setup.sh once (about a minute; it needs root). Then a detached worktree at 4f2baff0f.

PART 1, THE CHECKS, in the background:
1. `scripts/lint.sh` with MODEL_GATE_BASE=1f9e72fc7 (govulncheck is skipped here: fine).
2. All tests of internal/fsclient (it has never passed as a whole on this branch: `go test -count=1 -timeout 60m ./internal/fsclient`), then of every other package the three commits change and of all that import them (`go list`), at most two heavy packages at once.
3. `scripts/fault-cost.sh`, `scripts/pathcost.sh --check`.
A failure: run that test alone three times at the tip and three times at 1f9e72fc7, copy the lines that matter and the replay command, and go on.

PART 2, THE REVIEW of 4f2baff0f, meanwhile. Prove by running, with a failing test or the smallest repro.
Its rule: when a write call fails, Linux takes it back by a truncate of its own; the daemon now sends nothing for it and lowers only this node's idea of the size. A program's own truncate still goes to all nodes.
1. Can this node now show a size below the committed one, or below bytes it acknowledged itself and has not committed: another process of the node that writes the same file at the same time, buffered or direct, appends that were moved (`shift`), a daemon restart between the failed write and the kernel's truncate, a commit in flight, a write-back flush? Does a later fsync, close or commit then store too small a size, or leave acknowledged bytes out?
2. Does the kernel's page cache and its idea of the size stay right after the undo (this machine has FUSE and root: use the real mount tests in cmd/rock-solid, undo_linux_test.go and what scripts/fuse-review.sh kernel runs)? Next stat, read past the end, append, mmap.
3. The bytes the failed call left past the end: a later write over the gap must show zeros there, from this node and from another, also after a truncate up, a fallocate, a daemon restart, and when the gap was already settled once. The one accepted exception: another node's write lay past them before the failed call.
4. The new EIO: a truncate whose caller can't be told now fails once after any failed direct write of the file. Who meets it in practice (io_uring, ptrace_scope 3, another user's process, a container)? Can it hit a program that did nothing wrong, more than once, or for ever? Is the operator guide true about it?
5. The raise of alloc_end in the middle of a direct call no longer commits the size: what else relied on that commit?
6. Undo each product line, one at a time: which named test fails?
7. Is "Model: none" right for this commit? Read the rules `scripts/model-gate.sh for internal/fsclient/undo.go` and `... for internal/fsclient/ns.go` list.

Keep each run's output in a file; keep the session busy while runs go on: this machine is paused when you are idle.

PUSH only one new branch `cloud/review-dsyncone`, from 4f2baff0f: your tests (messages start with "review:", they never land) and as the last commit CLOUD-REPORT.md: part 1 with result and time per check; part 2 with LAND or FIX for 4f2baff0f, answers, findings (file:line, how to replay, a suggested fix, BLOCKING or MINOR, run or only read), and what you could not check. Push once after part 1's fsclient run and once at the end, never force. Never push to another branch, never to main, never delete one; start no workflow; open no pull request, issue or comment. Set the git author to the one of the newest commit on origin/main. No tokens, keys or addresses in anything you push.

YOUR LAST MESSAGE: passed or failed, the verdict and the findings in under 15 lines, and how long you waited for what. Take up to three hours.
