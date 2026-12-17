#!/bin/bash
# Records what a sweep ran in ledger.tsv on the branch sweep-ledger and opens or comments its issues
# (tools/sweep record), from the workflow run in GITHUB_*, or the run SWEEP_RUN names (tools/fleet). To see what it would
# do from any machine: SWEEP_FLAGS=-dry-run GITHUB_SHA=<commit swept> PARTS=<plan> scripts/sweep-record.sh -parts parts
#   sweep-record.sh range jobs part-dir...     one row for the range, its parts run by that many jobs
#   PARTS=json sweep-record.sh -parts dir      a row for each part of the plan (scripts/sweep-next.sh) that finished: its
#                                              output is in dir/sweep-part-<row>. Fails when dir holds a part the plan
#                                              lacks, rather than drop it.
#   sweep-record.sh -row line                  the line as given (scripts/sweep-canary.sh)
# SWEEP_FLAGS adds flags to tools/sweep record; with -dry-run among them no row is pushed. SWEEP_NOTE,
# a paragraph, goes into each issue's body.
# The lanes record at any time, so a rejected push takes the ledger again and adds the same rows to it; the issues are
# opened once.
set -uo pipefail
GITHUB_SHA=${GITHUB_SHA:-$(git rev-parse HEAD)}
SWEEP_RUN=${SWEEP_RUN:-${GITHUB_RUN_ID:+$GITHUB_SERVER_URL/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID}}
git worktree remove --force ledger 2>/dev/null
if git fetch -q origin sweep-ledger; then
	git worktree add -q --detach ledger FETCH_HEAD
else
	git worktree add -q --orphan -b sweep-ledger ledger
fi
touch ledger/ledger.tsv
# A last line cut short keeps to itself: the next row starts a line.
[ -z "$(tail -c 1 ledger/ledger.tsv)" ] || echo >>ledger/ledger.tsv
held=$(wc -l <ledger/ledger.tsv)
status=0
record() {
	local range=$1 jobs=$2
	shift 2
	go run ./tools/sweep record ${SWEEP_FLAGS:-} ${SWEEP_NOTE:+-note "$SWEEP_NOTE"} -ledger ledger/ledger.tsv -commit "$GITHUB_SHA" -range "$range" -jobs "$jobs" \
		-run "${SWEEP_RUN:-a run by hand}" "$@" || status=$?
}
if [ "$1" = -parts ]; then
	what="parts of ${SWEEP_RUN:-a run by hand}" n=0
	for row in $(jq -r '.[].row' <<<"$PARTS"); do
		[ -d "$2/sweep-part-$row" ] || continue
		record "$row" 1 "$2/sweep-part-$row"
		n=$((n + 1))
	done
	came=$(find "$2" -mindepth 1 -maxdepth 1 2>/dev/null | wc -l)
	echo "recorded $n of the $(jq length <<<"$PARTS") parts planned"
	((came == n)) || { echo "::error::$came parts were uploaded and $n recorded: $(ls "$2")"; status=1; }
elif [ "$1" = -row ]; then
	what="$(cut -f3,7 <<<"$2" | tr '\t' ' ')"
	echo "$2" >>ledger/ledger.tsv
else
	what="range $1"
	record "$@"
fi
rows=$(tail -n +$((held + 1)) ledger/ledger.tsv)
[ -n "$rows" ] || exit $status
echo "$rows"
[[ " ${SWEEP_FLAGS:-} " != *" -dry-run "* ]] || exit $status
cd ledger
for try in 1 2 3 4 5; do
	git add ledger.tsv
	git -c user.name='github-actions[bot]' -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
		commit -q -m "sweep: $what at ${GITHUB_SHA:0:12}"
	git push -q origin HEAD:sweep-ledger && exit $status
	((try < 5)) || break
	sleep $((try * 7))
	git fetch -q origin sweep-ledger && git reset -q --hard FETCH_HEAD
	[ -z "$(tail -c 1 ledger.tsv)" ] || echo >>ledger.tsv
	echo "$rows" >>ledger.tsv
done
echo "could not push the ledger rows for $what" >&2
exit 1
