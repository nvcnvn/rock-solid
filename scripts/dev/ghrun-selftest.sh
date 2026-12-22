#!/bin/bash
# ghrun-selftest.sh: what ghrun.sh's waiters ask GitHub and make of its answers, then boxrun.sh, tryrun.sh and land-after.sh whole, in a
# scratch checkout with gh, sleep and the clock stubbed: no request, push or cancel leaves the machine, and an hour's wait takes a second.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/state/runs" "$T/home/.claude/bin" "$T/repo/scripts" "$T/repo/.github/workflows"
export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/none GITHUB_REPOSITORY=o/r GHRUN_CANCEL_LOG=$T/cancelled.log GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
fail=0
check() { [ "$2" = "$3" ] || { echo "FAIL $1: got '$2', want '$3'"; fail=1; }; }

# The clock is a file: date reads it, sleep moves it on and runs $T/onsleep.
cat >"$T/bin/date" <<'S'
#!/bin/bash
[ "$*" != +%s ] || exec cat "$T/clock"
exec /bin/date "$@"
S
cat >"$T/bin/sleep" <<'S'
#!/bin/bash
echo $(($(cat "$T/clock") + $1)) >"$T/clock"
[ ! -e "$T/onsleep" ] || . "$T/onsleep"
S
# gh: each call is a line of $T/calls. $T/mode: refused (403), third0 to third2 (every third call refused, from that one), cut (a body that ends early),
# empty, none (no runs), hang. Runs are $T/runs/<id>, the API's fields; run 900 is the dispatched one, queued until QUEUED
# seconds after the dispatch and ended ENDS after it.
cat >"$T/bin/gh" <<'S'
#!/bin/bash
echo "$*" >>"$T/calls"
mode=$(cat "$T/mode" 2>/dev/null)
[[ $mode != third* ]] || (($(wc -l <"$T/calls") % 3 != ${mode#third})) || mode=refused
[ "$mode" != hang ] || { touch "$T/hanging"; exec /bin/sleep 20; }
if [ "$mode" = refused ]; then
	echo '{"message":"API rate limit exceeded for user ID 1.","status":"403"}'
	echo 'gh: API rate limit exceeded for user ID 1. (HTTP 403)' >&2; exit 1
fi
if [ -e "$T/dispatched" ]; then
	read -r at branch sha <"$T/dispatched"
	s=queued c=null
	t=$(($(cat "$T/clock") - at))
	((t < QUEUED)) || s=in_progress
	((t < ENDS)) || { s=completed; c=\"$(cat "$T/conclusion")\"; }
	echo "{\"id\":900,\"path\":\".github/workflows/try.yml\",\"head_branch\":\"main\",\"display_title\":\"try $branch $sha\",\"head_sha\":\"m\",\"status\":\"$s\",\"conclusion\":$c}" >"$T/runs/900"
	echo "{\"jobs\":[{\"name\":\"try (0)\",\"status\":\"$s\",\"conclusion\":$c,\"started_at\":\"2026-12-17T08:00:00Z\",\"completed_at\":\"2026-12-17T08:15:00Z\",\"steps\":[]}]}" >"$T/runs/900.jobs"
fi
q=. args="$*" wf='' ref='' sha='' br='' all=("$@")
while [ $# -gt 0 ]; do case $1 in -q | --jq) q=$2 ;; --workflow) wf=$2 ;; --commit) sha=$2 ;; --branch) br=$2 ;; branch=*) ref=${1#*=} ;; sha=*) sha=${1#*=} ;; esac; shift; done
all_runs() { local f; for f in $(ls "$T/runs" | grep -v jobs | sort -rn); do cat "$T/runs/$f"; done; }
# As gh run list and view name the fields.
cli='{databaseId: .id, status, conclusion, headSha: .head_sha, headBranch: .head_branch, displayTitle: .display_title, createdAt: "9999", startedAt: "9999", workflowName: (.path | split("/")[-1] | rtrimstr(".yml"))}'
case "$args" in
"api repos/o/r/actions/runs?per_page=100"*)
	[ "$mode" != empty ] || exit 0
	[ "$mode" != none ] || { echo '{"total_count":0,"workflow_runs":[]}'; exit 0; }
	[ "$mode" != cut ] || { echo '{"total_count":2,"workflow_runs":[{"id":900,"status":"completed","concl'; exit 0; }
	all_runs | jq -s '{workflow_runs: .[:100]}' ;;
*actions/runs/*/jobs*) id=${args#*runs/}; jq -r "$q" "$T/runs/${id%%/*}.jobs" ;;
"api repos/o/r/actions/runs/"*)
	id=${args#*runs/}; id=${id%% *}
	[ -e "$T/runs/$id" ] || { echo '{"message":"Not Found","status":"404"}'; echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
	jq -r "$q" "$T/runs/$id" ;;
*actions/runners*) echo '{"runners":[]}' ;;
*contents/*) printf '      sha:\n      runner:\n' ;;
"workflow run "*) echo "$(cat "$T/clock") $ref $sha" >"$T/dispatched" ;;
"run list "*) all_runs | jq -s --arg wf "$wf" --arg sha "$sha" --arg br "$br" "[.[] | select((.path | endswith(\$wf)) and (\$sha == \"\" or .head_sha == \$sha) and (\$br == \"\" or .head_branch == \$br)) | $cli]" | jq -r "$q" ;;
"run view "*--log*) printf 'try (0)\tRun eval x\t2026Z part 0 of 1: x\ntry (0)\tRun eval x\t2026Z the output\n' ;;
"run view "*) [ -e "$T/runs/${all[2]}" ] || exit 1; jq -s ".[0] as \$j | .[1] | $cli + {url: \"u\", jobs: \$j.jobs}" "$T/runs/${all[2]}.jobs" "$T/runs/${all[2]}" | jq -r "$q" ;;
"run cancel "*) echo "${all[2]}" >>"$T/cancels" ;;
*) echo "gh stub: $args" >&2; exit 2 ;;
esac
S
chmod +x "$T/bin/"*
export PATH=$T/bin:$PATH QUEUED=120 ENDS=300
reset() { rm -rf "$T/runs" "$T/calls" "$T/mode" "$T/dispatched" "$T/onsleep" "$T/cancels" "$T/hanging" "$T/state"; mkdir -p "$T/runs" "$T/state/runs"; echo 1000000 >"$T/clock"; echo success >"$T/conclusion"; : >"$T/calls"; }
run() { echo "{\"id\":$1,\"path\":\".github/workflows/$2.yml\",\"head_branch\":\"$3\",\"display_title\":\"${6:-x}\",\"head_sha\":\"$4\",\"status\":\"${5%:*}\",\"conclusion\":\"${5#*:}\"}" >"$T/runs/$1"; }
pass() { echo $(($(cat "$T/clock") + $1)) >"$T/clock"; }
lists() { grep -c 'runs?per_page=100' "$T/calls"; }
reset
. "$here/ghrun.sh"

# Two runs of 2026-12-10: a gate whose failed job cancelled the rest, and a try run dispatched from main.
run 48475987829 gate gate/slotrot-f87cbd m completed:cancelled
echo '{"jobs":[{"name":"test (rest)","conclusion":"cancelled"},{"name":"gate","conclusion":"failure"}]}' | jq '.jobs[] += {started_at: "2026-12-17T08:00:00Z", completed_at: null}' >"$T/runs/48475987829.jobs"
run 48479738391 try main m in_progress: "try try/imagesrc-sw10 464f140f127ce8bd4266fb7a2174f693fa6817f2"
echo '{"jobs":[]}' >"$T/runs/48479738391.jobs"
ghrun_wait 48475987829 >"$T/out"
check "conclusion of a gate a failed job cancelled" "$conclusion" failure
check "its jobs" "$(tail -1 "$T/out")" "gate failure 0 min"
ghrun_cancel 48479738391 try try/imagesrc-sw9 test 2>/dev/null
ghrun_cancel 48475987829 sweep main test 2>/dev/null
ghrun_cancel 1 try try/x test 2>/dev/null
check "another branch's, another workflow's and an unreadable run are left" "$(cat "$T/cancels" 2>/dev/null)" ""
ghrun_cancel 48479738391 try try/imagesrc-sw10 "selftest"
check "try run on its branch" "$(cat "$T/cancels" 2>/dev/null)" 48479738391
check "cancel logged" "$(cut -d' ' -f2- "$GHRUN_CANCEL_LOG")" "ghrun-selftest: cancelled run 48479738391 try try/imagesrc-sw10: selftest"

# 12 waiters, each looking every 30 s at the same moment, for 10 minutes: a request a minute in all.
reset
for i in 1 2 3 4 5 6 7 8 9 10 11 12; do run $((100 + i)) try main m in_progress:; done
for _ in $(seq 20); do
	for i in 1 2 3 4 5 6 7 8 9 10 11 12; do (ghrun_status $((100 + i)); echo "$run_status" >>"$T/seen") & done
	wait; pass 30
done
check "requests of 12 waiters in 10 minutes" "$(lists) $(wc -l <"$T/calls" | tr -d ' ')" "10 10"
check "what they read after the first moment" "$(tail -n +13 "$T/seen" | sort | uniq -c | xargs)" "228 in_progress"

# A waiter killed while it holds the lock and gh hangs: the next one asks.
reset; run 101 try main m in_progress:
echo hang >"$T/mode"
perl -e 'setpgrp; exec @ARGV' bash -c '. "$1/ghrun.sh"; ghrun_status 101' x "$here" & w=$!
while [ ! -e "$T/hanging" ]; do /bin/sleep 0.1; done
ghrun_refresh; check "one asks while it holds the lock" "$(lists)" 1
kill -9 -$w; wait $w 2>/dev/null
rm "$T/mode"; pass 61
ghrun_status 101; check "after a killed waiter" "$? $run_status" "0 in_progress"

# Refused for 5 minutes: the file stays, then stops counting as an answer; it is said once, and the requests stay one a minute.
echo refused >"$T/mode"; : >"$T/calls"; was=$(cat "$ghrun_runs"); : >"$T/err"
for _ in $(seq 10); do pass 30; ghrun_status 101 2>>"$T/err"; done
check "refused for 5 minutes" "$? ${run_status:-none} $(lists) $(wc -l <"$T/err" | tr -d ' ')" "1 none 5 1"
check "a refusal leaves the file" "$(cat "$ghrun_runs")" "$was"
rm "$T/mode"; run 101 try main m completed:success; pass 60; ghrun_status 101
check "answered again" "$? $run_status" "0 completed"
for m in cut empty none; do
	was=$(cat "$ghrun_runs"); echo $m >"$T/mode"; pass 61; ghrun_refresh
	check "an answer that is $m" "$(cat "$ghrun_runs")" "$was"; rm "$T/mode"
done

# A run off the list is asked for by itself, every 2 minutes; one GitHub does not have is gone; one newer than the list waits for the next.
reset; for i in $(seq 200 299); do run $i try main m completed:success; done; run 150 models main m in_progress:
for _ in $(seq 20); do ghrun_status 150 && echo "$run_status" >>"$T/off"; pass 30; done
check "a run off the list" "$(sort "$T/off" | uniq -c | xargs) $(grep -c 'runs/150' "$T/calls") $(lists)" "5 in_progress 5 10"
pass 120; ghrun_status 140; check "a run GitHub does not have" $? 2
run 300 try main m queued:; ghrun_status 300; check "a run newer than the list" $? 1
pass 60; ghrun_status 300; check "a run newer than the list, a minute later" "$? $run_status" "0 queued"

# preempt.py's rerun: the list still says cancelled when the hold is lifted.
reset; run 101 try main m completed:cancelled; echo '{"jobs":[]}' >"$T/runs/101.jobs"; mkdir -p "$T/state/runs/preempt-held"; touch "$T/state/runs/preempt-held/101"
ghrun_refresh; run 101 try main m in_progress:; rm "$T/state/runs/preempt-held/101"
echo '(($(cat "$T/clock") < 1000300)) || sed -i.bak "s/in_progress/completed/; s/\"conclusion\":\"\"/\"conclusion\":\"success\"/" "$T/runs/101"; rm -f "$T/runs/"*.bak' >"$T/onsleep"
ghrun_wait 101; check "a run rerun after the list was read" "$conclusion" success
# A held run is waited through until its rerun ends, by a waiter that gives up on a held run too once preempt.py has taken the
# hold to rerun it (<id>.rerun).
for c in "102 102" "103 103.rerun give-up"; do
	read -r id hold up <<<"$c"
	reset; run "$id" try main m completed:cancelled; echo '{"jobs":[]}' >"$T/runs/$id.jobs"; mkdir -p "$T/state/runs/preempt-held"; touch "$T/state/runs/preempt-held/$hold"
	echo "(( \$(cat \"\$T/clock\") < 1000300 )) || { rm -f \"\$T/state/runs/preempt-held/$hold\"; sed -i.bak s/cancelled/success/ \"\$T/runs/$id\"; }" >"$T/onsleep"
	rc=0; ghrun_wait "$id" $up >/dev/null || rc=$?
	check "a held run, waited on ${up:-without give-up}" "$rc $conclusion" "0 success"
done

# The scripts whole, in a checkout of their own.
cp -R "$here" "$T/repo/scripts/dev"; echo 'on: x' >"$T/repo/.github/workflows/try.yml"; printf '#!/bin/bash\nexit 0\n' >"$T/repo/scripts/gate-plan.sh"
# The real land.sh asks by itself; this one is refused as often as $T/landfail has lines.
cat >"$T/repo/scripts/land.sh" <<'S'
#!/bin/bash
[ ! -s "$T/landfail" ] || { sed -i.bak 1d "$T/landfail"; echo "HTTP 403: API rate limit exceeded"; exit 1; }
echo "land.sh: main is x"
S
chmod +x "$T/repo/scripts/"*.sh
cd "$T/repo" || exit
git init -q --bare -b main "$T/origin"; git init -q -b main .; git add -A; git commit -qm main; git remote add origin "$T/origin"; git push -q origin main
git checkout -qb lane; echo a >a; git add a; git commit -qm base; base=$(git rev-parse HEAD); echo b >a; git commit -qam top; git push -q origin lane:gate/top
box() { BOXRUN_RUNNER=hosted scripts/dev/boxrun.sh true >"$T/out" 2>&1 </dev/null; }
for c in success:0:pass: success:0:pass:third0 failure:1:fail:third1 cancelled:255:lost:third2; do
	IFS=: read -r c rc word m <<<"$c"
	reset; echo $c >"$T/conclusion"; echo "$m" >"$T/mode"
	box; check "a hosted boxrun that ends $c, refused: ${m:-no}" "$? $(grep -c '^the output$' "$T/out") $(tail -1 "$T/state/runs/boxrun-results.tsv" | cut -f6)" "$rc 1 $word"
	reset; echo $c >"$T/conclusion"; echo "$m" >"$T/mode"
	RUNNER=hosted scripts/dev/tryrun.sh true >"$T/out" 2>&1 </dev/null; check "a tryrun that ends $c, refused: ${m:-no}" $? $rc
done
# First come, first served: an older tryrun in the line holds back a tryrun, and a boxrun from hosted, until it is gone; one whose process
# is gone, or a younger one, holds back nobody.
/bin/sleep 100 & old=$!; (:) & dead=$!; wait $dead
for c in "$old 1000000 300" "$dead 1000000 0" "$old 1000002 0"; do
	read -r pid at waits <<<"$c"
	for what in try box; do
		reset; pass 1; mkdir -p "$T/state/runs/try-line"; echo "3 hosted" >"$T/state/runs/try-line/$at-$pid"
		echo '(($(cat "$T/clock") < 1000300)) || rm -f "$T/state/runs/try-line/"*-'"$old" >"$T/onsleep"
		if [ $what = try ]; then RUNNER=hosted scripts/dev/tryrun.sh true >"$T/out" 2>&1 </dev/null; else box; fi
		check "a $what run behind the line's $c" "$? $(($(cut -d' ' -f1 "$T/dispatched") - 1000000 >= waits && $(cut -d' ' -f1 "$T/dispatched") - 1000000 <= waits + 120))" "0 1"
	done
done
kill $old; wait $old 2>/dev/null
check "a tryrun leaves the line" "$(find "$T/state/runs/try-line" -type f ! -name "*-$old")" ""

reset; QUEUED=600 ENDS=1500 box; check "calls of a hosted boxrun, 10 minutes queued and 15 running: the list, and the rest" "$(lists) $(grep -vc 'runs?per_page=100$' "$T/calls")" "26 8"

la() { scripts/dev/land-after.sh top x "$base" >"$T/out" 2>&1 </dev/null; }
reset; echo refused >"$T/mode"; yes | head -2 >"$T/landfail"; run 77 gate gate/base "$base" in_progress:
echo '(($(cat "$T/clock") < 1000600)) || git -C "$T/repo" push -q origin '"$base"':main 2>/dev/null' >"$T/onsleep"
la; check "land-after refused for 10 minutes, then land.sh refused twice" "$? $(grep -c 'failed' "$T/out") $(tail -1 "$T/out" | cut -c1-5)" "0 0 main="
git push -qf origin main
for m in "" third0 third1 third2; do
	reset; echo "$m" >"$T/mode"; run 77 gate gate/base "$base" completed:cancelled; run 78 gate gate/top "$(git rev-parse HEAD)" in_progress:
	echo '{"jobs":[{"name":"test","steps":[{"name":"t","conclusion":"failure"}]}]}' >"$T/runs/77.jobs"; run 76 gate gate/base "$base" completed:success
	la; check "land-after, its base failed, refused: ${m:-no}" "$? $(grep -c 'failed its gate (run 77)' "$T/out")" "1 1"
	[ -n "$m" ] || check "land-after cancels its own gate's run" "$(cat "$T/cancels")" 78
done

[ $fail = 0 ] && echo "ghrun-selftest: ok" || cat "$T/out"
exit $fail
