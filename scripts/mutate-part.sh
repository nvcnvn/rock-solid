#!/bin/bash
# One slice of a spec mutation run of the fleet (tools/fleet): scripts/specmut.sh with the caller's
# PART, JOBS and WORKERS, its table in OUT/specmut.md and its log in OUT/specmut.log, and OUT/meta as
# scripts/sweep-part.sh writes it. Each TLC run's verdict stays in the host's specmut cache, so a slice
# cut short and started again on the same host reruns only the runs it was cut in.
#   mutate-part.sh model [cfg ...]
out=${OUT:-out}
mkdir -p "$out"
status=0
scripts/specmut.sh "$@" >"$out/specmut.md" 2>"$out/specmut.log" || status=$?
echo "$SECONDS ${CPUS:-1} $status" >"$out/meta"
exit $status
