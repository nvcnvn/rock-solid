#!/bin/bash
# One part of a seed sweep (sweep.yml, sweep-night.yml, tools/fleet): scripts/seeds.sh with the caller's
# SEEDS_RANGE, SEEDS_SCALE, SHARD, SHARDS and JOBS, over the tests TESTS names (all with none), run past a
# failing test (KEEP_GOING), its log and what explains
# a failure in OUT (default out/): the first failing run's status and dump, and for each failing test
# how many of two replays failed. Its meta counts CPUS (default the machine's) as busy. Exits as
# seeds.sh did.
out=${OUT:-out}
mkdir -p "$out"
status=0
# shellcheck disable=SC2086 # TESTS is a list of names.
KEEP_GOING=1 scripts/seeds.sh ${TESTS:-} >"$out/seeds.log" 2>&1 || status=$?
# A part cut off by a signal, as a cancelled run's is, writes no meta: it counts as unfinished, not failed.
case $status in 130 | 143) exit $status ;; esac
echo "$SECONDS ${CPUS:-$(nproc)} $status" >"$out/meta"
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
