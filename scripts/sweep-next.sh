#!/bin/bash
# Prints the parts a sweep lane runs now at GITHUB_SHA (default HEAD) as one line of JSON, a list of
#   {row, range, shard, shards, scale, tests[, canary]}
#   scripts/sweep-next.sh            the hosted lane's: none, [], while a gate or try run whose latest attempt started
#                                    in the last 2 hours is queued or in progress, as they need its runners
#   scripts/sweep-next.sh -night     the night lane's
# In a workflow it also writes them to GITHUB_OUTPUT as parts; stderr lists them. Each is a ledger row of its own:
# scripts/sweep-part.sh -plan runs one and scripts/sweep-record.sh -parts records them. scale is SEEDS_SCALE and tests
# TESTS, empty for every test. For the hosted lane, when packages changed recently (scripts/sweep-follow.sh), every second
# part is one of a fresh range of its own that runs those packages' tests alone, scale times over. When one is due, its
# first part is the canary, canary 1: the toy protocol's test with a bug planted (RS_SWEEP_CANARY), which
# scripts/sweep-canary.sh looks for once it is recorded.
# The ledger comes from the branch sweep-ledger, a missing one empty, or is the file SWEEP_LEDGER names; the tests an open
# sweep issue tracks, whose failed parts wait for their fix, come from GitHub. Fails when any of these cannot be read,
# so no sweep runs blind beside a gate. It changes nothing, so it runs anywhere with git, go, jq, curl, and gh or a GH_TOKEN
# (issues: read; actions: read for the hosted lane).
set -euo pipefail
cd "$(dirname "$0")/.."
lane=${1:-}
[ -z "$lane" ] || [ "$lane" = -night ] || { sed -n '2,6p' "$0" >&2; exit 2; }
sha=${GITHUB_SHA:-$(git rev-parse HEAD)}
repo=${GITHUB_REPOSITORY:-nvcnvn/rock-solid}
export GH_TOKEN=${GH_TOKEN:-$(gh auth token)}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
plan() {
	jq -r '.[] | "row \(.row): range \(.range) part \(.shard)/\(.shards), \(.scale) times, \(if .tests == "" then "every test" else .tests end)\(if .canary then ", the canary" else "" end)"' <<<"$1" >&2
	echo "$1"
	[ -z "${GITHUB_OUTPUT:-}" ] || echo "parts=$1" >>"$GITHUB_OUTPUT"
}
if [ -z "$lane" ]; then
	since=$(jq -rn 'now - 7200 | todate')
	for wf in gate.yml try.yml; do
		n=$(gh run list --repo "$repo" --workflow $wf --limit 50 --json status,startedAt \
			-q "[.[] | select(.status != \"completed\" and .startedAt >= \"$since\")] | length")
		((n == 0)) || { echo "$n $wf runs queued or in progress; no sweep this half hour" >&2; plan '[]'; exit 0; }
	done
fi
ledger=${SWEEP_LEDGER:-$tmp/ledger.tsv}
if [ -n "${SWEEP_LEDGER:-}" ]; then
	:
elif git fetch -q origin sweep-ledger; then
	git show FETCH_HEAD:ledger.tsv >"$ledger"
else
	absent=0
	git ls-remote --exit-code origin sweep-ledger >/dev/null || absent=$?
	[ "$absent" = 2 ] || { echo "sweep-next: cannot read the branch sweep-ledger" >&2; exit 1; }
	: >"$ledger"
fi
# ponytail: the first 100 open sweep issues; past that a range of the rest is swept again and fails again.
known=$(curl -fsSL -H "Authorization: Bearer $GH_TOKEN" -H "Accept: application/vnd.github+json" \
	"${GITHUB_API_URL:-https://api.github.com}/search/issues?per_page=100&q=$(jq -rn --arg q "repo:$repo is:issue is:open in:title sweep:" '$q | @uri')" |
	jq -r '.items[].title | capture("^sweep: (?<t>\\S+) fails at ").t' | paste -sd, -)
parts=$(go run ./tools/sweep next $lane -commit "$sha" -known "$known" "$ledger" | sed 's/$/ 1/')
canary=
if [ -z "$lane" ]; then
	canary=$(go run ./tools/sweep next -canary "$ledger")
	[ -z "$canary" ] || canary="$canary 1 TestTheFixedProtocolKeepsEveryAcknowledgedWrite"$'\n'
	follow=$(scripts/sweep-follow.sh)
	if [ -n "$follow" ]; then
		fresh=$parts
		# The draw is of a range the ledger does not hold, which may be the one just drawn for every test.
		while grep -q "^${fresh%% *} " <<<"$parts"; do
			fresh=$(go run ./tools/sweep next -fresh -commit "$sha" "$ledger" | sed "s/\$/ $follow/")
		done
		parts=$(paste -d '\n' <(echo "$parts") <(echo "$fresh") | grep .)
	fi
fi
plan "$(jq -Rnc --arg canary "$canary" '[inputs | split(" ") | (.[:5] | map(tonumber)) as $n
	| {row: $n[0], range: $n[1], shard: $n[2], shards: $n[3], scale: $n[4], tests: (.[5:] | join(" "))}]
	| if $canary != "" then .[0].canary = "1" else . end' <<<"$canary$parts")"
