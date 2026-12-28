#!/bin/bash
# opscheck-selftest.sh: a made-up machine shows in every tool that reads the list of machines; then opscheck.py's cases of the watchdog, lane.py listen,
# the line that says nobody listens and the notification. ssh, gh, launchctl and osascript are stubbed: no request or message leaves the machine.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'kill $(jobs -p) 2>/dev/null; rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/state/runs/failed" "$T/home/.claude/bin" "$T/home/runs" "$T/repo/scripts" "$T/home/.cache/claude-res" "$T/fleet"
export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/hosts RS_DEV_MACHINES=$T/machines GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
unset WT_GUARD_OWNER BOXRUN_RUNNER CLAUDE_CODE_SESSION_ID
fail=0 out=''
bad() { echo "FAIL $1"; printf '%s\n' "$out" | sed 's/^/     /'; fail=1; }
has() { grep -qE -- "$2" <<<"$out" || bad "$1: no /$2/ in"; }
hasnt() { ! grep -qE -- "$2" <<<"$out" || bad "$1: /$2/ in"; }
printf '#!/bin/bash\nexit 1\n' >"$T/bin/gh"
printf '#!/bin/bash\n' | tee "$T/bin/ps" "$T/bin/lsof" "$T/bin/launchctl" "$T/bin/limactl" "$T/bin/sleep" >/dev/null
printf '#!/bin/bash\necho "$*" >>"$T/shown"\n' >"$T/bin/osascript"
# ssh: a machine named in $T/down does not answer, with ssh's words in $T/says; on the others the command runs here, their ledger empty and their load in $T/loadavg, with $T/job a runner's job on them.
printf '#!/bin/bash\necho "$*" >>"$T/asked"\nfor d in $(cat "$T/down" 2>/dev/null); do case "$*" in *"$d"*) cat "$T/says" >&2; exit 255 ;; esac; done\ncase "$*" in *history.jsonl*) echo ;; *) p=/proc/loadavg; c="${@: -1}"; exec bash -c "${c//$p/$T/loadavg}" ;; esac\n' >"$T/bin/ssh"
printf '#!/bin/bash\ncase "$*" in *actions-runner/bin*) [ -e "$T/job" ] ;; *) exit 1 ;; esac\n' >"$T/bin/pgrep"
cat >"$HOME/runs/res" <<'E'
#!/bin/bash
[ "$1" != ls ] || { echo "capacity $RES_CPU cpu $RES_MEM_GB GB; running 0 cpu 0 GB; free $RES_CPU cpu $RES_MEM_GB GB"; exit; }
[ "$4" -le "$RES_CPU" ] && [ "$6" -le "$RES_MEM_GB" ] || exit 75
E
printf '#!/bin/bash\necho "capacity 12 cpu 52 GB; running 12 cpu 52 GB; free 0 cpu 0 GB"\n[ ! -e "$T/waits" ] || echo "  waiting   3 cpu    4 GB   20m  pid 1  go test"\n' >"$HOME/.claude/bin/res"
chmod +x "$T/bin/"* "$HOME/.claude/bin/res" "$HOME/runs/res"; touch "$HOME/.profile"
export PATH=$T/bin:$PATH
git init -q -b main "$T/repo"
cp -R "$here" "$T/repo/scripts/dev"
git -C "$T/repo" add -A; git -C "$T/repo" commit -qm one; git -C "$T/repo" update-ref refs/remotes/origin/main HEAD
dev=$T/repo/scripts/dev
# github COUNT-OF-forge-RUNNERS: poll.py's file, dated an hour ahead: on a loaded machine this test outlasts the 3 minutes it stays fresh.
github() { jq -n --argjson n "$1" '{at: (now + 3600), left: 4000, reset: 0, hours: {}, pulls: [], mac_runners: "", runs: [], jobs: {}, runners: [range($n) | {name: "f\(.)", status: "online", busy: false, labels: [{name: "self-hosted"}, {name: "forge"}]}]}' >"$T/state/runs/github.json"; }

# One line of the list, one of dev-hosts, and every tool knows the machine.
printf 'mac self 12 52 - 0:always\nshed server 5 7 forge=2 1:22:00-07:00 -4 -o ConnectTimeout=3\n' >"$T/machines"
echo 'shed dev@shed.example' >"$T/hosts"
github 2
cd "$T/repo" || exit 1
out=$(BOXRUN_DRY=1 "$dev/boxrun.sh" true 2>&1 </dev/null); has "boxrun" '^boxrun: dry shed: 4 cpu 6 GB, fits now'
has "boxrun's order" 'dry hosted'
out=$("$dev/ci-supply.py" 2>&1); has "ci-supply" '^runner shed: .* free 5 cpu 7 GB \(after 0 cpu 0 GB for'; has "ci-supply's classes" '^forge +2 '
touch "$T/waits"; : >"$T/asked"; out=$("$dev/ci-supply.py" --advice-keys 2>&1); has "ci-supply's advice" "^the Mac is full	.*room on shed \(5 cpu 7 GB\)"
grep -q -- '-4 -o ConnectTimeout=3 dev@shed.example' "$T/asked" || bad "ssh without the list's options: $(cat "$T/asked")"; rm "$T/waits"
out=$(cd "$dev" && python3 -c 'import health, preempt; print(health.SELF_HOSTED, sorted(health.HOSTS), health.job_class({"labels": ["self-hosted", "forge"]}), preempt.pool(["forge"]))'); has "health and preempt" "^\{'forge': 2\} \['shed'\] forge forge$"
out=$("$dev/env.sh" fleet); has "the fleet's lines" '^shed 5 7 1 22:00-07:00 ssh -F /dev/null -4 -o ConnectTimeout=3 dev@shed.example$'
# What runs on a machine outside its ledger, here a runner's job on the box, is off what every tool says is free there.
cp "$T/machines" "$T/machines.was"; cp "$T/hosts" "$T/hosts.was"; echo 'box server 6 14 - -' >>"$T/machines"; echo 'box dev@box.example' >>"$T/hosts"; touch "$T/waits"
out=$("$dev/ci-supply.py" --advice-keys 2>&1); has "room on the box" 'room on shed .*, box \(6 cpu 14 GB\)'
touch "$T/job"; said='free 2 cpu 4 GB \(after 4 cpu 10 GB for jobs outside its ledger\)'
out=$("$dev/ci-supply.py" 2>&1); has "a job on the box, to ci-supply" "^runner box: .*$said"; has "advice beside it" 'room on shed \(5 cpu 7 GB\):'
out=$(BOXRUN_RUNNER=box BOXRUN_DRY=1 "$dev/boxrun.sh" true 2>&1 </dev/null); has "a job on the box, to boxrun" "^boxrun: box has no room for 4 cpu 6 GB: .*$said"
rm "$T/waits" "$T/job"
# A re-plan is advised only while a runner would take a job: the box under the plan's load, 6, or the Mac with 4 cpu free by its heartbeat and
# by its ledger now, which counts what waits there but no runner's job; a box that does not say its load takes none.
cp "$here/../gate-plan.sh" "$here/../mac-runners.sh" "$T/repo/scripts/"; echo 'mini vm 10 18 rs-mac=2,sys2=1 -' >>"$T/machines"
cp "$HOME/.claude/bin/res" "$T/res.was"
for c in "loaded, Mac full:9.4:0:-" "quiet, Mac full:2.5:0:sys2:1" "loaded, Mac free:9.4:9:rs-mac:2" "loaded, room for one:9.4:5:rs-mac:1" "loaded, Mac booked since its heartbeat:9.4:9 9:-" "silent, Mac full::0:-"; do
	IFS=: read -r what load free idle <<<"$c"; echo "${load:+$load 1 1 1/1 1}" >"$T/loadavg"
	printf '#!/bin/bash\necho "capacity 12 cpu 52 GB; running 3 cpu 4 GB; free 9 cpu 48 GB"\necho "  running   4 cpu    4 GB   20m  pid 1  rock-solid-gh-runner-1"\necho "  waiting   %s cpu    4 GB   20m  pid 1  lint"\n' "$([ "$free" != "9 9" ] && echo 0 || echo 9)" >"$HOME/.claude/bin/res"
	jq -n --arg f "${free%% *}" '{at: (now + 3600), left: 4000, reset: 0, hours: {}, pulls: [], mac_runners: "2@\(now | floor):\($f)", runners: [{name: "s", status: "online", busy: false, labels: [{name: "self-hosted"}, {name: "sys2"}]}],
		runs: [{id: 9, path: ".github/workflows/gate.yml", head_branch: "gate/x", display_title: "x", status: "in_progress", created_at: (now | todate), run_started_at: (now | todate)}],
		jobs: {"9": [range(5) | {name: "models (\(.))", status: "queued", labels: ["ubuntu-latest"], created_at: (now | todate)}]}}' >"$T/state/runs/github.json"
	out=$("$dev/ci-supply.py" --advice-keys 2>&1)
	if [ "$idle" = - ]; then hasnt "a re-plan, box $what" '^replan'; else has "a re-plan, box $what" "^replan 9	.*self-hosted idle: ${idle}[.] "; fi
done
github 2; mv "$T/res.was" "$HOME/.claude/bin/res"
mv "$T/machines.was" "$T/machines"; mv "$T/hosts.was" "$T/hosts"
# In the repository itself, the seed fleet's own program reads them.
[ ! -d "$here/../../tools/fleet" ] || { out=$(cd "$here/../.." && HOME=$(eval echo "~$(id -un)") go run ./tools/fleet status -dir "$T/fleet" 2>&1); has "the fleet" '^shed '; }

# The watchdog: what it told now, of these cases.
watch() { : >"$T/state/findings.tsv"; "$dev/lane.py" watch >"$T/out" 2>&1; out=$(cut -f2- "$T/state/findings.tsv" | tr '\t' '|' | grep -E '^(advice|machine|due|red|retried|unstarted|unread)'); }
back() { python3 - "$@" <<'P'
import json, os, sys, time
p = os.environ["T"] + "/state/runs/opscheck.json"
s = json.load(open(p))
m = s["machines"]["shed"]
for a in sys.argv[1:]:
    k, h = a.split("=")
    if k == "advice": s["advice"] = {n: time.time() - float(h) * 3600 for n in s["advice"]}
    else: m[k] = time.time() - float(h) * 3600
json.dump(s, open(p, "w"))
P
}
checked() { printf 'time\tsetup\tnumbers\treport\n%s\t%s\n' "$1" "$2" >"$T/state/workflow-check.tsv"; }
hours() { date -r $(($(date +%s) - $1 * 3600)) +%Y-%m-%dT%H:%M 2>/dev/null || date -d "$1 hours ago" +%Y-%m-%dT%H:%M; }
watch; [ "$out" = "due|workflow check|none was made yet: start a session with the brief scripts/dev/workflow-check.md" ] || bad "a first pass"
setup=$(cd "$dev" && python3 -c 'import opscheck, waits; print(opscheck.setup(waits.ENV))')
checked "$(hours 40)" "$setup"; watch; has "a check of 40 hours ago" '^due\|workflow check\|cleared'
checked "$(hours 73)" "$setup"; watch; has "a check of 3 days ago" '^due\|workflow check\|the last was 3 d ago: start'
checked "$(hours 40)" "$setup"; watch; github 3; watch; has "a runner more" '^due\|.* since then changed: runners: '; has "a runner the list lacks" '^machine\|runners forge\|GitHub has 3 .* 2: '
github 2; watch; echo 'attic dev@attic.example' >>"$T/hosts"; watch; [ "$out" = "machine|attic|dev-hosts has it and scripts/dev/machines does not: no tool uses it; add its line" ] || bad "a machine the list lacks"
echo 'shed dev@shed.example' >"$T/hosts"; watch
printf 'lathe lent 1 1 - -\n' >>"$T/machines"; git -C "$T/repo" rm -q --cached scripts/dev/machines; git -C "$T/repo" commit -qm two; git -C "$T/repo" update-ref refs/remotes/origin/main HEAD
watch; [ -z "$out" ] || bad "a part of the setup that cannot be read"
# Advice is told once it has stood for 30 minutes.
touch "$T/waits"; watch; [ -z "$out" ] || bad "advice just given"
back advice=0.4; watch; [ -z "$out" ] || bad "advice of 24 minutes"
back advice=0.6; watch; has "advice of 36 minutes" '^advice\|the Mac is full\|ci-supply.py has said so for 36 min: 1 requests wait'
rm "$T/waits"; watch; has "advice that is gone" '^advice\|the Mac is full\|cleared'
# A machine that is away for a day; one that is there and got nothing though runs waited; one that got a run.
echo shed.example >"$T/down"; echo "ssh: connect to host shed.example port 22: Operation timed out" >"$T/says"; watch; back answered=23; watch; [ -z "$out" ] || bad "away for 23 hours"
back answered=25; watch; has "away for a day" '^machine\|shed\|it has not answered for 1 d'; rm "$T/down"; watch; has "back" '^machine\|shed\|cleared'
# One that turns us away is told apart from it, once it does so on two passes.
echo shed.example >"$T/down"; echo "Connection reset by 192.0.2.1 port 22" >"$T/says"; watch; back answered=25; [ -z "$out" ] || bad "refused once"
watch; [ "$(cut -d: -f1 <<<"$out")" = "machine|shed|it refuses our logins, 2 passes in a row" ] || bad "refused twice"
out=$("$dev/ci-supply.py" 2>&1); has "ci-supply says so too" '^runner shed: refuses our logins$'; rm "$T/down"; watch; has "it lets us in" '^machine\|shed\|cleared'
q=$T/state/runs/run-queue.tsv
run() { printf '%s\t%s\t%s\t%s\t%s\t%s\tx\ttrue\n' $(($(date +%s) - $1)) "$(date +%s)" "$1" "$2" "$3" 4 >>"$q"; }
printf 'asked\tstarted\twaited\trunner\tcpu\tmem\tworktree\tcommand\n' >"$q"
back ran=30; run 60 hosted 3; run 900 hosted 6; watch; [ -z "$out" ] || bad "no run waited that fits it"
cp "$HOME/runs/res" "$T/res.was"; printf '#!/bin/bash\necho "capacity 5 cpu 7 GB; running 3 cpu 1 GB; free 2 cpu 6 GB"\n' >"$HOME/runs/res"
run 900 hosted 3; watch; [ -z "$out" ] || bad "no run waited that fits what it has free"; cp "$T/res.was" "$HOME/runs/res"
run 900 hosted 3; back ran=20; watch; [ -z "$out" ] || bad "a run 20 hours ago"
back ran=30; watch; has "a day without a run" '^machine\|shed\|it answers and got no boxrun for 1 d, while 1 runs that fit it waited'
run 5 shed 2; watch; has "it got a run" '^machine\|shed\|cleared'
[ "$(tail -1 "$T/state/runs/answers.tsv" | cut -f2-)" = "shed	1" ] || bad "its answers are not kept"
# The VM rs-test's are whether it runs, as nothing counts its idle time while it is off; no ssh asks it.
cp "$T/machines" "$T/machines.was"; echo 'rs-test vm 6 14 - -' >>"$T/machines"
for s in Running Stopped; do printf '#!/bin/bash\n[ "${@: -1}" != rs-test ] || echo %s\n' "$s" >"$T/bin/limactl"; watch; done
[ "$(cut -f2- "$T/state/runs/answers.tsv" | grep rs-test | paste -s -d' ' -)" = "rs-test	1 rs-test	0" ] || bad "whether rs-test runs"
printf '#!/bin/bash\n' >"$T/bin/limactl"; mv "$T/machines.was" "$T/machines"
# fleet.sh asks launchd, which runs the loop and writes no pid file, before an old pid file.
cp "$here/../fleet.sh" "$T/repo/scripts/"; printf '#!/bin/bash\n' >"$T/bin/go"; chmod +x "$T/bin/go"; export FLEET_DIR=$T/fleet FLEET_SSH_KEY=x
fleet() { out=$("$T/repo/scripts/fleet.sh" "$1" 2>&1); }
printf '#!/bin/bash\nexit 113\n' >"$T/bin/launchctl"; echo $$ >"$T/fleet/pid"; fleet status; has "started by hand" "^the loop runs, pid $$\$"
printf '#!/bin/bash\nprintf "\\tstate = running\\n\\tpid = 77\\n"\n' >"$T/bin/launchctl"
fleet status; has "by launchd" '^the loop runs, pid 77, by launchd$'; fleet stop; has "no stop of a stranger" 'launchd runs it, pid 77.*loops.sh off fleet$'; fleet start; has "no second loop" 'already running, pid 77'
rm "$T/fleet/pid"; printf '#!/bin/bash\nprintf "\\tstate = not running\\n"\n' >"$T/bin/launchctl"; fleet status; has "loaded and ended" '^the loop is not running, though launchd has it'
printf '#!/bin/bash\nexit 113\n' >"$T/bin/launchctl"; fleet status; has "nobody runs it" '^the loop is not running [(]'
printf '#!/bin/bash\n' >"$T/bin/launchctl"; rm "$T/bin/go"; unset FLEET_DIR FLEET_SSH_KEY

# A run that failed on main. on: poll.py's file with the runs named, each ID:WORKFLOW:EVENT:BRANCH:STATUS[:CONCLUSION].
checked "$(hours 40)" "$setup"; watch
on() { github 2; jq '.runs = [$ARGS.positional[] | split(":") | {id: (.[0] | tonumber), display_title: (if .[2] == "push" then "a change" elif .[2] == "agent" then "\(.[1]) try/x 1" else .[1] end),
	path: ".github/workflows/\(.[1]).yml", event: (if .[2] == "agent" then "workflow_dispatch" else .[2] end), head_branch: .[3], status: .[4], conclusion: .[5], run_started_at: "2026-12-22T00:00:00Z"} | .name = .display_title]' \
	--args "$@" <"$T/state/runs/github.json" >"$T/on" && mv "$T/on" "$T/state/runs/github.json"; watch; }
bad5=5:release:push:main:completed:failure
on $bad5; [ -z "$out" ] || bad "a failure is told before a rerun had time to start"
on $bad5; [ "$(sed -E 's/of .* failed/of X failed/' <<<"$out")" = "red|release|its run of X failed: gh run view 5 --log-failed" ] || bad "a failed run on main"
on $bad5 6:release:push:main:completed:failure 7:release:push:main:in_progress; [ -z "$out" ] || bad "told twice"
on; [ -z "$out" ] || bad "a failure the file no longer holds clears"
on 6:release:push:main:completed:cancelled 8:release:push:main:completed:success; has "one passed" '^red\|release\|cleared'
on $bad5 6:release:push:main:completed:failure 8:release:push:main:completed:success; [ -z "$out" ] || bad "an old failure is told again"
on 11:posix:schedule:main:completed:failure; on 11:posix:schedule:main:in_progress; on 11:posix:schedule:main:completed:success; on; [ -z "$out" ] || bad "a rerun that passed"
on 12:posix:schedule:main:completed:failure; on 12:posix:schedule:main:in_progress; on 12:posix:schedule:main:in_progress; on 12:posix:schedule:main:completed:failure; [ -z "$out" ] || bad "a rerun under way"
on 12:posix:schedule:main:completed:failure; has "a rerun that failed too" '^red\|posix\|its run of .*view 12 '
on 13:posix:workflow_dispatch:main:completed:success; has "one started by hand passed" '^red\|posix\|cleared'
on 14:release:push:main:completed:failure 15:release:push:main:completed:success; has "a failure between two passes of the watchdog" '^red\|release\|.*view 14 .*; a later run passed$'
on 16:release:push:v0.1.0:completed:failure; on 17:release:push:main:completed:success; has "a tag's release, which main's does not clear" '^red\|release v0.1.0\|'
set -- 21:seeds-main:schedule:main:completed:failure 22:gate:push:gate/x:completed:failure 23:try:agent:main:completed:failure 24:models:agent:main:completed:failure 25:gate:pull_request:fix:completed:failure
on "$@"; on "$@"; [ -z "$out" ] || bad "red elsewhere, or not main's"
on 26:release:push:v0.1.0:completed:success; github 2; watch

# A gate's run that GitHub never started. queued: poll.py's file with run 5 of gate/x, AGE minutes old, its JOBS, and the runs named, each ID:WORKFLOW:SHA:STATUS[:CONCLUSION].
queued() { local age=$1 jobs=$2; shift 2; github 2; jq --argjson age "$age" --argjson jobs "$jobs" '(now - 60 * $age | todate) as $at | .jobs["5"] = $jobs
	| .runs = [$ARGS.positional[] | split(":") | {id: (.[0] | tonumber), path: ".github/workflows/\(.[1]).yml", head_sha: .[2], status: .[3], conclusion: .[4], event: "push", head_branch: "gate/x", display_title: "x", run_started_at: $at}]' \
	--args "5:posix:a:queued" "$@" <"$T/state/runs/github.json" >"$T/on" && mv "$T/on" "$T/state/runs/github.json"; watch; }
queued 29 '[]'; [ -z "$out" ] || bad "queued for 29 minutes"
queued 31 '[{}]'; [ -z "$out" ] || bad "queued with a job"
queued 31 '[]' 6:posix:b:in_progress; [ -z "$out" ] || bad "never started, and the gate pushed again"
queued 31 '[]' 6:posix:a:in_progress; [ -z "$out" ] || bad "never started, and another started"
queued 31 '[]' 6:gate:a:in_progress; [ "$out" = "unstarted|gate/x posix|GitHub never started run 5, queued for 31 min with no job: start another, which land.sh counts once it passes: gh workflow run posix --ref gate/x -f jobs=posix" ] || bad "never started"
queued 31 '[]' 6:posix:a:completed:success; has "never started, and another passed" '^unstarted\|gate/x posix\|cleared'
queued 31 '[]' 6:posix:a:completed:failure; has "never started, and another failed" '^unstarted\|gate/x posix\|.* its run 6 ended failure, so none counts: '
# A rerun that GitHub has not started: the job that failed before it is named at once, and no other run is advised.
retry() { jq --arg s "$1" '(.runs[] | select(.id == 5)) += {run_attempt: 2, status: $s} | .failed_before = {"5": [["posix-kills", 1]]}' "$T/state/runs/github.json" >"$T/on" && mv "$T/on" "$T/state/runs/github.json"; watch; }
queued 31 '[]' 6:gate:a:in_progress; retry queued
[ "$(grep -v cleared <<<"$out")" = "retried|gate/x posix|posix-kills failed on attempt 1 of run 5, whose attempt 2 is queued: gh run view 5 --attempt 1 --log-failed" ] || bad "a retry that waits"
has "a retry is no run never started" '^unstarted\|gate/x posix\|cleared'; retry completed; has "a retry that ended" '^retried\|gate/x posix\|cleared'
github 2; watch

# Who listens. A command of the coordinator says that nobody does, a lane's own does not, nor does one while a listener lives.
nobody='^nobody listens to the watchdog: run lane.py listen in the background$'
out=$("$dev/lane.py" set x stage=building 2>&1); has "nobody listens" "$nobody"
out=$("$dev/lane.py" 2>&1); has "the table" "$nobody"; [ "$(tail -1 <<<"$out" | grep -c "$nobody")" = 1 ] || bad "not the last line"
out=$(WT_GUARD_OWNER=x "$dev/lane.py" 2>&1); hasnt "in a lane's own session" "$nobody"
mkdir -p "$T/state/runs/listeners"; /bin/sleep 0 & dead=$!; wait $dead; touch "$T/state/runs/listeners/$dead"
out=$("$dev/lane.py" 2>&1); has "a dead listener's heartbeat" "$nobody"
until_() { local _; for _ in $(seq 100); do ! eval "$1" 2>/dev/null || return 0; /bin/sleep 0.1; done; bad "never: $1"; }
finding() { printf '2026-12-22T00:00:00+0700\t%s\t%s\t%s\n' "$@" >>"$T/state/findings.tsv"; }
: >"$T/state/findings.tsv"; rm -f "$T/state/runs/heard"
out=$("$dev/lane.py" listen 2>&1); has "the first ever, with findings open, ends at once" '^STUCK '
"$dev/lane.py" listen >"$T/l1" 2>&1 & a=$!
"$dev/lane.py" listen >"$T/l2" 2>&1 & b=$!
until_ '[ "$(ls "$T/state/runs/listeners" | wc -l)" -eq 2 ]'
out=$("$dev/lane.py" 2>&1); hasnt "somebody listens" "$nobody"
finding gates x "cleared after 5m"; /bin/sleep 2.5; kill -0 $a $b 2>/dev/null || bad "a finding that cleared woke a listener"
finding gates y "gate/y FAILED"; wait $a $b; out=$(cat "$T/l1"); has "the first listener" 'gates	y	gate/y FAILED'; out=$(cat "$T/l2"); has "the second listener" 'gates	y	gate/y FAILED'
[ -z "$(ls "$T/state/runs/listeners")" ] || bad "a listener that ended left its heartbeat"
finding gates z "gate/z FAILED"; out=$("$dev/lane.py" listen 2>&1); has "a finding nobody heard" 'gates	z	'; hasnt "one heard before" 'gates	y	'

# The user is shown what stood 30 minutes with nobody listening, once, and never by --dry.
checked "$(hours 100)" "$setup"; rm -f "$T/shown"; watch; [ ! -e "$T/shown" ] || bad "shown at once: $(cat "$T/shown")"
stood() { python3 - <<'P'
import json, os
p = os.environ["T"] + "/state/lanes.json"
t = json.load(open(p))
for k, f in t["watch"]["open"].items(): f["since"] -= 1900 * k.startswith("due")
json.dump(t, open(p, "w"))
P
}
stood; "$dev/lane.py" watch --dry >/dev/null 2>&1; [ ! -e "$T/shown" ] || bad "shown by --dry"
"$dev/lane.py" listen >/dev/null 2>&1 & a=$!; until_ '[ -n "$(ls "$T/state/runs/listeners")" ]'; "$dev/lane.py" watch >/dev/null 2>&1; [ ! -e "$T/shown" ] || bad "shown though somebody listens"
kill $a; wait $a 2>/dev/null
watch; out=$(cat "$T/shown" 2>/dev/null); has "a check due, shown" 'the last was 4 d ago.*rock-solid: 1 finding, and nobody listens$'
watch; [ "$(wc -l <"$T/shown")" -eq 1 ] || bad "shown twice"

# The numbers of a check, and its line.
echo "2 findings" >"$T/report.md"
out=$("$dev/waits.py" 2>&1); has "the numbers" '^boxrun: 5 runs started; waited min median 15'
out=$("$dev/opscheck.py" checked "$T/report.md" 2>&1); has "a check's line" ' idle_shed_h='; watch; has "a check made" '^due\|workflow check\|cleared'
out=$("$dev/waits.py" 2>&1); has "the check before beside it" 'runs=[0-5]\(5\)'
[ $fail = 0 ] && echo "opscheck-selftest: ok"
exit $fail
