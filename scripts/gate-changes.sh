#!/bin/bash
# What a change needs checked, as gate.yml's changes job and pregate.sh (an agent's checks before review) ask. Run from the
# root of the tree to check, at its committed HEAD.
#   scripts/gate-changes.sh DIR [BASE]   writes DIR/changed, the files that differ between BASE and HEAD (BASE the merge base
#                                        with origin/main when not given or unknown, the parent when that is HEAD), and
#                                        DIR/seeds.diff, scripts/seeds.sh's part of it, and prints:
#       code=     false when every changed path is a document, a spec or a model table, which no Go test reads but
#                 TestRuleReasonsResolve, run by lint when the design changes; the tests and seeds then have nothing to run
#       conform=  true when a path in scripts/conform-paths changed
#   scripts/gate-changes.sh --jobs DIR   prints the lists of the gate's jobs for DIR's change, each [] when there is none, from
#                                        gate-plan.sh: stage 1's seeds=, models= and sweeps= (conformance), and stage 2's
#                                        tests=, moreseeds= and plants= (conformance), with seedload=, moreseeds's runners and
#                                        seconds alone, by which plan lists stage 2's models. The parts go by the sweep's ledger (the regression
#                                        range each test runs, the last main passed; range 0 with none) and the newest gate's
#                                        seed-times artifact (each test's seconds as last measured). After a fix of test files alone, a push's
#                                        lists lack what passed before it and reads none of them (gate-keep.sh --find), which kept= names, with the run. The plan's summary names those,
#                                        and each test that main or such an earlier gate has and HEAD has not
#   scripts/gate-changes.sh --ledger DIR writes DIR/ledger.tsv, the sweep's ledger from its branch on origin, and fails when it can't be had
#   scripts/gate-changes.sh --end-sweep  a gate comes before the seed sweep: cancels each sweep run not yet down to its
#                                        record job, as an agent's try run does
# --jobs and --end-sweep read GitHub through gh; --jobs needs GH_REPO and gate-plan.sh's EVENT, MAC_RUNNERS, RECHECK, CODE and
# CONFORM (EVENT=pull_request plans for hosted runners alone, as on a machine that can't see the others).
set -euo pipefail
usage="usage: $0 DIR [BASE] | --jobs DIR | --ledger DIR | --end-sweep"

case ${1:?$usage} in
--end-sweep)
	for id in $(gh run list --workflow sweep.yml --limit 50 --json databaseId,status \
		-q '.[] | select(.status != "completed") | .databaseId'); do
		[ "$(gh run view "$id" --json jobs -q '.jobs == [] or any(.jobs[]; .status != "completed" and .name != "record")')" = false ] ||
			{ gh run cancel "$id" && echo "cancelled sweep run $id: a gate comes first"; } || true
	done
	exit 0
	;;
--ledger)
	git fetch -q origin sweep-ledger
	git show FETCH_HEAD:ledger.tsv >"${2:?$usage}/ledger.tsv"
	exit 0
	;;
--jobs)
	dir=${2:?$usage}
	export CHANGED_FILE=$dir/changed SEEDS_DIFF=$dir/seeds.diff
	tests='[]' seeds=$'[]\n[]'
	scripts/gate-keep.sh --find "$dir" || : >"$dir/kept"
	export KEPT=$dir/kept
	: >"$KEPT.out"
	if [ "${CODE:-}" != false ]; then
		tests=$(scripts/gate-plan.sh --tests)
		scripts/gate-changes.sh --ledger "$dir" || : >"$dir/ledger.tsv"
		scripts/gate-plan.sh --measured >"$dir/seed-times.tsv" || : >"$dir/seed-times.tsv"
		seeds=$(TESTS=$tests LEDGER=$dir/ledger.tsv SEED_TIMES=$dir/seed-times.tsv scripts/gate-plan.sh --seeds 1 2)
	fi
	more=${seeds#*$'\n'} seeds=${seeds%%$'\n'*}
	# Linux takes no environment variable of 128 KiB, which a list of every package's seeds can pass.
	load() { jq -c 'map({runner, secs})' <<<"$1"; }
	models=$(STAGE=1 SEEDS=$(load "$seeds") scripts/gate-plan.sh)
	sweeps=$(STAGE=1 scripts/gate-plan.sh --conform)
	plants=$(STAGE=2 scripts/gate-plan.sh --conform)
	# The models' plan asks for the count of the conform jobs, which names what it leaves out again.
	LC_ALL=C sort -u "$KEPT.out" -o "$KEPT.out"
	awk -F'\t' '{ print "left out: " $1 " " $2 ", which passed at " $3 " in run " $4 }' "$KEPT.out" | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}" >&2
	# A gate can turn green because the test that failed is no longer there, which whoever lands the change must see.
	{ scripts/gate-keep.sh --gone "$(git merge-base origin/main HEAD)" HEAD | sed 's/$/\tmain/' || true; cat "$dir/gone" 2>/dev/null || true; } |
		awk -F'\t' '!had[$1, $2]++ { print "TEST GONE: " $1 " " $2 ", which " ($3 == "main" ? "main has" : "the gate at " $3 " had, run " $4) }' | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}" >&2
	printf '%s\n' "kept=$(jq -Rnc '[inputs]' "$KEPT.out")" "tests=$tests" "seeds=$seeds" "moreseeds=$more" "seedload=$(load "$more")" "models=$models" "sweeps=$sweeps" "plants=$plants"
	exit 0
	;;
-*) echo "$usage" >&2; exit 2 ;;
esac

dir=$1 base=${2:-}
git cat-file -e "$base^{commit}" 2>/dev/null || base=$(git merge-base origin/main HEAD)
[ "$base" != "$(git rev-parse HEAD)" ] || base=HEAD^
git -c core.quotepath=off diff --no-renames --name-only "$base" HEAD >"$dir/changed"
git diff -U0 "$base" HEAD -- scripts/seeds.sh >"$dir/seeds.diff"
# Read before the loop, where a missing list would only print an error and ask for no conformance check.
globs=$(cat scripts/conform-paths)
# No path at all: what changed is unknown, so everything runs.
code=false conform=false
[ -s "$dir/changed" ] || code=true conform=true
while IFS= read -r f; do
	case $f in
	docs/* | *.md | models/*.tla | models/*.cfg | scripts/model-times.tsv | scripts/model-rules.tsv) ;;
	*) code=true ;;
	esac
	while IFS= read -r g; do
		# $g unquoted, as a glob.
		[[ $f != $g ]] || conform=true
	done <<<"$globs"
done <"$dir/changed"
printf 'code=%s\nconform=%s\n' "$code" "$conform"
