#!/bin/bash
# Records a swept range in ledger.tsv on the branch sweep-ledger and opens or comments its issues
# (tools/sweep record), from the workflow run in GITHUB_*, or the run SWEEP_RUN names (tools/fleet).
#   sweep-record.sh range jobs part-dir...
# SWEEP_FLAGS adds flags to tools/sweep record; with -dry-run among them the row is not pushed. SWEEP_NOTE,
# a paragraph, goes into each issue's body.
# The hosted and night lanes record at any time, so a rejected push takes the ledger again and adds
# the same row to it; the issues are opened once.
set -uo pipefail
range=$1 jobs=$2
shift 2
if git fetch -q origin sweep-ledger; then
	git worktree add -q --detach ledger FETCH_HEAD
else
	git worktree add -q --orphan -b sweep-ledger ledger
fi
status=0
go run ./tools/sweep record ${SWEEP_FLAGS:-} ${SWEEP_NOTE:+-note "$SWEEP_NOTE"} -ledger ledger/ledger.tsv -commit "$GITHUB_SHA" -range "$range" -jobs "$jobs" \
	-run "${SWEEP_RUN:-$GITHUB_SERVER_URL/$GITHUB_REPOSITORY/actions/runs/$GITHUB_RUN_ID}" "$@" || status=$?
row=$(tail -n 1 ledger/ledger.tsv)
echo "$row"
[[ " ${SWEEP_FLAGS:-} " != *" -dry-run "* ]] || exit $status
cd ledger
for try in 1 2 3 4 5; do
	git add ledger.tsv
	git -c user.name='github-actions[bot]' -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
		commit -q -m "sweep: range $range at ${GITHUB_SHA:0:12}"
	git push -q origin HEAD:sweep-ledger && exit $status
	((try < 5)) || break
	sleep $((try * 7))
	git fetch -q origin sweep-ledger && git reset -q --hard FETCH_HEAD
	echo "$row" >>ledger.tsv
done
echo "could not push the ledger row for range $range" >&2
exit 1
