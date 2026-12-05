#!/bin/bash
# Tests scripts/triage.sh and scripts/near.sh under -dry-run, on no real issue: a run that leaves no
# protocol trace is no-model-trace; a voter plant's trace, which the spec rejects, is code-drift; the
# same trace on the spec variant of neg-eager.cfg is protocol-suspect, and the near-trace
# search from it finds VotersCaughtUp broken within its depth. Not part of lint: it runs a seed of
# a Go test and TLC, each reserved through the resource ledger.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0
expect() {
	if grep -q -- "$2" "$3"; then echo "ok   $1"; else
		echo "FAIL $1: no \"$2\" in:"
		cat "$3"
		failed=1
	fi
}

c=$(git rev-parse HEAD)
cat >"$tmp/issue.md" <<EOF
The seed sweep's range 3 at $c failed \`TestPoolIsFirstFit\` in \`internal/core\` (run).

\`\`\`
git worktree add --detach ../replay-${c:0:12} $c && cd ../replay-${c:0:12}
go test ./internal/core -run '^TestPoolIsFirstFit\$' -seed 7
\`\`\`
EOF
scripts/triage.sh -dry-run "$tmp/issue.md" >"$tmp/none" 2>&1 || true
expect "a run with no trace" "add-label no-model-trace" "$tmp/none"

# A seed that passes on its replay has a trace too, of a passing run: no class read from it may stand
# for the failure (suspect-review blocker 2). Seed 0 of the primary-change run passes, and its trace
# conforms.
sed -e 's/TestPoolIsFirstFit/TestPeeringKeepsAcknowledgedWritesAcrossPrimaries/' -e 's#internal/core#internal/chunkstore#' \
	-e 's/-seed 7/-seed 0/' "$tmp/issue.md" >"$tmp/pass.md"
scripts/triage.sh -dry-run "$tmp/pass.md" >"$tmp/pass" 2>&1 || true
expect "a seed that passes on its replay is replayed" "passed on this replay" "$tmp/pass"
if grep -q -- "add-label \(outside-model\|code-drift\|protocol-suspect\)" "$tmp/pass"; then
	echo "FAIL a seed that passes on its replay is classed by its passing trace:"
	cat "$tmp/pass"
	failed=1
else echo "ok   a seed that passes on its replay is not classed by its trace"; fi

mkdir "$tmp/traces"
CONFORM_DIR=$tmp/traces go test -count=1 ./internal/raftshard -run '^TestVoterPlantsKeepTraces$' >"$tmp/go" 2>&1 || { cat "$tmp/go"; exit 1; }
trace=$(ls "$tmp"/traces/voters-plant-eager-*.trace)
scripts/triage.sh -dry-run -trace "$trace" >"$tmp/drift" 2>&1 || true
expect "a planted rule" "add-label code-drift" "$tmp/drift"

SPEC_SET="CatchUpFirst = FALSE" WORKERS=2 HEAP=3g NEAR_SECONDS=300 scripts/triage.sh -dry-run -trace "$trace" >"$tmp/suspect" 2>&1 || true
expect "the rule's spec variant" "add-label protocol-suspect" "$tmp/suspect"
expect "the near-trace search" "VotersCaughtUp: " "$tmp/suspect"
exit $failed
