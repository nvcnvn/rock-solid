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
unset JOBS # boxrun.sh sets it, and tryrun.sh splits a run by it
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
(($(cat "$T/clock") - $(cat "$T/polled" 2>/dev/null || echo 0) < 60)) || polled
S
# polled: a pass of poll.py, whose own test is poll-selftest.sh: it writes what GitHub says now, unless refused. sleep calls it each minute.
# The clock starts at the true time, at each reset again, as the Python tools read that and call a file of 3 minutes ago old.
polled() {
	cat "$T/clock" >"$T/polled"
	[ "$(cat "$T/mode" 2>/dev/null)" != refused ] || { echo "API rate limit exceeded" >"$T/state/runs/github.json.err"; return; }
	gh pass >/dev/null 2>&1
	# shellcheck disable=SC2046 # the files have plain names
	jq -n --argjson at "$(cat "$T/clock")" --slurpfile fb <(cat "$T/before" 2>/dev/null || echo '{}') --slurpfile r <(cat "$T/runners" 2>/dev/null || echo '{"runners": []}') '($at | todate) as $now
		| [inputs | {f: (input_filename | split("/")[-1]), v: .}] as $all | {at: $at, runners: $r[0].runners, pulls: [], mac_runners: "2@1", failed_before: $fb[0], left: 4000, reset: 0, hours: {},
		runs: ([$all[] | select(.f | endswith(".jobs") | not).v] | sort_by(-.id)[:100] | map({event: "x", created_at: $now, run_started_at: $now} + .)),
		jobs: ([$all[] | select(.f | endswith(".jobs")) | {key: .f[:-5], value: [.v.jobs[] | {labels: ["ubuntu-latest"], created_at: "2026-12-17T08:00:00Z"} + .]}] | from_entries)}' \
		/dev/null $(find "$T/runs" -type f ! -name '*.bak') >"$T/state/runs/github.json"
}
export -f polled
# gh: each call but a pass is a line of $T/calls. $T/mode: refused (403), third0 to third2 (every third call refused, from that one), cut (a body that ends early),
# Runs are $T/runs/<id>, the API's fields; run 900 is the dispatched one, queued until QUEUED
# seconds after the dispatch and ended ENDS after it.
cat >"$T/bin/gh" <<'S'
#!/bin/bash
[ "$1" = pass ] || echo "$*" >>"$T/calls"
mode=$(cat "$T/mode" 2>/dev/null)
[ "$1" != pass ] || mode=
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
*actions/jobs/*/logs) printf '2026-12-17T08:00:00.1Z FAIL internal/a TestB over 9 seeds from 5: go test ./internal/a -seed 7\n' ;;
*actions/runs/*/jobs*) id=${args#*runs/}; jq -r "$q" "$T/runs/${id%%/*}.jobs" ;;
"api repos/o/r/actions/runs/"*)
	id=${args#*runs/}; id=${id%% *}
	[ -e "$T/runs/$id" ] || { echo '{"message":"Not Found","status":"404"}'; echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
	jq -r "$q" "$T/runs/$id" ;;
*actions/runners*) echo '{"runners":[]}' ;;
*contents/*) printf '      sha:\n      runner:\n' ;;
"workflow run "*) [ ! -e "$T/ondispatch" ] || kill "$(cat "$T/ondispatch")"; echo "$args" >>"$T/ran"; echo "$(cat "$T/clock") $ref $sha" >"$T/dispatched" ;;
"run list "*) all_runs | jq -s --arg wf "$wf" --arg sha "$sha" --arg br "$br" "[.[] | select((.path | endswith(\$wf)) and (\$sha == \"\" or .head_sha == \$sha) and (\$br == \"\" or .head_branch == \$br)) | $cli]" | jq -r "$q" ;;
"run view "*--log*) printf 'try (0)\tRun eval x\t2026Z %s\n' "part 0 of 1: x" "the output"
	[ "$(cat "$T/conclusion")" != success ] || printf 'try (0)\tRun eval x\t2026Z part 0 of 1 passed\n' ;;
"run view "*) [ -e "$T/runs/${all[2]}" ] || exit 1; jq -s ".[0] as \$j | .[1] | $cli + {url: \"u\", jobs: \$j.jobs}" "$T/runs/${all[2]}.jobs" "$T/runs/${all[2]}" | jq -r "$q" ;;
"run cancel "*) echo "${all[2]}" >>"$T/cancels" ;;
*) echo "gh stub: $args" >&2; exit 2 ;;
esac
S
chmod +x "$T/bin/"*
export PATH=$T/bin:$PATH QUEUED=120 ENDS=300
export C0
# No lane.py runs here, whatever this machine or the test beside this one does: ci-supply.py halves the cap for one that ships.
printf '#!/bin/bash\nexit 1\n' >"$T/bin/pgrep"; chmod +x "$T/bin/pgrep"
reset() { C0=$(/bin/date +%s); rm -rf "$T/runs" "$T/calls" "$T/mode" "$T/dispatched" "$T/onsleep" "$T/cancels" "$T/hanging" "$T/state"; mkdir -p "$T/runs" "$T/state/runs"; echo $C0 >"$T/clock"; rm -f "$T/polled"; echo success >"$T/conclusion"; : >"$T/calls"; }
run() { echo "{\"id\":$1,\"path\":\".github/workflows/$2.yml\",\"head_branch\":\"$3\",\"display_title\":\"${6:-x}\",\"head_sha\":\"$4\",\"status\":\"${5%:*}\",\"conclusion\":\"${5#*:}\"}" >"$T/runs/$1"; }
pass() { echo $(($(cat "$T/clock") + $1)) >"$T/clock"; }
reset
. "$here/ghrun.sh"

# Two runs of 2026-12-10: a gate whose failed job cancelled the rest, and a try run dispatched from main.
run 48475987829 gate gate/slotrot-f87cbd m completed:cancelled
echo '{"jobs":[{"name":"test (rest)","conclusion":"cancelled"},{"name":"gate","conclusion":"failure"}]}' | jq '.jobs[] += {started_at: "2026-12-17T08:00:00Z", completed_at: null}' >"$T/runs/48475987829.jobs"
run 48479738391 try main m in_progress: "try try/imagesrc-sw10 464f140f127ce8bd4266fb7a2174f693fa6817f2"
echo '{"jobs":[]}' >"$T/runs/48479738391.jobs"
polled; ghrun_wait 48475987829 >"$T/out"
check "conclusion of a gate a failed job cancelled" "$conclusion" failure
check "its jobs" "$(tail -1 "$T/out")" "gate failure 0 min"
ghrun_cancel 48479738391 try try/imagesrc-sw9 test 2>/dev/null
ghrun_cancel 48475987829 sweep main test 2>/dev/null
ghrun_cancel 1 try try/x test 2>/dev/null
check "another branch's, another workflow's and an unreadable run are left" "$(cat "$T/cancels" 2>/dev/null)" ""
ghrun_cancel 48479738391 try try/imagesrc-sw10 "selftest"
check "try run on its branch" "$(cat "$T/cancels" 2>/dev/null)" 48479738391
check "cancel logged" "$(cut -d' ' -f2- "$GHRUN_CANCEL_LOG")" "ghrun-selftest: cancelled run 48479738391 try try/imagesrc-sw10: selftest"

# 12 waiters, each looking every 30 s for 10 minutes, ask GitHub nothing.
reset; for i in 1 2 3 4 5 6 7 8 9 10 11 12; do run $((100 + i)) try main m in_progress:; done; polled
for _ in $(seq 20); do
	for i in 1 2 3 4 5 6 7 8 9 10 11 12; do (ghrun_status $((100 + i)); echo "$run_status" >>"$T/seen") & done
	wait; sleep 30
done
check "requests of 12 waiters in 10 minutes" "$(wc -l <"$T/calls" | tr -d ' ') $(sort "$T/seen" | uniq -c | xargs)" "0 240 in_progress"

# Refused for 5 minutes: the file counts as an answer for 3, then the waiter waits, says why once, and still asks nothing itself.
echo refused >"$T/mode"; : >"$T/err"; : >"$T/seen"
for _ in $(seq 10); do sleep 30; if ghrun_status 101 2>>"$T/err"; then echo yes; else echo no; fi >>"$T/seen"; done
check "refused for 5 minutes" "$(uniq -c "$T/seen" | xargs) $(grep -c 'waiting: API rate limit exceeded' "$T/err") $(wc -l <"$T/calls" | tr -d ' ')" "6 yes 4 no 1 0"
rm "$T/mode"; run 101 try main m completed:success; sleep 60; ghrun_status 101
check "answered again" "$? $run_status" "0 completed"
# A run the file does not hold has ended when it is older than the file's newest, and is not there yet when newer.
ghrun_status 90; check "a run off the file" "$? $run_status" "0 completed"
run 300 try main m queued:; ghrun_status 300; check "a run newer than the file" $? 1
sleep 60; ghrun_status 300; check "a run newer than the file, a minute later" "$? $run_status" "0 queued"

# preempt.py's rerun: the list still says cancelled when the hold is lifted.
reset; run 101 try main m completed:cancelled; echo '{"jobs":[]}' >"$T/runs/101.jobs"; mkdir -p "$T/state/runs/preempt-held"; touch "$T/state/runs/preempt-held/101"
polled; run 101 try main m in_progress:; rm "$T/state/runs/preempt-held/101"
echo '(($(cat "$T/clock") < C0 + 300)) || sed -i.bak "s/in_progress/completed/; s/\"conclusion\":\"\"/\"conclusion\":\"success\"/" "$T/runs/101"; rm -f "$T/runs/"*.bak' >"$T/onsleep"
ghrun_wait 101; check "a run rerun after the list was read" "$conclusion" success
# A held run is waited through until its rerun ends, by a waiter that gives up on a held run too once preempt.py has taken the
# hold to rerun it (<id>.rerun).
for c in "102 102" "103 103.rerun give-up"; do
	read -r id hold up <<<"$c"
	reset; run "$id" try main m completed:cancelled; echo '{"jobs":[]}' >"$T/runs/$id.jobs"; mkdir -p "$T/state/runs/preempt-held"; touch "$T/state/runs/preempt-held/$hold"
	echo "(( \$(cat \"\$T/clock\") < C0 + 300 )) || { rm -f \"\$T/state/runs/preempt-held/$hold\"; sed -i.bak s/cancelled/success/ \"\$T/runs/$id\"; }" >"$T/onsleep"
	polled; rc=0; ghrun_wait "$id" $up >/dev/null || rc=$?
	check "a held run, waited on ${up:-without give-up}" "$rc $conclusion" "0 success"
done

# The scripts whole, in a checkout of their own.
cp -R "$here" "$T/repo/scripts/dev"; cp "$here/../private-check.sh" "$here/../tidy.sh" "$T/repo/scripts/"; echo 'on: x' >"$T/repo/.github/workflows/try.yml"; printf '#!/bin/bash\ncat "$T/plan" 2>/dev/null\n' >"$T/repo/scripts/gate-plan.sh"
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
# A try/ branch is pushed only when the commit it takes adds no private value to main, in a file or its name; the place is told, never the value.
printf '#!/bin/bash\necho "$1" >>"$T/pushed"\n' >"$T/origin/hooks/update"; chmod +x "$T/origin/hooks/update"; echo 'private farmhand' >"$T/words"
git fetch -q origin; top=$(git rev-parse HEAD)
for c in "clean:x:clean" "name:x:farmhand.txt" "content:by farmhand:held"; do
	IFS=: read -r what text file <<<"$c"
	echo "$text" >"$file"; git add "$file"; git commit -qm more; asked=$(git rev-parse HEAD); git reset -q --hard "$top"; : >"$T/pushed"
	(export RS_DEV_HOSTS=$T/words; ghrun_branch try/x; sha=$asked; ghrun_push) >"$T/out" 2>&1; rc=$?
	want="2 0 1 0"; [ $what != clean ] || want="0 2 0 0"
	check "a push, a private value planted: $what" "$rc $(grep -c try/x "$T/pushed") $(grep -c "${asked:0:9}.*: a private word" "$T/out") $(grep -c farmhand "$T/out")" "$want"
done
rm "$T/origin/hooks/update"
box() { polled; BOXRUN_RUNNER=hosted scripts/dev/boxrun.sh true >"$T/out" 2>&1 </dev/null; }
for c in success:0:pass: success:0:pass:third0 failure:1:fail:third1 cancelled:255:lost:third2; do
	IFS=: read -r c rc word m <<<"$c"
	reset; echo $c >"$T/conclusion"; echo "$m" >"$T/mode"
	box; check "a hosted boxrun that ends $c, refused: ${m:-no}" "$? $(grep -c '^the output$' "$T/out") $(tail -1 "$T/state/runs/boxrun-results.tsv" | cut -f6)" "$rc 1 $word"
	reset; echo $c >"$T/conclusion"; echo "$m" >"$T/mode"
	polled; RUNNER=hosted scripts/dev/tryrun.sh true >"$T/out" 2>&1 </dev/null; check "a tryrun that ends $c, refused: ${m:-no}" $? $rc
done
# A tryrun that is stopped cancels its run, also when the signal comes while GitHub starts it.
for when in "as it waits" "at its dispatch"; do
	reset; polled; rm -f "$T/ondispatch"; mkdir -p "$T/state/runs/preempt-held"; touch "$T/state/runs/preempt-held/900"
	[ "$when" = "at its dispatch" ] || echo '(($(cat "$T/clock") < C0 + 200)) || kill $PPID' >"$T/onsleep"
	RUNNER=hosted bash -c '[ "$1" = "as it waits" ] || echo $$ >"$T/ondispatch"; exec scripts/dev/tryrun.sh true' _ "$when" >"$T/out" 2>&1 </dev/null
	check "a tryrun stopped $when cancels its run" "$? $(cat "$T/cancels" 2>/dev/null) $(ls "$T/state/runs/preempt-held")" "130 900 "
done
rm -f "$T/ondispatch"
# Twenty runs that ask at one moment, four of 3 jobs and the rest of one, with 30 slots free: all go at their first look. $old stands for each one's process.
/bin/sleep 300 & old=$!
line=$T/state/runs/try-line
reset; polled; mkdir -p "$line"
for i in $(seq 20); do echo "$((i % 5 ? 1 : 3)) hosted" >"$line/$((C0 + i))-$old"; done
looks=0 asking=
while [ -n "$(ls "$line")" ] && ((looks < 40)); do
	looks=$((looks + 1))
	for f in "$line"/*; do
		(ghrun_ticket=$f; read -r n _ <"$f"; i=${f##*/}; ! ghrun_hosted "$n" "${i%-*}" queue || rm -f "$f") &
		asking+=" $!"
	done
	wait $asking; asking=
done
check "looks until twenty runs that asked at once have gone, 30 slots free" $looks 1
# First come, first served: an older tryrun in the line holds back a tryrun, and a boxrun from hosted, while its 3 jobs need the last 3 slots; one
# whose process is gone, or a younger one, holds back nobody.
(:) & dead=$!; wait $dead
for c in "$old 0 300" "$dead 0 0" "$old 2 0"; do
	read -r pid after waits <<<"$c"
	for what in try box; do
		reset; pass 1; at=$((C0 + after)); mkdir -p "$T/state/runs/try-line"; echo "3 hosted" >"$T/state/runs/try-line/$at-$pid"
		run 80 try main m in_progress: "try try/y s"; jq -n '{jobs: [range(27) | {name: "try (\(.))", status: "in_progress"}]}' >"$T/runs/80.jobs"
		echo '(($(cat "$T/clock") < C0 + 300)) || rm -f "$T/state/runs/try-line/"*-'"$old" >"$T/onsleep"
		if [ $what = try ]; then polled; RUNNER=hosted scripts/dev/tryrun.sh true >"$T/out" 2>&1 </dev/null; else box; fi
		check "a $what run behind the line's $c" "$? $(($(cut -d' ' -f1 "$T/dispatched") - C0 >= waits && $(cut -d' ' -f1 "$T/dispatched") - C0 <= waits + 120))" "0 1"
	done
done
# Nothing free and an older tryrun of 3 in line: a younger run cancels the sweep only when the sweep holds enough for both.
for c in "2 behind" "4 sweep"; do
	read -r holds word <<<"$c"
	reset; mkdir -p "$line"; echo "3 hosted" >"$line/$((C0 - 1200))-$old"
	run 80 try main m in_progress: "try try/y s"; jq -n '{jobs: [range(15) | {name: "try (\(.))", status: "in_progress"}]}' >"$T/runs/80.jobs"
	run 81 sqlite main m in_progress:; jq -n --argjson n $((25 - holds)) '{jobs: [range($n) | {name: "tlc (\(.))", status: "in_progress"}]}' >"$T/runs/81.jobs"
	run 82 sweep main m in_progress:; jq -n --argjson n "$holds" '{jobs: [range($n) | {name: "seeds (\(.))", status: "in_progress"}]}' >"$T/runs/82.jobs"; polled
	check "a run behind an older one, the sweep holding $holds" "$(python3 scripts/dev/ci-supply.py --hosted 1 "$((C0 - 1200))-$old" | cut -d' ' -f1,2)" "$word 0"
done
for t in tryrun boxrun; do
	reset; polled; RUNNER=hosted BOXRUN_RUNNER=hosted scripts/dev/$t.sh --help >"$T/out" 2>&1 </dev/null
	check "$t.sh --help prints its use and runs nothing" "$? $(grep -c "^# $t.sh <command" "$T/out") $(ls "$T/dispatched" 2>/dev/null)" "0 1 "
done
kill $old; wait $old 2>/dev/null
check "a tryrun leaves the line" "$(find "$T/state/runs/try-line" -type f ! -name "*-$old")" ""

# A boxrun that starts the Mac's VM asks hosted after its first 30 s all the same, and the Mac itself only once the VM had 2 minutes to come up.
cp scripts/dev/rs-ci.sh "$T/rs-ci.sh"; printf '#!/bin/bash\n' >scripts/dev/rs-ci.sh
printf '#!/bin/bash\n[ "$1" != run ] || cat "$T/clock" >>"$T/onmac"\n' >"$HOME/.claude/bin/res"; chmod +x "$HOME/.claude/bin/res"
reset; polled; BOXRUN_RUNNER="rs-ci hosted" scripts/dev/boxrun.sh true >"$T/out" 2>&1 </dev/null
rc=$? t=$(($(cut -d' ' -f1 "$T/dispatched") - C0)); check "a boxrun that starts rs-ci goes to hosted" "$rc $(grep -c 'starting rs-ci' "$T/out") $((t >= 30 && t <= 60))" "0 1 1"
reset; run 80 try main m in_progress: "try try/y s"; jq -n '{jobs: [range(30) | {name: "try (\(.))", status: "in_progress"}]}' >"$T/runs/80.jobs"; polled
BOXRUN_RUNNER="rs-ci hosted local" scripts/dev/boxrun.sh true >"$T/out" 2>&1 </dev/null
rc=$? t=$(($(head -1 "$T/onmac") - C0)); check "and, hosted full, to the Mac once the VM had its time" "$rc $((t >= 120 && t <= 180))" "0 1"
# Its hosted run cancelled for a gate within those 2 minutes, and no room on the box: the Mac takes it.
reset; rm -f "$T/onmac"; echo cancelled >"$T/conclusion"; echo "box dev@box.example" >"$T/hosts"; polled
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0 ;; *"res run --now"*) exit 75 ;; esac\n' >"$T/bin/ssh"
printf '#!/bin/bash\n[[ "$*" != *receive-pack* ]] || exit 0\nexec "%s" "$@"\n' "$(command -v git)" >"$T/bin/git"; chmod +x "$T/bin/ssh" "$T/bin/git"
echo '[ ! -e "$T/dispatched" ] || [ -e "$T/onmac" ] || { mkdir -p "$T/state/runs/preempt-held"; touch "$T/state/runs/preempt-held/900"; }; (($(cat "$T/clock") < C0 + 1500)) || kill $PPID' >"$T/onsleep"
RS_DEV_HOSTS=$T/hosts QUEUED=0 ENDS=1 BOXRUN_RUNNER="rs-ci box hosted local" scripts/dev/boxrun.sh true >"$T/out" 2>&1 </dev/null
check "a run preempted while the VM starts goes to the Mac" "$? $(grep -c 'placing it again' "$T/out") $(grep -c '' "$T/onmac")" "0 1 1"
rm "$T/bin/ssh" "$T/bin/git"
cp "$T/rs-ci.sh" scripts/dev/rs-ci.sh; rm "$HOME/.claude/bin/res"

# A tryrun that waits for hosted, here for a gate's queued job, goes to an rs-mac runner once the plan counts one free; a second one that
# looks before GitHub shows the first's job does not follow it there. It runs in an older branch's tree, whose own plan is not asked.
git worktree add -q -b older "$T/older"; echo 'echo "$0" >>"$T/older-asked"' >"$T/older/scripts/gate-plan.sh"; git -C "$T/older" commit -qam older
reset; rm -f "$T/ran" "$T/plan"; run 80 gate gate/x m in_progress:; echo '{"jobs":[{"name":"test","status":"queued"}]}' >"$T/runs/80.jobs"; polled
echo '(($(cat "$T/clock") < C0 + 400)) || echo "rs-mac 1 sys2 0" >"$T/plan"; (($(cat "$T/clock") < C0 + 900)) || echo "{\"jobs\":[]}" >"$T/runs/80.jobs"' >"$T/onsleep"
(cd "$T/older" && "$T/repo/scripts/dev/tryrun.sh" scripts/models.sh ci epoch) >"$T/out" 2>&1 </dev/null
check "a waiting tryrun takes an rs-mac runner that falls idle" "$? $(grep -c 'runner=rs-mac' "$T/ran") $(($(cut -d' ' -f1 "$T/dispatched") <= C0 + 460))" "0 1 1"
check "an older branch's plan is not asked" "$(cat "$T/older-asked" 2>/dev/null)" ""
reset; rm -f "$T/ran"; polled; echo "$C0" >"$T/state/runs/took-rs-mac"
scripts/dev/tryrun.sh scripts/models.sh ci epoch >"$T/out" 2>&1 </dev/null
check "one runner is not taken twice" "$? $(grep -c 'runner=rs-mac' "$T/ran")" "0 0"

reset; QUEUED=600 ENDS=1500 box; check "calls of a hosted boxrun, 10 minutes queued and 15 running" "$(wc -l <"$T/calls" | tr -d ' ')" 6

la() { polled; scripts/dev/land-after.sh top x "$base" >"$T/out" 2>&1 </dev/null; }
reset; echo refused >"$T/mode"; yes | head -2 >"$T/landfail"; run 77 gate gate/base "$base" in_progress:
echo '(($(cat "$T/clock") < C0 + 600)) || { rm -f "$T/mode"; git -C "$T/repo" push -q origin '"$base"':main 2>/dev/null; }' >"$T/onsleep"
la; check "land-after refused for 10 minutes, then land.sh refused twice" "$? $(grep -c 'failed' "$T/out") $(tail -1 "$T/out" | cut -c1-5)" "0 0 main="
# A run of the gate that GitHub never started holds land.sh back until a newer one of its workflow passed; one with a job, until it ends.
for c in "no job, another passed:[]:success:0" "no job, another failed:[]:failure:1" "a job, another passed:[{\"name\"%\"posix\"}]:success:1" "no job, alone:[]::1"; do
	IFS=: read -r what jobs other waits <<<"$c"
	reset; run 80 posix gate/top "$top" queued:; echo "{\"jobs\":${jobs//%/:}}" >"$T/runs/80.jobs"
	jq -c '. + {run_started_at: "2026-12-17T08:00:00Z"}' "$T/runs/80" >"$T/runs/80.bak" && mv "$T/runs/80.bak" "$T/runs/80"
	[ -z "$other" ] || run 81 posix gate/top "$top" "completed:$other"
	echo '(($(cat "$T/clock") < C0 + 600)) || sed -i.bak "s/queued/completed/" "$T/runs/80"; rm -f "$T/runs/"*.bak' >"$T/onsleep"
	la; check "land-after, a run never started: $what" "$? $(tail -1 "$T/out" | cut -c1-5) $(($(cat "$T/clock") - C0 >= 600))" "0 main= $waits"
done
# A rerun under way: the job that failed before it is in the lander's log, once.
reset; echo '{"80": [["kills", 1]]}' >"$T/before"; run 80 posix gate/top "$top" in_progress:; sed -i.bak 's/^{/{"run_attempt":2,/' "$T/runs/80"
echo '(($(cat "$T/clock") < C0 + 600)) || sed -i.bak "s/in_progress/completed/; s/\"conclusion\":\"\"/\"conclusion\":\"success\"/" "$T/runs/80"; rm -f "$T/runs/"*.bak' >"$T/onsleep"
la; check "land-after, a rerun" "$? $(grep -c '^run 80: kills failed on attempt 1; waiting for attempt 2$' "$T/out")" "0 1"; rm "$T/before"
# Its gate was landed by hand, and land.sh finds no branch of it any more: it ends.
reset; run 78 gate gate/top "$top" completed:success; yes | head -500 >"$T/landfail"; echo "$top" >"$T/byhand"
echo '[ ! -e "$T/byhand" ] || { git -C "$T/repo" push -qf origin "$(cat "$T/byhand")":main; rm "$T/byhand"; }; (($(cat "$T/clock") < C0 + 10800)) || kill $PPID' >"$T/onsleep"
la; check "land-after, landed by another" "$? $(grep -c '^main holds gate/top already' "$T/out") $(($(cat "$T/clock") - C0 < 3600))" "0 1 1"
git push -qf origin main
for m in "" third0 third1 third2; do
	reset; echo "$m" >"$T/mode"; run 77 gate gate/base "$base" completed:cancelled; run 78 gate gate/top "$(git rev-parse HEAD)" in_progress:
	echo '{"jobs":[{"id":7,"name":"test","steps":[{"name":"t","conclusion":"failure"}]}]}' >"$T/runs/77.jobs"; run 76 gate gate/base "$base" completed:success
	la; check "land-after, its base failed, refused: ${m:-no}" "$? $(grep -c 'failed its gate (run 77): .*; test failed: FAIL internal/a TestB over .* -seed 7$' "$T/out")" "1 1"
	[ -n "$m" ] || check "land-after cancels its own gate's run" "$(cat "$T/cancels")" 78
done
# The gate's own failure, which its fail-fast turned into a cancel, once its base landed.
reset; git push -qf origin "$base":main; echo x >"$T/landfail"; run 78 gate gate/top "$top" completed:cancelled
echo '{"jobs":[{"id":7,"name":"test","conclusion":"cancelled","steps":[{"name":"t","conclusion":"failure"}]},{"id":8,"name":"gate","conclusion":"failure"}]}' >"$T/runs/78.jobs"
la; check "land-after says why its own gate failed" "$? $(grep -c '^run 78 failed on top: test failed: FAIL internal/a TestB over .* -seed 7$' "$T/out")" "1 1"
# A failed run of the branch at an earlier commit is not this gate's, when GitHub refused land.sh once.
reset; echo x >"$T/landfail"; run 70 gate gate/top old completed:failure; run 78 gate gate/top "$top" completed:success
echo '{"jobs":[{"id":7,"name":"test","conclusion":"failure","steps":[{"name":"t","conclusion":"failure"}]}]}' >"$T/runs/70.jobs"
la; check "land-after, an earlier commit's run failed" "$? $(tail -1 "$T/out" | cut -c1-5)" "0 main="
# A base's gate run cancelled with no step failed but its first stage's verdict: by its own lander, at once; by hand, once nobody reran it for 10 minutes; not when it is rerun
# meanwhile, nor while the base's branch, pushed again, runs; its second run cancelled too, it is gone.
for c in "its lander:1:0:1" "by hand:1:600:1" "rerun:0:0:0" "pushed again:0:0:0" "pushed again, cancelled:1:600:1"; do
	IFS=: read -r what rc after gone <<<"$c"
	reset; git push -qf origin main
	run 77 gate gate/base "$base" completed:cancelled; run 78 gate gate/top "$(git rev-parse HEAD)" in_progress:
	echo '{"jobs":[{"name":"lint","steps":[{"name":"t","conclusion":"cancelled"}]},{"name":"first","steps":[{"name":"t","conclusion":"failure"}]}]}' | tee "$T/runs/77.jobs" >"$T/runs/79.jobs"
	case $what in
	"its lander") echo "2026-12-23T12:42:33Z land-after: cancelled run 77 gate/base (its base 0 failed its gate, run 70)" >"$T/state/runs/cancelled.log" ;;
	rerun) echo 'sed -i.bak "s/completed/in_progress/; s/cancelled//" "$T/runs/77"; rm -f "$T/runs/"*.bak' >"$T/onsleep" ;;
	"pushed again") run 79 gate gate/base other in_progress: ;;
	"pushed again, cancelled") run 79 gate gate/base other completed:cancelled ;;
	esac
	[ $rc = 1 ] || echo '(($(cat "$T/clock") < C0 + 1800)) || git -C "$T/repo" push -q origin '"$base"':main 2>/dev/null; (($(cat "$T/clock") < C0 + 1800)) || for i in 78 79; do [ ! -e "$T/runs/$i" ] || sed -i.bak "s/in_progress/completed/; s/\"conclusion\":\"\"/\"conclusion\":\"success\"/" "$T/runs/$i"; done; rm -f "$T/runs/"*.bak' >>"$T/onsleep"
	la; got=$?; t=$(($(cat "$T/clock") - C0))
	check "land-after, its base's gate cancelled: $what" "$got $(grep -c 'will not land, its gate ended cancelled (run 77): gate/top' "$T/out") $((t >= after && (rc == 0 || t <= after + 120))) $(cat "$T/cancels" 2>/dev/null)" "$rc $gone 1 $([ $gone = 0 ] || echo 78)"
done
# A base that passed, or still runs, on one gate branch is not gone when its run on another was cancelled or failed.
for c in "passed:completed:success:cancelled" "runs:in_progress::cancelled" "passed, the other failed:completed:success:failure"; do
	IFS=: read -r what status one other <<<"$c"
	reset; git push -qf origin main
	run 76 gate gate/base "$base" "$status:$one"; run 77 gate gate/twin "$base" completed:$other; run 78 gate gate/top "$top" completed:success
	echo "{\"jobs\":[{\"name\":\"test\",\"steps\":[{\"name\":\"t\",\"conclusion\":\"$other\"}]}]}" >"$T/runs/77.jobs"
	echo '(($(cat "$T/clock") < C0 + 1800)) || git -C "$T/repo" push -q origin '"$base"':main 2>/dev/null' >"$T/onsleep"
	la; check "land-after, its base gated twice: $what" "$? $(tail -1 "$T/out" | cut -c1-5) $(cat "$T/cancels" 2>/dev/null)" "0 main= "
done
# A base that main went on without ends the lander at once: pushed again as a commit that landed, or landed as another commit after it passed.
# Tidy commits on main do not (../tidy.sh). After 3 hours the lander is taken for one that waits for ever.
git checkout -q --detach main; echo z >z; git add z; git commit -qm "base, again"; new=$(git rev-parse HEAD)
git checkout -q --detach main; mkdir -p blogs docs; echo p | tee blogs/p.md >docs/p.md; git add blogs docs; git commit -qm post; tidy=$(git rev-parse HEAD)
git cherry-pick "$base" >/dev/null; over=$(git rev-parse HEAD); git mv scripts/private-check.sh blogs/moved.md; git commit -qm "a file moved into blogs/"; moved=$(git rev-parse HEAD); git checkout -q main
for c in "replaced:cancelled:$new:2" "landed as another commit:success:$new:2" "a file moved into blogs/ after it landed:success:$moved:2" "a tidy commit:success:$tidy:waits"; do
	IFS=: read -r what one on rc <<<"$c"
	reset; git push -qf origin "$on":main
	run 77 gate gate/base "$base" completed:$one; run 78 gate gate/top "$top" completed:success; run 79 gate gate/base "$new" completed:success
	echo '{"jobs":[{"name":"test","steps":[{"name":"t","conclusion":"cancelled"}]}]}' >"$T/runs/77.jobs"
	echo '(($(cat "$T/clock") < C0 + 10800)) || { echo waits >"$T/waits"; kill $PPID; }' >"$T/onsleep"; rm -f "$T/waits"
	la; got=$?; [ ! -e "$T/waits" ] || got=waits
	check "land-after, main went on: $what" "$got $(grep -c "^base ${base:0:12} will not land: main $on" "$T/out") $(($(cat "$T/clock") - C0 < 300))" "$rc $([ $rc = 2 ] && echo 1 1 || echo 0 0)"
done
# Main went on, by code, but tidy.sh can't tell (its exit 2): that is no reason to give the base up.
reset; rm -f "$T/waits"; git push -qf origin "$new":main; run 77 gate gate/base "$base" in_progress:; run 78 gate gate/top "$top" completed:success
cp scripts/tidy.sh "$T/tidy.sh"; printf '#!/bin/bash\nexit 2\n' >scripts/tidy.sh
echo '(($(cat "$T/clock") < C0 + 10800)) || { touch "$T/waits"; kill $PPID; }' >"$T/onsleep"
la; check "land-after, tidy.sh can't tell" "$([ -e "$T/waits" ] && echo waits) $(grep -c 'will not land' "$T/out")" "waits 0"
cat "$T/tidy.sh" >scripts/tidy.sh
# A base that main holds rebased over a tidy commit has landed; one that holds tidy files alone, whose tree differs from main's in no other, has not
# until main holds it.
reset; git push -qf origin "$over":main; run 78 gate gate/top "$top" completed:success
echo '(($(cat "$T/clock") < C0 + 10800)) || kill $PPID' >"$T/onsleep"
la; check "land-after, its base landed over a tidy commit" "$? $(head -1 "$T/out") $(($(cat "$T/clock") - C0 < 300))" "0 base landed 1"
reset; git push -qf origin main; run 77 gate gate/base "$tidy" in_progress:; run 78 gate gate/top "$top" completed:success
echo '(($(cat "$T/clock") < C0 + 1800)) || git -C "$T/repo" push -q origin '"$tidy"':main 2>/dev/null; (($(cat "$T/clock") < C0 + 10800)) || kill $PPID' >"$T/onsleep"
base=$tidy la; check "land-after, a base of tidy files alone" "$? $(head -1 "$T/out") $(($(cat "$T/clock") - C0 >= 1800))" "0 base landed 1"
git push -qf origin main

[ $fail = 0 ] && echo "ghrun-selftest: ok" || cat "$T/out"
exit $fail
