# Review and checks of one branch: peering's answers in pages (issue #466)
You are alone on a cloud machine with 4 CPUs and 15 GB. You fix nothing; you prove what you find with a failing test or the smallest repro. A coordinator reads your result; nobody answers questions meanwhile. The project is rock-solid, a distributed file system in Go.

THE BRANCH: origin/cloud/base-pages, tip 171c4c468: three commits above 8d91c2418 (a simulated link closes at 32 MiB queued, as the TCP driver does; the model models/peerpages; the change). What lies below is checked elsewhere.
WHY: after a restart every PG peers at once; the answers together passed a link's queue limit, the link closed, and every PG stayed stopped for good (#466). Now a member's answer comes in pages, and a missing list goes in parts. **It changes how peering collects its facts, so a mistake here can lose acknowledged data or bring dropped writes back.**

FIRST: `git fetch origin '+refs/heads/main:refs/remotes/origin/main' '+refs/heads/cloud/*:refs/remotes/origin/cloud/*'` (with --unshallow if the clone is shallow). Read CLAUDE.md, "Answers in pages, lists in parts" and the peering part of docs/design/epochs.md, and what `scripts/model-gate.sh for internal/chunkstore/replica_pages.go` lists. Our tools for a cloud machine are on origin/cloud/devcloud: make a worktree of it and run its scripts/dev/cloud-setup.sh once (it needs root). Then a detached worktree at 171c4c468.

PART 1, THE CHECKS, in the background:
1. `go test -count=1 -timeout 60m ./internal/chunkstore` and `./internal/node`: they have NOT run on this base. Sixteen planted bugs are caught at seeds that were moved; a plant that is no longer caught at its seed is a finding: say which, and in how many of 300 seeds it is caught at the tip and at 8d91c2418.
2. All tests of internal/sim and of every other package that imports a changed one (`go list`), at most two heavy packages at once.
3. `scripts/lint.sh` with MODEL_GATE_BASE=8d91c2418 (govulncheck is skipped here: fine), `scripts/fault-cost.sh`, `scripts/pathcost.sh --check epoch`, `scripts/models.sh ci peerpages`, and `scripts/conform.sh` for the epoch traces (its header says how; the scripted ones and seeds 0 to 5).

PART 2, THE REVIEW, meanwhile, by running:
1. Can pages of two different moments be put together as one answer: a write, a recovery, a drop of gated versions, a list, a flush, a checkpoint, a cleaned segment, a PG split, a disk its PG left, a second peering, a restart, in between two pages? The commit names what raises the answer's number: look for a change of the store that a page shows and that does not raise it. Write a test that makes changes at random between pages and compares the pages put together with one whole answer of either moment.
2. Can a list be logged in part, or with parts of two decisions, with a crash at each step? What does the member say of itself after such a crash?
3. Order and limits: 4 PGs past their first pages, the window for each disk, a second without an answer. Can PGs wait for each other for ever, with 2 to 5 members, some silent, slow, restarted again and again, or removed? Can one slow disk stop PGs it is not part of?
4. Memory: what does a primary hold with 1 million chunks, an empty replacement disk, and 100 PGs? Measure it.
5. Mixed versions during a rolling upgrade: an old member with a new primary and the other way round. Which messages changed (wire.go, wire_peering.go, the golden file)? Does peering still end, and is a refusal seen by the operator? docs/operator/how-to/upgrade.md promises a rolling upgrade.
6. Undo the product changes one line at a time (at least fifteen): which named test fails? A rule no test holds is a finding.
7. Does models/peerpages say what the code does, and does each negative break its property for the reason it names?
8. A loop's pass: what is the most work one pass does for peering at the tip (reading a page, taking a page, deciding, logging a list)? A second change (#490) will bound it; say what you would cut first.
9. The docs and the operator guide: true and plain? Files by topic?

Keep each run's output in a file; keep the session busy while runs go on: this machine is paused when you are idle.
PUSH only one new branch `cloud/review-pages`, from 171c4c468: your tests (messages start with "review:", they never land) and as the last commit CLOUD-REPORT.md: part 1 with result and time per check; part 2 with LAND or FIX, answers, findings (file:line, how to replay, a suggested fix, BLOCKING or MINOR, run or only read), and what you could not check. Push once when internal/chunkstore has ended and once at the end, never force. Never push to another branch, never to main, never delete one; start no workflow; open no pull request, issue or comment. Set the git author to the one of the newest commit on origin/main. No tokens, keys or addresses in anything you push.
YOUR LAST MESSAGE: passed or failed, the verdict and the findings in under 15 lines, and how long you waited for what. Take up to four hours.
