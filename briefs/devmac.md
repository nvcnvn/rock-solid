# devcloud-look: review of the workflow that runs on the Mac and on cloud machines
You are the reviewer of the daily tools of the rock-solid project (scripts/dev, a distributed file system's repo), alone on a cloud machine with 4 CPUs and 15 GB. You fix nothing; you prove what you find with the smallest repro. Nobody answers questions meanwhile.
THE BRANCH: origin/cloud/base-devmac-3, tip 36e53683c; its part starts above d9dd7646d (ten commits below that were reviewed already). Two halves: commits that make the tools work on a machine like yours, and commits (lanecloud.py, lane.py) that let the coordinator's Mac fetch a cloud session's branch as a lane, publish a base for one, and restack.
READ: CLAUDE.md, scripts/dev/README.md, then the diff.
ANSWER, by running:
1. Set up this machine from nothing with the branch's own cloud-setup.sh, as a new session would by the README alone. What was missing, unclear or slow?
2. Can any path from a cloud machine reach main or a gate/* branch, delete or force-push a branch outside try/*, or stop a run it did not start? Try each tool that writes to GitHub, against stubs or with a dry flag, never for real.
3. Can the Mac's side lose or mix commits? Fetch twice, after the session added commits, after the lane was rebased on the Mac, both sides with commits, a session's second branch forked from the middle of its first, a CLOUD-REPORT.md commit in the middle. In scratch repos, with a check of every commit by patch id. Can a report or an unreviewed commit land with the lane?
4. Secrets: does publish refuse a branch with a private value (scripts/private-check.sh)? What reaches a cloud machine from the Mac?
5. The selftests: undo five lines of your choice, one at a time; which test fails?
6. Do the tools still behave as before for a lane without a cloud session?
CHECKS: scripts/lint.sh and every selftest of scripts/dev and scripts/, each to its end.
PUSH only cloud/review-devmac from 36e53683c: repros and CLOUD-REPORT.md (LAND or FIX; findings with file:line, repro, fix, BLOCKING or MINOR, run or read; what you could not check). No force, no other branch, no workflow, no issue, no comment, no secrets or addresses.
LAST MESSAGE: verdict and findings in under 15 lines.
FIRST: `git fetch origin '+refs/heads/main:refs/remotes/origin/main' '+refs/heads/cloud/*:refs/remotes/origin/cloud/*'` (with --unshallow if the clone is shallow), then a detached worktree at the tip.
KNOWN: four conflicts were settled by hand when the branch moved onto d9dd7646d, in lane.py's beneath() and its comment; look there with extra care: does it still hold with both halves' rules, for a stack that was rebased, amended or rebuilt?
Keep the session busy while runs go on: the machine is paused when you are idle. Push once at the end, CLOUD-REPORT.md as the last commit. Set the git author to the one of the newest commit on origin/main.
