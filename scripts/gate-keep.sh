#!/bin/bash
# What a gate need not run again after a fix of test files alone (docs/design/automation.md, "After a fix of test files alone"): a job that passed in an
# earlier gate run at a commit P, when P..HEAD changes only _test.go files, none of which the job reads. The gate's plan, pregate.sh, round.sh and lane.py ask here.
#   scripts/gate-keep.sh --seeded FILE   FILE lists the paths that differ since a pass. Prints the packages with a seeded test they reach, one a line, nothing
#                                        when there is none, or "all" when a path is no test file, there is no path, or it can't tell
#   scripts/gate-keep.sh --reached FILE  the same for every package with tests
#   scripts/gate-keep.sh --find DIR      for the gate run of HEAD: writes DIR/kept, a line for each unit of work that passed at such a P, "kind<TAB>unit<TAB>P<TAB>
#                                        run<TAB>job|job...", kind and unit "test <a job of gate-plan.sh --tests>", "conform <mode part>" or "seeds <package test>".
#                                        gate-plan.sh leaves those out (KEPT). Empty but for a push (EVENT), and when GitHub or go list fails
#                                        DIR/gone gets the tests that such a P has and HEAD has not, "package<TAB>test<TAB>P<TAB>run": a fix can pass by dropping one
#   scripts/gate-keep.sh --gone A B      the tests that commit A has and B has not in that package, renamed or moved away or deleted, "package<TAB>test"
#   KEPT=<json list of such lines> scripts/gate-keep.sh --check   the gate's verdict on them: each job named has passed in that run, and the run is one that counts
# A run counts when it is of gate.yml, by a push to a gate/ branch of this repository (GH_REPO), as GitHub says, not a file of the branch. Each unit is held against the run in which it
# ran itself, and that run's commit against HEAD, so nothing is kept through a run that left it out: after two fixes P is the commit before the first for most.
# A test file is a _test.go outside testdata/, a plain file. Beside those P..HEAD may have pages of text (tidy.sh) that main brought in a rebase, as land.sh
# allows, and not one that the branch itself changes. What reads a changed file is reached()'s answer in gate-plan.sh, and scripts/conform-paths for conformance.
# Lint always runs, and reads the test files as text (the plants, sizes, model-rules.tsv's names). A cached model pass holds by its own key.
set -euo pipefail
usage="usage: $0 --seeded FILE | --reached FILE | --find DIR | --gone A B | --check"
cd "$(git rev-parse --show-toplevel)"
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT

# others FILE: the paths of FILE that are no test files.
others() { awk '/_test[.]go$/ && !/(^|\/)testdata\// { next } NF' "$1"; }
# reached FILE: the packages FILE's paths reach, by the gate's planner, or all.
reached() {
	: >"$t/sum"
	CHANGED_FILE=$1 SEEDS_DIFF=/dev/null GITHUB_STEP_SUMMARY=$t/sum scripts/gate-plan.sh --tests >"$t/jobs" || { echo all; return; }
	sed -n 's/^packages with tests the change reaches: //p' "$t/sum" | tr ' ' '\n' | grep . || echo all
}
# ours: the jq test of a run that counts.
ours='.event == "push" and .path == ".github/workflows/gate.yml" and (.head_branch | startswith("gate/")) and .head_repository.id != null and .head_repository.id == .repository.id'
# ask ARGS...: gh api, which fails now and then.
ask() { local n; for n in 1 2 3; do gh api "$@" && return; sleep $((n * ${KEEP_WAIT:-5})); done; return 1; }
# gone A B: --gone's lines. TestMain is no test, nor is a helper of such a name.
gone() {
	git diff --no-renames -U0 "$1" "$2" -- '*_test.go' ':!*/testdata/*' | awk '/^(---|[+][+][+]) [ab]\// { p = substr($2, 3); if (!sub("/[^/]*$", "", p)) p = "."; next }
		/^[-+]func (Test|Fuzz|Benchmark)([A-Z0-9_][A-Za-z0-9_]*)?[(][A-Za-z_]+ [*]testing[.][TFB][)]/ { t = $2; sub(/[(].*/, "", t); if (/^-/) old[p "\t" t]; else new[p "\t" t] }
		END { for (t in old) if (!(t in new)) print t }' | LC_ALL=C sort
}
passed_jobs() { ask --paginate "repos/$GH_REPO/actions/runs/$1/jobs?per_page=50" -q '.jobs[] | select(.conclusion == "success") | .name'; }

# since P: writes $t/changed, what differs from P to HEAD; fails unless it is test files, and pages main brought.
since() {
	local own
	git diff-tree -r --raw --no-renames "$1" HEAD >"$t/raw" || return
	# git quotes an odd name, which then ends in no _test.go.
	awk -F'\t' '$1 !~ /^:(100644|000000) (100644|000000) / { exit 1 }' "$t/raw" || return
	cut -f2 "$t/raw" >"$t/changed"
	grep -q '_test[.]go$' "$t/changed" || return
	others "$t/changed" >"$t/others"
	[ -s "$t/others" ] || return 0
	own=$(for c in "$1" HEAD; do git diff --no-renames --name-only "$(git merge-base origin/main "$c")" "$c" || exit; done) || return
	! grep -qxFf "$t/others" <<<"$own" || return
	tr '\n' '\0' <"$t/others" | xargs -0 scripts/tidy.sh >/dev/null
}

case ${1:-} in
--seeded | --reached)
	[ -z "$(others "${2:?$usage}")" ] || { echo all; exit 0; }
	got=$(reached "$2")
	[ "$1" = --reached ] || got=$(grep -xF -e all -e "$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3 { print $1 }')" <<<"$got" || true)
	[ -z "$got" ] || echo "$got"
	;;
--find)
	dir=${2:?$usage}
	: >"$dir/kept"
	: >"$dir/gone"
	[ "${EVENT:-}" = push ] || exit 0
	ask "repos/$GH_REPO/actions/workflows/gate.yml/runs?event=push&per_page=50" -q ".workflow_runs[] | select($ours) | \"\(.id) \(.head_sha)\"" >"$t/runs" ||
		{ echo "gate-keep: GitHub lists no gate runs: nothing is left out" >&2; exit 0; }
	while read -r id p; do
		((id < ${GITHUB_RUN_ID:-${id}0})) || continue
		git cat-file -e "$p^{commit}" 2>/dev/null || git fetch -q origin "$p" 2>/dev/null || continue
		since "$p" || continue
		gone "$p" HEAD | awk -v at="$p\t$id" '{ print $0 "\t" at }' >>"$dir/gone"
		reached "$t/changed" >"$t/reached"
		! grep -qx all "$t/reached" || continue
		passed_jobs "$id" >"$t/passed" || continue
		jq -r '.[]' "$t/jobs" >"$t/again"
		mkdir -p "$t/kind"
		conform=$(scripts/gate-changes.sh "$t/kind" "$p" | sed -n 's/^conform=//p')
		{
			sed -n 's/^test (\(.*\))$/\1/p' "$t/passed" | { grep -vxFf "$t/again" || true; } | awk -v OFS='\t' '{ print "test", $0, "test (" $0 ")" }'
			[ "$conform" != false ] || sed -n 's/^conform \/ traces (\(.*\))$/\1/p' "$t/passed" | awk -v OFS='\t' '{ print "conform", $0, "conform / traces (" $0 ")" }'
			scripts/gate-plan.sh --seeds-passed "$id" | awk -F'\t' -v OFS='\t' 'FILENAME == ARGV[1] { r[$0]; next } !($1 in r) { print "seeds", $1 " " $2, $3 }' "$t/reached" -
		} | awk -F'\t' -v OFS='\t' -v p="$p" -v id="$id" '{ print $1, $2, p, id, $3 }' >"$t/found"
		awk -F'\t' 'FILENAME == ARGV[1] { had[$1, $2]; next } !(($1, $2) in had)' "$dir/kept" "$t/found" >"$t/new"
		cat "$t/new" >>"$dir/kept"
	done <"$t/runs"
	;;
--gone) gone "${2:?$usage}" "${3:?$usage}" ;;
--check)
	jq -r '.[]' <<<"${KEPT:-[]}" >"$t/kept"
	[ -s "$t/kept" ] || { echo "gate-keep: every job of the plan ran in this run"; exit 0; }
	for id in $(cut -f4 "$t/kept" | sort -u); do
		sha=$(ask "repos/$GH_REPO/actions/runs/$id" -q "select($ours) | .head_sha")
		passed_jobs "$id" >"$t/passed"
		awk -F'\t' -v id="$id" -v sha="$sha" 'FILENAME == ARGV[1] { ok[$0]; next } $4 != id { next }
			{ n = split($5, j, "|"); bad = $3 != sha || n == 0
				if ($1 == "test") bad = bad || $5 != "test (" $2 ")"
				else if ($1 == "conform") bad = bad || $5 != "conform / traces (" $2 ")"
				else if ($1 != "seeds") bad = 1
				for (i = 1; i <= n; i++) bad = bad || !(j[i] in ok)
				if (bad) { print "gate-keep: " $1 " " $2 " was left out, and did not pass at " $3 " in run " id " (" $5 ")"; f = 1 } else k++ }
			END { print "gate-keep: " k + 0 " units left out here passed in run " id " at " sha; exit f }' "$t/passed" "$t/kept"
	done
	;;
*) echo "$usage" >&2; exit 2 ;;
esac
