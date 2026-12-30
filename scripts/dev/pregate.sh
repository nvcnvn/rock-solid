#!/bin/bash
# pregate.sh [--full] [--dry | --left] | --models MODEL/CONFIG... [--dry] | --passes: run once from your worktree before review, and again after each fix round. At the committed HEAD it
# runs the part of the gate's checks that the change itself is most likely to fail, for the change since origin/main
# (PREGATE_BASE=<rev> sets another base), and ends with what it left to the gate. --full adds the lines marked +, and then
# only these are left to the gate, which runs no random seeds (round.sh does, before it): the models past MODELS_CAP, the workflows named below, a
# regression range main passed since, and what the change meets when it is rebased:
#   lint     scripts/lint.sh on this machine through res; it runs each --full test whose inputs the change touches
#   test     scripts/gate-test.sh, the gate's own, over the changed packages and their direct importers, past a failure, one
#            boxrun per gate test job they fall in; a file belongs to the package of the nearest directory above it, as what a
#            package embeds or keeps in testdata does. Every package for a change of go.mod, go.sum or gate-test.sh, or of
#            no package when gate-plan's reached() says all; none when the change is documents and specs only
#          + the other packages reached() names
#   new      go test of the tests the change adds, once, on one of GitHub's hosted runners, whose Ubuntu is what the gate runs them on: test may run on another system.
#            One that a file of its package loses is moved, not added; TestMain is no test, and one that Linux does not build is left out
#   seeds    scripts/seeds.sh over the seeded tests the change adds or edits, each at the seeds the gate runs, the range
#            that the sweep's ledger says main passed last (scripts/gate-changes.sh --ledger, gate-plan.sh --seeds); without the
#            ledger it says so and runs range 0. A seed that fails here fails the gate unless it fails at main's tip too. Boxruns of
#            at most 2,400 s of scripts/seed-times.tsv, on the package tests' runners, hosted last
#          + the others gate-plan.sh --seeds plans for the change
#   conform  scripts/conform-part.sh, the gate's own, for the scripted traces, when the change touches a path in
#            scripts/conform-paths
#          + for seeds 0 to 39, and its four parts of the plants
#   models   scripts/models.sh ci, even boxruns of about 600 s of scripts/model-times.tsv, the Mac's seconds, as a hosted runner takes
#            twice that (gate-plan.sh's speed), at most 4 of them until they pass 900 s each (its job ends at 60 minutes), for uncached configurations: those
#            the change adds or edits; for a model whose .tla it changes also the two quickest ci ones, and the negative ones of
#            the rules it touches (touched()), quickest first up to TOUCHED_CAP (60) cpu-minutes
#          + every other one of a model the change touches, unless they come to more than MODELS_CAP (240) cpu-minutes
#   kernel + scripts/fuse-review.sh kernel, the first step of the posix workflow, when the change triggers that: in the VM rs-test, 4 cpu and 8 GB and nothing
#            else started there meanwhile (on a cloud machine there), about 10 minutes; with the VM stopped, or no room there for KERNEL_WAIT (600) seconds, on a
#            hosted runner, where that workflow runs it. It passes only by its log, once each test program in it ended with PASS; one that did not end is
#            "not run", also in the ledger (kernel-not-run, commit, time, why), and the run no full pass
# and names what only the gate runs: the posix, maelstrom and getting-started workflows the change triggers, a workflow
# change. Everything starts at once; one table follows (pregate-run.sh): check, where it ran, seconds, and ok, FAIL with
# a replay line, or "lost, not run" with its command when its runner was lost.
# Each pass (per package, seeded test and range, configuration) goes to runs/pregate/<branch>.tsv with its commit, and "full" once a --full
# run ends with all of it passed, which lane.py ready and ship ask for: not with a PREGATE_BASE that main lacks, or without the ledger. A rerun skips
# a check whose inputs are the same as at its pass: a package or seeded test that what changed since doesn't reach (reached()), no
# conform path, no path of posix, no file of the configuration's key; lint reruns on any change, but on the Mac without dev/selftest.sh
# while no file that reads changed since its pass there (lint.sh's pass_key). After a rebase, what main brought does not count, as round.sh's passes have it,
# but for a configuration's key; with new Go code of main in a package the change touches, no pass holds. Logs: runs/pregate/<branch>-logs/<time>/.
# --left runs nothing and prints a line for each check but lint that a run would not skip: none means that the passes so far are a full pass of HEAD, which
# lane.py takes for one, as ship runs lint. --passes prints the passes of this branch, round.sh's too, as the lines "PASS check commit [range scale]" that a cloud
# session ends its report with: lane.py reports and fetch write them in the ledger of its lane.
# --dry prints the plan, each check's estimated cpu-minutes, the size with and without --full, how many configurations have no
# recorded time (they count as 600 s), and what a rerun skips, and runs nothing. Each run adds its minutes on the clock, its waits
# for a machine included, to runs/pregate/wall.tsv.
# BOXRUN_RUNNER, as boxrun.sh reads it, names the machines for the package tests and seeds: hosted keeps a long package off a slow one.
# On a cloud machine every other check runs on that machine or, while it is full, on the 3 hosted jobs it may have.
# --models runs the ci and negative configurations named, and nothing else, on GitHub's hosted runners alone: only a pass from there is
# cached under the key the gate's plan skips on, which lane.py ready and ship ask for. They run again though another machine passed them.
set -euo pipefail
H=$(cd "$(dirname "$0")" && pwd)
. "$H/env.sh"
dry='' left='' full='' only='' configs=()
for a; do case $only$a in *--dry) dry=1 ;; --left) left=1 dry=1 full=1 ;; --passes) only=passes ;; --full) full=1 ;; --models) only=1 ;; 1*/*.cfg) configs+=("${a#models/}") ;; *) only=x; break ;; esac; done
[ "$only" != x ] && [ "${only:-0}${full:-0}" != 11 ] && { [ -z "$only" ] || [ "$only$dry$full$#" = passes1 ] || [ ${#configs[@]} -gt 0 ]; } ||
	{ echo "usage: $0 [--full] [--dry | --left] | --models MODEL/CONFIG... [--dry] | --passes" >&2; exit 2; }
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
if [ "$only" = passes ]; then
	awk -F'\t' '$1 == "round-owes" { for (l in r) delete out[l]; split("", r); next } $1 ~ /-not-run$|^round-/ { next }
		{ l = "PASS " $1 " " $2 ($1 == "round" ? " " $4 " " $5 : ""); out[l]; if ($1 == "round") r[l] } END { for (l in out) print l }' "$ledger" | sort
	exit 0
fi
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT

off_mac="${BOXRUN_RUNNER:-$(dev_machines vm lent server | paste -s -d' ' -) hosted}"
boxrun=$dev_main/scripts/dev/boxrun.sh
# The main checkout of a cloud machine may be older than what it has to run there.
[ -z "$dev_cloud" ] || off_mac="local hosted" boxrun=$H/boxrun.sh
# Runs: one per group; seeds packed, longest first, into boxruns of at most 2,400 s of their table, models dealt to even ones.
: >"$t/runs"
add() { printf '%s\t%s\t%s\t%s\n' "$@" >>"$t/runs"; } # add NAME EST-CPU-SECONDS COMMAND IDS(|-separated)
pack() { # pack CAP: "seconds<TAB>id" lines into bins of at most CAP seconds, "seconds<TAB>id|id..." a bin
	sort -t$'\t' -k1,1rn | awk -F'\t' -v cap="$1" '{ for (i = 1; i <= n && s[i] + $1 > cap; i++); if (i > n) n = i; s[i] += $1; c[i] = c[i] (c[i] == "" ? "" : "|") $2 }
		END { for (i = 1; i <= n; i++) print s[i] "\t" c[i] }'
}
deal() { # deal: "seconds<TAB>id" lines, longest first, each to the least of as many bins as the header says; pack's output
	sort -t$'\t' -k1,1rn | awk -F'\t' '{ s[NR] = $1; id[NR] = $2; sum += $1 }
		function up(x) { return int(x) + (x > int(x)) }
		END { n = up(sum / 600); if (n > 4) n = 4; if (n < up(sum / 900)) n = up(sum / 900); if (n < 1) n = 1; if (n > NR) n = NR
			for (j = 1; j <= NR; j++) { m = 1; for (i = 2; i <= n; i++) if (t[i] < t[m]) m = i; t[m] += s[j]; c[m] = c[m] (c[m] == "" ? "" : "|") id[j] }
			for (i = 1; i <= n; i++) print t[i] "\t" c[i] }'
}
# model_runs [VAR=VALUE]: "seconds<TAB>model CONFIG" lines dealt to boxruns, each under the variable.
model_runs() {
	local i=0 s b
	deal | while IFS=$'\t' read -r s b; do
		i=$((i + 1))
		add "models-$i" "$((s * 4))" "${1:+$1 }$boxrun scripts/models.sh ci $(tr '|' '\n' <<<"$b" | cut -d' ' -f2 | paste -s -d' ' -)" "$b"
	done
}
walls=$dev_state/runs/pregate/wall.tsv
whole= # set when a run with no failure passes all that --full checks of the change since main
# go_on runs the checks in $t/runs and ends with their result.
go_on() {
	[ -s "$t/runs" ] || { [ -z "$whole" ] || printf 'full\t%s\t%s\n' "$head" "$(date +%s)" >>"$ledger"; echo "pregate: nothing to run"; exit 0; }
	dev_keep_log pregate
	[ -s "$walls" ] || printf 'ended\tbranch\tcommit\tmode\tminutes\testimated cpu-min\texit\n' >"$walls"
	est=$(awk -F'\t' '{ s += $2 } END { printf "%.0f", s / 60 }' "$t/runs")
	# shellcheck source=/dev/null
	. "$H/pregate-run.sh"
}
if [ -n "$only" ]; then
	for c in "${configs[@]}"; do
		case ${c#*/} in ci*.cfg | neg-*.cfg) ;; *) false ;; esac && [ -f "models/$c" ] || { echo "pregate: models/$c is no ci or negative configuration" >&2; exit 2; }
		s=$(awk -v c="$c" '$1 == c { print $2 }' scripts/model-times.tsv)
		printf '%s\tmodel %s\n' "${s:-600}" "$c"
	done >"$t/named"
	model_runs BOXRUN_RUNNER=hosted <"$t/named"
	echo "pregate: $branch at ${head:0:9}, ${#configs[@]} model configurations on hosted runners"
	[ -z "$dry" ] || { awk -F'\t' '{ printf "  %-18s %5.0f cpu-min  %s\n", $1, $2 / 60, $3 }' "$t/runs"; exit 0; }
	go_on
fi

diffs() { # diffs REV NAME: NAME.changed, NAME.seeds and NAME.kind, what scripts/gate-changes.sh says changed from REV to HEAD
	mkdir "$t/$2" && scripts/gate-changes.sh "$t/$2" "$1" >"$t/$2.kind" && mv "$t/$2/changed" "$t/$2.changed" && mv "$t/$2/seeds.diff" "$t/$2.seeds"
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
# since COMMIT NAME: NAME's files, what differs between a pass at COMMIT and HEAD; 1 when that pass says nothing of HEAD. For a commit that HEAD does not hold, as
# after a rebase, NAME.changed is without what main brought, and NAME.whole has it all.
since() {
	local from onto
	[ -e "$t/$2.whole" ] || {
		: >"$t/$2.whole"
		git cat-file -e "$1^{commit}" 2>/dev/null || { touch "$t/$2.void"; return 1; }
		# Called in a condition, where a failed command ends nothing.
		diffs "$1" "$2" && cp "$t/$2.changed" "$t/$2.whole" || { touch "$t/$2.void"; return 1; }
		if ! git merge-base --is-ancestor "$1" HEAD; then
			from=$(git merge-base origin/main "$1") onto=$(git merge-base origin/main HEAD)
			git diff --no-renames --name-only "$from" "$onto" >"$t/brought"
			git diff --no-renames --name-only "$onto" HEAD >"$t/own" || touch "$t/$2.void"
			! git merge-base --is-ancestor "$from" "$onto" || ! awk '{ d = $0; if (!sub(/\/[^\/]*$/, "", d)) d = $0 } NR == FNR { own[d]; next }
				/[.]go$|(^|\/)go[.](mod|sum)$/ && d in own { f = 1 } END { exit !f }' "$t/own" "$t/brought" || touch "$t/$2.void"
			git merge-base --is-ancestor "$from" "$onto" || touch "$t/$2.void"
			grep -vxFf "$t/own" "$t/brought" >"$t/main" || true
			grep -vxFf "$t/main" "$t/$2.whole" >"$t/$2.changed" || true
			grep -qx scripts/seeds.sh "$t/$2.changed" || : >"$t/$2.seeds"
		fi
	}
	[ ! -e "$t/$2.void" ]
}
matches() { # matches NAME GLOB...: whether a file NAME's change holds matches a GLOB
	local g f
	for g in "${@:2}"; do
		# shellcheck disable=SC2053 # $g is a glob
		while IFS= read -r f; do [[ -n $f && $f == $g ]] && return 0; done <"$t/$1.changed"
	done
	return 1
}

# touched MODEL: the negative configurations of MODEL whose rule the change touches: a function or definition it edits holds the plant
# that removes the rule, in the code (scripts/model-rules.tsv) or in the spec, where it is a name in Bugs or a switch no ci configuration has so.
touched() {
	local go tla
	go=$(git diff -U0 -W "$base" HEAD -- '*.go' ':!*_test.go' | { grep -oE '\.[A-Za-z0-9]+' || true; } | tr -d . | sort -u)
	# The list of constants names every rule's switch, and comments name some.
	tla=$(git diff -U0 -W "$base" HEAD -- "models/$1/*.tla" | sed 's/\\\*.*//' |
		awk '/^[ +-](CONSTANT|VARIABLE|ASSUME)/ { d = 1 } /^[ +-][A-Za-z][^=]*==/ { d = 0 } !d' | { grep -oE '[A-Za-z0-9]+' || true; } | sort -u)
	{
		awk -F'\t' -v m="$1/" 'index($1, m) == 1 { for (i = 2; i < NF; i += 2) if ($i ~ /[.]/) {
			sub(/^[^.]*[.]/, "", $i); n = split($i, p, ","); for (j = 1; j <= n; j++) print "go", $1, p[j] } }' scripts/model-rules.tsv
		find "models/$1" -name 'ci*.cfg' -o -name 'neg-*.cfg' | sort | xargs awk 'FILENAME ~ /\/ci[^\/]*$/ { if (/= (TRUE|FALSE)/) ci[$1 $3]; next }
			/= (TRUE|FALSE)/ && !(($1 $3) in ci) { w[$1] } /Bugs *=/ { k = split($0, q, "\""); for (i = 2; i <= k; i += 2) w[q[i]] }
			{ f = FILENAME; gsub(/^models\/|[.]cfg$/, "", f); for (x in w) print "tla", f, x; split("", w) }'
	} | awk 'FILENAME != "-" { in_[(FILENAME == ARGV[1] ? "go" : "tla") $1]; next } ($1 $3) in in_ { print $2 ".cfg" }' <(echo "$go") <(echo "$tla") - | sort -u
}
[ "$base" != "$head" ] || { echo "pregate: no change from ${base:0:12}"; exit 0; }
diffs "$base" all
code=$(sed -n 's/^code=//p' "$t/all.kind")
[ -z "$full" ] || ! git merge-base --is-ancestor "$base" origin/main || whole=1
seeds_note=

# checks: "id<TAB>group<TAB>est cpu-seconds<TAB>mode", the id what the ledger records a pass of; mode full: with --full alone, gate:
# in neither.
: >"$t/checks"
printf 'lint\tlint\t120\n' >>"$t/checks"
if [ $code = true ]; then
	mod=$(go list -m)
	GOOS=linux go list -f '{{.ImportPath}}{{range .Imports}} {{.}}{{end}}{{range .TestImports}} {{.}}{{end}}{{range .XTestImports}} {{.}}{{end}}' ./... |
		sed -E "s|$mod/|./|g; s|^$mod |. |; s|go\.etcd\.io/raft/v3[^ ]*|./third_party/raft|g" >"$t/imports"
	# The raft fork is a module of its own, one name to gate-test.sh.
	echo ./third_party/raft >>"$t/imports"
	own=$({ grep -E '^(internal|cmd|tools|third_party)/' "$t/all.changed"; ! grep -qx scripts/raft-tests.sh "$t/all.changed" || echo third_party/raft/x; } |
		awk 'NR == FNR { p[$1]; next } { f = "./" $0; while (sub(/\/[^\/]*$/, "", f)) if (f in p && f != ".") { print f; break } }' "$t/imports" - | sort -u || true)
	r=$(reached all)
	if [ "$r" = all ]; then
		cut -d' ' -f1 "$t/imports" | while read -r p; do ! compgen -G "$p/*_test.go" >/dev/null || echo "$p"; done >"$t/reach"
	else
		{ grep -v '^none' <<<"$r" | grep . || true; } | sed 's|^|./|' >"$t/reach"
	fi
	if [ -n "$own" ] && ! grep -qxE 'go\.(mod|sum)|scripts/gate-test\.sh' "$t/all.changed"; then
		{ echo "$own"; own=$own awk 'BEGIN { n = split(ENVIRON["own"], o, "\n"); for (i = 1; i <= n; i++) p[o[i]] = 1 }
			{ for (i = 2; i <= NF; i++) if ($i in p) { print $1; next } }' "$t/imports"; } | sort -u >"$t/pkgs"
	else
		cp "$t/reach" "$t/pkgs"
	fi
	[ -s "$t/pkgs" ] || no_tests=" no go test: the change reaches no package with tests;"
	# A package's seconds: its share of the newest boxrun pass of a go test naming it with no -run, at the 3 cpu go test books.
	awk -F'\t' '$6 == "pass" && $5 ~ /^go test |gate-test[.]sh / && $5 !~ / -(run|skip)/ { n = split($5, w, " "); k = 0
			for (i = 1; i <= n; i++) if (w[i] ~ /^\.\//) p[++k] = w[i]
			for (i = 1; i <= k; i++) s[p[i]] = int($7 / k) }
		END { for (q in s) print q "\t" s[q] }' "$dev_state/runs/boxrun-results.tsv" >"$t/pkg-secs"
	{ sed 's/$/ -/' "$t/pkgs"; { grep -vxFf "$t/pkgs" "$t/reach" || true; } | sed 's/$/ full/'; } | while read -r p mode; do
		case $p in ./internal/chunkstore) g=chunkstore ;; ./cmd/rock-solid) g=rock-solid ;; ./internal/lsm | ./internal/fsclient) g=lsm-fsclient ;; *) g=rest ;; esac
		s=$(awk -F'\t' -v p="$p" '$1 == p { print $2 * 3 }' "$t/pkg-secs")
		printf 'test %s\ttest %s\t%s\t%s\n' "$p" "$g" "${s:-?}" "${mode#-}"
	done >>"$t/checks"
	# Those in a file that go list says Linux builds: another system's test runs nowhere there.
	GOOS=linux GOARCH=amd64 go list -e -f '{{$d := .Dir}}{{range .TestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}' ./... | sed "s|^$PWD/||" >"$t/linux"
	"$H/../gate-keep.sh" --gone HEAD "$base" >"$t/new"
	{ grep -E $'^(internal|cmd|tools)/[^\t]*\tTest' "$t/new" || true; } | while IFS=$'\t' read -r p n; do
		! { grep "^$p/[^/]*$" "$t/linux" || true; } | tr '\n' '\0' | xargs -0 grep -qE "^func $n\\(" /dev/null || printf 'new ./%s %s\tnew\t?\n' "$p" "$n"
	done >>"$t/checks"
	# The tests of the change's own hunks: a line of one it adds, or git's note of the function a hunk stands in; and the lines of seeds.sh's list.
	{ git diff -U0 "$base" HEAD -- '*_test.go' | sed -nE 's/^(@@ .* @@ |\+)func (Test[A-Za-z0-9_]+)\(.*/\2/p'
		sed -n '/^+/s/[^A-Za-z0-9_]/\n/gp' "$t/all.seeds" | sed -n '/^Test/p'; } | sort -u >"$t/mine"
	# The tools' own, as an older branch's has no --ledger.
	GIT_SSH_COMMAND=$(dev_ssh) "$H/../gate-changes.sh" --ledger "$t" ||
		{ : >"$t/ledger.tsv"; whole=; seeds_note="NO SWEEP LEDGER: the seeds run at range 0, not at the gate's, which is no --full pass"; }
	EVENT=pull_request CHANGED_FILE=$t/all.changed SEEDS_DIFF=$t/all.seeds LEDGER=$t/ledger.tsv GITHUB_STEP_SUMMARY=$t/seedsum scripts/gate-plan.sh --seeds |
		jq -r '.[].units' | awk 'NF <= 4 { print $1, $2, (NF == 4 ? $4 : 0) }' | sort -u | while read -r p n r; do
		s=$(awk -F'\t' -v p="$p" -v n="$n" '$1 == p && $2 == n { print $3 }' scripts/seed-times.tsv)
		printf 'seed %s %s %s\tseeds\t%s\t%s\n' "$p" "$n" "$r" "${s:-600}" "$(grep -qxF "$n" "$t/mine" || echo full)"
	done >>"$t/checks"
	[ -n "$seeds_note" ] || seeds_note=$(sed -n 's/^regression range /the seeds are the gate'"'"'s, of range /p' "$t/seedsum" 2>/dev/null || true)
fi
gate_only=
if grep -qx conform=true "$t/all.kind"; then
	for g in scripted 0-39 slow rest1 rest2 resend; do # its newest pass, at the 3 cpu a conform run books
		s=$(awk -F'\t' -v g="$g" '$6 == "pass" && $5 ~ ("conform-part[.]sh gate (sweep|plants) " g "$") { s = $7 * 3 } END { print s }' "$dev_state/runs/boxrun-results.tsv")
		printf 'conform %s\tconform %s\t%s\t%s\n' "$g" "$g" "${s:-?}" "$([ $g = scripted ] || echo full)"
	done >>"$t/checks"
fi
modelglobs() { # modelglobs CFG: the files of CFG's key in gate-plan.sh's keys()
	echo "models/${1%%/*}/*.tla" "models/$1" scripts/models.sh
}
if matches all 'models/*' scripts/models.sh; then
	EVENT=pull_request GITHUB_STEP_SUMMARY=/dev/null scripts/gate-plan.sh | jq -r '.[].configs' | tr ' ' '\n' | { grep . || true; } | while read -r c; do
		# shellcheck disable=SC2046
		(set -f; matches all $(modelglobs "$c")) || continue
		s=$(awk -v c="$c" '$1 == c { print $2 }' scripts/model-times.tsv)
		[ -n "$s" ] || echo "model $c" >>"$t/guessed"
		printf 'model %s\tmodels\t%s\n' "$c" "$((${s:-600} * 4))"
	done >"$t/models"
	sed -n 's|^models/|model |p' "$t/all.changed" >"$t/edited"
	{ cat "$t/edited"
		sed -nE 's|^model ([^/]*)/.*[.]tla$|\1|p' "$t/edited" | sort -u | while read -r m; do
			sed -n "\\|^model $m/ci|p" "$t/models" | sort -t$'\t' -k3,3n | awk -F'\t' 'NR <= 2 { print $1 }'
			touched "$m" | sed 's/^/model /' | awk -F'\t' 'NR == FNR { n[$1]; next } $1 in n' - "$t/models" | sort -t$'\t' -k3,3n |
				awk -F'\t' -v cap="${TOUCHED_CAP:-60}" -v past="$t/past" '(s += $3) <= cap * 60 { print $1; next } { print $1 >>past }'
		done; } >"$t/short"
	awk -F'\t' -v OFS='\t' -v cap="${MODELS_CAP:-240}" 'FILENAME == ARGV[1] { q[$1]; next } { row[++n] = $0; id[n] = $1; if (!($1 in q)) rest += $3 }
		END { for (i = 1; i <= n; i++) print row[i], ((id[i] in q) ? "" : (rest > cap * 60) ? "gate" : "full") }' "$t/short" "$t/models" >>"$t/checks"
fi

triggers() { # triggers WORKFLOW: the paths whose push starts it
	awk '/^  push:/ { p = 1 } p && /^    paths:/ { q = 1; next } q && /^      - / { print $2; next } q { exit }' ".github/workflows/$1.yml"
}
# shellcheck disable=SC2046
if (set -f; matches all $(triggers posix)); then
	s=$(awk -F'\t' '$6 == "pass" && $5 ~ /fuse-review[.]sh kernel$/ { s = $7 * 4 } END { print s }' "$dev_state/runs/boxrun-results.tsv")
	printf 'kernel\tkernel\t%s\tfull\n' "${s:-2400}" >>"$t/checks"
fi

touch "$t/guessed" "$t/past"

# Skip a check whose last pass is at an ancestor of HEAD whose diff to HEAD leaves its inputs alone.
: >"$t/run"
: >"$t/left"
: >"$t/sizes"
: >"$t/skip"
while IFS=$'\t' read -r id group est mode; do
	c=$(awk -F'\t' -v id="$id" '$1 == id { c = $2 } END { print c }' "$ledger")
	need=1
	k=d${c:0:12}
	if [ "$c" = "$head" ]; then
		need=
	elif [ -n "$c" ] && since "$c" "$k"; then
		if [ ! -s "$t/$k.whole" ]; then
			need=
		else
			case $id in
			lint) ;;
			"test ./third_party/raft") grep -qE '^(third_party/raft/|scripts/(raft|gate)-tests?\.sh$)' "$t/$k.changed" || need= ;;
			test\ * | seed\ * | new\ *)
				p=$(cut -d' ' -f2 <<<"$id")
				r=$([ ! -s "$t/$k.changed" ] || reached "$k")
				[ "$r" = all ] || grep -qxF "${p#./}" <<<"$r" || need= ;;
			conform\ *) # shellcheck disable=SC2046
				(set -f; matches "$k" $(cat scripts/conform-paths)) || need= ;;
			kernel) # shellcheck disable=SC2046
				(set -f; matches "$k" $(triggers posix)) || need=
				# Of test files alone, those of the packages whose tests it builds.
				[ -z "$need" ] || r=$("$H/../gate-keep.sh" --reached "$t/$k.changed") && ! grep -qxF -e all -e "$(sed -n 's|^go test -c .* \./||p' scripts/fuse-review.sh)" <<<"${r:-all}" && need= ;;
			model\ *)
				cp "$t/$k.whole" "$t/whole.changed"
				# shellcheck disable=SC2046
				(set -f; matches whole $(modelglobs "${id#model }")) || need= ;;
			esac
		fi
	fi
	if [ -n "$need" ]; then
		printf '%s\t%s\t%s\n' "$id" "$mode" "$est" >>"$t/sizes"
		case $full:$mode in *:gate | :full) printf '%s\t%s\t%s\n' "$group" "$est" "$id" >>"$t/left" ;; *) printf '%s\t%s\t%s\n' "$id" "$group" "$est" >>"$t/run" ;; esac
	else printf '%s\t%s\n' "$id" "${c:0:9}" >>"$t/skip"; fi
done <"$t/checks"

if [ -n "$left" ]; then
	cut -f1 "$t/run" | grep -vx lint || true
	[ -n "$whole" ] || echo "the seeds at the gate's range: ${seeds_note:-the change was not taken from main}"
	exit 0
fi

while read -r g; do
	ids=$(awk -F'\t' -v g="$g" '$2 == g { print $1 }' "$t/run" | paste -s -d'|' -)
	est=$(awk -F'\t' -v g="$g" '$2 == g { if ($3 == "?") u = 1; else s += $3 } END { print s (u ? "+" : "") }' "$t/run")
	case $g in
	lint) add lint "$est" "$HOME/.claude/bin/res run --cpu 4 --mem 4 --minutes 5 --name 'rock-solid pregate $branch: lint' -- env LINT_PASSES='$([ -n "$dev_cloud" ] || echo "$dev_state/runs/pregate/lint-passes")' scripts/lint.sh" "$ids" ;;
	test\ *) add "${g/ /-}" "$est" "BOXRUN_RUNNER='$off_mac' $boxrun KEEP_GOING=1 scripts/gate-test.sh $(tr '|' '\n' <<<"$ids" | cut -d' ' -f2 | paste -s -d' ' -)" "$ids" ;;
	new) add new-tests "$est" "BOXRUN_RUNNER=hosted $boxrun go test -count=1 -timeout 50m -run '^($(tr '|' '\n' <<<"$ids" | cut -d' ' -f3 | sort -u | paste -s -d'|' -))\$' $(tr '|' '\n' <<<"$ids" | cut -d' ' -f2 | sort -u | paste -s -d' ' -)" "$ids" ;;
	seeds)
		i=0
		for r in $(awk -F'\t' '$2 == "seeds" { sub(/.* /, "", $1); print $1 }' "$t/run" | sort -u); do
			awk -F'\t' -v r=" $r" '$2 == "seeds" && substr($1, length($1) - length(r) + 1) == r { print $3 "\t" $1 }' "$t/run" | pack 2400 | sed "s/^/$r"$'\t'"/"
		done | while IFS=$'\t' read -r r s b; do
			i=$((i + 1))
			add "seeds-$i" "$s" "BOXRUN_RUNNER='$off_mac' $boxrun KEEP_GOING=1 SEEDS_RANGE=$r scripts/seeds.sh $(tr '|' '\n' <<<"$b" | cut -d' ' -f3 | sort -u | paste -s -d' ' -)" "$b"
		done ;;
	conform\ *) add "${g/ /-}" "$est" "$boxrun TLC_SECONDS=1200 scripts/conform-part.sh gate $(case $g in (*[0-9]-* | *scripted) echo sweep ;; (*) echo plants ;; esac) ${g#* }" "$ids" ;;
	kernel)
		add kernel "$est" "BOXRUN_RUNNER='$([ -n "$dev_cloud" ] && echo local || echo rs-test) hosted' BOXRUN_SPILL=${KERNEL_WAIT:-600} BOXRUN_CPU=4 BOXRUN_MEM=8 $boxrun CI=true scripts/fuse-review.sh kernel" "$ids" ;;
	models) awk -F'\t' '$2 == "models" { print $3 / 4 "\t" $1 }' "$t/run" | model_runs ;;
	esac
done < <(cut -f2 "$t/run" | awk '!seen[$0]++')

gate_only+=$(awk -F'\t' '{ n[$1]++; s[$1] += $2 } sub(/^test /, "", $3) { p = p " " $3; k++ } END {
	if (k) printf " the go tests of %d packages it reaches through others:%s;", k, p
	if ("seeds" in n) printf " %d seeded tests it neither adds nor edits (%d cpu-min);", n["seeds"], s["seeds"] / 60
	if ("conform 0-39" in n) printf " conform seeds 0 to 39%s;", (s["conform 0-39"] ? sprintf(" (%d cpu-min)", s["conform 0-39"] / 60) : "")
	if (n["conform slow"] + n["conform rest1"] + n["conform rest2"] + n["conform resend"]) printf " the conformance plants;"
	if ("models" in n) printf " %d model configurations (%d cpu-min);", n["models"], s["models"] / 60 }' "$t/left")
past=$(awk -F'\t' 'NR == FNR { p[$1]; next } $3 in p { sub(/^model /, "", $3); print $3 }' "$t/past" "$t/left" | paste -s -d' ' -)
[ -z "$past" ] || gate_only+=" among them rules the change touches, past TOUCHED_CAP ${TOUCHED_CAP:-60}: $past;"
for w in posix maelstrom getting-started; do
	# shellcheck disable=SC2046
	if (set -f; matches all $(triggers $w)); then gate_only+=" $w workflow$([ "$full:$w" != 1:posix ] || echo ' but for its kernel tests');"; fi
done
matches all '.github/workflows/*' && gate_only+=" a workflow change (the gate runs the branch's workflows);"

echo "pregate: $branch at ${head:0:9}, change from ${base:0:9}: $(grep -c . "$t/all.changed") files, code=$code"
[ -z "$seeds_note" ] || echo "  $seeds_note"
[ ! -s "$t/skip" ] || awk -F'\t' '{ n[$2]++; k = $1; sub(/ .*/, "", k); kinds[$2] = kinds[$2] (index(kinds[$2], k) ? "" : " " k) }
	END { for (c in n) print "  skip " n[c] " checks (" substr(kinds[c], 2) ") that passed at " c ", untouched since" }' "$t/skip"
gate_only=${gate_only:+NOT checked here, left to the gate:${gate_only%;}}
[ -z "$gate_only" ] || echo "  $gate_only"
[ -z "${no_tests:-}" ] || echo " ${no_tests%;}"
if [ -n "$dry" ]; then
	awk -F'\t' '{ u = sub(/\+$/, "", $2); printf "  %-18s %5.0f%s cpu-min  %s\n", $1, $2 / 60, u ? "+" : " ", $3; s += $2; uu += u }
		END { printf "  total %.0f cpu-min%s\n", s / 60, uu ? ", more for the + ones (no past run to go by)" : "" }' "$t/runs"
	awk -F'\t' 'FILENAME == ARGV[1] { g[$1]; next } $2 != "gate" { k = $1 ~ /^model /; f += $3; m[1] += k; o[1] += $1 in g; if ($2 == "") { s += $3; m[0] += k; o[0] += $1 in g } }
		function guess(i) { return o[i] ? sprintf(" (%d of %d model configurations guessed at 600 s)", o[i], m[i]) : "" }
		END { printf "  by default %.0f cpu-min%s, with --full %.0f%s\n", s / 60, guess(0), f / 60, guess(1) }' "$t/guessed" "$t/sizes"
	exit 0
fi
go_on
