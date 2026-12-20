#!/bin/bash
# pregate.sh [--dry]: run once from your worktree before review, and again after each fix round. At the committed HEAD it
# runs what the gate runs for the change since origin/main (PREGATE_BASE=<rev> sets another base), less the gate's fresh
# seeds, so a gate then fails only on those:
#   lint     scripts/lint.sh on the Mac through res; it runs each --full test whose inputs the change touches
#   test     scripts/gate-test.sh, the gate's own, over the changed packages and their direct importers (every package when
#            the change has none and gate-plan's reached() says all, as for go.mod), past a failure, one boxrun per gate
#            test job they fall in; none when the change is documents and specs only
#   seeds    scripts/seeds.sh over the seeded tests gate-plan.sh --seeds plans, each at its own seeds (range 0): boxruns
#            of at most 2,400 s of scripts/seed-times.tsv, or past SEEDS_BOX (240) cpu-minutes in all, tryruns of at most SEEDS_TRY (300)
#   conform  scripts/conform-part.sh, the gate's own, for the scripted traces and seeds 0 to 39, when the change touches a
#            path in scripts/conform-paths; its plants only the gate runs
#   models   scripts/models.sh ci for the configurations the gate's model plan has uncached in a model the change
#            touches, boxruns of at most 1,200 s of scripts/model-times.tsv; past MODELS_CAP (240) cpu-minutes, as a
#            .tla change makes its whole model uncached, only the configurations the change edits
# and names what only the gate runs: the posix, maelstrom and getting-started workflows the change triggers, a workflow
# change. Everything starts at once; one table follows (pregate-run.sh): check, where it ran, seconds, and ok, FAIL with
# a replay line, or "lost, not run" with its command when its runner was lost.
# Each pass (per package, seeded test, configuration) goes to runs/pregate/<branch>.tsv with its commit. A rerun skips
# a check whose inputs the commits since its pass leave alone: a package or seeded test they don't reach (reached()), no
# conform path, no file of the configuration's key; lint reruns on any change. Logs: runs/pregate/<branch>-logs/<time>/.
# --dry prints the plan, each check's estimated cpu-minutes and what a rerun skips, and runs nothing.
set -euo pipefail
H=$(cd "$(dirname "$0")" && pwd)
. "$H/env.sh"
dry=
case ${1:-} in --dry) dry=1 ;; "") ;; *) echo "usage: $0 [--dry]" >&2; exit 2 ;; esac
cd "$(git rev-parse --show-toplevel)"
[ -x scripts/gate-test.sh ] || { echo "pregate: this branch is from before scripts/gate-test.sh: rebase it on origin/main" >&2; exit 2; }
[ -n "$dry" ] || git diff --quiet HEAD -- || { echo "pregate: uncommitted changes: commit first, the runs test HEAD" >&2; exit 2; }
head=$(git rev-parse HEAD)
base=$(git rev-parse "${PREGATE_BASE:-$(git merge-base origin/main HEAD)}")
branch=$(git symbolic-ref --short -q HEAD || basename "$PWD")
branch=${branch//\//-}
ledger=$dev_state/runs/pregate/$branch.tsv
logs=$dev_state/runs/pregate/$branch-logs
mkdir -p "$logs"
touch "$ledger" "$dev_state/runs/boxrun-results.tsv"
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT

diffs() { # diffs REV NAME: NAME.changed, NAME.seeds and NAME.kind, what scripts/gate-changes.sh says changed from REV to HEAD
	mkdir "$t/$2"
	scripts/gate-changes.sh "$t/$2" "$1" >"$t/$2.kind"
	mv "$t/$2/changed" "$t/$2.changed"
	mv "$t/$2/seeds.diff" "$t/$2.seeds"
}
# reached NAME: the packages with tests NAME's change reaches, one a line, or "all"; 1 when the gate's planner fails. Call it in an
# assignment, which ends the script then: inside [ ] its failure reads as a change that reaches nothing.
reached() {
	[ -e "$t/$1.reached" ] || {
		: >"$t/sum"
		CHANGED_FILE=$t/$1.changed SEEDS_DIFF=$t/$1.seeds GITHUB_STEP_SUMMARY=$t/sum scripts/gate-plan.sh --tests >/dev/null ||
			{ echo "pregate: scripts/gate-plan.sh --tests failed: no plan, nothing run" >&2; return 1; }
		sed -n 's/^packages with tests the change reaches: //p' "$t/sum" | tr ' ' '\n' | grep . >"$t/$1.reached" || true
	}
	cat "$t/$1.reached"
}
matches() { # matches NAME GLOB...: whether a file NAME's change holds matches a GLOB
	local g f
	for g in "${@:2}"; do
		# shellcheck disable=SC2053 # $g is a glob
		while IFS= read -r f; do [[ -n $f && $f == $g ]] && return 0; done <"$t/$1.changed"
	done
	return 1
}

[ "$base" != "$head" ] || { echo "pregate: no change from ${base:0:12}"; exit 0; }
diffs "$base" all
code=$(sed -n 's/^code=//p' "$t/all.kind")

# checks: "id<TAB>group<TAB>est cpu-seconds", the id what the ledger records a pass of.
: >"$t/checks"
printf 'lint\tlint\t120\n' >>"$t/checks"
if [ $code = true ]; then
	mod=$(go list -m)
	GOOS=linux go list -f '{{.ImportPath}}{{range .Imports}} {{.}}{{end}}{{range .TestImports}} {{.}}{{end}}{{range .XTestImports}} {{.}}{{end}}' ./... |
		sed -E "s|$mod/|./|g; s|^$mod |. |; s|go\.etcd\.io/raft/v3[^ ]*|./third_party/raft|g" >"$t/imports"
	# The raft fork is a module of its own, one name to gate-test.sh.
	echo ./third_party/raft >>"$t/imports"
	own=$({ grep -E '^(internal|cmd|tools|third_party)/' "$t/all.changed"; ! grep -qx scripts/raft-tests.sh "$t/all.changed" || echo third_party/raft/x; } |
		sed -E 's|^(third_party/raft)/.*|\1/x|; s|/testdata/.*|/x|; s|/[^/]*$||' | sort -u | sed 's|^|./|' |
		grep -xF "$(cut -d' ' -f1 "$t/imports")" || true)
	if [ -n "$own" ]; then
		{ echo "$own"; own=$own awk 'BEGIN { n = split(ENVIRON["own"], o, "\n"); for (i = 1; i <= n; i++) p[o[i]] = 1 }
			{ for (i = 2; i <= NF; i++) if ($i in p) { print $1; next } }' "$t/imports"; } | sort -u >"$t/pkgs"
	else
		r=$(reached all)
		if [ "$r" = all ]; then
			cut -d' ' -f1 "$t/imports" >"$t/pkgs"
		else
			{ grep -v '^none' <<<"$r" || true; } | sed 's|^|./|' >"$t/pkgs"
		fi
	fi
	[ -s "$t/pkgs" ] || no_tests=" no go test: the change reaches no package with tests;"
	# A package's seconds: its share of the newest boxrun pass of a go test naming it with no -run, at the 3 cpu go test books.
	awk -F'\t' '$6 == "pass" && $5 ~ /^go test |gate-test[.]sh / && $5 !~ / -(run|skip)/ { n = split($5, w, " "); k = 0
			for (i = 1; i <= n; i++) if (w[i] ~ /^\.\//) p[++k] = w[i]
			for (i = 1; i <= k; i++) s[p[i]] = int($7 / k) }
		END { for (q in s) print q "\t" s[q] }' "$dev_state/runs/boxrun-results.tsv" >"$t/pkg-secs"
	while read -r p; do
		case $p in ./internal/chunkstore) g=chunkstore ;; ./cmd/rock-solid) g=rock-solid ;; ./internal/lsm | ./internal/fsclient) g=lsm-fsclient ;; *) g=rest ;; esac
		s=$(awk -F'\t' -v p="$p" '$1 == p { print $2 * 3 }' "$t/pkg-secs")
		printf 'test %s\ttest %s\t%s\n' "$p" "$g" "${s:-?}"
	done <"$t/pkgs" >>"$t/checks"
	EVENT=pull_request CHANGED_FILE=$t/all.changed SEEDS_DIFF=$t/all.seeds GITHUB_STEP_SUMMARY=/dev/null scripts/gate-plan.sh --seeds |
		jq -r '.[].units' | awk 'NF <= 4 { print $1, $2 }' | sort -u | while read -r p n; do
		s=$(awk -F'\t' -v p="$p" -v n="$n" '$1 == p && $2 == n { print $3 }' scripts/seed-times.tsv)
		printf 'seed %s %s\tseeds\t%s\n' "$p" "$n" "${s:-600}"
	done >>"$t/checks"
fi
gate_only=
if grep -qx conform=true "$t/all.kind"; then
	printf 'conform %s\tconform %s\t?\n' scripted scripted 0-39 0-39 >>"$t/checks"
	gate_only=" the conformance plants;"
fi
modelglobs() { # modelglobs CFG: the files of CFG's key in gate-plan.sh's keys()
	echo "models/${1%%/*}/*.tla" "models/$1" scripts/models.sh
}
if matches all 'models/*' scripts/models.sh; then
	EVENT=pull_request GITHUB_STEP_SUMMARY=/dev/null scripts/gate-plan.sh | jq -r '.[].configs' | tr ' ' '\n' | { grep . || true; } | while read -r c; do
		# shellcheck disable=SC2046
		(set -f; matches all $(modelglobs "$c")) || continue
		s=$(awk -v c="$c" '$1 == c { print $2 }' scripts/model-times.tsv)
		printf 'model %s\tmodels\t%s\n' "$c" "$((${s:-600} * 4))"
	done >"$t/models"
	# Past MODELS_CAP cpu-minutes (a .tla change makes its whole model uncached) only the configurations the change edits run.
	msecs=$(awk -F'\t' '{ s += $3 } END { print s + 0 }' "$t/models")
	if ((msecs > ${MODELS_CAP:-240} * 60)); then
		awk -F'\t' 'NR == FNR { e["model " substr($0, 8)]; next } $1 in e' <(grep '^models/' "$t/all.changed") "$t/models" >"$t/models.mine"
		gate_models=" $(($(awk "END { print NR }" "$t/models") - $(awk "END { print NR }" "$t/models.mine"))) model configurations ($((msecs / 60)) cpu-min in all, past MODELS_CAP ${MODELS_CAP:-240}), on the gate's hosted runners;"
		mv "$t/models.mine" "$t/models"
	fi
	cat "$t/models" >>"$t/checks"
fi

# Skip a check whose last pass is at an ancestor of HEAD whose diff to HEAD leaves its inputs alone.
: >"$t/run"
: >"$t/skip"
while IFS=$'\t' read -r id group est; do
	c=$(awk -F'\t' -v id="$id" '$1 == id { c = $2 } END { print c }' "$ledger")
	need=1
	if [ -n "$c" ] && git merge-base --is-ancestor "$c" HEAD 2>/dev/null; then
		k=d${c:0:12}
		[ "$c" = "$head" ] || [ -e "$t/$k.changed" ] || diffs "$c" "$k"
		if [ "$c" = "$head" ] || [ ! -s "$t/$k.changed" ]; then
			need=
		else
			case $id in
			lint) ;;
			"test ./third_party/raft") grep -qE '^(third_party/raft/|scripts/(raft|gate)-tests?\.sh$)' "$t/$k.changed" || need= ;;
			test\ * | seed\ *)
				p=$(cut -d' ' -f2 <<<"$id")
				r=$(reached "$k")
				[ "$r" = all ] || grep -qxF "${p#./}" <<<"$r" || need= ;;
			conform\ *) grep -qx conform=true "$t/$k.kind" || need= ;;
			model\ *) # shellcheck disable=SC2046
				(set -f; matches "$k" $(modelglobs "${id#model }")) || need= ;;
			esac
		fi
	fi
	if [ -n "$need" ]; then printf '%s\t%s\t%s\n' "$id" "$group" "$est" >>"$t/run"; else printf '%s\t%s\n' "$id" "${c:0:9}" >>"$t/skip"; fi
done <"$t/checks"

# Runs: one per group; seeds and models packed, longest first, into boxruns of at most 2,400 s and 1,200 s of their tables.
: >"$t/runs"
add() { printf '%s\t%s\t%s\t%s\n' "$@" >>"$t/runs"; } # add NAME EST-CPU-SECONDS COMMAND IDS(|-separated)
pack() { # pack CAP: "seconds<TAB>id" lines into bins of at most CAP seconds, "seconds<TAB>id|id..." a bin
	sort -t$'\t' -k1,1rn | awk -F'\t' -v cap="$1" '{ for (i = 1; i <= n && s[i] + $1 > cap; i++); if (i > n) n = i; s[i] += $1; c[i] = c[i] (c[i] == "" ? "" : "|") $2 }
		END { for (i = 1; i <= n; i++) print s[i] "\t" c[i] }'
}
while read -r g; do
	ids=$(awk -F'\t' -v g="$g" '$2 == g { print $1 }' "$t/run" | paste -s -d'|' -)
	est=$(awk -F'\t' -v g="$g" '$2 == g { if ($3 == "?") u = 1; else s += $3 } END { print s (u ? "+" : "") }' "$t/run")
	case $g in
	lint) add lint "$est" "$HOME/.claude/bin/res run --cpu 4 --mem 4 --minutes 5 --name 'rock-solid pregate $branch: lint' -- scripts/lint.sh" "$ids" ;;
	test\ *) add "${g/ /-}" "$est" "BOXRUN_RUNNER='rs-ci rs-test lap box hosted' $H/boxrun.sh KEEP_GOING=1 scripts/gate-test.sh $(tr '|' '\n' <<<"$ids" | cut -d' ' -f2 | paste -s -d' ' -)" "$ids" ;;
	seeds)
		if ((est > ${SEEDS_BOX:-240} * 60)); then
			# A tryrun's 3 jobs share its seeds and try.yml cancels a job at 60 min: one tryrun per SEEDS_TRY (300) cpu-minutes.
			i=0
			awk -F'\t' '$2 == "seeds" { print $3 "\t" $1 }' "$t/run" | pack $((${SEEDS_TRY:-300} * 60)) | while IFS=$'\t' read -r s b; do
				i=$((i + 1))
				add "seeds-$i" "$s" "TRY_SUFFIX=seeds-$i $H/tryrun.sh KEEP_GOING=1 scripts/seeds.sh $(tr '|' '\n' <<<"$b" | cut -d' ' -f3 | sort -u | paste -s -d' ' -)" "$b"
			done
		else
			i=0
			awk -F'\t' '$2 == "seeds" { print $3 "\t" $1 }' "$t/run" | pack 2400 | while IFS=$'\t' read -r s b; do
				i=$((i + 1))
				add "seeds-$i" "$s" "BOXRUN_RUNNER='rs-ci rs-test lap box hosted' $H/boxrun.sh KEEP_GOING=1 scripts/seeds.sh $(tr '|' '\n' <<<"$b" | cut -d' ' -f3 | sort -u | paste -s -d' ' -)" "$b"
			done
		fi ;;
	conform\ *) add "${g/ /-}" "$est" "$H/boxrun.sh TLC_SECONDS=1200 scripts/conform-part.sh gate sweep ${g#* }" "$ids" ;;
	models)
		i=0
		awk -F'\t' '$2 == "models" { print $3 / 4 "\t" $1 }' "$t/run" | pack 1200 | while IFS=$'\t' read -r s b; do
			i=$((i + 1))
			add "models-$i" "$((s * 4))" "$H/boxrun.sh scripts/models.sh ci $(tr '|' '\n' <<<"$b" | cut -d' ' -f2 | paste -s -d' ' -)" "$b"
		done ;;
	esac
done < <(cut -f2 "$t/run" | awk '!seen[$0]++')

gate_only+=${gate_models:-}
for w in posix maelstrom getting-started; do
	globs=$(awk '/^  push:/ { p = 1 } p && /^    paths:/ { q = 1; next } q && /^      - / { print $2; next } q { exit }' ".github/workflows/$w.yml")
	# shellcheck disable=SC2086
	if (set -f; matches all $globs); then gate_only+=" $w workflow;"; fi
done
matches all '.github/workflows/*' && gate_only+=" a workflow change (the gate runs the branch's workflows);"

echo "pregate: $branch at ${head:0:9}, change from ${base:0:9}: $(grep -c . "$t/all.changed") files, code=$code"
[ ! -s "$t/skip" ] || awk -F'\t' '{ n[$2]++; k = $1; sub(/ .*/, "", k); kinds[$2] = kinds[$2] (index(kinds[$2], k) ? "" : " " k) }
	END { for (c in n) print "  skip " n[c] " checks (" substr(kinds[c], 2) ") that passed at " c ", untouched since" }' "$t/skip"
[ -z "$gate_only" ] || echo "  gate only:${gate_only%;}"
[ -z "${no_tests:-}" ] || echo " ${no_tests%;}"
if [ -n "$dry" ]; then
	awk -F'\t' '{ u = sub(/\+$/, "", $2); printf "  %-18s %5.0f%s cpu-min  %s\n", $1, $2 / 60, u ? "+" : " ", $3; s += $2; uu += u }
		END { printf "  total %.0f cpu-min%s\n", s / 60, uu ? ", more for the + ones (no past run to go by)" : "" }' "$t/runs"
	exit 0
fi
[ -s "$t/runs" ] || { echo "pregate: nothing to run"; exit 0; }

# shellcheck source=/dev/null
. "$H/pregate-run.sh"
