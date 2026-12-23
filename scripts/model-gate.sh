#!/bin/bash
# Ties the code to the TLA+ models with no one reading either.
#   scripts/model-gate.sh            checks the rule map and every commit since MODEL_GATE_BASE
#   scripts/model-gate.sh for FILE   lists the model rules whose plants FILE holds, what to read before changing it
# The rule map, scripts/model-rules.tsv, must name each negative model configuration, and each row a
# plant its package holds and a test whose file names that plant, an open checklist item, or none and
# why no plant of the rule can break a run, the code enforcing it elsewhere too. That the test fails
# under its plant is the test's own assertion; this only keeps the link from going missing.
# A commit that changes a protocol file must also change a spec or configuration under models/, or
# say why not in a line "Model: none, <reason>" of its body. Every .go file of a protocol package is
# a protocol file unless the exclusions name it, so a new file starts covered. MODEL_GATE_BASE
# defaults to the merge base with origin/main; with no base the commits go unchecked, which fails in CI.
set -euo pipefail
cd "$(dirname "$0")/.."

map=scripts/model-rules.tsv
protocol='^(internal/(chunkstore|fsclient|lease|meta|node|raftshard)|third_party/raft)/.*\.go$'
exclude='_test\.go$|^internal/chunkstore/(admission|capacity|cleaner|detector|disks|index|pool)\.go$|^internal/meta/txn\.go$'
# A reason that says no spec has the step, which is why it needs a check, not why it needs none.
unchecked='(not|never|un) ?model|no (tla\+ )?(spec|model)|(outside|below|beneath) [a-z ]*(spec|model|abstraction)|in (no|neither) (spec|model)|(spec|model)[a-z]*( \([^)]*\))? (has|have|holds?|carr(y|ies)|covers?) no |(spec|model)[a-z]* leaves? (it |this )?out'
tab=$'\t'
pair="[a-z/]+\.[A-Za-z]+(,[A-Za-z]+)*${tab}Test[A-Za-z0-9_]+"
shape="^[^$tab]+$tab(open$tab.+|none$tab.+|$pair($tab$pair)*)\$"
failed=0
fail() {
	echo "model gate: $*" >&2
	failed=1
}

rows() { grep -v '^#' "$map"; }
# pairs splits each row into its rule beside each of its plant and test pairs, one line apiece.
pairs() { awk -F'\t' -v OFS='\t' '{ for (i = 2; i < NF; i += 2) print $1, $i, $(i + 1) }'; }

if [ "${1:-}" = for ]; then
	file=${2:?usage: scripts/model-gate.sh for FILE}
	[ -f "$file" ] || { echo "model gate: no file $file" >&2; exit 2; }
	found=0
	while IFS=$'\t' read -r rule plant _; do
		case $plant in open | none) continue ;; esac
		cfg=models/${rule%%/*}/${rule#*/}.cfg
		for p in $(echo "${plant#*.}" | tr , ' '); do
			if lines=$(grep -n -w "$p" "$file" | cut -d: -f1 | paste -s -d, -); then
				found=1
				printf '%s\t%s\t%s:%s\n\t%s\n' "$rule" "$(sed -n '1s/^\\\* expect: //p' "$cfg")" "$p" "$lines" "$(sed -n '2s/^\\\* //p' "$cfg")"
			fi
		done
	done < <(rows | pairs)
	if [ "$found" = 0 ]; then
		echo "No plant is in $file, which does not mean no rule applies: $(rows | grep -c "${tab}open$tab") rules have no plant yet."
		echo "Find the protocol's open rows in $map, and its checklist item in docs/checklist/."
	fi
	exit 0
fi

# Each awk's output is collected before its loop, so that an awk that fails fails the gate.
unrowed=$(rows | cut -f1 | awk 'FNR == NR { n[$0]++; next } { sub(/^models\//, ""); sub(/\.cfg$/, ""); if (n[$0] != 1) print }' - <(ls models/*/neg-*.cfg))
while IFS= read -r rule; do
	[ -z "$rule" ] || fail "$rule needs exactly one row in $map"
done <<<"$unrowed"

while IFS= read -r row; do
	fail "malformed row: $row"
done < <(rows | grep -v -E "$shape" || true)

checked=$(rows | { grep -E "$shape" || true; } | pairs)
while IFS=$'\t' read -r rule plant test; do
	[ -n "$rule" ] || continue
	[ -f "models/$rule.cfg" ] || fail "$rule: no such configuration"
	[ "$plant" = open ] || continue
	case $test in
	"phase "*) ! grep -q -E "^#+ Phase ${test#phase }:" docs/checklist/*.md || fail "$rule: $test is in the checklist, name its item or its plant" ;;
	*) grep -q -F -- "- [ ] **$test**" docs/checklist/*.md || fail "$rule: \"$test\" is no unticked checklist item, name its plant" ;;
	esac
done <<<"$checked"

# The plant and test checks read each package and test file once, as words, for every row, since a process per row
# made this the slowest step of lint.
planted=$(awk -F'\t' -v OFS='\t' '$2 != "open" && $2 != "none" { print $1, $2, $3 }' <<<"$checked")
# with_file gives each row its package, plants, test and the file defining the test: in the package first, else
# anywhere under internal/.
with_file=$( { grep -r -o -E '^func Test[A-Za-z0-9_]+\(' internal --include='*_test.go' || true; echo '#rows'; echo "$planted"; } | awk -F'\t' -v OFS='\t' '
	/^#rows$/ { rows = 1; next }
	/^$/ { next }
	!rows { i = index($0, ":func "); f = substr($0, 1, i - 1); t = substr($0, i + 6); sub(/\($/, "", t)
		if (!(t in any)) any[t] = f
		d = f; sub(/^internal\//, "", d); sub(/\/.*/, "", d)
		if (!((d, t) in in_pkg)) in_pkg[d, t] = f
		next }
	{ pkg = $2; sub(/\..*/, "", pkg); f = (pkg, $3) in in_pkg ? in_pkg[pkg, $3] : ($3 in any ? any[$3] : "")
		print $1, pkg, substr($2, length(pkg) + 2), $3, f }')
# words splits as grep -w does in a UTF-8 locale, where a non-ASCII letter is part of a word.
words() { LC_ALL=C tr -cs 'A-Za-z0-9_\200-\377' '\n'; }
unheld=$({
	echo '#rows'
	echo "$with_file"
	for pkg in $(cut -f2 <<<"$with_file" | sort -u); do
		echo "#pkg $pkg"
		{ find "internal/$pkg" -name '*.go' -exec cat {} + 2>/dev/null || true; } | words
	done
	for f in $(cut -f5 <<<"$with_file" | sort -u); do
		echo "#file $f"
		words <"$f"
	done
} | awk -F'\t' '
	/^#rows$/ { part = "rows"; next }
	/^#pkg / { part = "pkg"; at = substr($0, 6); next }
	/^#file / { part = "file"; at = substr($0, 7); next }
	part == "rows" && NF { row[++rows] = $0; n = split($3, p, ",")
		for (i = 1; i <= n; i++) { want_pkg[$2, p[i]] = 1; if ($5 != "") want_file[$5, p[i]] = 1 }
		next }
	part == "pkg" && ((at, $0) in want_pkg) { held[at, $0] = 1; next }
	part == "file" && ((at, $0) in want_file) { named[at, $0] = 1; next }
	END { for (r = 1; r <= rows; r++) { split(row[r], c, "\t")
		if (c[5] == "") print c[1] ": no test " c[4]
		n = split(c[3], p, ",")
		for (i = 1; i <= n; i++) {
			if (!((c[2], p[i]) in held)) print c[1] ": internal/" c[2] " holds no plant " p[i]
			if (c[5] != "" && !((c[5], p[i]) in named)) print c[1] ": " c[5] " does not name " p[i]
		} } }')
while IFS= read -r m; do
	[ -z "$m" ] || fail "$m"
done <<<"$unheld"

base=${MODEL_GATE_BASE:-}
if [ -z "$base" ] || ! git cat-file -e "$base^{commit}" 2>/dev/null; then
	base=$(git merge-base origin/main HEAD 2>/dev/null || true)
fi
if [ -z "$base" ]; then
	echo "model gate: no base commit, so commits were not checked" >&2
	[ -z "${CI:-}" ] || failed=1
else
	while IFS= read -r c; do
		# A merge's own changes are what no parent's merge would give: its conflict resolutions.
		if [ "$(git rev-list --parents -n 1 "$c" | wc -w)" -gt 2 ]; then
			files=$(git show --remerge-diff --format= --name-only "$c")
		else
			files=$(git diff-tree --no-commit-id --name-only -r "$c")
		fi
		touched=$(echo "$files" | grep -E "$protocol" | grep -v -E "$exclude" || true)
		[ -n "$touched" ] || continue
		modelled=$(echo "$files" | grep -E '^models/.*\.(tla|cfg)$' || true)
		[ -z "$modelled" ] || continue
		# The reason is the line and those it wraps onto, up to a blank line or a trailer.
		reason=$(git log -1 --format=%b "$c" | awk '/^Model: none, ./ { on = 1; print; next } /^$/ || /^[A-Z][A-Za-z-]*: / { on = 0 } on' | paste -s -d' ' -)
		if [ -z "$reason" ]; then
			fail "$(git log -1 --format='%h %s' "$c"): changes $(echo "$touched" | head -1), so change models/ or add a body line \"Model: none, <reason>\""
		elif grep -q -i -E "$unchecked" <<<"$reason" && ! grep -q -E 'Test[A-Z][A-Za-z0-9_]+' <<<"$reason"; then
			fail "$(git log -1 --format='%h %s' "$c"): \"not modelled\" says nobody checks it: change models/, or say in the Model line which promise the step keeps, to whom, and the Go test that breaks without it"
		fi
	done < <(git rev-list "$base..HEAD")
fi
exit $failed
