#!/bin/bash
# One part of a seed sweep (sweep.yml, sweep-night.yml, tools/fleet): scripts/seeds.sh with the caller's
# SEEDS_RANGE, SHARD, SHARDS and JOBS, its log and what explains a failure in OUT (default out/): the
# failing run's status and dump, and how many of two replays failed. Its meta counts CPUS (default the
# machine's) as busy. Exits as seeds.sh did.
out=${OUT:-out}
mkdir -p "$out"
status=0
scripts/seeds.sh >"$out/seeds.log" 2>&1 || status=$?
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
# The replay line is the test binary's own, read from this part's log.
replay=$(grep -o -m1 'replay: go test .*' "$out/seeds.log" | cut -d' ' -f2- || true)
if [ -n "$replay" ]; then
	n=0
	for _ in 1 2; do eval "$replay" >/dev/null 2>&1 || n=$((n + 1)); done
	echo "$n" >"$out/replayed"
fi
exit $status
