# The daily tools

They run the project's checks on the machines we have, watch those machines, and land branches. Each script's head comment says
what it does and how to run it; run them from your own worktree, whose committed HEAD they check.

| Script | What for |
| --- | --- |
| `lane.py` | the table of the work under way: each lane's stage, last sign of life, gate and next step; sends a reviewed branch to the gate; looks for what is stuck |
| `pregate.sh` (`pregate-run.sh`) | what the gate will check of a change, once before review and after each fix round |
| `boxrun.sh` | one heavy command on the first Linux machine with room: the Mac's VMs, the laptop, the server, GitHub's hosted runners |
| `tryrun.sh`, `deeprun.sh` (`ghrun.sh`) | a wide seed or test run, or a deep TLC configuration, on GitHub's runners |
| `testsum.sh` | what a log's run really ran, so a green run that ran nothing shows |
| `land-after.sh` | lands a gated branch once the branch under it has landed |
| `cancel.sh` | cancels a GitHub run by hand, logged |
| `ci-supply.py`, `health.py`, `report.py` | runners free and jobs waiting now; the test pipeline over the last hours; open items, issues and tests |
| `rs-ci.sh`, `rs-test.sh` (`*.yaml`) | the Mac's two Lima VMs; `../mac-runners.sh` offers the first one's GitHub runners to gates |
| `loops.sh`, `preempt-loop.sh` (`preempt.py`), `night-dispatch.sh` | the Mac's LaunchAgents: keep the long-running ones alive, cancel lesser runs while a gate waits, start the night sweep and run the watchdog |
| `env.sh` | where state, hosts and the key are, for the others |
| `install.py` | once per Mac: the old paths of these scripts run the main checkout's, and the LaunchAgents |
| `selftest.sh` (`*-selftest.sh`) | the tools' own tests, stubbed; lint runs it when one of them changes |

The resource ledger they book in, `~/.claude/bin/res`, serves every project on the Mac and is not kept here.

## The lanes

A lane is a branch and whoever works on it. Its stage, next step and note are typed; its tip, worktree, gate and last sign of life are
read from git, GitHub and the agents' transcripts. The paths it plans to touch are `lanes/<branch>.txt` in the state folder, and the table
names the lanes that share one. A lane reads as landed when `origin/main` holds its commits, also after a later commit reverted them.

```
scripts/dev/lane.py                                            # the table
scripts/dev/lane.py set bug12 stage=review next="second check" # adds or changes a line; gate=bug12 for a gate pushed by hand
scripts/dev/lane.py free                                       # open checklist items no lane works on
scripts/dev/lane.py ship bug12 --reviewed 4f2a91c              # to the gate, once its review is done
scripts/dev/lane.py lander bug12                               # its lander again, after one that died
scripts/dev/lane.py watch --dry                                # what is stuck now, writing nothing
```

`ship` takes the branch only at the commit that was reviewed, named by its id, or at a rebase of it that changed nothing, and not with
commits of another lane that has not shipped. It rebases onto the gate in flight, or main, runs the private check and lint, pushes
`gate/bug12` (`gate/bug12-2` on a second try: it never force-pushes or deletes a branch) and starts `land-after.sh`, whose log is
`runs/land-bug12.log`. Where it stops, it says what to do; after one that was cut short, run the same again.

`night-dispatch.sh` runs `lane.py watch` every 10 minutes. It reports and never stops, cancels or restarts anything: a command under one of
these scripts that should take seconds and still runs after 10 minutes, or such an ssh that `boxrun.sh` did not start; a request that waits over 10 minutes though it fits, on the Mac or
the server; a lane with no sign of life for an hour; a gate that failed, lost its lander, or has not landed hours after it was sent; under
1,000 GitHub requests left; a launchd job that is not loaded or makes no pass. A new finding is a line of `findings.tsv` in the state folder (time, case, lane or program, what
to look at), repeated after a day, with one more line when it clears. A session follows it with `tail -n0 -F`; the table shows the
open ones, what the watchdog had no way to read, and when it last ran, as does `loops.sh status`.

## Hosts and the key

The repository is public, so no host, user or key is named in it. They are in `~/.config/rock-solid/dev-hosts` (`RS_DEV_HOSTS`
names another file), mode 600, a setting a line:

```
# The ssh key that reaches GitHub and the hosts below; without this line, ssh's own configuration decides.
key      ~/.ssh/widget_key
# The always-on amd64 server, and the lent laptop.
box      builder@203.0.113.7
lap      sam@sams-laptop.local
# More words no commit may hold, beside the values above and this machine's and its user's names (scripts/private-check.sh).
private  sams-laptop example-corp.test
```

Without the file, or a line of it, a script says what is missing and works with what needs no host: the Mac's VMs and GitHub's
runners.

## Waiting for GitHub

GitHub answers 5,000 requests an hour for the whole account, and a dozen waits that each asked for their own run once used them up.
So `boxrun.sh`, `tryrun.sh`, `deeprun.sh` and `land-after.sh` learn how their runs stand from one file, `runs/gh-runs.json`: the
newest 100 runs, asked for at most once a minute by whichever waiter looks first. A refused request is "no answer yet": the
waiter says so once and goes on waiting. The scripts that decide about every active run (`preempt.py`, `ci-supply.py`,
`tryrun.sh` when it looks for room) and `../land.sh` ask by themselves, as 100 runs reach back only a few hours.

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
