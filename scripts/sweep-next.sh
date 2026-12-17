#!/bin/bash
# Prints the parts a sweep lane runs at GITHUB_SHA (tools/sweep next, its flags given) as one line of JSON, a list of
#   {row, range, shard, shards, scale, tests[, canary]}
# each a ledger row of its own (scripts/sweep-record.sh): ledger.tsv comes from the branch sweep-ledger, and the tests an
# open sweep issue tracks, whose failed parts wait for their fix, from GitHub. scale is SEEDS_SCALE and tests TESTS,
# empty for every test. For the hosted lane (no flags), when packages changed recently (scripts/sweep-follow.sh), every
# second part is one of a fresh range of its own that runs those packages' tests alone, scale times over. When
# one is due, the hosted lane's first part is the canary, canary 1: the toy protocol's test with a bug planted
# (RS_SWEEP_CANARY), which scripts/sweep-canary.sh looks for once it is recorded. Fails when the
# ledger or the issues cannot be read (GH_TOKEN, issues: read); a missing branch is an empty ledger.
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
parts=$(go run ./tools/sweep next "$@" -commit "$GITHUB_SHA" -known "$known" ledger.tsv | sed 's/$/ 1/')
canary=
if [ $# = 0 ]; then
	canary=$(go run ./tools/sweep next -canary ledger.tsv)
	[ -z "$canary" ] || canary="$canary 1 TestTheFixedProtocolKeepsEveryAcknowledgedWrite"$'\n'
	follow=$(scripts/sweep-follow.sh)
	if [ -n "$follow" ]; then
		fresh=$parts
		# The draw is of a range the ledger does not hold, which may be the one just drawn for every test.
		while grep -q "^${fresh%% *} " <<<"$parts"; do
			fresh=$(go run ./tools/sweep next -fresh -commit "$GITHUB_SHA" ledger.tsv | sed "s/\$/ $follow/")
		done
		parts=$(paste -d '\n' <(echo "$parts") <(echo "$fresh") | grep .)
	fi
fi
jq -Rnc --arg canary "$canary" '[inputs | split(" ") | (.[:5] | map(tonumber)) as $n
	| {row: $n[0], range: $n[1], shard: $n[2], shards: $n[3], scale: $n[4], tests: (.[5:] | join(" "))}]
	| if $canary != "" then .[0].canary = "1" else . end' <<<"$canary$parts"
