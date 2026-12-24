#!/bin/bash
# round.sh [--scale M] [--range R] [--on hosted|mac] [--dry] [TEST...]: the random seeds of a change, all of them before its gate, which runs
# none. At the worktree's committed HEAD it runs every seeded test of scripts/seeds.sh that the change since origin/main reaches (what
# gate-plan.sh --seeds plans: all of them for a change of a base package) over seeds no gate and no sweep ran, never stopping at a failure, and
# ends with every failing seed, its replay line and whether main's tip fails it too.
#   --scale M   M times each test's own count (default 2). A test that would take a job past its hour at M is refused by name
#   --range R   the seeds from range R (SEEDS_RANGE), to repeat a round; else one drawn at random from 2^31 up, a band no sweep draws from, and printed
#   --on mac    this machine instead of GitHub's hosted runners: the groups one after another, 4 processes each, under res
#   --dry       prints the groups and runs nothing
#   TEST...     only these, reached or not: no round of the change, so it is not recorded
# The tests are dealt by scripts/seed-times.tsv into even groups, a tryrun.sh each of at most 3 jobs, side by side as far as the account's cap for
# try jobs lets them; on a cloud machine one after another, as it may hold 3 jobs. One that ends with no result, as when preempt.py cancels it for a gate, is
# run again, twice at most. All 161 tests at scale 2 are 6 groups of about 45 minutes.
# A failing seed is replayed at main's tip, as scripts/seeds-fresh.sh judges a gate's: main failing the test there too, the bug is main's and not the
# change's; main passing it, or not able to run it, it is the change's. So is a failure that names no seed (a timeout, a build). A
# process stops at its first failing seed, so after a seed main fails too the rest of that part, a twelfth of the test's seeds, is left unrun.
# A round of the whole change that ran to its end with no failure of the change's own is a line "round, commit, time, range, scale" of
# runs/pregate/<branch>.tsv, where pregate.sh records its passes; lane.py ready, ship and batch ask for it. Exit 0 only then, or when the TESTs
# named have none. Logs: runs/round/<branch>/<time>/, kept a week. Test: round-selftest.sh.
{
set -euo pipefail
H=$(cd "$(dirname "$0")" && pwd)
case ${1:-} in -h | --help) sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit ;; esac
. "$H/ghrun.sh"
usage() { echo "usage: $0 [--scale M] [--range R] [--on hosted|mac] [--dry] [TEST...]" >&2; exit 2; }
scale=2 range='' on=hosted dry='' tests=''
while [ $# -gt 0 ]; do
	case $1 in
	--scale) scale=${2:-}; [[ $scale =~ ^[1-9][0-9]?$ ]] || usage; shift ;;
	--range) range=${2:-}; [[ $range =~ ^[1-9][0-9]{0,11}$ ]] || usage; shift ;;
	--on) on=${2:-}; case $on in hosted | mac) ;; *) usage ;; esac; shift ;;
	--dry) dry=1 ;;
	Test*) tests+=" $1" ;;
	*) usage ;;
	esac
	shift
done
cd "$(git rev-parse --show-toplevel)"
[ -n "$dry" ] || git diff --quiet HEAD -- || { echo "round: uncommitted changes: commit first, the round runs HEAD" >&2; exit 2; }
GIT_SSH_COMMAND=$(dev_ssh) git fetch -q origin "+refs/heads/main:refs/remotes/origin/main"
head=$(git rev-parse HEAD)
main=$(git rev-parse origin/main)
base=$(git merge-base origin/main HEAD)
branch=$(git symbolic-ref --short -q HEAD || basename "$PWD")
branch=${branch//\//-}
ledger=$dev_state/runs/pregate/$branch.tsv
t=$(mktemp -d)
trap 'git worktree remove --force "$t/head" 2>/dev/null || true; git worktree remove --force "$t/main" 2>/dev/null || true; rm -rf "$t"' EXIT
[ -n "$range" ] || range=$(((1 << 31) + $(od -An -N4 -tu4 /dev/urandom | tr -d ' ') % (1 << 20)))
# Only a whole round, printed with what it ran, counts.
record() { mkdir -p "$(dirname "$ledger")"; printf 'round\t%s\t%s\t%s\t%s\n' "$head" "$(date +%s)" "$range" "$scale" >>"$ledger"; echo "round: recorded for ${head:0:9} in $ledger"; }

# The tests, "package test" a line.
sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3 { print $1, $2 }' >"$t/list"
if [ -n "$tests" ]; then
	for n in $tests; do
		grep " $n\$" "$t/list" || { echo "round: $n is not in the list of scripts/seeds.sh" >&2; exit 2; }
	done | sort -u >"$t/tests"
else
	[ "$base" != "$head" ] || { echo "round: no change from main"; exit 0; }
	mkdir "$t/change"
	scripts/gate-changes.sh "$t/change" "$base" >"$t/kind"
	: >"$t/tests"
	if grep -qx code=true "$t/kind"; then
		EVENT=pull_request CHANGED_FILE=$t/change/changed SEEDS_DIFF=$t/change/seeds.diff GITHUB_STEP_SUMMARY=/dev/null scripts/gate-plan.sh --seeds >"$t/plan" ||
			{ echo "round: scripts/gate-plan.sh --seeds failed: no plan, nothing run" >&2; exit 1; }
		jq -r '.[].units' "$t/plan" | awk 'NF { print $1, $2 }' | sort -u >"$t/tests"
	fi
	if [ ! -s "$t/tests" ]; then
		echo "round: ${head:0:9} reaches no seeded test"
		[ -n "$dry" ] || record
		exit 0
	fi
fi

# A group is at most 16,200 s of one process: 3 jobs of 4 for 1,350 s by the table, which take about twice that, of a try job's 60 minutes.
cap=16200
# seeds.sh takes names, and runs a name two packages have (TestMetamorphic) in both, so a name is dealt once with the seconds of both.
awk -v scale="$scale" 'NR == FNR { s[$1 " " $2] = $3; next } { k = $1 " " $2; v = k in s ? s[k] : 600; sum[$2] += (v > 0 ? v : 1) * scale }
	END { for (n in sum) print sum[n], n }' \
	scripts/seed-times.tsv "$t/tests" | sort -k1,1nr -k2 >"$t/secs"
read -r longest name <"$t/secs"
((longest <= cap)) || { echo "round: at --scale $scale $name alone may take a job past its hour: --scale $((cap * scale / longest)) at most, and a second round for more seeds" >&2; exit 2; }
# "jobs seconds test..." a group, each test to the one with the least so far.
awk -v cap=$cap '{ s[NR] = $1; n[NR] = $2; sum += $1 }
	function up(x) { return int(x) + (x > int(x)) }
	END { k = up(sum / cap)
		for (i = 1; i <= NR; i++) { m = 1; for (j = 2; j <= k; j++) if (g[j] < g[m]) m = j; g[m] += s[i]; l[m] = l[m] " " n[i] }
		for (j = 1; j <= k; j++) { jobs = up(g[j] * 3 / cap); print (jobs > 3 ? 3 : jobs), g[j] l[j] } }' "$t/secs" >"$t/groups"
groups=$(grep -c . "$t/groups")
echo "round: $(grep -c . "$t/tests") seeded tests at ${head:0:9} (main's tip ${main:0:9}), SEEDS_RANGE=$range SEEDS_SCALE=$scale, $groups groups on $on"
i=0
while read -r jobs secs names; do
	i=$((i + 1))
	[ $on = hosted ] || jobs=1
	echo "  group $i: about $((secs / jobs / 120 + 1)) min in $jobs jobs: $names"
done <"$t/groups"
[ -z "$dry" ] || exit 0

mkdir -p "$dev_state/runs/round/$branch"
find "$dev_state/runs/round/$branch" -mindepth 1 -maxdepth 1 -mtime +7 -exec rm -rf {} +
logs=$(mktemp -d "$dev_state/runs/round/$branch/$(date +%m%d-%H%M%S)-XXXXXX")
echo "round: logs in $logs"
res() { "$HOME/.claude/bin/res" run --cpu 4 --mem 6 --minutes "$1" --name "rock-solid round $branch: $2" -- "${@:3}"; }

# run I JOBS SECONDS TEST...: runs group I and leaves group-I.rc, 0 passed, 1 failed or 255 no result, and group-I.log, "job<TAB>line" of each line
# its jobs printed when it failed.
run() {
	local i=$1 jobs=$2 secs=$3 rc=0 id='' try suffix=r$1
	shift 3
	local env=("SEEDS_SCALE=$scale" "SEEDS_RANGE=$range" KEEP_GOING=1)
	if [ $on = mac ]; then
		(cd "$t/head" && res $((secs / 240 + 1)) "group $i" env "${env[@]}" JOBS=4 scripts/seeds.sh "$@") </dev/null >"$logs/group-$i.out" 2>&1 || rc=1
		sed $'s/^/mac\t/' "$logs/group-$i.out" >"$logs/group-$i.log"
	else
		# No two of a cloud machine's groups run at once, and it cannot delete the branch: one name serves all.
		[ -z "$dev_cloud" ] || suffix=r1
		for try in 1 2 3; do
			rc=0
			JOBS=$jobs RUNNER=hosted TRY_SUFFIX=$suffix "$H/tryrun.sh" "${env[@]}" scripts/seeds.sh "$@" </dev/null >"$logs/group-$i.out" 2>&1 || rc=$?
			[ $rc = 255 ] || break
			echo "round: group $i ended with no result, time $try of 3" >&2
		done
		if [ $rc = 1 ]; then
			id=$(sed -n 's/^tryrun: run \([0-9]*\) on .*/\1/p' "$logs/group-$i.out" | tail -1)
			# GitHub may give the log of a run that just ended without its end.
			for try in 1 2 3 4 5; do
				ghrun_ask run view "$id" --log | awk -F'\t' '{ l = $0; sub(/^[^\t]*\t[^\t]*\t[^ ]* ?/, "", l); print $1 "\t" l }' >"$logs/group-$i.log" || true
				[ "$(ends "$logs/group-$i.log")" -lt "$jobs" ] || break
				sleep 15
			done
		elif [ $rc != 0 ]; then
			rc=255
		fi
	fi
	echo $rc >"$logs/group-$i.rc"
	echo "round: $(date +%H:%M): group $i $(case $rc in 0) echo passed ;; 1) echo "has failures" ;; *) echo "has no result" ;; esac)"
}
# ends LOG: how many jobs ran every test, as seeds.sh's last line says.
ends() { grep -cE $'\t(part [0-9]+/[0-9]+ of )?[0-9]+ seeds in [0-9]+ s$' "$1" || true; }

[ $on = hosted ] || git worktree add -q --detach "$t/head" "$head"
i=0 pids=()
while read -r jobs secs names; do
	i=$((i + 1))
	# shellcheck disable=SC2086 # a test's name has no space
	if [ $on = mac ] || [ -n "$dev_cloud" ]; then
		run $i "$([ $on = mac ] && echo 1 || echo "$jobs")" "$secs" $names
	else
		run $i "$jobs" "$secs" $names &
		pids+=($!)
	fi
done <"$t/groups"
[ ${#pids[@]} = 0 ] || wait "${pids[@]}" || true

# replays: "package test<TAB>seed<TAB>command" of each failing seed; unnamed: each test that failed in a job with a process or a verdict that names none; lost: each group not run to its end.
: >"$t/replays"; : >"$t/unnamed"; : >"$t/lost"
i=0
while read -r jobs _ names; do
	i=$((i + 1))
	[ $on = hosted ] || jobs=1
	rc=$(cat "$logs/group-$i.rc" 2>/dev/null || echo 255)
	[ "$rc" != 0 ] || continue
	log=$logs/group-$i.log
	if [ "$rc" != 1 ] || [ "$(ends "$log")" -lt "$jobs" ]; then
		echo "group $i did not run every test to its end: $names; $logs/group-$i.out" >>"$t/lost"
		[ "$rc" = 1 ] || continue
	fi
	awk -F'\t' -v replays="$t/replays" -v unnamed="$t/unnamed" '
		{ l = substr($0, length($1) + 2) }
		match(l, /replay: go test \.\/[A-Za-z0-9_.\/-]+ -run [^ ]+ -seed [0-9]+( -[a-z.-]+=[A-Za-z0-9_.-]+)*$/) {
			c = substr(l, RSTART + 8, RLENGTH - 8); n = c; sub(/.* -run .\^/, "", n); sub(/[$].*/, "", n)
			p = c; sub(/^go test \.\//, "", p); sub(/ .*/, "", p); n = p " " n
			s = c; sub(/.* -seed /, "", s); sub(/ .*/, "", s); seen[$1, n]
			if (!((n, s) in had)) { had[n, s]; print n "\t" s "\t" c >>replays } }
		match(l, /FAIL [^ ]+ Test[A-Za-z0-9_]+ over /) { split(substr(l, RSTART), w, " "); failed[$1 SUBSEP w[2] " " w[3]] = w[2] " " w[3] }
		l ~ / failed and named no seed$/ { split(l, w, " "); sub(/:$/, "", w[2]); mute[w[1] " " w[2]] }
		END { for (k in failed) if (!(k in seen)) mute[failed[k]]; for (n in mute) print n "\t" >>unnamed }' "$log"
	# A failed job whose log shows no failure is no pass either.
	[ -s "$t/replays" ] || [ -s "$t/unnamed" ] || [ -s "$t/lost" ] || echo "group $i failed and its log names no test: $logs/group-$i.out" >>"$t/lost"
done <"$t/groups"
sort -u "$t/unnamed" -o "$t/unnamed"

# Each failing seed at main's tip, 24 a run: "round: replay N passes", "fails" or "cannot run" is its verdict.
if [ -s "$t/replays" ]; then
	echo "round: $(grep -c . "$t/replays") failing seeds, replayed at main's tip ${main:0:9}"
	git worktree add -q --detach "$t/main" "$main"
	pids=() part=0 n=0 script=''
	judge() {
		part=$((part + 1))
		if [ $on = mac ]; then (cd "$t/main" && res 20 "replays at main" bash -c "$script") </dev/null >"$logs/main-$part.log" 2>&1 || true
		else (cd "$t/main" && exec "$H/boxrun.sh" bash -c "$script") </dev/null >"$logs/main-$part.log" 2>&1 & pids+=($!); fi
		script=''
	}
	while IFS=$'\t' read -r name _ replay; do
		n=$((n + 1))
		script+="o=\$($replay 2>&1); rc=\$?; tail -n 40 <<<\"\$o\"; if grep -q 'no tests to run' <<<\"\$o\"; then v='cannot run'; elif [ \$rc = 0 ]; then v=passes; elif grep -qF -- '--- FAIL: ${name#* }' <<<\"\$o\"; then v=fails; else v='cannot run'; fi; echo \"round: replay $n \$v\"; "
		((n % 24)) || judge
	done <"$t/replays"
	[ -z "$script" ] || judge
	[ ${#pids[@]} = 0 ] || wait "${pids[@]}" || true
fi

own=0 mains=0 n=0
while IFS=$'\t' read -r name seed replay; do
	n=$((n + 1))
	case $(cat "$logs"/main-*.log | grep -oE "^round: replay $n (passes|fails|cannot run)\$" | cut -d' ' -f4 | tail -1) in
	fails) mains=$((mains + 1)) says="main's tip fails it too: main's bug, not the change's" ;;
	passes) own=$((own + 1)) says="main's tip passes it: the change's$([ "$base" = "$main" ] || echo ", or main fixed it since ${base:0:9}, where the change starts")" ;;
	cannot) own=$((own + 1)) says="main's tip cannot run it: the change's" ;;
	*) own=$((own + 1)) says="NOT JUDGED, no answer from its replay at main's tip: $logs/main-*.log" ;;
	esac
	printf 'FAIL %s seed %s: %s\n     %s\n' "$name" "$seed" "$says" "$replay"
done <"$t/replays"
while IFS=$'\t' read -r name _; do
	own=$((own + 1))
	echo "FAIL $name: a process of it failed and named no seed (a timeout, killed, a build): the change's; grep -n '${name#* }' $logs/group-*.log"
done <"$t/unnamed"
sed 's/^/LOST /' "$t/lost"
echo "round: SEEDS_RANGE=$range SEEDS_SCALE=$scale: $own failures of the change's own, $mains of main's, $(grep -c . "$t/lost" || true) groups not run to their end"
[ $own = 0 ] && [ ! -s "$t/lost" ] || { echo "round: not recorded; the same seeds again: $0 --scale $scale --range $range${tests}"; exit 1; }
if [ -n "$tests" ]; then echo "round: of the tests named alone, so not recorded"; else record; fi
exit 0
}
