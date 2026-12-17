#!/bin/bash
# One part of a seed sweep (sweep.yml, sweep-night.yml, tools/fleet): scripts/seeds.sh with the caller's
# SEEDS_RANGE, SEEDS_SCALE, SHARD, SHARDS and JOBS, over the tests TESTS names (all with none), run past a
# failing test (KEEP_GOING), its log and what explains
# a failure in OUT (default out/): the first failing run's status and dump, and for each failing test
# how many of two replays failed. Its meta counts CPUS (default the machine's) as busy. Exits as
# seeds.sh did. A part that did not run every test (its modules did not download, a build failed, a signal) leaves no
# meta, says why in an ::error:: line and fails.
#   SEEDS_RANGE=5 SHARD=0 SHARDS=16 scripts/sweep-part.sh   by hand, as the fleet and seeds-main.yml run it
#   scripts/sweep-part.sh -plan "$(scripts/sweep-next.sh -night | jq -c '.[0]')"
# runs one part of a lane's plan instead, the workflows' way, on any machine: into parts/sweep-part-<row>, in as many
# processes as a hosted runner has cpus, or on another Linux machine as its free memory holds, two cpus left to its
# owner. It exits 0 once the part finished, its tests failing or not, as scripts/sweep-record.sh reads which.
if [ "${1:-}" = -plan ]; then
	get() { jq -r ".$1 // empty" <<<"$plan"; }
	plan=$2
	SEEDS_RANGE=$(get range) SEEDS_SCALE=$(get scale) SHARD=$(get shard) SHARDS=$(get shards) TESTS=$(get tests)
	RS_SWEEP_CANARY=$(get canary) OUT=parts/sweep-part-$(get row)
	[ -n "$SEEDS_RANGE" ] && [ "$OUT" != parts/sweep-part- ] || { echo "sweep-part: no part of a plan: $plan" >&2; exit 2; }
	export SEEDS_RANGE SEEDS_SCALE SHARD SHARDS TESTS RS_SWEEP_CANARY OUT
	if [ -z "${JOBS:-}" ] && [ -r /proc/meminfo ]; then
		JOBS=$(nproc)
		if [ "${RUNNER_ENVIRONMENT:-}" != github-hosted ]; then
			fits=$(awk '/MemAvailable/ { print int(($2 / 1048576 - 2) * 2 / 3) }' /proc/meminfo)
			JOBS=$((JOBS - 2 < fits ? JOBS - 2 : fits))
			((JOBS > 0)) || JOBS=1
		fi
		export JOBS
	fi
	echo "range $SEEDS_RANGE part $SHARD/$SHARDS in ${JOBS:-the default} processes"
	rm -rf "$OUT"
	"$0"
	status=$?
	[ -s "$OUT/meta" ] || exit $((status > 0 ? status : 1))
	exit 0
fi
out=${OUT:-out}
mkdir -p "$out"
# unfinished REASON [STATUS]: ends a part that did not run its seeds, with no meta, so that no lane records it as swept.
unfinished() {
	echo "::error::the part did not finish: $1"
	exit "${2:-1}"
}
# seeds.sh builds one package after another, so a download that fails there ends the part halfway.
for try in 1 2 3 4; do
	go mod download >"$out/seeds.log" 2>&1 && break
	((try < 4)) || unfinished "the modules did not download in $try tries: $(tail -n 1 "$out/seeds.log")"
	sleep $((try * ${DOWNLOAD_WAIT:-10}))
done
status=0
# shellcheck disable=SC2086 # TESTS is a list of names.
KEEP_GOING=1 scripts/seeds.sh ${TESTS:-} >"$out/seeds.log" 2>&1 || status=$?
# Its last line, which it reaches past any failing test, says that every test ran: without it the run was cut off by a
# signal, as a cancelled run's is, or stopped at a build.
last=$(tail -n 1 "$out/seeds.log")
if ! grep -qE '^(part [0-9]+/[0-9]+ of )?[0-9]+ seeds in [0-9]+ s$' <<<"$last"; then
	tail -n 60 "$out/seeds.log"
	unfinished "scripts/seeds.sh stopped with status $status before its last test: $last" $((status > 0 ? status : 1))
fi
echo "$SECONDS ${CPUS:-$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN)} $status" >"$out/meta"
tail -n 60 "$out/seeds.log"
from=$(grep -o -m1 'rock-solid status --from [^ ]*' "$out/seeds.log" | cut -d' ' -f4 || true)
if [ -n "$from" ]; then
	{ echo "\$ rock-solid status --from $from"; go run ./cmd/rock-solid status --from "$from" 2>&1 || true; } >"$out/status.txt"
	ring=$(dirname "$from")
	tar -C "$(dirname "$ring")" -czf "$out/dump.tgz" "$(basename "$ring")"
fi
# Each failing test's first replay line, the test binary's own, printed since the test before it.
awk '/replay: go test / && r == "" { r = substr($0, index($0, "replay: ") + 8) }
	/^ok / { r = "" }
	/^FAIL [^ ]+ [^ ]+ over/ { if (r != "") print $3 "\t" r; r = "" }' "$out/seeds.log" |
	while IFS=$'\t' read -r test replay; do
		n=0
		for _ in 1 2; do eval "$replay" </dev/null >/dev/null 2>&1 || n=$((n + 1)); done
		echo "$test $n"
	done >"$out/replayed"
exit $status
