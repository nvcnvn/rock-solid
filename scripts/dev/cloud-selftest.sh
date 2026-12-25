#!/bin/bash
# cloud-selftest.sh: the daily tools as a cloud session's machine has them (RS_DEV_CLOUD=1), in a scratch checkout with gh stubbed and sleep cut
# to a tenth of a second: the ledger, one pass a minute for all who wait, 3 hosted jobs and gates first, cancels of its own runs only, where
# boxrun and tryrun send a run, cloud-push.sh, and what refuses. It runs on the Mac too.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/home" "$T/repo/scripts" "$T/repo/.github/workflows" "$T/hub"
unset RES_CPU RES_MEM_GB JOBS WORKERS BOXRUN_RUNNER RUNNER RS_DEV_MACHINES
export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/none GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null RS_DEV_CLOUD=1
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
fail=0
check() { [ "$2" = "$3" ] && echo "ok   $1" || { echo "FAIL $1: got '$2', want '$3'"; tail -8 "$T/out" 2>/dev/null; fail=1; }; }

check "Claude Code's variable is the sign" "$(env -u RS_DEV_CLOUD CLAUDE_CODE_REMOTE=true "$here/env.sh" | grep ^cloud=) $(env -u RS_DEV_CLOUD -u CLAUDE_CODE_REMOTE "$here/env.sh" | grep ^cloud=)" "cloud=1 cloud="

cp -R "$here" "$T/repo/scripts/dev"; cp "$here/../private-check.sh" "$here/../land.sh" "$here/../mac-runners.sh" "$T/repo/scripts/"
echo 'on: x' >"$T/repo/.github/workflows/try.yml"
cd "$T/repo" || exit
git init -q --bare -b main "$T/origin"; git init -q -b main .; git add -A; git commit -qm main; git remote add origin "$T/origin"; git push -q origin main; git fetch -q
git checkout -qb cloud/lane; echo a >a; git add a; git commit -qm a
dev=$T/repo/scripts/dev

# The ledger.
export RES_CPU=4 RES_MEM_GB=8
"$dev/env.sh" >/dev/null
res=$HOME/.claude/bin/res
check "this machine is the only one" "$(sed 's/^cloud self //' "$T/state/machines")" "4 8 - -"
free() { "$res" ls | sed -nE '1s/.*free ([0-9]+) cpu ([0-9]+) GB$/\1 \2/p'; }
held() { until [ "$(free)" = "$1" ]; do /bin/sleep 0.1; done; }
"$res" run --cpu 3 --mem 4 --name one -- bash -c 'trap "exit 7" TERM; while :; do /bin/sleep 0.1; done' & one=$!
held "1 4"
"$res" run --now --cpu 2 --mem 1 --name big -- true; check "what does not fit is refused with 75" $? 75
bash -c '"$0" run --now --cpu 1 --mem 1 --name small -- true; exit $?' "$res"; check "and keeps its place: a younger one waits behind it" $? 75
check "ls shows what runs and what waits, and no place of a caller that ended" "$("$res" ls | awk 'NR > 1 { print $1 $2 }' | paste -s -d' ' -)" "running3 waiting2"
"$res" run --now --cpu 9 --mem 1 -- true; check "more than the machine is refused" $? 75
kill $one; wait $one; check "a TERM reaches the command, whose exit code is kept" "$? $(free)" "7 4 8"
"$res" run --now --cpu 2 --mem 1 --name big -- bash -c 'exit 3'; check "the oldest of the line goes in" $? 3
"$res" run --cpu 2 --mem 1 --name orphan -- /bin/sleep 3 & orphan=$!
held "2 7"; kill -9 $orphan; wait $orphan 2>/dev/null
check "a killed ledger process frees nothing its command uses" "$(free)" "2 7"
held "4 8"

# What GitHub says: poll.py's pages from $T/hub/<name>, else none; each call a line of $T/calls. Run 900 is the one dispatched, over at once.
cat >"$T/bin/gh" <<'S'
#!/bin/bash
echo "$*" >>"$T/calls"
q=. all=("$@")
while [ $# -gt 0 ]; do case $1 in -q | --jq) q=$2 ;; branch=*) branch=${1#*=} ;; sha=*) sha=${1#*=} ;; esac; shift; done
[ ! -e "$T/refused" ] || { echo "gh: API rate limit exceeded (HTTP 403)" >&2; exit 1; }
[ ! -e "$T/dispatched" ] || read -r at branch sha <"$T/dispatched"
run900="{\"id\":900,\"path\":\".github/workflows/try.yml\",\"head_branch\":\"main\",\"display_title\":\"try ${branch:-} ${sha:-}\",\"status\":\"completed\",\"conclusion\":\"$(cat "$T/conclusion" 2>/dev/null || echo success)\",\"created_at\":\"9999\",\"run_started_at\":\"9999\"}"
case "${all[*]}" in
"api -i "*)
	printf 'HTTP/2.0 200 OK\r\nX-Ratelimit-Remaining: 4000\r\n\r\n'
	case "${all[*]}" in
	*pulls*) echo '[]' ;;
	*/jobs*) f=${all[*]}; f=${f#*runs/}; cat "$T/hub/${f%%/*}.jobs" 2>/dev/null || echo '{"total_count":0,"jobs":[]}' ;;
	*status=in_progress*) cat "$T/hub/runs" 2>/dev/null || echo '{"workflow_runs":[]}' ;;
	*status=*) echo '{"workflow_runs":[]}' ;;
	*) echo "{\"workflow_runs\":[$run900]}" ;;
	esac ;;
"workflow run "*) echo "0 $branch $sha" >"$T/dispatched" ;;
"run list "*) echo 900 ;;
"run view 900 --log") printf 'try (0)\tRun .ci/scripts/try-part.sh "$COMMAND"\t2026Z %s\n' "part 0 of 1: true" "its output" "part 0 of 1 passed" ;;
"run view "*) echo "try ${branch:-try/other}" ;;
"run cancel "*) echo "${all[2]}" >>"$T/cancels" ;;
*contents/*) printf '      sha:\n      runner:\n' ;;
*/jobs*) echo '{"jobs":[]}' ;;
*actions/runs/900*) echo "$run900" ;;
*) echo "gh stub: ${all[*]}" >&2; exit 2 ;;
esac
S
printf '#!/bin/bash\n[ ! -e "$T/forget" ] || rm -f "$RS_DEV_STATE/runs/hosted-claims.json"\nexec /bin/sleep 0.1\n' >"$T/bin/sleep"
chmod +x "$T/bin/"*
export PATH=$T/bin:$PATH
ago() { python3 -c 'import sys, time; print(time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() - 300)))'; }
# hub RUN...: what is under way; RUN is "id workflow branch job-name:status..."
hub() {
	local id wf br jobs j s=''
	rm -f "$T/hub/"* "$T/state/runs/"github.json* "$T/state/runs/"hosted-claims.json*
	for j; do
		read -r id wf br jobs <<<"$j"
		s="$s${s:+,}{\"id\":$id,\"path\":\".github/workflows/$wf.yml\",\"head_branch\":\"$br\",\"display_title\":\"$wf try/x s\",\"status\":\"in_progress\",\"created_at\":\"$(ago)\",\"run_started_at\":\"$(ago)\"}"
		tr ' ' '\n' <<<"$jobs" | jq -Rn --arg at "$(ago)" '[inputs | select(. != "") | split(":") | {name: .[0], status: .[1], labels: ["ubuntu-latest"], created_at: $at}] | {total_count: length, jobs: .}' >"$T/hub/$id.jobs"
	done
	echo "{\"workflow_runs\":[$s]}" >"$T/hub/runs"
	: >"$T/calls"
}

hub "1 gate gate/x test:in_progress"
for _ in 1 2 3 4 5 6 7 8; do (. "$dev/env.sh"; dev_github -r .left) >>"$T/lefts" & done; wait
check "8 who wait make one pass" "$(sort "$T/lefts" | uniq -c | xargs) $(grep -c 'actions/runs?per_page' "$T/calls") $(grep -cE 'runners|variables' "$T/calls")" "8 4000 1 0"
rm -f "$T/state/runs/github.json"*; touch "$T/refused"; : >"$T/calls"
for _ in 1 2 3; do (. "$dev/env.sh"; dev_github -r .left); done; check "a refused pass is not repeated within the minute" "$(wc -l <"$T/calls" | tr -d ' ')" 1
rm "$T/refused"

asks() { for _ in $(seq "$1"); do python3 "$dev/ci-supply.py" --hosted 1 & done | cut -d' ' -f1 | sort | uniq -c | xargs; }
hub "1 gate gate/x test:in_progress"; check "10 asks get 3 hosted jobs" "$(asks 10)" "7 no 3 yes"
hub "1 gate gate/x test:queued"; check "none while a gate's job waits" "$(asks 2)" "2 no"
printf '5\ttry\ttry/a\t2\t0\n' >"$T/state/runs/own-runs.tsv"
hub "5 try main a:in_progress b:queued"; check "its own jobs count" "$(asks 3)" "2 no 1 yes"
hub "6 try main a:in_progress b:queued"; check "another's do not" "$(asks 4)" "1 no 3 yes"
hub "7 sweep main $(printf 'c%s:in_progress ' $(seq 40))"; check "with every slot the sweep's it queues, and leaves the sweep alone" "$(python3 "$dev/ci-supply.py" --hosted 3 | cut -d' ' -f1-4)" "yes 0 0 0"

"$dev/cancel.sh" 6 test >"$T/out" 2>&1; check "cancel.sh leaves a run of another" "$? $(cat "$T/cancels" 2>/dev/null)" "2 "
echo "0 try/a s" >"$T/dispatched"
"$dev/cancel.sh" 5 test >"$T/out" 2>&1; check "and cancels its own" "$? $(cat "$T/cancels" 2>/dev/null)" "0 5"

# Where runs go.
export POLL_EACH=1
rm -f "$T/dispatched"; hub; "$dev/boxrun.sh" bash -c 'pwd; exit 4' >"$T/out" 2>&1 </dev/null
check "boxrun runs here first, in a worktree of its own" "$? $(grep -c "^$HOME/.cache/rock-solid/boxrun/" "$T/out") $(cut -f3,6 "$T/state/runs/boxrun-results.tsv" | tail -1) $(ls "$T/dispatched" 2>/dev/null)" "4 1 local	fail "
check "its log is kept" "$(grep -l '^boxrun: local' "$T/state/runs/logs/"*boxrun*.log | wc -l | tr -d ' ')" 1
"$res" run --cpu 4 --mem 8 --name full -- /bin/sleep 60 & full=$!
held "0 0"
BOXRUN_SPILL=1 "$dev/boxrun.sh" true >"$T/out" 2>&1 </dev/null
check "and goes to hosted while the machine is full" "$? $(cut -f3,6 "$T/state/runs/boxrun-results.tsv" | tail -1) $(cut -d' ' -f2 "$T/dispatched" | sed 's/-box-[0-9]*-.*//') $(tail -1 "$T/state/runs/own-runs.tsv" | cut -f1,2,4)" "0 hosted	pass try/cloud-lane$(! command -v flock >/dev/null || echo -box-1) 900	try	1"
kill $full; wait $full
echo cancelled >"$T/conclusion"; touch "$T/forget" # its slots count for 45 s
BOXRUN_HOSTED_RETRY=0 BOXRUN_SPILL=0 BOXRUN_RUNNER=hosted "$dev/boxrun.sh" true >"$T/out" 2>&1 </dev/null
check "a hosted run another hand cancels is placed again, twice" "$? $(grep -c 'cancelled by another hand' "$T/out")" "255 3"
rm "$T/conclusion"
BOXRUN_RUNNER=box "$dev/boxrun.sh" true >"$T/out" 2>&1 </dev/null; check "no other machine is in reach" "$? $(grep -c 'not in a cloud session' "$T/out")" "2 1"
rm -f "$T/dispatched"; "$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "tryrun's branch is named after this one" "$? $(cut -d' ' -f2 "$T/dispatched")" "0 try/cloud-lane"
check "and is deleted" "$(git ls-remote origin 'refs/heads/try/*')" ""
git -C "$T/origin" config receive.denyDeletes true
"$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "or, as GitHub has it here, said to stay" "$? $(grep -c 'try/cloud-lane stays at GitHub' "$T/out")" "0 1"
"$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "and is used again" "$? $(git ls-remote origin 'refs/heads/try/*' | wc -l | tr -d ' ')" "0 1"
if command -v flock >/dev/null; then
	rm -f "$T/state/runs/hosted-claims.json" "$T/dispatched"
	BOXRUN_RUNNER=hosted flock "$T/state/runs/box-name-1" "$dev/boxrun.sh" true >"$T/out" 2>&1 </dev/null
	check "a second hosted boxrun has a branch of its own" "$? $(cut -d' ' -f2 "$T/dispatched")" "0 try/cloud-lane-box-2"
fi
git checkout -q --detach
who() { (export RS_DEV_STATE=$T/$1; . "$dev/env.sh"; dev_who); }
check "with no branch, two machines on one commit have two names" "$(for m in state state2 state; do who $m; done | sort -u | wc -l | tr -d ' ') $(who state | grep -c "^cloud-$(git rev-parse --short HEAD)-[0-9a-f]*$")" "2 1"
git checkout -q cloud/lane
RUNNER=sys2 "$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "no self-hosted runner" $? 2

# A milestone's push.
"$dev/cloud-push.sh" >"$T/out" 2>&1; check "cloud-push sends the branch" "$? $(git ls-remote origin refs/heads/cloud/lane | cut -f1)" "0 $(git rev-parse HEAD)"
git commit -q --amend -m other; "$dev/cloud-push.sh" >"$T/out" 2>&1; check "and never forces" "$? $(git ls-remote origin refs/heads/cloud/lane | cut -f1)" "1 $(git rev-parse 'HEAD@{1}')"
git checkout -qb cloud/secret; printf -- '-----BEGIN %s KEY-----\n' PRIVATE >k; git add k; git commit -qm k
"$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor sends a private value" "$? $(git ls-remote origin refs/heads/cloud/secret)" "1 "
git checkout -q main; "$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor another branch" $? 2
for b in base-low briefs; do
	git checkout -qb cloud/$b main; "$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor the coordinator's cloud/$b" "$? $(git ls-remote origin refs/heads/cloud/$b)" "2 "
done
git checkout -qb cloud/mail main; GIT_AUTHOR_EMAIL=someone@''gmail.com git commit -q --allow-empty -m mail; "$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor a gmail address" "$? $(git ls-remote origin refs/heads/cloud/mail)" "1 "
git checkout -q main

# A worktree of this branch beside a main checkout from before these tools.
git init -q -b main "$T/old"; git -C "$T/old" commit -q --allow-empty -m old; git -C "$T/old" fetch -q "$T/repo" cloud/lane; git -C "$T/old" worktree add -q --detach "$T/new" FETCH_HEAD
(export HOME=$T/home2 RS_DEV_STATE=$T/state3; "$T/new/scripts/dev/env.sh" >"$T/out"; "$HOME/.claude/bin/res" run --now --cpu 1 --mem 1 -- true); check "the ledger works where the main checkout has none" "$? $(grep -c '^machine.cloud=self 4 8' "$T/out")" "0 1"

# pregate.sh's end, its log kept.
mkdir "$T/pre"; printf 'lint\t1\ttrue\tlint\ntest-a\t1\techo "boxrun: local (x) at 1"\ttest ./a\n' >"$T/pre/runs"
(. "$dev/env.sh"; dev_limit 20 bash -c 'set -euo pipefail; . "$0/env.sh"; dev_keep_log pregate; t=$T/pre logs=$T/pre ledger=$T/pre/ledger head=abc; . "$0/pregate-run.sh"' "$dev") >"$T/out" 2>&1
check "pregate ends, and its checks ran here" "$? $(awk '$4 == "ok" { print $1 $2 }' "$T/out" | paste -s -d' ' -)" "0 lintlocal test-alocal"

# The coordinator's.
: >"$T/calls"
while read -r c; do
	# shellcheck disable=SC2086 # a script and its arguments
	(cd scripts && ./$c) >"$T/out" 2>&1 </dev/null; check "refused: $c" "$? $(grep -c 'for the coordinator' "$T/out") $(wc -l <"$T/out" | tr -d ' ')" "2 1 1"
done <<'E2'
land.sh x
mac-runners.sh up
dev/land-after.sh x y z
dev/loops.sh
dev/preempt-loop.sh --act
dev/night-dispatch.sh
dev/rs-ci.sh up
dev/rs-test.sh up
dev/install.py agents
dev/preempt.py --act
dev/health.py
dev/next.py
dev/waits.py
dev/opscheck.py checked land.sh
dev/ci-supply.py --advice
dev/lane.py ship x --reviewed 1234567
dev/lane.py batch x y:1234567
dev/lane.py plan --go
dev/lane.py set x stage=review
dev/lane.py fetch cloud/x
dev/lane.py publish x
dev/lane.py restack x
E2
check "and asks GitHub nothing" "$(cat "$T/calls")" ""
[ $fail = 0 ] && echo "cloud-selftest: ok"
exit $fail
