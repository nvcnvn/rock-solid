# Five recorded runs our models refuse: is the code wrong, or the model?
You are alone on a cloud machine with 4 CPUs and 15 GB, as root. The project is rock-solid, a distributed file system in Go; its protocols are TLA+ specs under models/, and scripts/conform.sh replays seeded runs of the code against them. A run with a step the spec does not have is refused. That is either a mistake in the code, which can lose data, or a step the spec lacks, which means nobody ever checked it. A coordinator reads your result; nobody answers questions meanwhile.
FIRST: `git fetch origin "+refs/heads/main:refs/remotes/origin/main" "+refs/heads/cloud/*:refs/remotes/origin/cloud/*"` (with --unshallow if the clone is shallow). Our tools for a cloud machine are on origin/cloud/base-devmac-3: make a worktree of it and run its scripts/dev/cloud-setup.sh once (as root). Read CLAUDE.md and docs/design/protocol-models.md. Start long programs without nohup.
THE RUNS, refused by the nightly check at 5ef4e293c:
| Run | Line | Kind | At main 099475670 and at 7d0285cb1 |
| --- | --- | --- | --- |
| resend-123 (TestConformResend, seed 123) | 219 of 1691 | peer | still refused, both |
| resend-277 (seed 277) | 1117 of 1313 | fullread | still refused, both |
| primaries-123 | 213 of 742 | peer | not tried (find the test's name; its trace is "primaries") |
| recall-mixed-190 | 125 of 205 | free | passes, but its run is another one now |
| recall-truncate-48-3 | 349 of 400 | truncated | passes, but its run is another one now |
Replay one: `RUN='TestConformResend.*' FIRST=123 COUNT=1 JOBS=2 scripts/conform.sh`.
7d0285cb1 (origin/cloud/base-pages-2 has it as an ancestor) is main and five peering fixes, at the gate now: BASE YOUR WORK ON IT. 
FOR EACH
1. The line refused, the state of the spec there, what the code did, and which conjunct of which action says no. In plain words: which node, which message, what happened just before.
2. Code or spec? The rule: a spec is right until shown wrong, and code follows it. Say what the step would do to data in the worst case. If the step is harmless and real, the spec gets it, and TLC must pass on it with the ci configurations (the invariants, not only the trace); when a negative guards it, a row in scripts/model-rules.tsv. If it is not harmless: a scripted test, valid state in, the few events, the state out, which fails before the fix; then the smallest fix at the root.
3. The two that pass now: go to 5ef4e293c, settle them there, then say which commit on main cured them, or that the same step is still possible and only the seed moved (then it is open: script it).
4. Seeds 300 to 699 of the resend and primaries runs, and 200 to 499 of the recall ones, on your tip, in pieces beside your other work: more refusals go in the same table.
One commit per cause, spec first. The commit message is the explanation, in plain words for a reader outside the specialty: what happens, why nobody saw it, what changes. "Fixes #N" only where an issue exists.
CHECKS at the end, on the tip: scripts/lint.sh with MODEL_GATE_BASE=7d0285cb1 (govulncheck is skipped here: fine), the ci and negative configurations your spec changes reach, the scripted traces of conform.sh, the changed packages and those that import them whole (`go test -count=1 -timeout 60m`; internal/node and internal/chunkstore take 8 to 9 GB each, alone).
The shortest change that holds. Comments only for what code cannot say. Files by topic; the 1,000-line limit is about structure.
PUSH only the new branches `cloud/rejected` and `cloud/rejected-wip`, from 7d0285cb1; no force. Push the table of causes as soon as you have it (PROGRESS.md on the wip branch). At the very end CLOUD-REPORT.md as the last commit of cloud/rejected: the table with code or spec, the worst case in plain words, what you fixed, what is open, the checks. Never another branch, never main, delete none, start no workflow, open no pull request, issue or comment. Set the git author to the one of the newest commit on origin/main. No tokens, keys or addresses in what you push. Commit trailer: Co-Authored-By and Claude-Session as in the newest commits on main. Keep the session busy while runs go on: this machine is paused when you are idle.
YOUR LAST MESSAGE: how many are the code's fault, the worst one in two sentences, what is fixed, in under 12 lines. Take up to five hours.
