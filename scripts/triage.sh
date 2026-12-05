#!/bin/bash
# Classes a sweep issue's failing seed by its model ("Triage of a failing seed" in
# docs/design/protocol-models.md): replays the seed at the issue's commit with CONFORM_DIR set, has
# TLC check the protocol trace the run leaves (scripts/conform.sh, TRIAGE_SECONDS, default 600), and
# labels the issue with the class, replacing needs-triage:
#   code-drift        the spec rejects the trace: the code left a checked protocol; fix the code
#   protocol-suspect  the spec takes the trace and one of the model's invariants breaks; scripts/near.sh
#                     searches around it and the model is fixed first
#   outside-model     the spec takes the trace with its invariants intact: the failure is in what the
#                     model leaves out
#   triage-timeout    TLC gave no verdict in time
#   no-model-trace    the run leaves no trace a mapping tool reads; the comment names the item owing one
# The comment gives the class, TLC's verdict and the command for each step.
#   scripts/triage.sh [-dry-run] <issue number | file holding an issue's body>
#   scripts/triage.sh [-dry-run] -trace file.trace      classes one trace, the issue's steps skipped
# -dry-run prints the comment and labels instead of posting them. Each heavy step reserves through the
# resource ledger when the machine has one. The commit's code runs; the models, tools and scripts are
# this checkout's.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$(pwd)
dry=
[ "${1:-}" != -dry-run ] || { dry=1; shift; }
work=$(mktemp -d)
trap 'git -C "$root" worktree remove --force "$work/at" 2>/dev/null; rm -rf "$work"' EXIT
ledger() {
	local cpu=$1 mem=$2 what=$3
	shift 3
	if [ -x ~/.claude/bin/res ]; then ~/.claude/bin/res run --cpu "$cpu" --mem "$mem" --name "rock-solid triage: $what" -- "$@"; else "$@"; fi
}

# owed names the checklist item that owes a trace of package $1's protocol.
owed() {
	case $1 in
	internal/chunkstore | internal/lease | internal/raftshard) echo "**Spec conformance of the untraced protocols** (docs/checklist/phase-4.md)" ;;
	internal/meta | internal/node) echo "**Purge and session conformance** (docs/checklist/phase-6.md)" ;;
	internal/fsclient) echo "**Recall conformance** (docs/checklist/phase-7.md)" ;;
	*) echo "none: no model covers \`$1\`" ;;
	esac
}

# post comments $report on issue $n and swaps its needs-triage label for $class.
post() {
	if [ -n "$dry" ]; then
		echo "gh issue edit $n --remove-label needs-triage --add-label $class"
		echo "gh issue comment $n"
		echo "$report"
		return
	fi
	gh issue comment "$n" --body "$report" >/dev/null
	gh label create "$class" --force >/dev/null 2>&1 || true
	gh issue edit "$n" --remove-label needs-triage --add-label "$class" >/dev/null
}

if [ "${1:-}" = -trace ]; then
	n= trace=${2:?usage: $0 [-dry-run] -trace file.trace} replay="(a trace given)"
else
	src=${1:?usage: $0 [-dry-run] <issue | body file> | -trace file.trace}
	if [ -f "$src" ]; then n=$(basename "$src") body=$(cat "$src"); else n=$src body=$(gh issue view "$n" --json body -q .body); fi
	# The body comes from a host's log (tools/sweep): take only what these patterns allow.
	read -r pkg test seed < <(sed -nE "s/.*go test (\.\/)?((internal|cmd|tools)\/[a-z0-9_\/]+) -run '\^(Test[A-Za-z0-9_]+)\\$' -seed ([0-9]+).*/\2 \4 \5/p" <<<"$body" | head -1) || true
	commit=$(sed -nE 's/.*git worktree add --detach [^ ]+ ([0-9a-f]{7,40}).*/\1/p' <<<"$body" | head -1)
	if [ -z "${seed:-}" ] || [ -z "$commit" ]; then
		echo "triage: issue $n names no replay command and commit" >&2
		exit 2
	fi
	git -C "$root" cat-file -e "$commit^{commit}" 2>/dev/null || git -C "$root" fetch -q origin
	git -C "$root" worktree add -q --detach "$work/at" "$commit"
	mkdir -p "$work/traces"
	replay="CONFORM_DIR=\$dir go test -count=1 ./$pkg -run '^$test\$' -seed $seed"
	rc=0
	(cd "$work/at" && ledger 2 4 "$test seed $seed" env CONFORM_DIR="$work/traces" GOMEMLIMIT=3GiB go test -count=1 -timeout 30m "./$pkg" \
		-run "^$test\$" -seed "$seed") >"$work/replay.log" 2>&1 || rc=$?
	ran=$([ $rc = 0 ] && echo "passed on this replay" || echo "failed again")
	trace=$(ls "$work/traces"/*.trace 2>/dev/null | head -1 || true)
	if [ -z "$trace" ]; then
		class=no-model-trace
		report="Triage: **$class**. \`$test\` seed $seed at ${commit:0:12} ($ran) leaves no protocol trace a mapping tool reads (\`tools/tracedata\`, \`tools/leasedata\`, \`tools/votersdata\`), so no model checks this run. Owed by: $(owed "$pkg").

Replay, at the commit: \`$replay\`; a run that leaves a trace writes \`\$dir/*.trace\`."
		post
		exit 0
	fi
	replay="at ${commit:0:12}: \`$replay\` ($ran)"
fi

base=$(basename "$trace" .trace)
case $base in voters-*) m=voters ;; *) m=epoch ;; esac
rc=0
KEEP=$work/conform TLC_SECONDS=${TRIAGE_SECONDS:-600} ledger 1 3 "conform $base" scripts/conform.sh "$trace" >"$work/conform.log" 2>&1 || rc=$?
verdict=$(head -1 "$work/conform/check/$base/verdict" 2>/dev/null || grep -m1 "FAIL\|ok " "$work/conform.log" || echo "no verdict: conform.sh exited $rc")
inv=$(sed -n 's/^invariant \([A-Za-z0-9_]*\) broken by line .*/\1/p' <<<"$verdict")
case $verdict in
ok*) class=outside-model ;;
"no verdict"*) class=triage-timeout ;;
*) if [ -n "$inv" ] && grep -q "^$inv ==" "models/$m/$m.tla"; then class=protocol-suspect; else class=code-drift; fi ;;
esac
grep -q "no data" "$work/conform.log" && class=code-drift verdict="$(grep -m1 "no data" "$work/conform.log"): the mapping tool stopped on a record no spec action takes"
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
- the search around it: \`KEEP=\$keep scripts/near.sh ${id:+-issue $id }\$dir/$base.trace\`, which leaves $where: it fails until the model's fix holds, then is its regression check

\`\`\`
$(cut -c1-300 "$work/near.log" | head -40)
\`\`\`

A protocol suspect is fixed in the model first (its near configuration fails before and passes after), then in the code, whose commits name the model's commit."
fi
post
