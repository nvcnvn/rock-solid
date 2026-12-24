#!/bin/bash
# Classes a sweep issue's failing seed by its model ("Triage of a failing seed" in
# docs/design/protocol-models.md): replays the seed at the issue's commit with CONFORM_DIR set, has
# TLC check the protocol trace the run leaves (scripts/conform.sh, TRIAGE_SECONDS, default 600), and
# labels the issue with the class, replacing needs-triage:
#   code-drift        the spec rejects the trace: the code, its logging or a detail the spec lacks left
#                     the checked protocol
#   protocol-suspect  the spec takes the trace and one of the model's invariants breaks; scripts/near.sh
#                     searches around it and the model is fixed first
#   outside-model     the spec takes the trace with its invariants intact: the failure is in what the
#                     model leaves out
#   not-reproduced    the seed passed on this replay, so no trace of it stands for the failure; no TLC
#   no-model-trace    the run leaves no trace a mapping tool reads, or one with no protocol step
#   triage-timeout    TLC gave no verdict in time
#   triage-error      TLC stopped with no verdict before its time
#   triage-failed     the issue names no replay of its test at a commit of origin/main
# The comment gives the class, TLC's verdict and the command for each step.
#   scripts/triage.sh [-dry-run] <issue number | file holding an issue's body>
#   scripts/triage.sh [-dry-run] -trace file.trace      classes one trace, the issue's steps skipped
# -dry-run prints the comment and labels instead of posting them; a body file needs it. Each heavy step
# reserves through the resource ledger when the machine has one, and has its own time limit, counted
# once the ledger grants it. The commit's code runs; the models, tools and scripts are this checkout's.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$(pwd)
dry=
[ "${1:-}" != -dry-run ] || { dry=1; shift; }
work=$(mktemp -d)
trap 'git -C "$root" worktree remove --force "$work/at" 2>/dev/null || true; rm -rf "$work"' EXIT
trap 'exit 143' TERM INT
ledger() {
	local cpu=$1 mem=$2 what=$3
	shift 3
	if [ -x ~/.claude/bin/res ]; then ~/.claude/bin/res run --cpu "$cpu" --mem "$mem" --name "rock-solid triage: $what" -- "$@"; else "$@"; fi
}
timed=(perl -e 'alarm shift; exec @ARGV')

# owed names the checklist item that owes a trace of package $1's protocol.
owed() {
	case $1 in
	internal/chunkstore | internal/lease | internal/raftshard) echo "**Spec conformance of the untraced protocols** (docs/checklist/phase-4.md)" ;;
	internal/meta | internal/node) echo "**Purge and session conformance** (docs/checklist/phase-6.md)" ;;
	internal/fsclient) echo "**Recall conformance, cache modes** (docs/checklist/phase-7.md)" ;;
	*) echo "none: no model covers \`$1\`" ;;
	esac
}

# post comments $report on issue $n and swaps its needs-triage label for $class.
post() {
	report=${report//"$work"/\$work}
	if [ -n "$dry" ]; then
		echo "gh issue edit $n --remove-label needs-triage --add-label $class"
		echo "gh issue comment $n"
		echo "$report"
		return
	fi
	# A triage cut short between its comment and its label comments once when it runs again.
	last=$("${timed[@]}" 120 gh issue view "$n" --json comments -q '(.comments[-1].body // "") | split("\n")[0]')
	case $last in "Triage: **$class**"*) ;; *) "${timed[@]}" 120 gh issue comment "$n" --body "$report" >/dev/null ;; esac
	"${timed[@]}" 120 gh label create "$class" --force >/dev/null 2>&1 || true
	"${timed[@]}" 120 gh issue edit "$n" --remove-label needs-triage --add-label "$class" >/dev/null
}

# failed labels the issue triage-failed, saying why, and ends the triage.
failed() {
	class=triage-failed report="Triage: **triage-failed**. $1"
	post
	exit 0
}

if [ "${1:-}" = -trace ]; then
	n= dry=1 trace=${2:?usage: $0 [-dry-run] -trace file.trace} replay="(a trace given)"
else
	src=${1:?usage: $0 [-dry-run] <issue | body file> | -trace file.trace}
	if [ -f "$src" ]; then
		[ -n "$dry" ] || { echo "triage: a body file is triaged only with -dry-run" >&2; exit 2; }
		n=$(basename "$src") body=$(cat "$src")
	else
		[[ $src =~ ^[0-9]+$ ]] || { echo "triage: $src is no issue number or file" >&2; exit 2; }
		n=$src body=$("${timed[@]}" 120 gh issue view "$n" --json body -q .body)
	fi
	body=${body//$'\r'/}
	# Only the first line is the Mac's (tools/sweep); the rest quotes hosts' logs. The commit, test and
	# package come from that line, and the seed from the replay under the worktree line of that commit, with -seeds.first,
	# which a run draws by too. No other flag is taken: go test has some that run a command.
	read -r commit test pkg < <(sed -nE '1s/^The seed sweep'\''s range [0-9]+ at ([0-9a-f]{7,40}) failed `(Test[A-Za-z0-9_]+)` in `((internal|cmd|tools)\/[a-z0-9_/]+)` .*/\1 \2 \3/p' <<<"$body") || true
	[ -n "${pkg:-}" ] || failed "The issue's first line names no commit, test and package in the sweep's words."
	read -r seed first < <({ grep -m1 -A1 -F "git worktree add --detach ../replay-${commit:0:12} $commit " <<<"$body" || true; } |
		sed -nE "2s#^go test (\./)?$pkg -run '\^$test\\\$' -seed ([0-9]+)( -seeds\.first=[0-9]+)?\$#\2\3#p") || true
	[ -n "$seed" ] || failed "The issue names no replay of \`$test\` at ${commit:0:12}, so there is no seed to replay, or one with a flag other than -seeds.first."
	if ! git -C "$root" merge-base --is-ancestor "$commit" origin/main 2>/dev/null; then
		"${timed[@]}" 300 git -C "$root" fetch -q origin main
		git -C "$root" merge-base --is-ancestor "$commit" origin/main 2>/dev/null ||
			failed "Commit \`$commit\` is not on origin/main, and triage replays only main's commits."
	fi
	git -C "$root" worktree add -q --detach "$work/at" "$commit"
	mkdir -p "$work/traces"
	replay="CONFORM_DIR=\$dir go test -count=1 ./$pkg -run '^$test\$' -seed $seed${first:+ $first}"
	rc=0
	(cd "$work/at" && ledger 2 4 "$test seed $seed" "${timed[@]}" 2400 env CONFORM_DIR="$work/traces" GOMEMLIMIT=3GiB go test -count=1 -timeout 30m "./$pkg" \
		-run "^$test\$" -seed "$seed" ${first:+"$first"}) >"$work/replay.log" 2>&1 || rc=$?
	if [ $rc = 0 ]; then
		class=not-reproduced
		report="Triage: **$class**. \`$test\` seed $seed passed on its replay at ${commit:0:12} on $(uname -sm), so no trace of it stands for the failure, and no model checked one. The failure may depend on the runner, its architecture, -race, or a non-determinism.

Replay, at the commit: \`$replay\`."
		post
		exit 0
	fi
	trace=$(ls "$work/traces"/*.trace 2>/dev/null | head -1 || true)
	if [ -z "$trace" ]; then
		class=no-model-trace
		report="Triage: **$class**. \`$test\` seed $seed at ${commit:0:12} (failed again) leaves no protocol trace a mapping tool reads (\`tools/tracedata\`, \`tools/leasedata\`, \`tools/votersdata\`, \`tools/recalldata\`), so no model checks this run. Owed by: $(owed "$pkg").

Replay, at the commit: \`$replay\`; a run that leaves a trace writes \`\$dir/*.trace\`."
		post
		exit 0
	fi
	replay="at ${commit:0:12}: \`$replay\` (failed again)"
fi

base=$(basename "$trace" .trace)
case $base in voters-*) m=voters ;; recall-*) m=recall ;; *) m=epoch ;; esac
rc=0
KEEP=$work/conform TLC_SECONDS=${TRIAGE_SECONDS:-600} ledger 1 3 "conform $base" scripts/conform.sh "$trace" >"$work/conform.log" 2>&1 || rc=$?
verdict=$(head -1 "$work/conform/check/$base/verdict" 2>/dev/null || grep -m1 "FAIL\|ok " "$work/conform.log" || echo "no verdict: conform.sh exited $rc")
inv=$(sed -n 's/^invariant \([A-Za-z0-9_]*\) broken by line .*/\1/p' <<<"$verdict")
case $verdict in
ok*) class=outside-model ;;
"no verdict after"*) class=triage-timeout ;;
"no verdict"*) class=triage-error ;;
*) if [ -n "$inv" ] && grep -q "^$inv ==" "models/$m/$m.tla"; then class=protocol-suspect; else class=code-drift; fi ;;
esac
if grep -q ": no data$" "$work/conform.log"; then
	why=$(grep -m1 -E '^(tracedata|leasedata|votersdata|recalldata): ' "$work/conform.log" || echo "the mapping tool stopped")
	case $why in
	*"no table in the trace" | *"has no protocol step" | *"has no Raft step")
		class=no-model-trace verdict="$why: the run took no protocol step its trace records (it failed before the protocol ran, or the code logs none of its steps), so no model checks it" ;;
	*) class=code-drift verdict="$why: the mapping tool stopped on a record no spec action takes" ;;
	esac
fi
report="Triage: **$class**. TLC on the run's trace \`$base\` against \`models/$m\`: $verdict

Steps:
- the trace, $replay
- its check: \`KEEP=\$keep scripts/conform.sh \$dir/$base.trace\` (verdict in \`\$keep/check/$base/verdict\`)"
if [ $class = protocol-suspect ]; then
	id=${n//[^0-9]/}
	where="\`models/$m/near-$id.cfg\`"
	[ -n "$id" ] || where="\`near-${base//-/_}.cfg\` in its work directory"
	KEEP=$work/conform ledger "${WORKERS:-4}" 6 "near $base" scripts/near.sh -issue "$id" -out "$work/near" "$trace" >"$work/near.log" 2>&1 || true
	report="$report
- the search around it: \`KEEP=\$keep scripts/near.sh ${id:+-issue $id }\$dir/$base.trace\`, which leaves $where to search from by hand

\`\`\`
$(cut -c1-300 "$work/near.log" | head -40)
\`\`\`

A protocol suspect is fixed in the model first, then in the code, whose commits name the model's commit. The near configuration starts from a state of the unfixed model, which the fix may make unreachable or ill-typed, so it is a search aid, not the fix's regression check: that is a configuration of the model that reaches the break from its Init."
fi
post
