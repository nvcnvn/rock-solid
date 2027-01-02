# The daily tools

They run the project's checks on the machines we have, watch those machines, and land branches. Each script's head comment (`--help` prints most) says all
it does; this page says which one to take, and what no single script says. Run them from your own worktree: they check its committed HEAD.

| Script | What for |
| --- | --- |
| **While you work** | |
| `fn.sh` | a Go function, method, type or constant by its name, whole, or the places that use it |
| `boxrun.sh` | one heavy command on the first Linux machine with room, or GitHub's hosted runners |
| `tryrun.sh`, `deeprun.sh` (`ghrun.sh`) | a wide seed or test run, or a deep TLC configuration, on GitHub's runners |
| `after.sh` | waits for logs and runs at GitHub, and says once what each did |
| `testsum.sh` (`testfail.py`) | what a log or a run at GitHub really ran, what failed, why, and how to replay it |
| `mutants.py` | which of the changes planted in the code the tests catch |
| `pregate.sh` (`pregate-run.sh`) | the gate's checks a change is most likely to fail: once before review and after each fix round. `--full` runs all but [what only the gate runs](#what-only-the-gate-runs) |
| `round.sh` | the random seeds of a change, which the gate does not run |
| `cancel.sh` | cancels a GitHub run by hand, logged |
| **The coordinator's** | |
| `lane.py` (`lanecloud.py`, `modelpass.py`) | the table of the work under way; sends reviewed lanes to the gate; finds what is stuck |
| `next.py` | what to start next, and what is owed |
| `land-after.sh`, `../land.sh --tidy` (`../tidy.sh`) | lands a gated branch after the one under it; lands pages of text alone without a gate |
| `gatecause.py` | why a gate's run failed, in a line |
| `cloudwait.sh`, `cloudbrief.sh` | takes in the next report of a cloud session; puts a brief or a note where sessions read it |
| `ci-supply.py`, `health.py`, `report.py` | runners free and jobs waiting now; the test pipeline over the last hours; open items, issues and tests |
| `flow.py` | how well work flows to main, and what the bugs that landed cost |
| `opscheck.py`, `waits.py`, `steps.py`, `workflow-check.md` | the tools checked by themselves: the watchdog's cases, the numbers of a check, what sessions spend their calls on, the brief of a check |
| **The machines'** | |
| `machines` (`machines.py`), `hosted-jobs` | the list of machines, and how many hosted jobs run at once |
| `rs-ci.sh`, `rs-test.sh` (`*.yaml`) | the Mac's two Lima VMs; `../mac-runners.sh` offers the first one's GitHub runners to gates |
| `loops.sh`, `preempt-loop.sh` (`preempt.py`, `poll.py`), `night-dispatch.sh` | the Mac's LaunchAgents: keep the long-running ones alive, ask GitHub for all, cancel lesser runs while a gate waits, run the watchdog |
| `env.sh`, `install.py` | where state, hosts and the key are; points a Mac at the main checkout's scripts |
| `cloud-setup.sh`, `cloud-push.sh`, `cloud-res.py` | a cloud machine's setup, the push of its branch, its resource ledger |
| `selftest.sh` (`*-selftest.sh`) | the tools' own tests, stubbed; lint runs it when one of them changes |

Heavy runs book in the resource ledger `~/.claude/bin/res`, which serves every project on the Mac and is not kept here; on a cloud machine it is `cloud-res.py`.
Logs and state, `runs/` in the scripts' comments, are outside git in the folder that `env.sh` prints as `state=` (`RS_DEV_STATE`).

## What only the gate runs

After `pregate.sh --full` passed, a gate can still fail on:

- the `posix` workflow's suites and kills, `maelstrom`, `getting-started`, and a change of a workflow;
- the model configurations past `MODELS_CAP`, when a changed model has more than 240 cpu-minutes of them;
- a regression range main passed after the run, and what the change meets when it is rebased.

A seed that fails here and at main's tip too does not fail the gate. A run that could not fetch the sweep's ledger, or whose table says `NOT RUN` for the
kernel tests, is no full pass: the same command again runs what is missing. The kernel tests take the VM `rs-test` alone for about 10 minutes; start nothing else there.

## On a cloud machine

The scripts are the same and find out by themselves (`env.sh`). What differs:

- **Runs.** `boxrun.sh` takes this machine, then a hosted runner; `tryrun.sh` and `deeprun.sh` hosted alone; `round.sh` runs one group after another. At most 3 hosted
  jobs of this machine are queued or running, and none starts while a gate's job waits. When `preempt.py` cut a `tryrun.sh` off, run the command again.
- **GitHub** answers neither GraphQL (`gh pr`, `gh issue`) nor how our runners stand, and refuses the deletion of a branch: the coordinator deletes `try/` branches with the lane's.
- **The coordinator's tools refuse**, and `lane.py` shows its table, `free` and `plan` only. `cancel.sh` takes only the runs this machine started.
- **The private check** has no `dev-hosts` here: it looks for keys, tokens, gmail addresses and home paths alone, so write no host name yourself.
- **Lint** passes where the network does not allow `vuln.go.dev` and says `skipping the vulnerability check`; `selftest.sh` leaves out `batch-selftest.sh` under git 2.45. The gate runs both.
- **The machine** is paused while its session is idle, and can be lost with all that is on it: keep the session busy while something runs here, and push with
  `cloud-push.sh` at each milestone. What a run printed is in `runs/logs/` for a week.

## The lanes

A lane is a branch and whoever works on it; the table reads its tip, gate and last sign of life by itself, and only stage, next step and note are typed. `lane.py --help` has
every command and what it refuses. The usual way:

```
scripts/dev/lane.py                                            # the table
scripts/dev/lane.py set bug12 stage=review next="second check" # adds or changes a line
scripts/dev/lane.py ready bug12 4f2a91c                        # its review is done at that commit
scripts/dev/lane.py plan                                       # where the ready lanes gate, and why; --go sends them
scripts/dev/lane.py batch-drop b1221a ui30                     # after the batch failed in ui30's package: b1221a-2 without it
scripts/dev/lane.py restack ui30                               # onto what it stands on, after that was rebased or changed
scripts/dev/lane.py listen                                     # waits for the watchdog's next finding; run it in the background
```

- **Before `ready`:** `pregate.sh --full` passed at that commit, for a change of Go code; a `round.sh` counts for it; and each model configuration it affects has a pass at
  GitHub, so that no gate is the first to run it. A refusal names what is open and the command that runs just that. A round counts until main's new Go code touches
  a package of the lane ([why](../../docs/design/automation.md#random-seeds-before-the-gate)); one of a stack's top does not count for the lanes under it.
- **`--unchecked REASON`** goes past these, not past a merge in the lane, which nothing checks; the reason stays in the note, and `waits.py` counts them.
- **The order** is oldest first. Nothing that started is reshuffled and nothing jumps the queue, a fix for lost data neither.
- **Nothing is forced or deleted:** a second try is `gate/bug12-2`, and `land.sh` deletes a gate branch once main holds it. A command that stopped or was cut short says what to do, or is run again.
- **A failed gate:** `gatecause.py` says why. A failure no lane of the batch touches: replay it on main; if it fails there too, or a runner was at fault,
  `gh run rerun --failed`. Two lanes touch it: run the test on each alone and drop the one that fails.
- **A fix of `_test.go` files alone** keeps what they cannot reach ([the rule](../../docs/design/automation.md#after-a-fix-of-test-files-alone)): run `pregate.sh --full` and `round.sh` as ever, they run only the rest.
- **The watchdog** (`lane.py watch`, every 10 minutes) reports and never stops, cancels or restarts anything. Its findings are in `findings.tsv`, the table, and `lane.py listen`;
  one that says a workflow check is due is answered by a session with the brief `workflow-check.md`.

## Lanes in the cloud

Only branches on origin pass between a cloud session and the Mac.

1. `lane.py publish bug12`, when it builds on a lane of the Mac, prints the branch to start from: that, `gate/<name>` or main, never another session's branch, which moves.
2. Start the session with a brief as its prompt (`cloudbrief.sh NAME FILE` puts a long one on `cloud/briefs`), then `lane.py set disks stage=building cloud=cloud/disks`.
3. Keep `cloudwait.sh` running in the background: it ends with the next report, whose text is then `cloud-<name>.md` in the state folder. Run it again.
4. `lane.py fetch cloud/disks` takes the commits as lane `disks`, and later the new ones; the report never enters the lane. It takes nothing from a branch that was rewritten or holds a
   merge, or when the Mac added commits too: pick by hand then, or have the next session start from `publish`. Of two stacked branches, fetch the lower first.
5. After the lane under it changed, `lane.py restack` moves it, one lane at a time from the bottom up; a session at work keeps its base until its fetch.

**The brief.** Nobody answers a session and it sees none of our notes, so the brief holds all of it, one piece of work each:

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

## The machines

`machines` is the one list: how each is reached, the cpu and memory our runs share there, its runners, and when the seed fleet may use it. A new machine is a line there
and, unless it is a VM on the Mac, its address in `dev-hosts` under the same name; it needs a clone in `~/rock-solid` and `~/runs/capped`, which holds a run to its share and
puts Go, and a JDK for TLC, on its `PATH`. The fleet reads the list when it starts: `loops.sh off fleet`, then `on fleet`.

## Hosts and the key

The repository is public, so no host, user or key is named in it. They are in `~/.config/rock-solid/dev-hosts` (`RS_DEV_HOSTS` names another file), mode 600, a setting a line:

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

`scripts/pre-push.sh --install`, once in a clone, makes every `git push` from it and its worktrees run the private check first. Without the file, or a line of it, a
script says what is missing and works with what needs no host.

## Asking GitHub

GitHub answers 5,000 requests an hour for the whole account, so one process asks for all: `preempt-loop.sh` writes `runs/github.json` each minute (`poll.py`), and every other script
reads that. A script asks GitHub itself only to act (push, dispatch, cancel, rerun), to read a run that has ended, to read history the file does not hold (`health.py`, `report.py`),
and in `../land.sh`, whose last look must not be a minute old. While the file is over 3 minutes old every waiter waits, and none asks by itself;
`loops.sh status` says whether the loop runs.

## Who gets a hosted runner

Gates first, then the public suites a person started (`suite-*.yml`, at most 15 jobs, never cancelled), agents' runs, then the sweep. Agents have at most 3/8 of the slots (15 of 40) while a gate's jobs wait or are about to
come, 3/4 (30) otherwise, and none while a gate has a hosted job queued. Tryruns stand in line, first come, first served; one whose jobs do not fit is passed by smaller ones for
10 minutes at most. `preempt.py` cancels a try run for a gate only in its first 15 minutes, and reruns the jobs it cut off.

## Installing, and the way back

`install.py wrappers` and `install.py agents` switch a Mac to the main checkout's scripts; either can be run again after it was cut short. What each replaced is in
`scripts-old/` of the state folder. From the main checkout, this puts it back; an agent that had no older file stays as it is, and `launchctl bootout` stops it:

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
