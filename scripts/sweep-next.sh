#!/bin/bash
# Prints the range a sweep lane runs at GITHUB_SHA (tools/sweep next, its flags given): ledger.tsv from
# the branch sweep-ledger, and the tests an open sweep issue tracks, whose failed ranges wait for
# their fix. Fails when the ledger or the issues cannot be read (GH_TOKEN, issues: read); a missing
# branch is an empty ledger.
set -euo pipefail
if git fetch -q origin sweep-ledger; then
	git show FETCH_HEAD:ledger.tsv >ledger.tsv
else
	absent=0
	git ls-remote --exit-code origin sweep-ledger >/dev/null || absent=$?
	[ "$absent" = 2 ] || { echo "sweep-next: cannot read the branch sweep-ledger" >&2; exit 1; }
	: >ledger.tsv
fi
# ponytail: the first 100 open sweep issues; past that a range of the rest is swept again and fails again.
known=$(curl -fsSL -H "Authorization: Bearer $GH_TOKEN" -H "Accept: application/vnd.github+json" \
	"$GITHUB_API_URL/search/issues?per_page=100&q=$(jq -rn --arg q "repo:$GITHUB_REPOSITORY is:issue is:open in:title sweep:" '$q | @uri')" |
	jq -r '.items[].title | capture("^sweep: (?<t>\\S+) fails at ").t' | paste -sd, -)
go run ./tools/sweep next "$@" -commit "$GITHUB_SHA" -known "$known" ledger.tsv
