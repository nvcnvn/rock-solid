#!/bin/bash
#   scripts/salts.sh PACKAGE...
# Finds the seeded tests that hold only on the schedules they were written on: a change that sends one message or disk trim fewer moves the
# schedule of every simulated run, and such a test then fails with nothing wrong in the product. It runs each test of the packages that makes
# a simulated run (-list: tools/salts finds them) with -seeds.salt 1 to SALTS (default 20, from SALTS_FIRST), each salt another schedule of
# every seed, and prints a line for each test that failed: at how many salts, and by kind the line it failed with:
#   BROKEN  a seed's run failed or panicked: a bug, until its replay, printed below it, shows otherwise
#   scan    a planted bug was caught at none of its scan's seeds (seeds.Catch)
#   check   the test's own check: a floor, a pinned seed or a scan it wrote itself. Read the line: a broken invariant may be one too
#   late    no end within TIMEOUT (default 20m)
# JOBS tests run at once (default: the CPUs, at most 4). WITHIN (such as 3h) starts no salt after that long, but for the first; the last line says how
# many ran. RUN keeps the tests an expression matches. The output of each failed run is kept in OUT (default: salts/ of the ignored bin/). It exits 0 whatever failed.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# -gt 0 ] || { sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit 2; }
GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod)
export GOTOOLCHAIN GOMEMLIMIT=${GOMEMLIMIT:-2GiB}
cpus=$(getconf _NPROCESSORS_ONLN)
list=
[ "$1" != -list ] || { list=-list; shift; }
mkdir -p bin
go build -o bin/salts-tool ./tools/salts
exec bin/salts-tool -first "${SALTS_FIRST:-1}" -salts "${SALTS:-20}" -jobs "${JOBS:-$((cpus < 4 ? cpus : 4))}" -timeout "${TIMEOUT:-20m}" \
	-within "${WITHIN:-0}" -run "${RUN:-}" -out "${OUT:-bin/salts}" $list "$@"
