#!/bin/bash
# Spec mutation: checks each guard of a model's actions with that guard removed, on the model's ci
# configurations or those named, and prints the verdicts (tools/specmut). A survivor is a guard
# no configuration needs: redundant, or a property the model does not state.
#   scripts/specmut.sh <model> [cfg ...]
# JOBS (default 1) TLC runs at once, each with WORKERS (default 1) workers and a heap of HEAP
# (default 2g); LIMIT (default 600) seconds per configuration on a mutant; PART k/n runs every n-th
# mutant from the k-th, to split one model across machines. Reserve JOBS*WORKERS
# cpus and about 2.5*JOBS GB through ~/.claude/bin/res on the M4 Pro.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# -ge 1 ] || { echo "usage: $0 <model> [cfg ...]" >&2; exit 2; }
scripts/models.sh fetch
jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-$(sed -n 's/^version=//p' scripts/models.sh).jar
model=${1#models/}
shift
# The binary runs in place of this script, so a signal to its PID reaches specmut, which stops its
# TLC runs; `go run` would die and leave them running. Builds older than a day are swept.
tmp=${TMPDIR:-/tmp}
find "$tmp" -maxdepth 1 -name 'specmut-bin.*' -mmin +1440 -exec rm -rf {} + 2>/dev/null || true
bin=$(mktemp -d "$tmp/specmut-bin.XXXXXX")/specmut
go build -o "$bin" ./tools/specmut
exec "$bin" -jar "$jar" \
	-jobs "${JOBS:-1}" -workers "${WORKERS:-1}" -heap "${HEAP:-2g}" -limit "${LIMIT:-600}" -part "${PART:-1/1}" "models/$model" "$@"
