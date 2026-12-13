#!/bin/bash
# admitfloor-measure.sh <first> <last> <variant env...>: each seed in its own process, 4 at a time.
cd "$(dirname "$0")"
first=$1 last=$2; shift 2
go test -c -o /tmp/admitfloor.$$.test ./internal/chunkstore || exit 1
seq "$first" "$last" | xargs -P 4 -I{} env "$@" ADMIT_MEASURE=1 GOMEMLIMIT=1500MiB /tmp/admitfloor.$$.test -test.v -test.timeout 20m -test.run '^TestAdmitFloorMeasure$' -seed {} 2>&1 | grep -E "MEASURE|FAIL|panic|timed out"
rm -f /tmp/admitfloor.$$.test
