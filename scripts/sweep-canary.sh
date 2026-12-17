#!/bin/bash
#   GITHUB_SHA=<commit swept> PARTS=<plan> scripts/sweep-canary.sh <parts directory>
# After sweep-record.sh -parts in the hosted sweep's record job: when the run's plan (PARTS) held the canary and its
# part finished (in the directory given), checks that the bug planted in it came out the far end, as a failing row
# in ledger.tsv on the branch sweep-ledger and as an open issue labelled canary that names its seed and that its
# replays failed, read back from GitHub. Then it records the next range with result "caught", which the Test health
# issue counts (scripts/test-health.tsv), and fails otherwise. Closes every open canary issue either way.
set -euo pipefail
row=$(jq -r '.[] | select(.canary) | .row' <<<"$PARTS")
[ -n "$row" ] && [ -d "$1/sweep-part-$row" ] || { echo "no canary ran"; exit 0; }
git fetch -q origin sweep-ledger
failure=$(git show FETCH_HEAD:ledger.tsv | awk -F'\t' -v r="$row" -v c="$GITHUB_SHA" '$3 == r && $2 == c && $7 == "fail" { print $8 }')
found=
for try in 1 2 3; do
	issues=$(gh issue list --label canary --state open --json number,body)
	[ -z "$failure" ] || found=$(jq -r --arg seed " -seed ${failure##*@} " \
		'[.[] | select(.body | contains($seed) and contains("failed both times")) | .number][0] // empty' <<<"$issues")
	[ -z "$found" ] || break
	sleep $((try * ${CANARY_WAIT:-5}))
done
for n in $(jq -r '.[].number' <<<"$issues"); do gh issue close "$n"; done
if [ -z "$failure" ] || [ -z "$found" ]; then
	echo "::error::the canary's planted bug was lost: ledger row $row names \"$failure\", and the issue naming its seed is \"${found:-none}\""
	exit 1
fi
echo "canary caught: $failure in row $row and issue #$found"
"$(dirname "$0")/sweep-record.sh" -row "$(printf '%s\t%s\t%s\t0\t1\t0.0\tcaught\t%s' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$GITHUB_SHA" $((row + 1)) "$failure")"
