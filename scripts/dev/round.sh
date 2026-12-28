#!/bin/bash
# round.sh [--scale M] [--range R] [--on hosted|mac] [--dry] [TEST...]: the random seeds of a change, all of them before its gate, which runs
# none. At the worktree's committed HEAD, in a checkout of its own that a later commit does not move, it runs every seeded test of
# scripts/seeds.sh that the change since origin/main reaches (what gate-plan.sh --seeds plans: all of them for a change of a base package) over
# seeds no gate and no sweep ran, never stopping at a failure, and ends with every failing seed, its replay line and whose it is.
#   --scale M   M times each test's own count (default 2). A test that would take a job past its hour at M is refused by name
#   --range R   the seeds from range R (SEEDS_RANGE), to repeat a round; else one drawn at random from 2^31 up, a band no sweep draws from, and printed
#   --on mac    this machine instead of GitHub's hosted runners: the groups one after another, 4 processes each, under res
#   --dry       prints the groups and runs nothing
#   TEST...     only these, reached or not: no round of the change, so a pass is not recorded
# A test of a package the change touches runs for 600 s by scripts/seed-times.tsv when that is more than M times its count. Where the round would
# pass 18 hosted jobs of about 45 minutes, and M alone does not, those 600 s fall by quarters, and it says so.
# The tests are dealt by the same table into even groups, a tryrun.sh each of at most 3 jobs, side by side as far as the account's cap for
# try jobs lets them; on a cloud machine one after another, as it may hold 3 jobs. One that ends with no result, as when preempt.py cancels it for a gate, is
# run again, twice at most.
# A failing seed is replayed at main's tip: main failing the test there too, with the same message but for its numbers, the bug is main's and not the
# change's; main passing it, failing otherwise, or not able to run it, it is the change's. So is a failure that names no seed (a timeout, a build). A
# process goes on past a failing seed, 10 of them at most (SEEDS_PAST of seeds.sh); what is left unrun then is printed.
# A round of the whole change is a line "round, commit, time, range, scale" of runs/pregate/<branch>.tsv, where pregate.sh records its passes, when it
# ran to its end at scale 2 or more over a range of that band, with no failure of the change's own and no test with over a tenth of its seeds unrun;
# lane.py ready, ship and batch ask for it. Any other is a line "round-failed", with a line "round-owes" (commit, time, range, scale, package:test, seeds,
# seed or -, replay) for each failure of the change's own. The branch's later rounds, and one of the same commit on any branch, run those first, by
# themselves, and end there if one still fails, until a round is recorded; one that named no seed runs its test again over its range.
# After a round of the whole change, a fix of test files alone asks only for the seeded tests of the packages those files reach (gate-keep.sh --seeded): with a
# "round" line of this branch at a commit from which HEAD differs in nothing else, only those run, and a pass is the line "round-part" (commit, time, range, scale, the commit of
# that whole round), which lane.py takes for a round of HEAD. The newest such round is taken, never a part, and none from before a "round-owes".
# Stopped early (TERM, INT, HUP), it cancels the runs it started, which would hold the hosted slots the next round waits for.
# Exit 0 only for a round that passed, or when the TESTs named have no such failure. Logs: runs/round/<branch>/<time>/, kept a week. Test: round-selftest.sh.
{
set -euo pipefail
H=$(cd "$(dirname "$0")" && pwd)
case ${1:-} in -h | --help) sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit ;; esac
. "$H/ghrun.sh"
usage() { echo "usage: $0 [--scale M] [--range R] [--on hosted|mac] [--dry] [TEST...]" >&2; exit 2; }
# seeds.sh reads these, and one left in the caller's environment would shrink the round.
unset SEEDS SEEDS_FIRST SEEDS_RANGE SEEDS_SALT SEEDS_SCALE SEEDS_PAST SHARD SHARDS UNITS TIMEOUT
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
top=$(git rev-parse --show-toplevel)
cd "$top"
[ -n "$dry" ] || git diff --quiet HEAD -- || { echo "round: uncommitted changes: commit first, the round runs HEAD" >&2; exit 2; }
GIT_SSH_COMMAND=$(dev_ssh) git fetch -q origin "+refs/heads/main:refs/remotes/origin/main"
head=$(git rev-parse HEAD)
main=$(git rev-parse origin/main)
base=$(git merge-base origin/main HEAD)
branch=$(git symbolic-ref --short -q HEAD || basename "$PWD")
branch=${branch//\//-}
passes=$dev_state/runs/pregate
ledger=$passes/$branch.tsv
low=$((1 << 31))
[ -n "$range" ] || range=$((low + $(od -An -N4 -tu4 /dev/urandom | tr -d ' ') % (1 << 20)))
small=''
((scale >= 2)) || small="--scale $scale is less than 2"
((range >= low && range < 1 << 32)) || small="range $range is outside the rounds' band, 2^31 to 2^32"
t=$(mktemp -d)
# Off a branch, a run at GitHub is named after its worktree's folder.
tree=$t/head/$(basename "$top")
trap 'cd "$top"; git worktree remove --force "$tree" 2>/dev/null || true; git worktree remove --force "$t/main" 2>/dev/null || true; rm -rf "$t"' EXIT
# stop ends the runs this round placed: tryrun.sh and boxrun.sh cancel theirs at GitHub, and res passes the signal on. Its own groups' shells go first,
# as each would start its run again. Whatever this script waits for runs in the background, or the trap would run only after it.
below() { local p; for p in $(pgrep -P "$1"); do echo "$p"; below "$p"; done; }
stop() {
	local p n all placed=''
	trap '' INT TERM HUP
	all=$(below $$)
	for p in $all; do
		case $(ps -o command= -p "$p" 2>/dev/null) in
		*/tryrun.sh\ * | */boxrun.sh\ * | */bin/res\ *) placed+=" $p" ;;
		*/round.sh*) kill -KILL "$p" 2>/dev/null || true ;;
		esac
	done
	# shellcheck disable=SC2086 # pids
	[ -z "$placed" ] || kill -TERM $placed 2>/dev/null || true
	for n in $(seq 60); do
		# shellcheck disable=SC2086
		[ -n "$placed" ] && kill -0 $placed 2>/dev/null || break
		sleep 1
	done
	echo "round: stopped, and the runs it had placed with it" >&2
	exit 130
}
trap stop INT TERM HUP
mkdir "$t/head"
git worktree add -q --detach "$tree" "$head"
cd "$tree"
grep -q 'failed and named no seed' scripts/seeds.sh && grep -q SEEDS_PAST scripts/seeds.sh ||
	{ echo "round: scripts/seeds.sh at ${head:0:9} is older than this script and would hide a process that died: rebase onto main first" >&2; exit 2; }

# line KIND [FIELD...]: a line of the ledger.
line() { mkdir -p "$passes"; { printf '%s\t%s\t%s\t%s\t%s' "$1" "$head" "$(date +%s)" "$range" "$scale"; shift; [ $# = 0 ] || printf '\t%s' "$@"; echo; } >>"$ledger"; }
# Only a whole round, printed with what it ran, counts.
record() {
	[ -z "$small" ] || { echo "round: not recorded: $small"; return; }
	if [ -n "$holds" ]; then line round-part "$holds"; else line round; fi
	echo "round: recorded for ${head:0:9} in $ledger"
}

sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3' >"$t/list"
logs='' holds='' # holds: the commit whose whole round this one adds to
makelogs() {
	[ -z "$logs" ] || return 0
	mkdir -p "$dev_state/runs/round/$branch"
	find "$dev_state/runs/round/$branch" -mindepth 1 -maxdepth 1 -mtime +7 -exec rm -rf {} +
	logs=$(mktemp -d "$dev_state/runs/round/$branch/$(date +%m%d-%H%M%S)-XXXXXX")
	echo "round: logs in $logs"
}
res() { "$HOME/.claude/bin/res" run --cpu 4 --mem 6 --minutes "$1" --name "rock-solid round $branch: $2" -- "${@:3}"; }

# hear reads a test's output a line at a time: it returns 1 at a replay line, and keeps in said what the failure before it says, its numbers taken
# out: the last "file.go:N: " line before the replay, else the first after it (a subtest's, a panic).
hear='function plain(m) { gsub(/0x[0-9a-f]+/, "N", m); gsub(/[0-9]+/, "N", m); gsub(/[\t\r]/, " ", m); return substr(m, 1, 300) }
	function hear(l, m) {
		if (l ~ /^--- FAIL: /) last = ""
		if (match(l, /[A-Za-z0-9_]+[.]go:[0-9]+: /)) {
			m = substr(l, RSTART)
			if (m ~ /: replay: go test /) { said = last; last = ""; return 1 }
			last = plain(m)
			if (said == "") said = last
		} else if (l ~ /^panic: / && said == "") said = plain(l)
		return 0 }'
# replay WHERE LIST: each command of LIST ("package:test<TAB>seed<TAB>command..."), 24 a run, at the checkout WHERE, head or main; then
# $t/WHERE.said has "N<TAB>verdict<TAB>what the failure says" of each that ended, passes, fails or cannot run.
replay() {
	local where=$1 dir=$tree pids=() part=0 n=0 script='' name cmd log
	[ "$where" = head ] || dir=$t/main
	makelogs
	send() {
		part=$((part + 1)) log=$logs/$where-$part.log
		if [ $on = mac ]; then (cd "$dir" && res 20 "replays at $where" bash -c "$script") </dev/null >"$log" 2>&1 & wait $! || true
		else (cd "$dir" && exec "$H/boxrun.sh" bash -c "$script") </dev/null >"$log" 2>&1 & pids+=($!); fi
		script=''
	}
	while IFS=$'\t' read -r name _ cmd _; do
		n=$((n + 1))
		script+="o=\$($cmd 2>&1); rc=\$?; tail -n 1000 <<<\"\$o\"; if grep -q 'no tests to run' <<<\"\$o\"; then v='cannot run'; elif [ \$rc = 0 ]; then v=passes; elif grep -qF -- '--- FAIL: ${name#*:}' <<<\"\$o\"; then v=fails; else v='cannot run'; fi; echo \"round: replay $n \$v\"; "
		((n % 24)) || send
	done <"$2"
	[ -z "$script" ] || send
	[ ${#pids[@]} = 0 ] || wait "${pids[@]}" || true
	cat "$logs/$where"-*.log | awk "$hear"'
		/^round: replay [0-9]+ (passes|fails|cannot run)$/ { v = $4; print $3 "\t" (v == "cannot" ? "cannot run" : v) "\t" said; said = last = ""; next }
		{ hear($0) }' >"$t/$where.said"
}
answer() { awk -F'\t' -v n="$2" -v f="$3" '$1 == n { a = $f } END { print a }' "$t/$1.said"; }

own=0 mains=0
# fault SEEDS SEED NAME SAYS [REPLAY]: a failure of the change's own, printed, and owed by the rounds to come.
fault() {
	own=$((own + 1))
	printf 'FAIL %s%s: %s\n' "${3/:/ }" "$([ "$2" = - ] || echo " seed $2")" "$4"
	[ -z "${5:-}" ] || echo "     $5"
	printf '%s\t%s\t%s\t%s\n' "$3" "$1" "$2" "${5:-}" >>"$t/owes"
}
# judge LIST: whose each failing seed of LIST ("package:test<TAB>seed<TAB>command<TAB>seeds<TAB>what it says") is, by its replay at main's tip.
judge() {
	local n=0 name seed cmd seeds said theirs
	[ -s "$1" ] || return 0
	echo "round: $(grep -c . "$1") failing seeds, replayed at main's tip ${main:0:9}"
	[ -d "$t/main" ] || git worktree add -q --detach "$t/main" "$main"
	replay main "$1"
	while IFS=$'\t' read -r name seed cmd seeds said; do
		n=$((n + 1)) theirs=$(answer main $n 3)
		case $(answer main $n 2) in
		fails)
			if [ "$said" = "$theirs" ]; then
				mains=$((mains + 1))
				printf 'FAIL %s seed %s: %s\n     %s\n' "${name/:/ }" "$seed" "main's tip fails it too: main's bug, not the change's" "$cmd"
			else
				fault "$seeds" "$seed" "$name" "main's tip fails it otherwise: the change's
     here: ${said:-no message}
     main: ${theirs:-no message}" "$cmd"
			fi ;;
		passes) fault "$seeds" "$seed" "$name" "main's tip passes it: the change's$([ "$base" = "$main" ] || echo ", or main fixed it since ${base:0:9}, where the change starts")" "$cmd" ;;
		cannot*) fault "$seeds" "$seed" "$name" "main's tip cannot run it: the change's" "$cmd" ;;
		*) fault "$seeds" "$seed" "$name" "NOT JUDGED, no answer from its replay at main's tip: $logs/main-*.log" "$cmd" ;;
		esac
	done <"$1"
}
# failed: the lines in the ledger of a round that is no pass.
failed() {
	local name seeds seed cmd
	line round-failed "$own" "$mains"
	while IFS=$'\t' read -r name seeds seed cmd; do line round-owes "$name" "$seeds" "$seed" "$cmd"; done <"$t/owes"
}
: >"$t/owes"

# What earlier rounds found and none since passed, "package:test seeds seed range replay": a recorded round has run all that came before it in its file.
: >"$t/owed"
if [ -z "$tests" ]; then
	for f in "$passes"/*.tsv; do
		[ -e "$f" ] || continue
		awk -F'\t' -v OFS='\t' -v all="$([ "$f" != "$ledger" ] || echo 1)" -v head="$head" '$1 == "round" { n = 0 }
			$1 == "round-owes" && (all || $2 == head) { l[++n] = $2 OFS $6 OFS $7 OFS $8 OFS $4 OFS $9 } END { for (i = 1; i <= n; i++) print l[i] }' "$f"
	done | sort -u | while IFS=$'\t' read -r commit name rest; do
		# A branch's name may be used again after its change landed.
		! git merge-base --is-ancestor "$commit" origin/main 2>/dev/null || continue
		if awk -v n="$name" '$1 ":" $2 == n { f = 1 } END { exit !f }' "$t/list"; then printf '%s\t%s\n' "$name" "$rest" >>"$t/owed"
		else echo "round: ${name/:/ } failed in an earlier round and is no longer in the list of scripts/seeds.sh: not run again"; fi
	done
	awk -F'\t' -v OFS='\t' '$3 != "-" && !(($1, $3) in had) { had[$1, $3]; print $1, $3, $5, $2 }' "$t/owed" >"$t/pairs"
	if [ -s "$t/pairs" ]; then
		echo "round: $(grep -c . "$t/pairs") seeds that failed in an earlier round of this change run first"
		awk -F'\t' '{ print "  " $3 }' "$t/pairs"
		if [ -z "$dry" ]; then
			replay head "$t/pairs"
			n=0
			: >"$t/still"
			while IFS=$'\t' read -r name seed cmd seeds; do
				n=$((n + 1))
				case $(answer head $n 2) in
				passes) ;;
				fails) printf '%s\t%s\t%s\t%s\t%s\n' "$name" "$seed" "$cmd" "$seeds" "$(answer head $n 3)" >>"$t/still" ;;
				*) fault "$seeds" "$seed" "$name" "it failed in an earlier round, and its replay here did not run or gave no answer: $logs/head-*.log" "$cmd" ;;
				esac
			done <"$t/pairs"
			judge "$t/still"
			[ $own = 0 ] || { failed; echo "round: not recorded, and nothing else run: $own seeds of an earlier round still fail"; exit 1; }
			own=0 mains=0
			echo "round: none of them is a failure of the change's own any more"
		fi
	fi
fi

# The tests, "stage package test" a line, stage 1 for a package the change touches: gate-plan.sh's, which gives those to the gate's stage 1.
if [ -n "$tests" ]; then
	for n in $tests; do
		awk -v n="$n" '$2 == n { print 2, $1, $2; f = 1 } END { exit !f }' "$t/list" || { echo "round: $n is not in the list of scripts/seeds.sh" >&2; exit 2; }
	done | sort -u >"$t/tests"
else
	[ "$base" != "$head" ] || { echo "round: no change from main"; exit 0; }
	mkdir "$t/change"
	scripts/gate-changes.sh "$t/change" "$base" >"$t/kind"
	: >"$t/tests"
	if grep -qx code=true "$t/kind"; then
		EVENT=pull_request CHANGED_FILE=$t/change/changed SEEDS_DIFF=$t/change/seeds.diff GITHUB_STEP_SUMMARY=/dev/null scripts/gate-plan.sh --seeds 1 2 >"$t/plan" ||
			{ echo "round: scripts/gate-plan.sh --seeds failed: no plan, nothing run" >&2; exit 1; }
		jq -rs 'to_entries[] | (.key + 1) as $stage | .value[].units | split("\n")[] | "\($stage) \(.)"' "$t/plan" | awk 'NF > 2 { print $1, $2, $3 }' | sort | awk '!had[$2, $3]++' >"$t/tests"
	fi
	for c in $(awk -F'\t' '$1 == "round" { l[++n] = $2 } $1 == "round-owes" { n = 0 } END { for (i = n; i > 0; i--) if (!had[l[i]]++) print l[i] }' "$ledger" 2>/dev/null); do
		git cat-file -e "$c^{commit}" 2>/dev/null && [ "$c" != "$head" ] || continue
		git -c core.quotepath=off diff --no-renames --name-only "$c" "$head" >"$t/since"
		"$H/../gate-keep.sh" --seeded "$t/since" >"$t/reach" || echo all >"$t/reach"
		! grep -qx all "$t/reach" || continue
		holds=$c
		awk 'FILENAME == ARGV[1] { r[$0]; next } $2 in r' "$t/reach" "$t/tests" >"$t/part"
		mv "$t/part" "$t/tests"
		echo "round: only test files differ from ${c:0:9}, whose round holds for all but the seeded tests of: $(paste -s -d' ' - <"$t/reach" | grep . || echo none)"
		break
	done
	# A failure that named no seed is run again over its range, whether the change still reaches its test or not.
	awk -F'\t' '$3 == "-" { print $4, $1, $2 }' "$t/owed" | sort -u >"$t/again"
	if [ ! -s "$t/tests" ] && [ ! -s "$t/again" ]; then
		echo "round: ${head:0:9} reaches no seeded test"
		[ -n "$dry" ] || record
		exit 0
	fi
fi
[ -e "$t/again" ] || : >"$t/again"

# A group is at most 16,200 s of one process: 3 jobs of 4 for 1,350 s by the table, which take about twice that, of a try job's 60 minutes.
cap=16200
# "range seconds package:test seeds" each: a touched test's seeds are those of floor seconds when that is more than scale times its count.
awk -v scale="$scale" -v cap=$cap -v range="$range" -v note="$t/note" '
	FILENAME == ARGV[1] { count[$1 ":" $2] = $3; next }
	FILENAME == ARGV[2] { s[$1 ":" $2] = $3; next }
	function secs(k) { return k in s ? (s[k] > 0 ? s[k] : 1) : 600 }
	FILENAME == ARGV[3] { k = $2 ":" $3; t[++n] = k; touched[n] = $1 == 1; plain += secs(k) * scale; next }
	{ again += secs($2) * $3 / count[$2]; print $1, int(secs($2) * $3 / count[$2]) + 1, $2, $3 }
	function seeds(i, floor, c, m) { c = count[t[i]] * scale; m = touched[i] ? int(count[t[i]] * floor / secs(t[i])) : 0; return m > c ? m : c }
	function sum(floor, i, x) { for (i = 1; i <= n; i++) x += seeds(i, floor) * secs(t[i]) / count[t[i]]; return x }
	END { most = 18 * cap / 3; if (plain > most) most = plain
		for (floor = 600; floor > 0 && sum(floor) > most + cap / 3; floor -= 150) cut = 1
		for (i = 1; i <= n; i++) { c = seeds(i, floor); x = c * secs(t[i]) / count[t[i]]; near += touched[i]; print range, int(x) + (x > int(x)), t[i], c }
		if (near) print "round: " near " of them of packages the change touches, each for " (floor ? "at least " floor " s" (cut ? ", cut from 600 s to stay within about 18 jobs" : "") : "its --scale alone, as 600 s would pass 18 jobs") >note }' \
	"$t/list" scripts/seed-times.tsv "$t/tests" "$t/again" >"$t/secs"
sort -k2,2nr -k3 "$t/secs" -o "$t/secs"
read -r _ longest name _ <"$t/secs"
((longest <= cap)) || { echo "round: at --scale $scale ${name#*:} alone may take a job past its hour: --scale $((cap * scale / longest)) at most, and a second round for more seeds" >&2; exit 2; }
# "jobs seconds range package:test=seeds..." a group, one range each. As few jobs as hold the seconds, the last group taking what is left over 3 a
# group, when the tests, longest first to the least loaded job, then fit; else even groups.
ranges=$(awk '{ print $1 }' "$t/secs" | sort -u)
for r in $range $(grep -vx "$range" <<<"$ranges" || true); do
	awk -v cap=$cap -v r="$r" '$1 == r { s[++n] = $2; t[n] = $3 "=" $4; sum += $2 }
		function up(x) { return int(x) + (x > int(x)) }
		function deal(even, i, j, m, worst) {
			for (j = 1; j <= k; j++) { g[j] = 0; l[j] = ""; size[j] = j < k || even ? 3 : up(sum * 3 / cap) - 3 * (k - 1) }
			for (i = 1; i <= n; i++) { m = 1; for (j = 2; j <= k; j++) if ((g[j] + s[i]) / size[j] < (g[m] + s[i]) / size[m]) m = j; g[m] += s[i]; l[m] = l[m] " " t[i] }
			for (j = 1; j <= k; j++) if (g[j] / size[j] > worst) worst = g[j] / size[j]
			return worst }
		END { k = up(sum / cap)
			if (deal(0) > cap / 3 * 1.05) deal(1)
			for (j = 1; j <= k; j++) if (g[j]) { jobs = up(g[j] * 3 / cap - 0.05); print (jobs > 3 ? 3 : jobs < 1 ? 1 : jobs), g[j], r l[j] } }' "$t/secs"
done >"$t/groups"
groups=$(grep -c . "$t/groups")
[ $on = hosted ] || { sed 's/^[0-9]*/1/' "$t/groups" >"$t/one" && mv "$t/one" "$t/groups"; }
echo "round: $(grep -c . "$t/secs") seeded tests at ${head:0:9} (main's tip ${main:0:9}), SEEDS_RANGE=$range scale $scale, $groups groups on $on"
[ ! -s "$t/note" ] || cat "$t/note"
awk '{ jobs += $1; secs += $2; for (i = 4; i <= NF; i++) { split($i, a, "="); n += a[2] } }
	END { print "round: " n " seeds in " jobs " jobs, about " int(secs / 120 + 1) " job-minutes" }' "$t/groups"
i=0
while read -r jobs secs r names; do
	i=$((i + 1))
	echo "  group $i: about $((secs / jobs / 120 + 1)) min in $jobs jobs$([ "$r" = "$range" ] || echo ", again over range $r"): $names"
done <"$t/groups"
[ -z "$small" ] || [ -n "$tests" ] || echo "round: a pass will not be recorded: $small"
[ -z "$dry" ] || exit 0
makelogs

# run I JOBS SECONDS RANGE TEST...: runs group I and leaves group-I.rc, 0 passed, 1 failed or 255 no result, and group-I.log, "job<TAB>line" of each line
# its jobs printed.
run() {
	local i=$1 jobs=$2 secs=$3 rc=0 id='' try suffix=r$1
	# A process of a job on its own may take the job's whole time, past seeds.sh's 30 minutes.
	local env=("SEEDS_RANGE=$4" SEEDS_PAST=10 KEEP_GOING=1 "TIMEOUT=$([ $on = mac ] && echo 150m || echo 50m)")
	shift 4
	if [ $on = mac ]; then
		res $((secs / 240 + 1)) "group $i" env "${env[@]}" JOBS=4 scripts/seeds.sh "$@" </dev/null >"$logs/group-$i.out" 2>&1 || rc=1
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
	echo "round: $(date +%H:%M): group $i $(case $rc in (0) echo passed ;; (1) echo "has failures" ;; (*) echo "has no result" ;; esac)"
}
# ends LOG: how many jobs ran every test, as seeds.sh's last line says.
ends() { grep -cE $'\t(part [0-9]+/[0-9]+ of )?[0-9]+ seeds in [0-9]+ s$' "$1" || true; }

i=0 pids=()
while read -r jobs secs r names; do
	i=$((i + 1))
	# shellcheck disable=SC2086 # a test's name has no space
	run $i "$jobs" "$secs" "$r" $names &
	pids+=($!)
	[ $on != mac ] && [ -z "$dev_cloud" ] || wait $! || true
done <"$t/groups"
[ ${#pids[@]} = 0 ] || wait "${pids[@]}" || true

# replays: judge's lines of each failing seed; unnamed: "package:test seeds group" of each test with a process or a job that failed and named none;
# unrun: "package:test left seeds" of each process that stopped; lost: each group not run to its end. Each group by itself, so none hides another's.
: >"$t/replays"; : >"$t/unnamed"; : >"$t/unrun"; : >"$t/lost"
i=0
while read -r jobs _ _ names; do
	i=$((i + 1))
	rc=$(cat "$logs/group-$i.rc" 2>/dev/null || echo 255)
	[ "$rc" != 0 ] || continue
	log=$logs/group-$i.log
	if [ "$rc" != 1 ] || [ "$(ends "$log")" -lt "$jobs" ]; then
		echo "group $i did not run every test to its end: $names; $logs/group-$i.out" >>"$t/lost"
		[ "$rc" = 1 ] || continue
	fi
	: >"$t/g.replays"; : >"$t/g.unnamed"
	awk -F'\t' -v OFS='\t' -v group="$i" -v names="$names" -v replays="$t/g.replays" -v unnamed="$t/g.unnamed" -v unrun="$t/unrun" "$hear"'
		function keep() { if (key != "") say[key] = said; key = "" }
		BEGIN { n = split(names, a, " "); for (i = 1; i <= n; i++) { split(a[i], w, "="); count[w[1]] = w[2] } }
		$1 != job { keep(); job = $1; last = "" }
		{ l = substr($0, length($1) + 2) }
		l ~ /^(--- FAIL: |FAIL [^ ]+ Test|ok )/ { keep() }
		l ~ /: replay: go test / { keep() }
		hear(l) && match(l, /replay: go test \.\/[A-Za-z0-9_.\/-]+ -run [^ ]+ -seed [0-9]+( -[a-z.-]+=[A-Za-z0-9_.-]+)*$/) {
			c = substr(l, RSTART + 8, RLENGTH - 8); name = c; sub(/.* -run .\^/, "", name); sub(/[$].*/, "", name)
			p = c; sub(/^go test \.\//, "", p); sub(/ .*/, "", p); name = p ":" name
			s = c; sub(/.* -seed /, "", s); sub(/ .*/, "", s); seen[$1, name]
			if (!((name, s) in had)) { had[name, s]; key = ++rows; row[key] = name OFS s OFS c OFS (count[name] + 0) } }
		match(l, /FAIL [^ ]+ Test[A-Za-z0-9_]+ over /) { split(substr(l, RSTART), w, " "); bad[$1 SUBSEP w[2] ":" w[3]] = w[2] ":" w[3] }
		l ~ / failed and named no seed$/ { split(l, w, " "); sub(/:$/, "", w[2]); mute[w[1] ":" w[2]] }
		l ~ /: left [0-9]+ of [0-9]+ seeds unrun after [0-9]+ failures$/ { split(l, w, " "); sub(/:$/, "", w[2]); print w[1] ":" w[2], w[4], w[6] >>unrun }
		END { keep(); for (i = 1; i <= rows; i++) print row[i], say[i] >>replays
			for (k in bad) if (!(k in seen)) mute[bad[k]]; for (name in mute) print name, count[name], group >>unnamed }' "$log"
	# A failed job whose log shows no failure is no pass either.
	[ -s "$t/g.replays" ] || [ -s "$t/g.unnamed" ] || echo "group $i failed and its log names no test: $logs/group-$i.out" >>"$t/lost"
	cat "$t/g.replays" >>"$t/replays"
	sort "$t/g.unnamed" >>"$t/unnamed"
done <"$t/groups"

judge "$t/replays"
while IFS=$'\t' read -r name seeds group; do
	fault "$seeds" - "$name" "a process of it failed and named no seed (a timeout, killed, a build): the change's; grep -n '${name#*:}' $logs/group-$group.log"
done <"$t/unnamed"
sed 's/^/LOST /' "$t/lost"
awk -F'\t' '{ left[$1] += $2; of[$1] = $3 } END { for (n in left) { m = n; sub(/:/, " ", m)
	print "LEFT " m ": " left[n] " of its " of[n] " seeds unrun, past 10 failing seeds of a process" (left[n] * 10 > of[n] ? ", over a tenth of them" : "") } }' "$t/unrun" | sort >"$t/left"
cat "$t/left"
echo "round: SEEDS_RANGE=$range scale $scale: $own failures of the change's own, $mains of main's, $(grep -c . "$t/lost" || true) groups not run to their end"
if [ $own != 0 ] || [ -s "$t/lost" ] || grep -q ', over a tenth of them$' "$t/left"; then
	[ $own != 0 ] || [ -s "$t/lost" ] || echo "round: main's own failures left too much unrun to say anything of the change: fix those first"
	failed
	echo "round: not recorded; the same seeds again: $0 --scale $scale --range $range${tests}"
	exit 1
fi
if [ -n "$tests" ]; then echo "round: of the tests named alone, so not recorded"; else record; fi
exit 0
}
