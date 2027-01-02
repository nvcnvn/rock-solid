#!/bin/bash
# Runs the model gate, the check that a commit making a fault or a path cost more states its trade-off (fault-cost.sh), the file size limits, a check that every seeded test has a seed-times.tsv row, the path-triggered checks' paths, a check that each workflow step calls a script (workflow-steps.sh), one that the tests that read the docs are known to what lands without a gate (tidy.sh), one that the gate's plan can follow what each package reads outside itself (gate-plan.sh --unseen), a refusal of private values in what the branch adds (private-check.sh), a refusal of TLA+ lists out of line (tla-lists.py) and of a TLC configuration that leaves a constant unset (cfg-constants.sh), a refusal of committed binaries, a parse of every script, a refusal of jq's internal builtins and every Go check: formatting, vet, the sans-IO
# analyzer (which also refuses a plant set outside a test), staticcheck, actionlint, known vulnerabilities and dependency licenses,
# the check that every action of a traced model's Next is one a trace line names or has a reason (conform.sh actions), with the pinned tools built once per version and Go installation under the user's cache. The tests of model-gate, sizes, dep-paths, land, the workflows' scripts, the
# plants analyzer, gate-branch's plan, what a gate leaves out after a fix of test files alone, conform.sh's lease plant verdicts, the sweep's scripts, the daily tools (scripts/dev) and the SQLite helper, the ops test that reads the design, the operator pages' tests,
# internal/ops's golden tests, the path costs of the models it touches (pathcost.sh), the schedules' floors (scripts/test-health.tsv) and the fixture the pages read (internal/node's TestOperatorFixture) run when the change
# since MODEL_GATE_BASE (the merge base with origin/main by default) touches what they read, the script tests three at a time
# (LINT_JOBS); --full, which lint-full.yml runs on main nightly, runs them all. With LINT_PASSES, a file that pregate.sh alone names, and only on the Mac, a
# script test whose reads pass_key can tell is skipped while they are as at a pass noted there. --tools only builds the pinned tools, for a new machine.
#   scripts/lint.sh [--full | --tools]
set -euo pipefail
cd "$(dirname "$0")/.."
full=''
only_tools=''
case "${1:-}" in
"") ;;
--full) full=1 ;;
--tools) only_tools=1 ;;
*) echo "usage: scripts/lint.sh [--full | --tools]" >&2; exit 2 ;;
esac

# pinned_tools sets staticcheck, govulncheck, go_licenses and actionlint to their binaries, built once, and the Go every check from there on runs with.
pinned_tools() {
	GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod)
	export GOTOOLCHAIN

	STATICCHECK=honnef.co/go/tools/cmd/staticcheck@v0.8.2
	GOVULNCHECK=golang.org/x/vuln/cmd/govulncheck@v1.9.0
	ACTIONLINT=github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
	GO_LICENSES=github.com/google/go-licenses/v2@v2.0.1
	ALLOWED_LICENSES=Apache-2.0,MIT,BSD-2-Clause,BSD-3-Clause,ISC,Zlib,CC0-1.0,Unicode-3.0

	# Keyed by the Go in use, not only its version: go-licenses built under one GOROOT reports every standard package of
	# another as having no module info, and two runners of one user each have their own.
	tools=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tools/$(go env GOVERSION)-$(go env GOROOT | cksum | cut -d' ' -f1)
	mkdir -p "$tools"
	# tool PKG@VERSION: prints its binary's path, installing it on first use; the rename keeps a concurrent lint from
	# running a half-written binary.
	tool() {
		local bin=$tools/${1//\//_} dir
		if [ ! -x "$bin" ]; then
			dir=$(mktemp -d "$tools/.install.XXXXXX")
			GOBIN=$dir go install "$1" || { rm -rf "$dir"; return 1; }
			mv "$dir"/* "$bin"
			rmdir "$dir"
		fi
		echo "$bin"
	}
	staticcheck=$(tool "$STATICCHECK")
	govulncheck=$(tool "$GOVULNCHECK")
	go_licenses=$(tool "$GO_LICENSES")
	actionlint=$(tool "$ACTIONLINT")
}
if [ -n "$only_tools" ]; then pinned_tools; exit 0; fi

scripts/model-gate.sh
scripts/fault-cost.sh --commits
scripts/sizes.sh
scripts/dep-paths.sh --check
scripts/workflow-steps.sh
scripts/tidy.sh --check
scripts/gate-plan.sh --unseen
scripts/conform.sh actions
scripts/cfg-constants.sh
scripts/private-check.sh
scripts/doc-checks.py
scripts/commit-lines.sh
binaries=$(git diff --cached --numstat "$(git hash-object -t tree /dev/null)" -- ':!:third_party/**' ':!:spikes/**' ':!:studies/**' ':!:docs/operator/images/*.png' | awk -F'\t' '$1 == "-" {print $3}')
[ -z "$binaries" ] || { printf 'binary files in the index; build with scripts/build.sh, which writes to bin/:\n%s\n' "$binaries" >&2; exit 1; }
for f in scripts/*.sh scripts/dev/*.sh; do bash -n "$f"; done
markers=$(git grep -nE '^(<{7}|>{7}) ' || true)
[ -z "$markers" ] || { printf 'a merge conflict left its markers:\n%s\n' "$markers" >&2; exit 1; }
# jq's _-prefixed builtins are internals that change between versions (1.8 dropped _nwise/1), and the runners
# carry jq 1.7 to 1.8.1 while lint runs one of them, so a file that runs jq calls none.
jqfiles=$(git grep -lw jq -- ':!:*.md' ':!:*.go' ':!:third_party/**' ':!:spikes/**' ':!:studies/**' || true)
internals=$([ -z "$jqfiles" ] || git grep -nE '(^|[^A-Za-z0-9_$.])_[a-z][a-z0-9_]*[(]' -- $jqfiles || true)
[ -z "$internals" ] || { printf "jq internals (a _-prefixed builtin) in a file that runs jq; use jq's documented builtins:\n%s\n" "$internals" >&2; exit 1; }
# A seeded test's first gate plans it by its row in scripts/seed-times.tsv, as no gate has measured it yet.
norow=$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NR == FNR { r[$1 " " $2]; next } NF == 3 && !(($1 " " $2) in r) { print "  " $1, $2 }' scripts/seed-times.tsv -)
[ -z "$norow" ] || { printf 'seeded tests with no row in scripts/seed-times.tsv: add the seconds one process takes over its seeds on a hosted runner, about 4 times what scripts/seeds.sh <test> prints on a 4-cpu Linux box, 8 times on the Mac:\n%s\n' "$norow" >&2; exit 1; }

base=${MODEL_GATE_BASE:-}
if [ -z "$base" ] || ! git cat-file -e "$base^{commit}" 2>/dev/null; then
	base=$(git merge-base origin/main HEAD 2>/dev/null || true)
fi
changed=
[ -z "$base" ] || changed=$(git diff --name-only --no-renames "$base"; git ls-files --others --exclude-standard)
touches() {
	local p f
	for p; do
		while IFS= read -r f; do
			# $p unquoted, as a glob.
			[[ -n $f && $f == $p ]] && return 0
		done <<<"$changed"
	done
	return 1
}
# A TLA+ list out of line changes what its rule says: no .tla the change touches holds one, and under --full none does.
scripts/tla-lists.py --selftest
scripts/rwx-bench.py --selftest
scripts/posix-kills.py --selftest >/dev/null
scripts/posix-kills-trace.py --selftest
scripts/posix-kills-stale.py --selftest
scripts/k8s-upgrade.sh plants
if [ -n "$full" ] || [ -z "$base" ]; then
	scripts/tla-lists.py
else
	specs=$(while IFS= read -r f; do [[ $f != *.tla || $f == third_party/* || ! -f $f ]] || echo "$f"; done <<<"$changed")
	[ -z "$specs" ] || scripts/tla-lists.py $specs
fi
# script_test TEST GLOB...: queues scripts/TEST under --full, with no base, or when a changed path matches a GLOB.
script_tests=()
script_test() {
	local t=$1
	shift
	if [ -n "$full" ] || [ -z "$base" ] || touches "$@"; then script_tests+=("$t"); fi
}
script_test model-gate-test.sh 'scripts/model-gate*' scripts/model-rules.tsv
script_test cfg-constants-test.sh 'scripts/cfg-constants*'
script_test fault-cost-test.sh 'scripts/fault-cost*' docs/operator/reference/config.md
script_test sizes-test.sh 'scripts/sizes*'
script_test dep-paths-test.sh 'scripts/dep-paths*'
script_test chart-test.sh 'scripts/chart-test*' 'charts/*'
script_test private-check-test.sh 'scripts/private-check*' scripts/pre-push.sh
script_test dev/selftest.sh 'scripts/dev/*' scripts/lint.sh scripts/mac-runners.sh scripts/gate-keep.sh
script_test sqlite-test.sh 'scripts/sqlite*'
script_test home-cluster-test.sh 'scripts/home-cluster*'
script_test land-test.sh 'scripts/land*' scripts/tidy.sh scripts/rerun.sh '.github/workflows/*'
script_test plants-test.sh scripts/plants-test.sh 'tools/sansio/*' '*.go'
script_test gate-branch-test.sh scripts/dev/hosted-jobs 'scripts/gate-branch*' 'scripts/gate-plan*' scripts/seeds.sh scripts/seed-times.tsv scripts/test-times.tsv scripts/mac-runners.sh scripts/models.sh scripts/gate-changes.sh .github/workflows/gate.yml .github/workflows/try.yml '.github/workflows/conform*.yml'
script_test gate-stages-test.sh 'scripts/gate-stages*' 'scripts/gate-plan*' scripts/gate-changes.sh scripts/seeds.sh scripts/seed-times.tsv scripts/model-times.tsv scripts/models.sh .github/workflows/gate.yml
script_test gate-keep-test.sh 'scripts/gate-keep*' 'scripts/gate-plan*' scripts/gate-changes.sh scripts/tidy.sh .github/workflows/gate.yml
script_test workflow-scripts-test.sh 'scripts/workflow-s*' scripts/rerun.sh scripts/release.sh scripts/gate-changes.sh scripts/gate-verdict.sh scripts/model-passes.sh scripts/try-part.sh scripts/models-nightly.sh scripts/models-fetch.sh scripts/gate-test.sh scripts/raft-tests.sh scripts/conform-part.sh scripts/conform-paths
script_test conform-test.sh 'scripts/conform*' scripts/next-actions.py
script_test sweep-test.sh 'scripts/sweep-*' scripts/retriage.sh scripts/test-health.sh 'tools/sweep/*'
script_test seeds-full-due-test.sh 'scripts/seeds-full-due*' scripts/seeds.sh scripts/seeds-fresh.sh scripts/sweep-follow.sh scripts/sweep-part.sh .github/workflows/seeds-main.yml 'tools/sweep/*'
# pass_key TEST: one line for all that TEST reads at HEAD, or nothing when that can't be told. The tests of gate-plan.sh read what every
# source file names, so they have none.
pass_key() {
	local paths
	case $1 in
	dev/selftest.sh) paths='scripts .github tools/fleet go.mod go.sum' ;;
	*) return 1 ;;
	esac
	# shellcheck disable=SC2086 # Words of the list above.
	[ -z "$(git status --porcelain --untracked-files=all -- $paths)" ] || return 1
	# shellcheck disable=SC2086
	echo "$1 $({ git ls-tree HEAD $paths; bash --version; git --version; python3 --version; jq --version; go version; shellcheck --version; } 2>&1 | git hash-object --stdin)"
}
[ -z "$full${CI:-}" ] || LINT_PASSES=
keys=
if [ -n "${LINT_PASSES:-}" ] && [ ${#script_tests[@]} -gt 0 ]; then
	queued=("${script_tests[@]}") script_tests=()
	for t in "${queued[@]}"; do
		if key=$(pass_key "$t") && grep -qxF "$key" "$LINT_PASSES" 2>/dev/null; then
			echo "lint: scripts/$t passed before, and no file it reads changed since"
		else
			script_tests+=("$t")
			keys+=$key$'\n'
		fi
	done
fi
# The queued tests, LINT_JOBS (3) at a time, each one's output shown whole after the last ends.
if [ ${#script_tests[@]} -gt 0 ]; then
	logs=$(mktemp -d)
	# git's cleanup in the background packs a scratch repository's objects away beneath a clone of it, which then fails.
	export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_0=maintenance.auto GIT_CONFIG_VALUE_0=false GIT_CONFIG_KEY_1=gc.auto GIT_CONFIG_VALUE_1=0
	echo "lint: ${#script_tests[@]} script tests, ${LINT_JOBS:-3} at a time: ${script_tests[*]}"
	printf '%s\n' "${script_tests[@]}" | xargs -P "${LINT_JOBS:-3}" -I{} bash -c \
		'l=$2/${1//\//_}; s=$SECONDS; rc=0; "scripts/$1" </dev/null >"$l.log" 2>&1 || rc=$?; echo "$rc $((SECONDS - s))" >"$l.rc"' _ {} "$logs"
	failed=
	for t in "${script_tests[@]}"; do
		l=$logs/${t//\//_}
		{ read -r rc secs <"$l.rc"; } 2>/dev/null || { rc="no status"; secs=?; }
		if [ "$rc" = 0 ]; then
			cat "$l.log"
			echo "lint: ok scripts/$t, ${secs}s"
			# A file changed while the test ran leaves no pass.
			[ -z "$keys" ] || ! key=$(pass_key "$t") || ! grep -qxF "$key" <<<"$keys" || echo "$key" >>"$LINT_PASSES"
		else
			cat "$l.log" >&2
			echo "lint: FAIL scripts/$t, exit $rc, ${secs}s" >&2
			failed=1
		fi
	done
	rm -rf "$logs"
	[ -z "$failed" ] || exit 1
fi
# Each happy-path configuration has its row in scripts/path-cost.tsv, and a model the change touches costs what its rows say.
diff <(ls models/*/pathcost-*.cfg | sed 's|^models/||; s|\.cfg$||' | LC_ALL=C sort) <(grep -v -e '^#' -e '^path' scripts/path-cost.tsv | cut -f1 | LC_ALL=C sort) >&2 ||
	{ echo "scripts/path-cost.tsv's rows are not the models' pathcost-*.cfg: scripts/pathcost.sh --check --update <model>" >&2; exit 1; }
costed=()
for m in $(ls models/*/pathcost-*.cfg | cut -d/ -f2 | sort -u); do
	if [ -n "$base" ] && touches "models/$m/$m*.tla" "models/$m/pathcost-*" scripts/pathcost.sh; then costed+=("$m"); fi
done
if [ ${#costed[@]} -gt 0 ]; then
	if java -version >/dev/null 2>&1; then
		scripts/pathcost.sh --check "${costed[@]}"
	else
		[ -z "${CI:-}" ] || { echo "lint: no java to check the path costs of ${costed[*]}" >&2; exit 1; }
		echo "lint: no java here, so the path costs of ${costed[*]} were not checked" >&2
	fi
fi
# go_tests PKG TEST...: runs the named tests of PKG, failing unless each of them ran and passed.
go_tests() {
	local pkg=$1 out t
	shift
	[ $# -gt 0 ] || { echo "lint: no test of $pkg named" >&2; return 1; }
	out=$(go test -count=1 -v -run "^($(IFS='|'; echo "$*"))\$" "$pkg" 2>&1) || { echo "$out" >&2; return 1; }
	for t; do
		grep -q "^--- PASS: $t " <<<"$out" || { echo "lint: $pkg has no test $t, or it did not pass" >&2; return 1; }
	done
}
# The seeded runs' liveness registry reads scripts/seeds.sh and the tests' sources.
if [ -n "$full" ] || [ -z "$base" ] || touches scripts/seeds.sh '*_test.go'; then
	go_tests ./internal/sim/seeds TestEverySeededRunChecksLiveness
fi
# Every workflow with a schedule has a row in scripts/test-health.tsv, whose columns parse.
if [ -n "$full" ] || [ -z "$base" ] || touches '.github/workflows/*' scripts/test-health.tsv; then
	go_tests ./tools/sweep TestEveryScheduleHasAFloor
fi
# The one Go test that reads the design, which the gate's test jobs skip for a change of documents only.
if [ -n "$full" ] || [ -z "$base" ] || touches 'docs/design/*' docs/design.md; then
	go_tests ./internal/ops TestRuleReasonsResolve
fi
# The operator pages' tests, every test of cmd/rock-solid/docs_test.go: the generated CLI reference and every
# command the pages show, run against the fixture where marked. The gate's test jobs skip them for a change of
# documents only.
if [ -n "$full" ] || [ -z "$base" ] || touches 'docs/operator/*' 'cmd/*' 'internal/ops/*'; then
	go_tests ./cmd/rock-solid $(sed -n 's/^func \(Test[A-Za-z0-9_]*\)(t \*testing\.T) {$/\1/p' cmd/rock-solid/docs_test.go)
fi
# The posts' headings the web UI links to. A post lands without a gate (scripts/tidy.sh).
if [ -n "$full" ] || [ -z "$base" ] || touches 'blogs/*' 'cmd/rock-solid/ui*'; then
	go_tests ./cmd/rock-solid TestLearnAnchorsResolve
fi
# A new facts or status field (internal/ops) fails internal/ops's schema goldens and the fixture those pages read,
# the facts of a run of internal/node, which only a run of the whole package reached.
if [ -n "$full" ] || [ -z "$base" ] || touches 'internal/ops/*' 'internal/node/*' 'cmd/rock-solid/testdata/operator/*'; then
	go_tests ./internal/ops $(sed -n 's/^func \(Test[A-Za-z0-9_]*Golden\)(t \*testing\.T) {$/\1/p' internal/ops/*_test.go)
	go_tests ./internal/node TestOperatorFixture
fi

pinned_tools

files=()
while IFS= read -r f; do
	files+=("$f")
done < <(git ls-files --cached --others --exclude-standard '*.go' ':!:spikes/**' ':!:studies/**')
if [ ${#files[@]} -eq 0 ]; then
	echo "no Go files outside spikes/ and studies/; nothing to lint"
	exit 0
fi

unformatted=$(gofmt -l "${files[@]}")
if [ -n "$unformatted" ]; then
	echo "gofmt needed:" >&2
	echo "$unformatted" >&2
	exit 1
fi

go vet ./...
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/sansio" ./tools/sansio
go vet -vettool="$tmp/sansio" ./...

# It runs shellcheck on the steps too where that is installed; its notes below a warning ask to quote lists split on purpose.
SHELLCHECK_OPTS="-S warning" "$actionlint"

"$staticcheck" ./...
status=0
"$govulncheck" ./... || status=$?
case $status in
0) ;;
3) exit 3 ;;
*)
	echo "govulncheck could not run (exit $status)" >&2
	[ "${CI:-}" != true ] || exit 1
	echo "skipping the vulnerability check outside CI" >&2 ;;
esac
"$go_licenses" check ./... --allowed_licenses="$ALLOWED_LICENSES"
echo "lint: every check passed${full:+, every test with it}"
