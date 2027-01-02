#!/bin/bash
# poll-selftest.sh: poll.py's pass over a stubbed gh that keeps count, then the readers of its file: forty at once ask GitHub nothing.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/state/runs" "$T/hub/actions/runs"
export T RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/none GITHUB_REPOSITORY=o/r PATH=$T/bin:$PATH
fail=0
check() { [ "$2" = "$3" ] || { echo "FAIL $1: got '$2', want '$3'"; fail=1; }; }
# gh api -i answers repos/o/r/PATH from $T/hub/PATH with its checksum for a tag, 304 to that tag, 404 without the file. $T/bad: a path
# to refuse, or, with cut, to answer half of.
cat >"$T/bin/gh" <<'S'
#!/bin/bash
path=${!#} path=${path#repos/o/r/} tag=
echo "$path" >>"$T/calls"
[ "$3" != -H ] || tag=${4#If-None-Match: }
read -r bad how <"$T/bad" 2>/dev/null
f="$T/hub/$(tr '?&' '__' <<<"$path")"
answer() { printf 'HTTP/2.0 %s\r\nEtag: %s\r\nX-Ratelimit-Remaining: %s\r\nX-Ratelimit-Reset: 4102444800\r\n\r\n' "$1" "$2" "$(cat "$T/left" 2>/dev/null || echo 4000)"; }
{ [ "$path" != "$bad" ] && { [ ! -e "$T/bad-all" ] || [[ $path != */jobs* ]]; }; } || [ "$how" = cut ] || { answer "403 Forbidden" ""; echo 'gh: API rate limit exceeded (HTTP 403)' >&2; exit 1; }
[ -e "$f" ] || { answer "404 Not Found" ""; exit 1; }
etag="W/\"Ab$(cksum <"$f" | cut -d' ' -f1)\""
[ "$tag" != "$etag" ] || { echo 304 >>"$T/free"; answer "304 Not Modified" "$etag"; exit 1; }
answer "200 OK" "$etag"
if [ "$path" = "$bad" ]; then head -c 40 "$f"; else cat "$f"; fi
S
chmod +x "$T/bin/gh"
iso() { python3 -c 'import sys, time; print(time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() - float(sys.argv[1]))))' "$1"; }
# run ID WORKFLOW BRANCH STATUS SECONDS-OLD
run() { echo "{\"id\":$1,\"path\":\".github/workflows/$2.yml\",\"name\":\"$2\",\"display_title\":\"$2 $3 s\",\"event\":\"push\",\"head_branch\":\"$3\",\"head_sha\":\"s$1\",\"status\":\"$4\",\"conclusion\":null,\"created_at\":\"$(iso "$5")\",\"run_started_at\":\"$(iso "$5")\",\"noise\":1}"; }
list() { local f=$1; shift; (IFS=,; echo "{\"total_count\":$#,\"workflow_runs\":[$*]}") >"$T/hub/actions/runs_$f"; }
# jobs ID STATUS [HOW MANY [ON WHICH PAGE]]
jobs() { mkdir -p "$T/hub/actions/runs/$1"; jq -nc --argjson n "${3:-1}" --arg s "$2" --argjson p "${4:-1}" '{total_count: $n, jobs: [range(($p - 1) * 100; [$p * 100, $n] | min) | {id: ., run_id: 1, name: "j\(.)", status: $s, conclusion: null, labels: ["ubuntu-latest"], created_at: "2026-12-22T00:00:00Z", started_at: null, completed_at: null, steps: []}]}' \
	>"$T/hub/actions/runs/$1/jobs_per_page=50_page=${4:-1}"; }
pass() { : >"$T/calls"; : >"$T/free"; python3 -c 'import sys; sys.path.insert(0, sys.argv[1]); import poll, os
try: poll.poll({"state": os.environ["RS_DEV_STATE"], "repo": "o/r"})
except poll.Refused as e: print("refused:", e)' "$here"; }
asked() { echo "$(wc -l <"$T/calls" | tr -d ' ') $(wc -l <"$T/free" | tr -d ' ')"; }
G=$T/state/runs/github.json
gate=$(run 5 gate gate/a in_progress 600) try=$(run 6 try try/x-box-1 in_progress 300) dead=$(run 2 try main queued 900000)
list status=queued_per_page=100 "$dead"; list status=in_progress_per_page=100 "$gate" "$try"
mv "$T/hub/actions/runs_status=queued_per_page=100" "$T/hub/actions/x"; mv "$T/hub/actions/x" "$T/hub/actions/runs_status=queued_per_page=100"
list status=pending_per_page=100 "$(run 1 sweep main pending 7200)"; jobs 1 x 0
list per_page=100 "$try" "$gate" "$(run 4 gate gate/old completed 400000)"
jobs 5 queued 130 1; jobs 5 queued 130 2; jobs 6 in_progress; jobs 2 x 0
echo '{"runners":[{"id":1,"name":"r","status":"online","busy":false,"labels":[{"name":"sys2"}]}]}' >"$T/hub/actions/runners_per_page=100"
echo '[{"head":{"ref":"pr1"}}]' >"$T/hub/pulls_state=open_per_page=100"

check "a first pass" "$(pass) $(asked) $(jq -r '"\([.runs[].id] | join(" ")) | \(.jobs["5"] | length) \(.jobs["6"][0].labels[0]) \(.runners[0].labels[0].name) \(.pulls[0]) [\(.mac_runners)] \(.left)"' "$G")" \
	" 12 0 6 5 4 1 | 130 ubuntu-latest sys2 pr1 [] 4000"
check "a pass when nothing changed costs one request, the missing variable" "$(pass) $(asked) $(jq -c '[.hours[][]] | [.[0], .[1]]' "$G")" " 11 10 [13,10]"
jobs 6 completed; list status=in_progress_per_page=100 "$gate"; list per_page=100 "$(run 6 try try/x-box-1 completed 300)"
check "a gate run off the newest list is kept, a run that ended loses its jobs" "$(pass)$(jq -r '"\([.runs[] | "\(.id):\(.status)"] | join(" ")) \(.jobs | keys | join(","))"' "$G")" "6:completed 5:in_progress 1:pending 1,2,5"
list status=in_progress_per_page=100; run 5 gate gate/a completed 600 >"$T/hub/actions/runs/5.x"; rm -rf "$T/hub/actions/runs/5"; mv "$T/hub/actions/runs/5.x" "$T/hub/actions/runs/5"
check "a gate that ended off the list is asked for by itself, once" "$(pass)$(grep -c 'runs/5$' "$T/calls") $(jq -r '.runs[] | select(.id == 5).status' "$G") $(pass)$(grep -c 'runs/5$' "$T/calls")" "1 completed 0"

# A nightly of main runs for hours and ends off the newest list: how it ended is asked for once, and kept for opscheck.py's red.
list status=in_progress_per_page=100 "$(run 8 conform main in_progress 20000)"; jobs 8 in_progress; pass >/dev/null
list status=in_progress_per_page=100; run 8 conform main completed 20000 | jq -c '.conclusion = "failure"' >"$T/hub/actions/runs/8.x"; rm -rf "$T/hub/actions/runs/8"; mv "$T/hub/actions/runs/8.x" "$T/hub/actions/runs/8"
check "a nightly that ended off the list is asked for by itself, once, and kept" "$(pass)$(grep -c 'runs/8$' "$T/calls") $(pass)$(grep -c 'runs/8$' "$T/calls") $(jq -r '.runs[] | select(.id == 8) | "\(.status) \(.conclusion)"' "$G")" "1 0 completed failure"
list status=in_progress_per_page=100 "$(run 9 conform main in_progress 20000)"; jobs 9 in_progress; pass >/dev/null
list status=in_progress_per_page=100; echo "actions/runs/9 refuse" >"$T/bad"; at=$(jq .at "$G")
check "one run that GitHub refuses to show stops no pass, and stays as it was" "$(pass)$(jq --argjson at "$at" -r '"\(.at > $at) \(.runs[] | select(.id == 9) | .status)"' "$G")" "true in_progress"
rm "$T/bad"; pass >/dev/null

# A rerun: which jobs failed before it, by their attempt; of a first attempt nothing is asked, and those that passed or still run are not named.
rm -rf "$T/hub/actions/runs/5"; list status=in_progress_per_page=100 "$(run 5 gate gate/a queued 600 | jq -c '.run_attempt = 2')"; jobs 5 x 0
jq -nc '{total_count: 4, jobs: [["kills", "failure", 1], ["posix", "success", 1], ["late", "failure", 2], ["slow", "timed_out", 1]] | map({name: .[0], conclusion: .[1], run_attempt: .[2]})}' >"$T/hub/actions/runs/5/jobs_per_page=50_page=1_filter=all"
check "a rerun's failed jobs" "$(pass)$(jq -c '[.failed_before, .jobs["5"]]' "$G") $(grep -c filter=all "$T/calls")" '[{"5":[["kills",1],["slow",1]]},[]] 1'
echo "actions/runs/5/jobs?per_page=50&page=1&filter=all refuse" >"$T/bad"
check "that list refused stops nobody, and the last one stands" "$(pass)$(jq -c '[.failed_before, .at == (.jobs_at["5"])]' "$G")" '[{"5":[["kills",1],["slow",1]]},true]'; rm "$T/bad"
rm -rf "$T/hub/actions/runs/5"; jobs 5 queued

# A part refused, or cut short, is no pass: the file stays as it was, and says why once it is old.
list status=in_progress_per_page=100 "$gate"; jobs 7 queued; list status=queued_per_page=100 "$(run 7 try try/y queued 60)"
was=$(cat "$G")
for how in refuse cut; do
	echo "actions/runs/7/jobs?per_page=50&page=1 $how" >"$T/bad"; rm -rf "$T/hub/actions/runs/5"; jobs 5 queued
	check "a job list that GitHub answers with $how" "$(pass | cut -c1-32) $([ "$(cat "$G")" = "$was" ] && echo kept)" "refused: actions/runs/7/jobs?per kept"
done
rm "$T/bad"; pass >/dev/null
jobs 7 in_progress; echo "actions/runs/5/jobs?per_page=50&page=1 refuse" >"$T/bad"
check "one run's refused job list leaves its last one, and the pass goes on" "$(pass) $(jq -r '"\(.jobs["5"][0].status) \(.jobs["7"][0].status) \(.jobs_at["5"] < .at) \(.jobs_at["7"] == .at)"' "$G")" " queued in_progress true true"
touch "$T/bad-all"; was=$(cat "$G"); check "two refused stop it" "$(pass | cut -c1-21) $([ "$(cat "$G")" = "$was" ] && echo kept)" "refused: actions/runs kept"; rm "$T/bad" "$T/bad-all"
echo 100 >"$T/left"; pass >/dev/null; check "the last requests are left to others" "$(pass | cut -c1-32) $(asked)" "refused: 100 requests left until 0 0"
jq '.at = now - 370' "$G" >"$T/x"; mv "$T/x" "$G"; : >"$T/calls"
check "a reader of an old file" "$("$here/ci-supply.py" --hosted 1 2>&1 | sed 's/until.*//')" "ci-supply: runs/github.json is 6 min old: $(cut -c1-5 "$G.err") 100 requests left "
rm "$T/left" "$G.state"; pass >/dev/null

# Forty waiters at one moment, and the watchdog's and gate-plan's looks: nobody asks but the poller.
: >"$T/calls"
for _ in $(seq 20); do
	python3 "$here/ci-supply.py" --hosted 1 >>"$T/out" 2>&1 &
	bash -c '. "$1/ghrun.sh"; ghrun_status 5; echo "status $run_status"' x "$here" >>"$T/out" 2>&1 &
done
wait
check "forty waiters" "$(grep -cE '^(yes|no) ' "$T/out") $(grep -c 'status in_progress' "$T/out") $(cat "$T/calls")" "20 20 "
check "the gate plan's free runners" "$(cd "$here/../.." && GH_SNAPSHOT=$G GH_REPO=o/r SYS2_ONLINE=yes SYS2_LOAD=1 scripts/gate-plan.sh --self-hosted | cut -d' ' -f1-3) $(cat "$T/calls")" "rs-mac 0 sys2 "
[ $fail = 0 ] && echo "poll-selftest: ok"
exit $fail
