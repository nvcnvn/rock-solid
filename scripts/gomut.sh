#!/bin/bash
# Go mutation: runs a package's unit tests, then its seeded tests over their per-commit seeds, on each
# mutant of its code, and prints the verdicts (tools/gomut). A survivor is a planted bug no test
# catches. Named tests run alone: a seeded one over its per-commit seeds, any other at its own.
#   scripts/gomut.sh <package dir> [test ...]
# JOBS (default 4) processes per test, of GOMEMLIMIT 1GiB each; LIMIT (default 600) seconds per test
# on a mutant; SITES a regexp on file.go:Func to keep; PART k/n runs every n-th mutant from the k-th,
# to split one package across machines. Reserve JOBS cpus and 1.5*JOBS GB on the M4 Pro.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# -ge 1 ] || { echo "usage: $0 <package dir> [test ...]" >&2; exit 2; }
GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod)
export GOTOOLCHAIN
# The binary runs in place of this script, so a signal to its PID reaches gomut, which stops its test
# processes; `go run` would die and leave them running. Builds older than a day are swept.
tmp=${TMPDIR:-/tmp}
find "$tmp" -maxdepth 1 -name 'gomut-bin.*' -mmin +1440 -exec rm -rf {} + 2>/dev/null || true
bin=$(mktemp -d "$tmp/gomut-bin.XXXXXX")/gomut
go build -o "$bin" ./tools/gomut
exec "$bin" -jobs "${JOBS:-4}" -limit "${LIMIT:-600}" -part "${PART:-1/1}" -sites "${SITES:-}" "$@"
