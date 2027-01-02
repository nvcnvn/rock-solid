# The daily tools

They run the project's checks on the machines we have, watch those machines, and land branches, on the coordinator's Mac and, as far as
the second table says, on the machine of a cloud session. Each script's head comment says what it does and how to run it; run them from
your own worktree, whose committed HEAD they check.

| Script | What for |
| --- | --- |
| `lane.py` (`lanecloud.py`, `modelpass.py`) | the table of the work under way: each lane's stage, last sign of life, gate and next step; decides which reviewed lanes gate alone or together, and sends them; takes in what cloud sessions push; looks for what is stuck |
| `pregate.sh` (`pregate-run.sh`) | the part of the gate's checks a change is most likely to fail, once before review and after each fix round; its last line names what it left to the gate, `--full` runs that too, but for [what only the gate runs](#what-only-the-gate-runs), `--models` runs only the model configurations named, on hosted, `--dry` prints the plan and both sizes, `--left` the checks of `--full` without a pass that still holds, `--passes` the passes, for a cloud session's report |
| `round.sh` | the random seeds of a change, which the gate does not run: every seeded test it reaches over a fresh range, those of the packages it touches for 10 minutes each, past every failure, each failing seed judged at main's tip; what it found runs first next time; stopped early, it cancels its runs at GitHub, as `tryrun.sh` and `boxrun.sh` do theirs; `--dry` prints the plan |
| `boxrun.sh` | one heavy command on the first Linux machine with room: the Mac's VMs, the laptop, the server, GitHub's hosted runners; while none has room it asks each again every 10 s |
| `tryrun.sh`, `deeprun.sh` (`ghrun.sh`) | a wide seed or test run, or a deep TLC configuration, on GitHub's runners |
| `cloudwait.sh`, `cloudbrief.sh` | from and to cloud sessions: waits for the next report and takes it into the table; puts a brief, or a note for a session at work, on `cloud/briefs` |
| `testsum.sh` (`testfail.py`) | what a log's run, or a run's at GitHub by its id, really ran, so a green run that ran nothing shows; what failed, why and how to replay it |
| `after.sh` | waits for logs and runs at GitHub, says nothing until all have ended, then what each did: one call in the background instead of looks |
| `mutants.py` | which of the changes planted in the code the tests catch: a list of old and new texts and a test command, several at once, the worktree untouched |
| `fn.sh` | a Go function, method, type or constant by its name, whole, or the places that use it |
| `land-after.sh` | lands a gated branch once the branch under it has landed; cancels its runs once that one failed or was cancelled for good |
| `../land.sh --tidy` (`../tidy.sh`) | lands a branch of pages of text alone without a gate, once `../lint.sh --full` passed on it; `tidy.sh` says which files those are |
| `cancel.sh` | cancels a GitHub run by hand, logged |
| `ci-supply.py`, `health.py`, `report.py` | runners free and jobs waiting now; the test pipeline over the last hours; open items, issues and tests |
| `flow.py` | how well work flows to main: time from start to main, landings, the bugs that landed changes cause, bugs found and how long their fix takes, and what explains them, the model's tokens in each stage among it; every evening at 20:00 into `runs/flow-daily.log`. `flow.py sql` asks its tables (DuckDB, `brew install duckdb`) anything else, `flow.py note` keeps what no log shows: conflicts, false alarms, work done again |
| `next.py` | what to start next: room at GitHub and until when, what is owed (reports to read, reviews, reviewed lanes in no stack, rounds, pregates, gates) with its cost, its command and why it has to wait, what was put off; the watchdog says it when runners stand idle. `next.py later WHEN TEXT` puts something off, `next.py done N` closes it |
| `gatecause.py` | why a gate's run failed, in a line: the first job with a failed step (fail-fast makes it read `cancelled`), its FAIL line and the replay, or who cancelled the run; in the watchdog's finding and the lander's log, and by hand with a run's id |
| `opscheck.py`, `waits.py`, `workflow-check.md` | the tools checked by themselves: cases of the watchdog; the numbers of a check; the brief of the session that makes one every 3 days |
| `steps.py` | what the sessions spent their calls on, by kind, and the steps done by hand that one of these tools would do |
| `machines` (`machines.py`) | the list of machines, which every tool reads |
| `rs-ci.sh`, `rs-test.sh` (`*.yaml`) | the Mac's two Lima VMs; `../mac-runners.sh` offers the first one's GitHub runners to gates |
| `loops.sh`, `preempt-loop.sh` (`preempt.py`, `poll.py`), `night-dispatch.sh` | the Mac's LaunchAgents: keep the long-running ones alive, ask GitHub how the runs stand for every other script (`poll.py`), cancel lesser runs while a gate waits (never a daily suite's scheduled run), run the watchdog |
| `env.sh` | where state, hosts and the key are, for the others |
| `install.py` | once per Mac: the old paths of these scripts run the main checkout's, and the LaunchAgents |
| `cloud-setup.sh`, `cloud-push.sh`, `cloud-res.py` | a cloud machine's: what a new one needs, the push of its branch at a milestone, its resource ledger |
| `selftest.sh` (`*-selftest.sh`) | the tools' own tests, stubbed; lint runs it when one of them changes |

The resource ledger they book in, `~/.claude/bin/res`, serves every project on the Mac and is not kept here; on a cloud machine that name is
a link to `cloud-res.py`.

## What only the gate runs

`pregate.sh --full` plans its seeds with the gate's own script and the same regression ranges from the sweep's ledger, and runs past a failure, so
one run shows them all. After it passed, a gate can still fail on:

- the `posix` workflow's suites and kills, `maelstrom`, `getting-started`, and a change of a workflow;
- the model configurations past `MODELS_CAP`, when a changed model has more than 240 cpu-minutes of them;
- a regression range main passed after the run, and what the change meets when it is rebased.

A pass of the kernel tests holds over a change of test files alone, unless they are of a package whose tests that suite builds.

The run names those of its change, except the last item. The gate runs no random seeds: those are `round.sh`'s, before it. A seed that fails here and at main's tip too does not fail the gate. When the sweep's ledger can't be fetched, the run
says so, takes range 0, and is no full pass.

**The kernel tests.** A change that triggers `posix` runs that workflow's first step, `scripts/fuse-review.sh kernel`, with `--full`: real FUSE mounts in the VM `rs-test`, for about 10 minutes,
with nothing else started there meanwhile, and not beside such tests that somebody runs there by hand (on a cloud machine, on that machine). When the VM is stopped (`rs-test.sh up` starts it), or has had no room for
10 minutes, they go to a GitHub hosted runner, behind any gate, and the pass counts the same. When the log does not show every test program to its end, the table and the ledger say `NOT RUN` and why, and the run is no
full pass; the same command again then runs these tests alone, with lint.

## On a cloud machine

`env.sh` takes a machine for a cloud session's when Claude Code set `CLAUDE_CODE_REMOTE=true`, as it does there and nowhere else. The scripts
are the same; what differs is what they can reach. There is no private file `dev-hosts` (the private check then looks for keys, tokens, gmail addresses and the owner's home paths alone), no other machine of ours and no loop that watches GitHub, and GitHub answers neither
GraphQL (`gh pr`, `gh issue`) nor how our runners and `MAC_RUNNERS` stand. So a run books this machine's whole cpu, less 2 GB of its memory, and
goes to a hosted runner once there was no room for 30 s.

| Script | On the Mac | On a cloud machine |
| --- | --- | --- |
| `pregate.sh` | lint on the Mac, where `selftest.sh`'s pass holds while nothing under `scripts/` or else it reads changed; the rest where there is room | the same checks here and on hosted, lint whole |
| `boxrun.sh` | the first machine with room, hosted, the Mac last | `local` (Linux, so its pass counts in full), then `hosted`; other names are refused |
| `tryrun.sh` | hosted, `rs-mac` or `sys2`; branch `try/<worktree>` | hosted alone; branch `try/<this branch>`, as every session's worktree has one name, or `try/cloud-<commit>-<this machine>` with no branch checked out |
| `round.sh` | its groups side by side, or `--on mac` | one group after another, as each takes the 3 jobs; `--on mac` is this machine |
| `deeprun.sh` | dispatches at once | waits for its place among this machine's hosted jobs |
| `testsum.sh`, `report.py` | whole | whole, but `report.py` has no numbers of `health.py` |
| `cancel.sh` | any run | the runs this machine started (`runs/own-runs.tsv`) |
| `ci-supply.py` | runners, queue, ledgers, advice | the hosted queue, this machine's hosted jobs and ledger; `--advice` refuses |
| `lane.py` | whole | the table, `free` and `plan`, which know only this machine's state; what changes a lane or sends one refuses |
| `selftest.sh` | whole | leaves out `batch-selftest.sh` where git is older than 2.45, and says so |
| `cloud-setup.sh`, `cloud-push.sh` | setup refuses; the push takes a `cloud/` branch anywhere, but `cloud/base-*` and `cloud/briefs` | whole |
| `../lint.sh` | whole | says `skipping the vulnerability check` in the middle of its log and passes where the environment's network does not allow `vuln.go.dev`; the gate runs it |
| `../land.sh`, `land-after.sh`, `cloudwait.sh`, `cloudbrief.sh`, `loops.sh`, `preempt-loop.sh`, `preempt.py`, `night-dispatch.sh`, `install.py`, `health.py`, `flow.py`, `next.py`, `waits.py`, `opscheck.py`, `rs-ci.sh`, `rs-test.sh`, `../mac-runners.sh` | the coordinator's | refuse, and do nothing |

**Hosted runners.** One cloud machine has at most 3 hosted jobs queued or running, however many of its scripts ask, and starts none while a gate has a
job queued for hosted. It goes by what GitHub's API shows, as the Mac's line of waiting runs (`runs/try-line/`) is a file there. It never cancels the seed
sweep: `preempt.py` on the Mac makes room for a try job that stays queued. When `preempt.py` cancels one of its runs for a gate, the hold that says so is on the Mac too, so `boxrun.sh`
places the run again, twice at most, and `tryrun.sh` says to run the command again.

**Asking GitHub.** The first script that wants to know how a run stands, when the last pass is a minute old, makes the pass of `poll.py` under a lock; the others wait for it and read the
same file. A pass GitHub refused counts as one.

**A machine that stops.** The machine is paused while its session is idle, and its waits with it, though not the runs at GitHub; it can also be lost with all that is on it. So keep a session busy while something of it runs here, push with
`cloud-push.sh` at each milestone, and find what a run printed, passed or not, in `runs/logs/` of the state folder, for a week.

**Branches it leaves.** GitHub refuses a cloud session the deletion of a branch, so a `try/` branch stays after its run, and the script says so.
Their names are used again, `try/<branch>`, `-deep` and `-box-1` to `-box-3`, and a round, which runs in a checkout of its own, leaves `try/cloud-<commit>-<this machine>-r1` and, for its replays, `-box-1` to `-box-3`, so a lane leaves few, which the coordinator deletes with the lane's `cloud/` branch.

**A new machine.** `cloud-setup.sh` is the setup script of the environment (its head has the line), or the first command of a session.

## The lanes

A lane is a branch and whoever works on it. Its stage, next step and note are typed; its tip, worktree, gate and last sign of life are
read from git, GitHub and the agents' transcripts. The paths it plans to touch are `lanes/<branch>.txt` in the state folder, and the table
names the lanes that share one. A lane reads as landed when `origin/main` holds its commits, also after a later commit reverted them.

```
scripts/dev/lane.py                                            # the table
scripts/dev/lane.py set bug12 stage=review next="second check" # adds or changes a line; gate=bug12 for a gate pushed by hand
scripts/dev/lane.py free                                       # open checklist items no lane works on
scripts/dev/lane.py ready bug12 4f2a91c                        # its review is done at that commit
scripts/dev/lane.py ready bug12 4f2a91c --unchecked "why"      # though the gate would be the first to check its models or run its tests
scripts/dev/lane.py plan                                       # which ready lanes gate alone, which batch, where they queue; --go sends them
scripts/dev/lane.py ship bug12 --reviewed 4f2a91c              # one lane to the gate by hand
scripts/dev/lane.py batch b1221a bug12:4f2a91c ui30:9c01d2e   # several reviewed lanes through one gate by hand; --dry shows the plan
scripts/dev/lane.py batch-drop b1221a ui30                     # after the batch failed in ui30's package: b1221a-2 without it
scripts/dev/lane.py fetch cloud/disks                          # what a cloud session pushed there, as lane disks; again for its new commits
scripts/dev/lane.py reports                                    # takes in the reports that cloud sessions pushed since, as cloudwait.sh does
scripts/dev/lane.py publish bug12                              # bug12 as cloud/base-bug12, for a cloud session to start on
scripts/dev/lane.py restack ui30                               # ui30 onto what it stands on, after that was rebased or changed
scripts/dev/lane.py lander bug12                               # its lander again, after one that died
scripts/dev/lane.py watch --dry                                # what is stuck now, writing nothing
scripts/dev/lane.py listen                                     # waits for the watchdog's next finding; run it in the background
```

`plan` is the way to the gate. `ready` marks the commit a review passed, under the check `ship` makes (the tip, or a rebase of it that
changed nothing), and the check of its models below; a later change of stage clears it. `plan` takes the ready lanes, oldest first, and says for each where it goes and why:
a lane that changes `models/` gates alone; the others go in batches of up to 4 with no package shared, a lane stacked on another after
it, and a lane left on its own goes as a batch of one, which a later lane can join. `plan --go` sends them through `ship` and `batch`,
each gate on the one before, with all their checks.

While gates wait for runners, nothing that has started is reshuffled. A new lane joins the last gate in the queue only while that gate
is a batch that has started nothing, has room and shares no package with it: `--go` builds the batch anew with it and, once the new
gate is pushed, cancels the old gate's queued runs and stops its lander; a rebuild that stops before its push leaves the old gate as
it was. Otherwise the lane gets a batch of its own, or a lone gate, at the tail. A gate has started once a posix, maelstrom or
getting-started run of it is under way (they start at the push), or its gate run has a job beyond `changes`, `wait`, `first`, `plan` and the
verdict (which only plan and book) and lint; in its first 2 minutes, before GitHub shows its runs, it counts as started. When several gates
wait, the first is never changed: that would rebuild every gate stacked on it, and it is the next to get runners. There is no jumping
the queue: a fix for lost data waits its turn like any other lane.

`ship` takes the branch only at the commit that was reviewed, named by its id, or at a rebase of it that changed nothing, and not with
commits of another lane that has not shipped. It rebases onto the gate in flight, or main, runs the private check and lint, pushes
`gate/bug12` (`gate/bug12-2` on a second try: it never force-pushes or deletes a branch; `land.sh` deletes a gate branch once main holds it) and starts `land-after.sh`, whose log is
`runs/land-bug12.log`. A push of commits GitHub has seen before starts no workflow with a path filter, so `ship` then asks `land.sh --start` for the
required runs that are missing, or were cancelled with no job of them failed. Where it stops, it says what to do; after one that was cut short, run the same again.

A lane that changes `models/` is taken by `ready` and `ship` only once each ci and negative configuration its own commits affect (it checks a module
or is a file they change) has a pass at that content which the gate's plan would skip on, so no gate is the first to run it. Such a pass is one cached at GitHub,
which only a run on GitHub's runners leaves: one on the Mac or the server, as `pregate.sh` may place it, does not count, but one that a cloud
session's report names does, though the gate runs that configuration again. The refusal lists the
configurations and the `pregate.sh --models` command that runs just those on the hosted runners. `ship` looks again after its rebase, as a base that changes the same
spec makes a new one. `--unchecked REASON` goes past it, for `plan --go` too when `ready` got it, and the lane's note keeps the reason.

A lane that changes Go code, or that holds another lane's commits, is taken by `ready`, `ship` and `batch` only once `pregate.sh --full` passed, as
this Mac's state folder records, at the reviewed commit or the lane's tip, or when `pregate.sh --left` there says that nothing is left to run: each check
passed at that commit, or at an earlier one or one before a rebase with the same inputs. A refusal names the checks still open, and `pregate.sh --full` runs just those. A rebase
that `ship` makes itself asks for no new one, and neither does a batch, whose lanes were each asked. The same `--unchecked REASON` goes past it; the log of the
ship says so, and `waits.py` counts them.

A pass on a cloud machine counts once its report was taken in: a line `PASS check commit`, with the range and scale of a round, as
`pregate.sh --passes` prints them there, is written to the ledger of the report's lane when it names a commit of that session's branch.

A lane that changes Go code also needs a `round.sh` that counts for it, and so does one that changes testdata, an embedded file or `scripts/seeds.sh`
when the gate's plan has a seeded test for it. It counts at those commits, and at a later one of the branch while nothing a seeded test may
read differs, but no longer once main's new Go code touches a package the lane touches
([why](../../docs/design/automation.md#random-seeds-before-the-gate)). After `ship` stopped for that, the branch is rebased already: run the round there and ship again.
The round of a stack's top does not count for a lane under it, which gates as a commit of its own.

After a red gate, a fix that changes `_test.go` files alone keeps what those files cannot reach: jobs of that gate, checks of `pregate.sh`, and the round. `../gate-keep.sh` says what they reach
([the rule](../../docs/design/automation.md#after-a-fix-of-test-files-alone)). Run `pregate.sh --full` and `round.sh` as ever: the first runs the checks still open, the second only the seeded
tests of the changed files' packages, and writes a `round-part` line that names the whole round it adds to; `lane.py` says when it wants one. A failure of the change's own in such a part
asks for a whole round again, and a cloud session's report cannot carry a part. Any other changed file, testdata too, takes everything.

No lane goes with a merge in it, `--unchecked` or not: what was edited in the merge itself is in no commit's files, so nothing would ask for its checks.

`batch` puts lanes that each passed review, their package tests and lint through one gate: a gate run costs about an hour of runners
whatever it carries, and a failure names its package, so lanes in different packages share one with little risk. It takes each lane
under the checks `ship` makes, refuses a protocol lane (one that changes `models/`, whose model jobs gate alone; a lane in
protocol code with a `Model: none` line starts no model job and batches) and two lanes that touch one package (`--force` takes
them), cherry-picks each lane's own commits onto the base `ship` would pick, on a branch and worktree named after the batch, and ships that (`ship` picks the base again under its lock, and rebases
onto a gate pushed meanwhile). Its members turn `gate` with it and `landed` when the watchdog sees it land. After a failed batch,
`batch-drop` reads the jobs with a failed step (gate.yml's fail-fast cancels the job that failed, so its conclusion says nothing), takes
the packages their `FAIL` lines name, less a seed that fails at main's tip too, and says which lanes touch them. It sends the lane named
back to `fixing`, and the lanes stacked on it back to `review`, and ships the rest as `<batch>-2`, after checking that batch before it
changes the table; one that stops later is run again. A failure no lane touches drops none: replay it on main, and if it fails there
too or was a runner's fault, `gh run rerun --failed`. Two lanes that touch it: run the failing test on each alone (`boxrun.sh`) and
drop the one that fails.

`night-dispatch.sh` runs `lane.py watch` every 10 minutes. It reports and never stops, cancels or restarts anything: a command under one of
these scripts that should take seconds and still runs after 10 minutes, or such an ssh that `boxrun.sh` did not start; a request that waits over 10 minutes though it fits, on the Mac or
the server; a runner that waiting runs name and that is gone; a cloud session's report that nobody took in, at once; a lane with no sign of life for an hour, or a cloud session's with no push for 4 and no report, counted from when its stage was set and this machine started
(the sessions that work on it, their worktrees and transcripts are signs too; lanes stacked on one another are told once, and one at the gate not at all); a gate that failed (with its cause, by `gatecause.py`), lost its lander, whose lander stopped at a worktree with uncommitted changes, or has not landed hours after it was sent; a gate's run that GitHub
left queued with no job for 30 minutes, with the command that starts another, whose pass `land.sh` then counts; a run whose earlier attempt failed a job while the retry waits or runs, with the job's name, as GitHub's list shows the last attempt alone; under
1,000 GitHub requests left, or no answer from GitHub in 3 minutes; a launchd job that is not loaded or makes no pass; advice of
`ci-supply.py` that stands for 30 minutes; a machine that has not answered for a day, refuses our logins on two passes, or answers and got no boxrun for a day while runs
that fit it waited; a machine or a GitHub runner the list of machines does not have; a workflow check that is due; a workflow's run on main, on a schedule or for a release's tag that
failed, until one passes (a rerun gets its chance first; `opscheck.py` lists the workflows left out, with who tells of theirs); under half of GitHub's hosted jobs in use and none queued for 10 minutes while
something owed fits, again after an hour or once something else does; the date of something put off (both by `next.py`). A new finding is a line of `findings.tsv` in the state folder (time, case, lane or program, what
to look at), repeated after a day, with one more line when it clears. The table shows the
open ones, what the watchdog had no way to read, and when it last ran, as does `loops.sh status`.

A session hears of a finding by `lane.py listen`, run in the background: it ends with the next new one, or at once with those that came
while nobody listened, and is then run again. While no listener is alive, every command of `lane.py` but the watchdog's ends by saying so
(not in a lane's own session, where `WT_GUARD_OWNER` is set), and a finding that stood 30 minutes is shown once as a notification of the Mac.

**The workflow check.** Every 3 days, or a day after the last one when the machines, the runners or a workflow changed, the watchdog says that a
check is due. The coordinator starts a session with the brief `workflow-check.md`, which reads the numbers (`waits.py`), holds every tool
against the real setup, and reports at most 5 findings without fixing one. `workflow-check.tsv` in the state folder has a line a check.

## Lanes in the cloud

Only branches on origin pass between a cloud session and the Mac. The coordinator starts one with a brief as its prompt, since no script
can (`cloudbrief.sh NAME FILE` puts a long one on `cloud/briefs`, where the prompt sends it), and puts it in the table: `lane.py set disks stage=building cloud=cloud/disks`. LIFE then says when that
branch last moved (`push 40m`), as fetched every 10 minutes by the watchdog, until the session's report was fetched; the same `set` again
says that a new session works on the lane.

`fetch` makes the lane and its worktree at the session's commits. The session's last commit is `CLOUD-REPORT.md` alone: it never enters the
lane, its text goes to `cloud-disks.md` in the state folder, and its presence turns the stage to `review`. From there it is a lane like any other, for
`ready`, `plan`, `ship` and `batch`, which refuse one that took the report in by hand. A report with commits after it is saved too, but the stage stays. Another fetch adds the commits that are new, also on a lane that was rebased since. When the Mac added
commits too, it takes none and lists both sides: pick the cloud's by hand and fetch again, or let the next session start from
`publish`. It refuses a branch that was rewritten, or holds a merge.

A session that ends says so in its report alone, so the coordinator keeps `cloudwait.sh` running in the background: it ends with the next report on any
`cloud/` branch, whose text is then `cloud-<name>.md` in the state folder and whose lanes are in `review`, and is run again. The commits stay on origin until `fetch`, or
a pick by hand, takes them. A report that starts with `RUNNING` is a sign of life and no more. `runs/cloud-reports` there names the reports taken in, a branch and its
report's blob a line; one whose commits, rebased or not, are all on main or in another lane's branch counts as taken in by hand, but a review, which has no commit of its
own, never does.

Work stacks both ways. `publish` pushes a Mac lane, after the private check, as a branch that never moves: a lane that changed gets
`cloud/base-bug12-2`. A session starts there, on `gate/<name>` or on main, not on another session's branch, which moves and holds a report. Where
a session stacked two branches of its own, fetch the lower one first.
`fetch` records what its lane stands on; for a Mac lane built on another lane, `restack ui30 disks` does. After the lower lane was
changed, the table says `STACK: ui30 stands on disks as it was at ...`, and `ship` and `batch` refuse the old commits, also in a lane rebased by hand. `restack
ui30` then moves its own commits over, one lane at a time from the bottom up; a review holds when the move left them unchanged, which it checks. After a gate under
it failed: `restack ui30 main`, or the gate made anew. A session at work keeps the base it started from: restack after its fetch.

**The brief.** Nobody answers a session and it sees none of our notes, so the brief holds all of it:

```
You are a lane session of the rock-solid project (a distributed file system in Go), alone on a cloud machine with 4 CPUs, 15 GB and root.
FUSE mounts, loop devices and network namespaces work; KVM and tc netem do not. A coordinator reads your result later; nobody answers
questions meanwhile, so decide and write down why.
THE ITEM: <the checklist item or issue, by file and title>. Built already: <...>. Left, and yours: <...>.
FIRST: read CLAUDE.md and follow it, and "On a cloud machine" in scripts/dev/README.md. Run scripts/dev/cloud-setup.sh. Set the git author to that of the
newest commit on origin/main. Work on a new branch cloud/<name> from <origin/main, or the line that lane.py publish prints>.
WHAT IT MUST SHOW: <the outcomes, numbered; the plant that must make the test fail; the numbers to measure>.
IF SOMETHING FAILS: decide with evidence whether the test or the product is wrong. <Fix it, or write its replay command and steps and leave
it.> A possible loss of acknowledged data goes to the top of the report.
CHECKS: <the packages' tests>, scripts/lint.sh, scripts/dev/pregate.sh and scripts/dev/round.sh once at the end.
PUSH: only with scripts/dev/cloud-push.sh, at each milestone, the first within an hour: what is not pushed is lost with
the machine. Add commits, no merge and no rebase of what was pushed. A pushed message that turns out wrong: correct it in the report. Never another branch, never a force push, never a deletion. No pull request, issue or
comment; no workflow started but by tryrun.sh, boxrun.sh and deeprun.sh <or: none at all>. Use none of the account's connectors. Keep the session busy until
you are done: the machine is paused while it is idle.
AT THE END: commit messages in plain words: what was missing, what is there now, what came out. Then CLOUD-REPORT.md as a last commit of its
own: what was done, checks run with their times, what was not checked, what the machine lacked, what you waited for, and the lines that
scripts/dev/pregate.sh --passes prints, as they are: a pass that is not in them has to run again. A report pushed before the end starts with
the word RUNNING. Your last message: the
same in under 20 lines, with the branch's tip. No tokens, keys, host names or e-mail addresses in either.
```

Two pieces of work are two briefs, or two branches named in one.

## The machines

`scripts/dev/machines` is the one list of the machines and their GitHub runners: how each is reached, the cpu and memory our runs share there,
its runners, and when the seed fleet may use it. `env.sh` reads it for `boxrun.sh`, `pregate.sh`, `ci-supply.py`, `health.py`, `preempt.py`, the watchdog and
the seed fleet (`tools/fleet`). A new machine is one line there and, unless it is a VM on the Mac, its address in `dev-hosts` under the same name; the fleet reads the list
when it starts (`loops.sh off fleet`, then `on fleet`). What the machine itself needs is a clone in `~/rock-solid` and `~/runs/capped`, which holds a run to its share and puts Go, and a JDK for TLC, on its `PATH`. The hosted runners are not in it: `hosted-jobs` has their number.

## Hosts and the key

The repository is public, so no host, user or key is named in it. They are in `~/.config/rock-solid/dev-hosts` (`RS_DEV_HOSTS`
names another file), mode 600, a setting a line:

```
# The ssh key that reaches GitHub and the hosts below; without this line, ssh's own configuration decides.
key      ~/.ssh/widget_key
# The address of each machine of the list (scripts/dev/machines) that is not on the Mac.
box      builder@203.0.113.7
lap      sam@sams-laptop.local
lap2     sam@sams-other-laptop.local
# More words no commit may hold, beside the values above and this machine's and its user's names (scripts/private-check.sh).
private  sams-laptop example-corp.test
```

`scripts/pre-push.sh --install`, once in a clone, makes every `git push` from it and its worktrees run that check first, over the commits
it would publish, by whichever session or by hand.

Without the file, or a line of it, a script says what is missing and works with what needs no host: the Mac's VMs and GitHub's
runners.

## Asking GitHub

GitHub answers 5,000 requests an hour for the whole account, and scripts that each asked how every run stands once used 140 a minute.
So on the Mac one asks for all: the pass `preempt-loop.sh` makes each minute fetches the runs, their jobs, the runners and the open pull requests
(`poll.py`) and writes them to `runs/github.json`; every other script reads that file. GitHub does not count an answer that is "not
modified" since the last one, so a pass costs what changed; `ci-supply.py` prints the count of the last two hours.

A script asks GitHub itself only to act (push, dispatch, cancel, rerun), to read a run that has ended, and in `../land.sh`, whose
last look at the very commit before it lands must not be a minute old. `health.py`, every 6 hours, and `report.py`, by hand, read history
the file does not hold.

A pass that GitHub refuses in any part writes nothing, but for one run's job list, whose last answer stands. While the file is over 3 minutes old every waiter waits, says why once and
takes no hosted slot; none asks by itself, as all of them doing so is what used the hour up. The watchdog reports it
(`requests`, `poller`), and `loops.sh status` says whether the loop runs.

## Who gets a hosted runner

`scripts/dev/hosted-jobs` holds how many hosted jobs run at once for the account (`gate-plan.sh`, `ci-supply.py` and `preempt.py` read it), and gates come first, then the public suites a person started (`suite-*.yml`, at most 15 jobs, never cancelled). `ci-supply.py --hosted N` gives slots to agents' runs: at most 3/8
of them (15 of 40) queued or running while a gate's jobs wait or are about to come, 3/4 (30) otherwise, and none while a gate has a hosted job
queued. It counts by `runs/github.json`, less the slots given out since that was asked (`runs/hosted-claims.json`), under a lock, so forty
waiters asking at one moment share what is free rather than each take all of it. Waiting tryruns stand in line in `runs/try-line/`, first come, first served: a tryrun
or boxrun goes as soon as there are slots for it beside those its older ones in line could take now. An older one whose jobs do not all fit yet is passed, but by nobody once it asked 10 minutes
ago: from then on the slots that end are kept for it, so it waits at most an hour more, a try job's limit, beside what gates, runs that asked before it and cloud sessions, which do not see the line, take. Boxruns have no line among
themselves, as each may start on another machine first.
`preempt.py` cancels a try run for a gate only in its first 15 minutes, and reruns the jobs it cut off.

## Logs and state

Logs and state, `runs/` in the scripts' comments, stay outside git, in the folder `RS_DEV_STATE` names, by default
`~/.claude/projects/<the main checkout's path, with - for / and .>/handoff`.

## Installing, and the way back

`install.py wrappers` and `install.py agents` switch a Mac to the main checkout's scripts; either can be run again after it was cut
short. What each replaced is in `scripts-old/` of the state folder. From the main checkout, this puts it back; an agent that
had no older file stays as it is, and `launchctl bootout` stops it:

```
# The way back
cd "$(scripts/dev/env.sh | sed -n 's/^state=//p')/scripts-old"
find . -type f ! -path './LaunchAgents/*' | while read -r f; do cp -p "$f" "../$f.new" && mv "../$f.new" "../$f"; done
for f in LaunchAgents/*.plist; do
	[ -e "$f" ] || continue
	launchctl bootout "gui/$(id -u)/$(basename "$f" .plist)" || true
	cp "$f" ~/Library/LaunchAgents/
	until launchctl bootstrap "gui/$(id -u)" ~/Library/"$f"; do sleep 5; done
done
```
