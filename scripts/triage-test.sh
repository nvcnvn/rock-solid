#!/bin/bash
# Tests scripts/triage.sh and scripts/near.sh under -dry-run, on no real issue: a failing run that
# leaves no protocol trace, or one with no protocol step, is no-model-trace; a seed that passes is
# not-reproduced; an issue with no replay at a commit of origin/main is triage-failed; a voter plant's
# trace, which the spec rejects, is code-drift, and triage-error when TLC cannot start; the same trace
# on the spec variant of neg-eager.cfg is protocol-suspect, as is an epoch plant's trace whose break an
# AtEnd wrapper checks, and the near-trace search from each finds its invariant broken within its depth. Not part of lint: it runs seeds of
# Go tests and TLC, each reserved through the resource ledger; lint-full.yml runs it nightly.
#   scripts/triage-test.sh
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

# The commit must be on origin/main; the replays run main's code.
c=$(git merge-base HEAD origin/main)
issue() {
	cat <<EOF
The seed sweep's range 3 at $c failed \`$1\` in \`$2\` (run).

### part-1, seed $3

Replay, at the commit (a seed draws other events on other code):

\`\`\`
git worktree add --detach ../replay-${c:0:12} $c && cd ../replay-${c:0:12}
go test ./$2 -run '^$1\$' -seed $3
\`\`\`
EOF
}

# A replay that fails and leaves no trace: fuseproto's tests take no -seed flag, so go test fails.
issue TestGoldenRequestsEncode internal/fuseproto 7 >"$tmp/none.md"
scripts/triage.sh -dry-run "$tmp/none.md" >"$tmp/none" 2>&1 || true
expect "a run with no trace" "add-label no-model-trace" "$tmp/none"
expect "a run with no trace failed again" "(failed again)" "$tmp/none"

# A seed that passes on its replay has a trace too, of a passing run: no class read from it may stand
# for the failure (suspect-review blocker 2). Seed 0 of the primary-change run passes, and its trace
# conforms. The body has CRLF line ends, as GitHub's web editor leaves them.
issue TestPeeringKeepsAcknowledgedWritesAcrossPrimaries internal/chunkstore '0 -seeds.first=0' | perl -pe 's/\n/\r\n/' >"$tmp/pass.md"
scripts/triage.sh -dry-run "$tmp/pass.md" >"$tmp/pass" 2>&1 || true
expect "a seed that passes on its replay" "add-label not-reproduced" "$tmp/pass"
expect "a replay draws by the issue's -seeds.first" "-seed 0 -seeds.first=0" "$tmp/pass"
if grep -q "TLC" "$tmp/pass"; then
	echo "FAIL a seed that passes on its replay is checked by TLC:"
	cat "$tmp/pass"
	failed=1
else echo "ok   a seed that passes on its replay is not classed by its trace"; fi

# A host's text below the first line can name a replay only at the first line's commit: here the
# first part has none, and a log's tail names one at another commit.
{
	issue TestPeeringKeepsAcknowledgedWritesAcrossPrimaries internal/chunkstore 0 | sed '/^Replay/,$d'
	echo "The log names no replay command."
	echo
	echo "git worktree add --detach ../replay-0123456789ab 0123456789abcdef && cd ../replay-0123456789ab"
	echo "go test ./internal/chunkstore -run '^TestPeeringKeepsAcknowledgedWritesAcrossPrimaries\$' -seed 3"
} >"$tmp/noreplay.md"
scripts/triage.sh -dry-run "$tmp/noreplay.md" >"$tmp/noreplay" 2>&1 || true
expect "an issue with no replay" "add-label triage-failed" "$tmp/noreplay"

# A flag of go test may run a command, so a replay with one is not run without it either.
issue TestGoldenRequestsEncode internal/fuseproto '7 -exec=true' >"$tmp/flag.md"
scripts/triage.sh -dry-run "$tmp/flag.md" >"$tmp/flag" 2>&1 || true
expect "a replay with another flag" "add-label triage-failed" "$tmp/flag"

# A commit not on origin/main is not replayed.
off=$(git -c user.name=x -c user.email=x@x commit-tree "HEAD^{tree}" -p HEAD -m "triage-test: a commit on no branch")
issue TestGoldenRequestsEncode internal/fuseproto 7 | sed "s/$c/$off/g; s/${c:0:12}/${off:0:12}/g" >"$tmp/off.md"
scripts/triage.sh -dry-run "$tmp/off.md" >"$tmp/off" 2>&1 || true
expect "a commit off main" "add-label triage-failed" "$tmp/off"

# A trace with no protocol step is no code drift.
: >"$tmp/primaries-0.trace"
scripts/triage.sh -dry-run -trace "$tmp/primaries-0.trace" >"$tmp/empty" 2>&1 || true
expect "a trace with no protocol step" "add-label no-model-trace" "$tmp/empty"

mkdir "$tmp/traces"
CONFORM_DIR=$tmp/traces go test -count=1 ./internal/raftshard -run '^TestVoterPlantsKeepTraces$' >"$tmp/go" 2>&1 || { cat "$tmp/go"; exit 1; }
trace=$(ls "$tmp"/traces/voters-plant-eager-*.trace)
scripts/triage.sh -dry-run -trace "$trace" >"$tmp/drift" 2>&1 || true
expect "a planted rule" "add-label code-drift" "$tmp/drift"

# TLC that stops before its time, here on a heap too small to start, is a triage error.
HEAP=1m scripts/triage.sh -dry-run -trace "$trace" >"$tmp/crash" 2>&1 || true
expect "TLC that crashes" "add-label triage-error" "$tmp/crash"

# An invariant the epoch trace spec checks once the trace is taken, through an AtEnd wrapper, is the model's (suspect-review blocker 1): on its
# spec variant, the reportDecided plant breaks TablesForward at its trace's last line, on every seed, as a primary that reports each interval it
# decided soon reports one that never activated.
mkdir "$tmp/report"
CONFORM_DIR=$tmp/report CONFORM_PLANTS=reportDecided GOMEMLIMIT=3GiB go test -count=1 -parallel 2 ./internal/chunkstore -run '^TestPlantsKeepTraces$' \
	-seeds.first 0 -seeds 1 >"$tmp/go" 2>&1 || { cat "$tmp/go"; exit 1; }
SPEC_SET='Bugs = {"ReportBeforeActivate"}' WORKERS=2 HEAP=3g NEAR_SECONDS=300 \
	scripts/triage.sh -dry-run -trace "$tmp/report/reportDecided-0.trace" >"$tmp/atend" 2>&1 || true
expect "an invariant checked at the trace's end" "add-label protocol-suspect" "$tmp/atend"
expect "it broke at the last line" 'invariant TablesForward broken by line \([0-9]*\) of \1,' "$tmp/atend"
expect "its near search, from before the first state breaking it" "TablesForward: [A-Z]" "$tmp/atend"
if grep -qE '(/var/folders|/tmp)/' "$tmp/atend"; then
	echo "FAIL the comment names a path of this machine:"
	cat "$tmp/atend"
	failed=1
else echo "ok   the comment names no path of this machine"; fi

SPEC_SET="CatchUpFirst = FALSE" WORKERS=2 HEAP=3g NEAR_SECONDS=300 scripts/triage.sh -dry-run -trace "$trace" >"$tmp/suspect" 2>&1 || true
expect "the rule's spec variant" "add-label protocol-suspect" "$tmp/suspect"
expect "the near-trace search" "VotersCaughtUp: " "$tmp/suspect"
[ $failed = 1 ] || echo "triage-test: ok"
exit $failed
