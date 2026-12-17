#!/bin/bash
# What a change needs checked, as gate.yml's changes job and pregate.sh (an agent's checks before review) ask. Run from the
# root of the tree to check, at its committed HEAD.
#   scripts/gate-changes.sh DIR [BASE]   writes DIR/changed, the files that differ between BASE and HEAD (BASE the merge base
#                                        with origin/main when not given or unknown, the parent when that is HEAD), and
#                                        DIR/seeds.diff, scripts/seeds.sh's part of it, and prints:
#       code=     false when every changed path is a document, a spec or a model table, which no Go test reads but
#                 TestRuleReasonsResolve, run by lint when the design changes; the tests and seeds then have nothing to run
#       conform=  true when a path in scripts/conform-paths changed
#   scripts/gate-changes.sh --jobs DIR   prints tests= and jobs=, the JSON matrices of the gate's test and seeds jobs for
#                                        DIR's change: gate-plan.sh --tests and --seeds, the latter with the sweep's ledger
#                                        (the regression range each test runs, the last main passed; range 0 with none) and
#                                        the newest gate's seed-times artifact (each test's seconds as last measured)
#   scripts/gate-changes.sh --end-sweep  a gate comes before the seed sweep: cancels each sweep run not yet down to its
#                                        record job, as an agent's try run does
# --jobs and --end-sweep read GitHub through gh; --jobs needs GH_REPO and gate-plan.sh's EVENT, MAC_RUNNERS and CONFORM
# (EVENT=pull_request plans for hosted runners alone, as on a machine that can't see the others).
set -euo pipefail
usage="usage: $0 DIR [BASE] | --jobs DIR | --end-sweep"

case ${1:?$usage} in
--end-sweep)
	for id in $(gh run list --workflow sweep.yml --limit 50 --json databaseId,status \
		-q '.[] | select(.status != "completed") | .databaseId'); do
		[ "$(gh run view "$id" --json jobs -q '.jobs == [] or any(.jobs[]; .status != "completed" and .name != "record")')" = false ] ||
			{ gh run cancel "$id" && echo "cancelled sweep run $id: a gate comes first"; } || true
	done
	exit 0
	;;
--jobs)
	dir=${2:?$usage}
	export CHANGED_FILE=$dir/changed SEEDS_DIFF=$dir/seeds.diff
	tests=$(scripts/gate-plan.sh --tests)
	if git fetch -q origin sweep-ledger; then git show FETCH_HEAD:ledger.tsv >"$dir/ledger.tsv"; else : >"$dir/ledger.tsv"; fi
	scripts/gate-plan.sh --measured >"$dir/seed-times.tsv" || : >"$dir/seed-times.tsv"
	jobs=$(TESTS=$tests LEDGER=$dir/ledger.tsv SEED_TIMES=$dir/seed-times.tsv scripts/gate-plan.sh --seeds)
	printf 'tests=%s\njobs=%s\n' "$tests" "$jobs"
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
