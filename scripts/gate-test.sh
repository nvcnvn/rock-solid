#!/bin/bash
# The gate's Go tests, as gate.yml's test jobs, pregate.sh (an agent's checks before review) and gate-branch.sh run them:
#   scripts/gate-test.sh [package...]
# A package is ./internal/x or its import path; rest is every package gate-plan.sh gives no job of its own, the raft fork
# with them; ./third_party/raft is the fork's own tests (scripts/raft-tests.sh); with none, everything. ./internal/x#1/2 is
# the first of two parts of a package's tests, as the gate's jobs name them: the parts share out what go test -list names
# by the seconds in scripts/test-times.tsv, so a test is in exactly one; --names ./internal/x#1/2 prints a part's. Beside go test,
# internal/node runs the fault-cost table (scripts/fault-cost.sh), cmd/rock-solid two tests under the race detector and
# internal/driver/uring its crash test at two more seeds.
# No pass comes from Go's test cache. It stops at the first go test that fails; KEEP_GOING=1 runs the rest too.
# For the machine: TEST_P packages at once (default 3), TEST_PARALLEL tests of one at once (default 4), GOMEMLIMIT for each
# (default 6GiB), TEST_TIMEOUT for a package or part (default 50m, which the whole chunk store needs; the gate's jobs set less). The defaults suit 4 cpu and 16 GB, where chunkstore's four parallel tests otherwise take 8.5 GB and
# another package near 9 GB. CI=true makes a test fail where it would skip for want of java, FUSE or the like.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOMEMLIMIT=${GOMEMLIMIT:-6GiB}

# names PACKAGE#I/N: that part's tests, a line each: longest first to the part with the least so far, one with no row as 0.4 s.
names() {
	local p=${1%#*} part=${1##*#} all
	[[ $part =~ ^([1-9][0-9]*)/([1-9][0-9]*)$ ]] && ((BASH_REMATCH[1] <= BASH_REMATCH[2])) || { echo "gate-test: no such part: $1" >&2; return 1; }
	all=$(go test -list . "$p") || { echo "$all" >&2; return 1; }
	grep -E '^(Test|Fuzz|Example)[A-Za-z0-9_]*$' <<<"$all" |
		awk -v p="$p" 'FILENAME != "-" { if ($1 == p) s[$2] = $3; next } { print ($1 in s ? s[$1] : 0.4) "\t" $1 }' scripts/test-times.tsv - |
		LC_ALL=C sort -t$'\t' -k1,1nr -k2 |
		awk -F'\t' -v i="${part%/*}" -v n="${part#*/}" '{ m = 1; for (k = 2; k <= n; k++) if (s[k] < s[m]) m = k; s[m] += $1; if (m == i) print $2 }' | grep .
}
if [ "${1:-}" = --names ]; then names "$2"; exit; fi

raft= pkgs=() parts=()
[ $# -gt 0 ] || set -- ./... ./third_party/raft
for p; do
	case $p in
	rest)
		raft=1
		rest=$(scripts/gate-plan.sh --rest)
		# shellcheck disable=SC2206
		pkgs+=($rest)
		;;
	./third_party/raft) raft=1 ;;
	*'#'*) parts+=("$p") ;;
	*) pkgs+=("$p") ;;
	esac
done

status=0
run() { "$@" || { status=1; [ -n "${KEEP_GOING:-}" ] || exit 1; }; }
# named: a go test of one package, its last word, with -run of one test; go test passes where there is no such test, here it fails.
named() { "$@" 2>&1 | awk -v p="${*: -1}" '{ print; fflush() } /no tests to run/ { n = 1 } END { if (n) print "FAIL\t" p "\tno test matches the -run filter"; exit n }'; }

if [ $((${#pkgs[@]} + ${#parts[@]})) -gt 0 ]; then
	paths=
	gotest=(go test -p "${TEST_P:-3}" -parallel "${TEST_PARALLEL:-4}" -count=1 -timeout "${TEST_TIMEOUT:-50m}")
	if [ ${#pkgs[@]} -gt 0 ]; then
		paths=$(go list -e "${pkgs[@]}")
		run "${gotest[@]}" "${pkgs[@]}"
	fi
	for p in ${parts[@]+"${parts[@]}"}; do
		tests=$(names "$p")
		echo "gate-test: $p: $(grep -c . <<<"$tests") tests"
		run named "${gotest[@]}" -run "^($(paste -s -d'|' - <<<"$tests"))\$" "${p%#*}"
		# What runs beside a package's tests runs with its first part.
		[[ $p != *'#1/'* ]] || paths+=$'\n'$(go list -e "${p%#*}")
	done
	if grep -q '/internal/node$' <<<"$paths"; then run scripts/fault-cost.sh; fi
	if [ "$(go env GOOS)" != linux ]; then
		echo "gate-test: on $(go env GOOS), so no Linux-only test ran: the race run, the crash seeds and *_linux_test.go"
	else
		if grep -q '/cmd/rock-solid$' <<<"$paths"; then
			for t in TestRingsLeaveALateLoopsDump TestRecorderLeavesALateLoopsSession; do
				run named go test -race -count=1 -run "^$t\$" ./cmd/rock-solid
			done
		fi
		if grep -q '/internal/driver/uring$' <<<"$paths"; then
			for seed in 2 3; do
				RS_CRASH_SEED=$seed run named go test -count=1 -run '^TestCrashOnARealDisk$' ./internal/driver/uring
			done
		fi
	fi
fi
[ -z "$raft" ] || GOMEMLIMIT=1GiB run scripts/raft-tests.sh
# pregate-run.sh takes a package as passed beside a failure only under this line.
echo "gate-test: every run ended"
exit $status
