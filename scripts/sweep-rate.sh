#!/bin/bash
# Prints, per week, the seed-hours the seed sweep ran (.github/workflows/sweep.yml) and the new failing
# tests per thousand seed-hours, the measure of stability, from the ledger on the sweep-ledger branch.
# A ledger file given as the argument is read instead.
set -euo pipefail
cd "$(dirname "$0")/.."
GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod)
export GOTOOLCHAIN
if [ $# -gt 0 ]; then
	go run ./tools/sweep rate <"$1"
else
	git fetch -q origin sweep-ledger
	git show FETCH_HEAD:ledger.tsv | go run ./tools/sweep rate
fi
