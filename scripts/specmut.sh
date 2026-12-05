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
model=${1#models/}
shift
exec go run ./tools/specmut -jar "${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-1.7.4.jar" \
	-jobs "${JOBS:-1}" -workers "${WORKERS:-1}" -heap "${HEAP:-2g}" -limit "${LIMIT:-600}" -part "${PART:-1/1}" "models/$model" "$@"
