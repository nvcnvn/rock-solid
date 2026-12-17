#!/bin/bash
# What each fault costs a cluster under writes, checked against a baseline, so a change that makes a number worse says so.
#   scripts/fault-cost.sh [--update]   runs the table (internal/node's TestFaultCost, the same numbers on every machine),
#                                      prints it and compares it with scripts/fault-cost.tsv; a row out of margin is
#                                      measured again over 72 seeds, as the baseline was, and only that decides
#   scripts/fault-cost.sh --compare BASELINE MEASURED [--update]   compares two tables; scripts/pathcost.sh --check uses it
#   scripts/fault-cost.sh --commits    checks every commit since MODEL_GATE_BASE (as scripts/model-gate.sh finds it) that
#                                      changed a baseline; lint runs it
# A table is a header and a row per scenario, every number a cost. Its baseline may hold a row named margin, how
# far each column may move, either way, before the comparison fails, and rows margin:<row>, which hold it for one row. A
# number worse by more than its margin fails, and so does one better by more: --update moves only the rows out of margin,
# better or worse, in the commit that moved them.
# A commit says why, in a line of its body naming the rows it covers, when it makes a row worse (a number past its margin,
# or up within it with none of the row better; a margin wider; the row gone), and for every row it changes when the branch
# also changes how the numbers are taken (measures below):
#   Trade-off: <row> [<row> ...]: <setting>, default <value>, <reason>   the setting an operator changes it with and its
#                                                                        default, as the operator's config.md has them
#   Trade-off: <row> [<row> ...]: none, <reason>                         a reason has five words or more
# Each line accepted is printed beside its numbers; whether the setting fits the row and the reason holds is the
# reviewer's to judge. Nothing covers a cell that is not a number, a column dropped or renamed, or a number but 0 under
# lost, the acknowledged writes a read or a copy doesn't hold.
set -euo pipefail
cd "$(dirname "$0")/.."
config=docs/operator/reference/config.md
baselines="scripts/fault-cost.tsv scripts/path-cost.tsv"
form='"Trade-off: <row>: <setting>, default <value>, <reason>" or "Trade-off: <row>: none, <reason>"'

# measures BASELINE: what decides how its numbers are taken, and whether they are checked.
measures() {
	case $1 in
	*path-cost.tsv) echo "scripts/pathcost.sh scripts/fault-cost.sh scripts/lint.sh :(glob)models/*/pathcost-*.cfg" ;;
	*) echo "internal/node/nodes_faultcost_test.go scripts/fault-cost.sh scripts/gate-test.sh scripts/lint.sh" ;;
	esac
}

# broken TABLE [OLD]: what no line covers.
broken() {
	awk -F'\t' '
		/^#/ || !NF { next }
		FILENAME != was { was = FILENAME; n = NF; split($0, name); for (i = 2; i <= NF; i++) has[FILENAME, $i] = 1; if (FILENAME == ARGV[2]) for (i = 2; i <= NF; i++) if (!((ARGV[1], $i) in has)) print "the column " $i " is gone"; next }
		FILENAME == ARGV[2] { next }
		NF != n { print $1 ": " NF " cells under " n " columns"; next }
		{ rows++; for (i = 2; i <= NF; i++) if ($i !~ /^[0-9]+(\.[0-9]+)?$/) print $1 ": " name[i] " is \"" $i "\", not a number"; else if (name[i] == "lost" && $1 !~ /^margin/ && $i != 0) print $1 ": " $i " acknowledged writes lost" }
		END { if (!rows) print "the table has no row" }' "$@"
}

# moves OLD NEW: "<verdict> <row> <what moved>" for each number of table NEW that is not OLD's, by OLD's margins: worse or
# better past the margin, up or down within it; and for each row NEW (new) or OLD (gone) alone has.
moves() {
	awk -F'\t' -v OFS='\t' '
		/^#/ || !NF { next }
		FILENAME != was { was = FILENAME; files++; for (i = 2; i <= NF; i++) { if (files == 1) at[$i] = i; else name[i] = $i }; next }
		files == 1 { row[$1] = $0; order[++n] = $1; next }
		{ seen[$1] = 1
			if (!($1 in row)) { print "new", $1, "no row in the baseline"; next }
			split(row[$1], b); split(row[("margin:" $1) in row ? "margin:" $1 : "margin"], margin)
			for (i = 2; i <= NF; i++) { if (!(name[i] in at)) continue
				j = at[name[i]]; d = $i - b[j]; lim = $1 ~ /^margin/ ? 0 : margin[j] + 0
				if (d != 0) print (d > lim + 1e-9 ? "worse" : d < -lim - 1e-9 ? "better" : d > 0 ? "up" : "down"), $1, name[i] " " b[j] " to " $i } }
		END { for (i = 1; i <= n; i++) if (!(order[i] in seen)) print "gone", order[i], "row removed" }' "$1" "$2"
}

# out BASELINE MEASURED: the moves past a margin, and the rows one of them lacks.
out() { moves "$1" "$2" | awk -F'\t' '$1 != "up" && $1 != "down" && !($1 == "gone" && $2 ~ /^margin/)'; }

# compare BASELINE MEASURED UPDATE
compare() {
	broken "$2" "$1" >"$tmp/broken"
	if [ -s "$tmp/broken" ]; then
		sed 's/^/fault-cost: /' "$tmp/broken" >&2
		echo "fault-cost: no trade-off covers a lost write or a number not measured: fix the change" >&2
		return 1
	fi
	if [ "$(grep -v '^#' "$1" | head -1)" != "$(head -1 "$2")" ]; then
		echo "fault-cost: $1's columns are not the ones measured, $(head -1 "$2"): edit its header and rows" >&2
		return 1
	fi
	out "$1" "$2" >"$tmp/moves"
	[ -s "$tmp/moves" ] || return 0
	awk -F'\t' '{ print "fault-cost: " $1 ": " $2 ": " $3 }' "$tmp/moves" >&2
	if [ -n "$3" ]; then
		awk -F'\t' 'FILENAME == ARGV[1] { moved[$2] = $1; next } FILENAME == ARGV[2] { row[$1] = $0; order[++n] = $1; next }
			/^#/ || !($1 in moved) { print; next } moved[$1] != "gone" { print row[$1] }
			END { for (i = 1; i <= n; i++) if (moved[order[i]] == "new") print row[order[i]] }' "$tmp/moves" "$2" "$1" >"$tmp/new.tsv"
		cp "$tmp/new.tsv" "$1"
		echo "fault-cost: $1 updated; a worse row needs its line in the same commit, $form" >&2
		return 0
	fi
	echo "fault-cost: a worse number is a change to fix, or a trade-off to state: --update the baseline in the same commit, with a body line $form. A better one tightens the baseline: --update it in the same change." >&2
	return 1
}

# default COMMIT SETTING: the setting's default in config.md; fails when no table with a Default column has the setting.
default() {
	git show "$1:$config" | awk -F'|' -v s="$2" '
		function cell(x) { gsub(/`/, "", x); gsub(/^ +| +$/, "", x); return x }
		!/^\|/ { head = 0; next }
		!head { head = 1; col = 0; for (i = 2; i < NF; i++) if (cell($i) == "Default") col = i; next }
		col { n = split($2, names, ","); for (i = 1; i <= n; i++) if (cell(names[i]) == s && !found) { found = 1; print cell($col) } }
		END { exit !found }'
}

# refusal COMMIT LINE ROWS: why the line is no trade-off for rows among ROWS, or nothing.
refusal() {
	local names rest setting value row
	[[ $2 == "Trade-off: "*": "* ]] || { echo "does not read $form"; return; }
	rest=${2#Trade-off: } rest=${rest//\`/}
	names=${rest%%: *} rest=${rest#*: }
	for row in $names; do
		grep -qxF -- "$row" <<<"$3" || { echo "names the row \"$row\", which it does not make worse"; return; }
	done
	setting=${rest%%,*}
	rest=${rest#"$setting"}
	if [ "$setting" != none ]; then
		value=$(default "$1" "$setting") || { echo "names \"$setting\", no setting with a default in $config"; return; }
		[ -n "$value" ] && [ "${rest#", default $value, "}" != "$rest" ] || { echo "does not give $setting's default as $config has it, \"default $value\""; return; }
		rest=${rest#", default $value"}
	fi
	[ "$(wc -w <<<"${rest#,}")" -ge 5 ] || echo "gives no reason of five words or more"
}

# commits: the rule of this script's head, over every commit that changed a baseline.
commits() {
	local base c f p rows why line covered failed=0
	base=${MODEL_GATE_BASE:-}
	if [ -z "$base" ] || ! git cat-file -e "$base^{commit}" 2>/dev/null; then
		base=$(git merge-base origin/main HEAD 2>/dev/null || true)
	fi
	if [ -z "$base" ]; then
		echo "fault-cost: no base commit, so commits were not checked" >&2
		[ -z "${CI:-}" ]
		return
	fi
	say() { echo "fault-cost: $(git log -1 --format='%h %s' "$c"): $*" >&2; }
	while IFS= read -r c; do
		: >"$tmp/worse"
		for f in $baselines; do
			why='$1 == "worse" || $1 == "gone" || $1 == "new" && $2 ~ /^margin/ || $1 == "up" && !better[$2]'
			# shellcheck disable=SC2046
			if [ -n "$(set -f; git diff --name-only "$base" HEAD -- $(measures "$f"))" ]; then why='$1 != "new" || $2 ~ /^margin/'; fi
			git show "$c:$f" >"$tmp/is" 2>/dev/null || : >"$tmp/is"
			[ ! -s "$tmp/is" ] || broken "$tmp/is" >"$tmp/broken"
			rm -f "$tmp/all"
			# A merge is worse only where it is worse than each of its parents.
			for p in $(git rev-parse "$c^@"); do
				if ! git show "$p:$f" >"$tmp/was" 2>/dev/null; then : >"$tmp/all"; continue; fi
				cmp -s "$tmp/was" "$tmp/is" || [ ! -s "$tmp/is" ] || broken "$tmp/is" "$tmp/was" >>"$tmp/broken"
				moves "$tmp/was" "$tmp/is" >"$tmp/moves"
				awk -F'\t' 'FNR == NR { if ($1 == "better") better[$2] = 1; next } '"$why"' { print $2 ": " $3 }' "$tmp/moves" "$tmp/moves" | sort >"$tmp/one"
				if [ -e "$tmp/all" ]; then comm -12 "$tmp/all" "$tmp/one" >"$tmp/both"; mv "$tmp/both" "$tmp/all"; else mv "$tmp/one" "$tmp/all"; fi
			done
			if [ -s "$tmp/broken" ]; then
				while IFS= read -r line; do say "$f: $line: no trade-off covers it"; done < <(sort -u "$tmp/broken")
				failed=1
			fi
			: >"$tmp/broken"
			[ ! -e "$tmp/all" ] || cat "$tmp/all" >>"$tmp/worse"
		done
		[ -s "$tmp/worse" ] || continue
		rows=$(sed -E 's/: [^:]*$//' "$tmp/worse" | sort -u) covered=
		while IFS= read -r line; do
			[ -n "$line" ] || continue
			why=$(refusal "$c" "$line" "$rows")
			if [ -n "$why" ]; then say "its line \"$line\" $why"; failed=1; continue; fi
			line=${line#Trade-off: }
			for p in ${line%%: *}; do
				covered+="$p"$'\n'
				say "accepted, for the reviewer to judge: $(awk -v r="$p: " 'index($0, r) == 1 { printf "%s%s", sep, substr($0, length(r) + 1); sep = ", " }' "$tmp/worse") on $line"
			done
		done < <(git log -1 --format=%b "$c" | grep '^Trade-off:' || true)
		while IFS= read -r line; do
			grep -qxF -- "$line" <<<"$covered" && continue
			say "changes $(grep -F -- "$line: " "$tmp/worse" | head -1) with no body line for it, $form"
			failed=1
		done <<<"$rows"
	done < <(git rev-list "$base..HEAD")
	return $failed
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
: >"$tmp/broken"
case ${1:-} in
--commits) commits ;;
--compare) compare "${2:?baseline}" "${3:?measured}" "${4:-}" ;;
"" | --update)
	# table FILE [ARG...]: TestFaultCost's table in FILE, printed.
	table() {
		go test -count=1 -parallel "${TEST_PARALLEL:-4}" -timeout 60m -run '^TestFaultCost$' ./internal/node -fault-cost "$@" >"$tmp/log" 2>&1 || { cat "$tmp/log"; exit 1; }
		awk -F'\t' '{ printf "%-26s", $1; for (i = 2; i <= NF; i++) printf "%15s", $i; print "" }' "$1"
	}
	table "$tmp/table"
	rows=$(out scripts/fault-cost.tsv "$tmp/table" | awk -F'\t' '$1 != "gone" { print $2 }' | sort -u | paste -sd, -)
	if [ -z "$(broken "$tmp/table")" ] && [ -n "$rows" ]; then
		echo "fault-cost: out of margin, so measured again over 72 seeds: $rows"
		table "$tmp/again" -fault-cost-rows "$rows" -fault-cost-seeds 72
		awk -F'\t' 'FILENAME == ARGV[1] { again[$1] = $0; next } { print ($1 in again ? again[$1] : $0) }' "$tmp/again" "$tmp/table" >"$tmp/both"
		mv "$tmp/both" "$tmp/table"
	fi
	compare scripts/fault-cost.tsv "$tmp/table" "${1:-}"
	;;
*) sed -n '2,/^set/{/^set/d;s/^# \{0,1\}//;p;}' "$0" >&2; exit 2 ;;
esac
