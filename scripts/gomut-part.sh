#!/bin/bash
# One slice of a Go mutation run of the fleet (tools/fleet): scripts/gomut.sh with the caller's PART,
# JOBS and SITES, its table in OUT/gomut.md and its log in OUT/gomut.log, and OUT/meta as
# scripts/sweep-part.sh writes it. Each verdict stays in the host's gomut cache, so a slice cut short
# and started again on the same host reruns only the test it was cut in.
#   gomut-part.sh <package dir> [test ...]
out=${OUT:-out}
mkdir -p "$out"
status=0
scripts/gomut.sh "$@" >"$out/gomut.md" 2>"$out/gomut.log" || status=$?
echo "$SECONDS ${CPUS:-1} $status" >"$out/meta"
exit $status
