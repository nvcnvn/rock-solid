#!/bin/bash
# lintpass-selftest.sh: lint.sh's own lines that queue and run the script tests, in a throwaway repository. A pass of dev/selftest.sh holds, for pregate.sh
# on the Mac, while nothing it reads changed; one of a test whose reads can't be told never does, nor any under --full, in CI or with no LINT_PASSES.
here=$(cd "$(dirname "$0")" && pwd); t=$(cd "$(mktemp -d)" && pwd -P); trap 'rm -rf "$t"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x T=$t
unset CI LINT_PASSES
{ printf 'set -euo pipefail\nfull=${FULL:-}\nscript_tests=(dev/selftest.sh gate-branch-test.sh)\n'
	sed -n '/^# pass_key TEST/,/^# Each happy-path/p' "$here/../lint.sh"; } >"$t/queue.sh"
[ "$(wc -l <"$t/queue.sh")" -gt 40 ] || { echo "lintpass-selftest: lint.sh's queue is not where this looks" >&2; exit 1; }
git init -q "$t/r"; cd "$t/r" || exit
mkdir -p scripts/dev .github/workflows tools/fleet internal docs
for f in dev/selftest.sh gate-branch-test.sh; do printf '#!/bin/bash\necho %s >>"$T/ran"\n[ ! -e "$T/during" ] || { echo x >>scripts/a; git commit -qam during; }\n[ ! -e "$T/fail" ]\n' "$f" >"scripts/$f"; chmod +x "scripts/$f"; done
echo a | tee scripts/a scripts/dev/b .github/workflows/try.yml tools/fleet/main.go internal/a.go docs/d.md go.mod >go.sum
git add -A; git commit -qm base
failed=
ran() { # ran WHAT WANT [VAR=VALUE...]: the tests that a run of the queue started
	local what=$1 want=$2 got; shift 2; : >"$t/ran"
	env LINT_PASSES="$t/passes" "$@" bash "$t/queue.sh" >"$t/out" 2>&1
	got=$(sort "$t/ran" | paste -s -d' ' -)
	[ "$got" = "$want" ] || { echo "lintpass-selftest: $what: ran \"$got\", want \"$want\"" >&2; cat "$t/out" >&2; failed=1; }
}
both="dev/selftest.sh gate-branch-test.sh" plan=gate-branch-test.sh
touch "$t/fail"; ran "the first run, which fails" "$both"; rm "$t/fail"
ran "after a failure" "$both"
ran "after a pass" "$plan"
grep -q 'dev/selftest.sh passed before' "$t/out" || { echo "lintpass-selftest: a kept pass goes unsaid" >&2; failed=1; }
ran "--full" "$both" FULL=1; ran "in CI" "$both" CI=true; ran "with no LINT_PASSES" "$both" LINT_PASSES=
echo b | tee internal/a.go >docs/d.md; git commit -qam "nothing it reads"; ran "a change of Go and a page" "$plan"
for f in scripts/a scripts/dev/b .github/workflows/try.yml tools/fleet/main.go go.mod go.sum; do
	echo b >"$f"; ran "$f changed, uncommitted" "$both"; ran "$f still uncommitted" "$both"
	git commit -qam "$f"; ran "$f committed" "$both"; ran "$f passed" "$plan"
done
echo n >scripts/dev/new-selftest.sh; ran "an untracked test" "$both"; rm scripts/dev/new-selftest.sh
chmod +x scripts/a; git commit -qam mode; ran "a file's mode" "$both"
mkdir "$t/bin"; printf '#!/bin/sh\necho jq-9\n' >"$t/bin/jq"; chmod +x "$t/bin/jq"; ran "another jq" "$both" PATH="$t/bin:$PATH"
echo c >scripts/a; git commit -qam c; touch "$t/during"; ran "a run during which a file changes" "$both"; rm "$t/during"; ran "after it" "$both"
[ -z "$failed" ] && echo "lintpass-selftest: ok"
