#!/bin/bash
# gate-plan.sh: prints the gate's model jobs, the JSON matrix of gate.yml's models job, for the ci and
# negative configurations with no pass cached under the hash of their model's spec, the configuration
# and the TLC pin. Only passes saved by a push to main or gate/** count; RECHECK=true ignores them all.
# Reads EVENT, MAC_RUNNERS, RECHECK and GH_REPO; appends what it decided to GITHUB_STEP_SUMMARY.
#
# Longest first, packed into jobs of at most 16 configurations and 300 s by their seconds in
# scripts/model-times.tsv, an unlisted one counted as 600 s, so a long check never starts last. Each
# job then goes to the runner that would end it first, as if every runner took its jobs in turn: the
# account's 20 hosted ones, as many of them busy for about 900 s as gate.yml has test and seeds jobs;
# while the Mac's are up (MAC_RUNNERS, set by scripts/mac-runners.sh) each of them at twice a hosted
# one's speed; and the SYS-2's sys2 at a hosted one's, given only jobs of at most 600 s so a busy box
# keeps them under CI_LIMIT. A self-hosted runner starts behind the jobs other gates have queued or
# running there, 300 s each. On a pull request, or when a GitHub call fails, a class of self-hosted
# runner gets nothing, so a failure only makes the gate slower (docs/design/testing-clusters.md).
set -euo pipefail
cd "$(dirname "$0")/.."
summary=${GITHUB_STEP_SUMMARY:-/dev/null}

passed=
[ "${RECHECK:-}" = true ] || passed=$(gh cache list --key models-ci- --limit 10000 --json key,ref \
	-q '.[] | select(.ref == "refs/heads/main" or (.ref | startswith("refs/heads/gate/"))) | .key')
pin=$(grep -E '^(version|sha256)=' scripts/models.sh)
todo= skipped=0
for c in $(cd models && ls -- */ci*.cfg */neg-*.cfg); do
	sum=$({ cat "models/${c%%/*}"/*.tla "models/$c"; echo "$pin"; } | sha256sum)
	key=models-ci-${c/\//-}-${sum%% *}
	if grep -qxF "$key" <<<"$passed"; then
		echo "skip $c: a pass is cached" >>"$summary"
		skipped=$((skipped + 1))
	else
		todo+=$(printf '%s\t%s\t%s' "$c" "$key" "$(awk -v c="$c" '$1 == c { print $2 }' scripts/model-times.tsv)")$'\n'
	fi
done
echo "$(grep -c . <<<"$todo" || true) configurations to check, $skipped skipped" >>"$summary"

# sys2 is also the nightly conform runner: it takes nothing while a conform run is queued or running,
# nor in the hour before its cron, as one starting after this plan could hold its jobs for hours.
mac=0 sys2=0 busy=
if [ "${EVENT:-}" != pull_request ]; then
	mac=${MAC_RUNNERS:-0}
	if systemctl is-active --quiet "actions.runner.${GH_REPO/\//-}.sys2" 2>/dev/null; then sys2=1; fi
	if read -r cm ch < <(sed -nE 's/^ *- cron: "([0-9]+) ([0-9]+) .*/\1 \2/p' .github/workflows/conform.yml); then
		now=$(date -u +%H%M)
		(((ch * 60 + cm - 10#${now:0:2} * 60 - 10#${now:2} + 1440) % 1440 >= 60)) || sys2=0
	fi
	runs=$(gh run list --workflow conform.yml --limit 20 --json status -q '.[] | select(.status != "completed") | .status') || sys2=0
	[ -z "${runs:-}" ] || sys2=0
	ids=$(gh run list --workflow gate.yml --status queued --limit 100 --json databaseId -q '.[].databaseId' &&
		gh run list --workflow gate.yml --status in_progress --limit 100 --json databaseId -q '.[].databaseId') || mac=0 sys2=0 ids=
	for id in $ids; do
		labels=$(gh api --paginate "repos/$GH_REPO/actions/runs/$id/jobs?per_page=100" \
			-q '.jobs[] | select(.status != "completed") | .labels[] | select(. == "rs-mac" or . == "sys2")') || { mac=0 sys2=0; break; }
		busy+=$labels$'\n'
	done
fi
echo "self-hosted: $mac rs-mac, $sys2 sys2; other gates' jobs there: $(grep -c . <<<"$busy" || true)" >>"$summary"
other=$(sed -nE 's/^ +(pkgs|part): \[(.*)\]$/\2/p' .github/workflows/gate.yml | tr ',' '\n' | grep -c .)

jobs=$(printf '%s' "$todo" | jq -Rnc '[inputs | split("\t") | {config: .[0], key: .[1], secs: (.[2] // "" | if . == "" then 600 else tonumber end)}]
	| sort_by(-.secs)
	| reduce .[] as $c ([];
		(map(.secs + $c.secs <= 300 and (.configs | length) < 16) | index(true)) as $i
		| if $i == null then . + [{secs: $c.secs, configs: [$c.config], keys: [$c.key]}]
		  else .[$i].secs += $c.secs | .[$i].configs += [$c.config] | .[$i].keys += [$c.key] end)
	| reduce .[] as $j ({out: [], slots: (
		  [range(20) | {runner: "hosted", speed: 1, max: 1e9, free: (if . < $other then 900 else 0 end)}]
		  + [range($mac) | {runner: "rs-mac", speed: 2, max: 1e9, free: ($busy.mac * 300 / $mac / 2)}]
		  + [range($sys2) | {runner: "sys2", speed: 1, max: 600, free: ($busy.sys2 * 300)}])};
		(.slots | to_entries | map(select(.value.max >= $j.secs)) | min_by(.value.free + $j.secs / .value.speed) | .key) as $i
		| .slots[$i].free += $j.secs / .slots[$i].speed
		| .out += [{name: ($j.configs[0] + (if ($j.configs | length) > 1 then " and \($j.configs | length - 1) more" else "" end)),
			configs: ($j.configs | join(" ")), keys: ($j.keys | tojson), runner: .slots[$i].runner}])
	| .out' \
	--argjson other "$other" --argjson mac "$mac" --argjson sys2 "$sys2" \
	--argjson busy "{\"mac\": $(grep -cx rs-mac <<<"$busy" || true), \"sys2\": $(grep -cx sys2 <<<"$busy" || true)}")
jq -r 'group_by(.runner) | map("\(.[0].runner): \(length) jobs") | join(", ")' <<<"$jobs" >>"$summary"
echo "$jobs"
