#!/bin/bash
# Prints why seeds-main.yml's full run of the gate's seeds (the regression lane's next range, tools/sweep next -main)
# is due at HEAD, main's tip, or nothing.
#   scripts/seeds-full-due.sh ledger.tsv
# With no ledger it reads the branch's and prints what seeds-main.yml's plan does with the answer: why=, empty when not
# due, and range=, the range to run.
# The last full run is the last finished row of the regression lane (range 0 or from 2^32) in ledger.tsv (branch
# sweep-ledger): passed, or failed with
# every failure a test's, as a part that died with none named ("?", a build break or a module download timing out)
# ran few of its seeds. It is due once 10 landings, commits since that row's that a gate push ran on, reached
# main; after one, as soon as the window is empty: no gate run queued or in progress, and no try run that
# started in the last 2 hours, as the sweep yields (a gate can run for hours in a burst). With no such row, or
# one whose commit main lost, it is due now. Never at a commit with a row of the lane already, which the lane takes
# one per commit and lane: a run cut short or died there is retried after the next landing. Fails when GitHub can't be
# read.
set -euo pipefail
if [ $# = 0 ]; then
	ledger=$(mktemp)
	trap 'rm -f "$ledger"' EXIT
	if git fetch -q origin sweep-ledger; then git show FETCH_HEAD:ledger.tsv >"$ledger"; fi
	why=$("$0" "$ledger")
	echo "${why:-not due}" >&2
	range=$(go run ./tools/sweep next -main "$ledger")
	printf 'why=%s\nrange=%s\n' "$why" "$range"
	exit 0
fi
ledger=$1
head=$(git rev-parse HEAD)
last=$(awk -F'\t' '($3 == 0 || $3 >= 4294967296) && ($7 == "ok" || $7 == "fail" && $8 !~ /(^|,)\?@/) { c = $2 } END { print c }' "$ledger")
awk -F'\t' -v h="$head" '($3 == 0 || $3 >= 4294967296) && $2 == h { f = 1 } END { exit !f }' "$ledger" && exit 0
[ -n "$last" ] || { echo "no full run of the gate's seeds recorded yet"; exit 0; }
git merge-base --is-ancestor "$last" HEAD 2>/dev/null || { echo "the last full run's commit ${last:0:12} is not on main"; exit 0; }
tips=$(gh run list --workflow gate.yml --event push --limit 1000 --json headSha -q '.[].headSha')
n=$(git rev-list "$last..HEAD" | grep -cxFf <(echo "$tips") || true)
((n > 0)) || exit 0
range="${last:0:12}..${head:0:12}"
((n < 10)) || { echo "$n landings in $range"; exit 0; }
since=$(jq -rn 'now - 7200 | todate')
for wf in gate.yml try.yml; do
	[ $wf = gate.yml ] && from= || from=$since
	busy=$(gh run list --workflow $wf --limit 50 --json status,startedAt -q "[.[] | select(.status != \"completed\" and .startedAt >= \"$from\")] | length")
	((busy == 0)) || exit 0
done
echo "$n landings in $range, in an empty window"
