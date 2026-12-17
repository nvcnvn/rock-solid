#!/bin/bash
# Checks that what GitHub Actions runs can be run anywhere: a workflow holds its trigger, runner, permissions and tool
# setup, and each step calls one script of scripts/, so a check that fails there can be run, and tested, without it.
#   scripts/workflow-steps.sh [workflow.yml...]        every workflow and composite action of .github by default; lint runs it
# A run: step fails when it is over 3 lines, when it runs a tool below itself rather than through a script, or when a
# script it calls does not show in its head comment how to run it ("<name>.sh ..."). ALLOWED names the exceptions.
set -euo pipefail
cd "$(dirname "$0")/.."
tools='go|gh|java|docker|helm|python3?|pip3?|npm|make|curl|wget|apt-get|mkdocs'
# ALLOWED: the workflow (* for any), an extended regexp the step matches, and why, between |s. One that matches no step fails
# too, so an exception goes with what it excused.
ALLOWED='
*| ^gh run cancel "\$GITHUB_RUN_ID" $| ends the run the job is in; there is nothing to run elsewhere
*| ^sudo apt-get update | installs the tools a script needs, as every machine does its own way
retry.yml| ^gh run rerun | one call on the run that failed
sweep.yml| .| lane harnesswatch moves its steps into scripts
sweep-night.yml| .| lane harnesswatch moves its steps into scripts
retriage.yml| .| lane harnesswatch moves its steps into scripts
seeds-main.yml| ^scripts/sweep-part.sh $| lane harnesswatch gives its head comment a usage line
'
all=
shopt -s nullglob
[ $# -gt 0 ] || { all=1; set -- .github/workflows/*.y{,a}ml .github/actions/*/action.y{,a}ml; }

# steps FILE: each run: step, its lines joined by a tab, after its line number and its count of lines. Its value is a block, a
# plain or quoted scalar, over lines too (every line indented deeper is the step's), or in a step written in braces.
steps() {
	awk 'function put() { if (n) print at "\t" n "\t" text; n = 0; text = "" }
		block { match($0, /^ */); if ($0 ~ /^ *$/) next; if (RLENGTH > indent) { s = $0; sub(/^ */, "", s); text = text (n++ ? "\t" : "") s; next } block = 0; put() }
		match($0, /^ *- *\{(.*[ ,])?run: */) { at = FNR; n = 1; text = substr($0, RLENGTH + 1); put(); next }
		match($0, /^ *(- )?run: */) && !/^ {0,4}run:/ { indent = $0 ~ /^ *- / ? index($0, "run:") - 1 : index($0, "r") - 1; at = FNR; s = substr($0, RLENGTH + 1)
			block = 1; if (s !~ /^([|>][-+0-9]*)?( *#.*)?$/) { n = 1; text = s } }
		END { put() }' "$1"
}

status=0 used=
bad() { echo "$1: $2" >&2; status=1; }
for f; do
	while IFS=$'\t' read -r at n text; do
		skip=
		while IFS='|' read -r file re why; do
			[ -n "$file" ] && [[ $file == '*' || $file == "${f##*/}" ]] || continue
			grep -qE -- "${re# }" <<<"${text//$'\t'/ } " || continue
			skip=1 used+="$file|$re|$why"$'\n'
		done <<<"$ALLOWED"
		[ -z "$skip" ] || continue
		((n <= 3)) || bad "$f:$at" "a run: step of $n lines; move its logic to a script in scripts/"
		! sed -E $'s/(^|\t)#[^\t]*//g' <<<"$text" | grep -qE "(^|[[:space:];&|(\"'\`])($tools) " || bad "$f:$at" "runs a tool itself, not a script in scripts/: ${text%%$'\t'*}"
		for s in $(grep -oE 'scripts/[A-Za-z0-9_.-]+\.(sh|py)' <<<"$text" | sort -u); do
			if [ ! -x "$s" ]; then
				bad "$f:$at" "$s is no script"
			elif ! awk 'NR == 1 { next } !/^#/ { exit } { print }' "$s" | grep -qE "(^|[^A-Za-z0-9_-])${s#scripts/}( |$)"; then
				bad "$f:$at" "$s does not say in its head comment how to run it ($s ...)"
			fi
		done
	done < <(steps "$f")
done
[ -z "$all" ] || while IFS= read -r a; do
	[ -z "$a" ] || grep -qxF -- "$a" <<<"$used" || bad "scripts/workflow-steps.sh" "ALLOWED excuses no step any more: $a"
done <<<"$ALLOWED"
exit $status
