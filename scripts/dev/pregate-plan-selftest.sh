#!/bin/bash
# pregate-plan-selftest.sh: pregate.sh --dry in a throwaway module whose gate-plan.sh --tests fails: it ends with an error or runs the
# tests, and never says that the change reaches none or that a changed package is untouched.
here=$(cd "$(dirname "$0")" && pwd)
t=$(cd "$(mktemp -d)" && pwd -P); trap 'rm -rf "$t"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x RS_DEV_STATE=$t/state RS_DEV_HOSTS=$t/none GOWORK=off GOFLAGS=-mod=mod
git init -q --bare -b main "$t/origin"; git init -q -b main "$t/r"; cd "$t/r" || exit
mkdir -p scripts .github/workflows internal/a internal/b
cp -R "$here" scripts/dev; printf 'module example.com/m\n\ngo 1.24\n' >go.mod
echo 'package a' >internal/a/a.go; printf 'package b\nimport _ "example.com/m/internal/a"\n' >internal/b/b.go
for p in a b; do printf 'package %s\nimport "testing"\nfunc TestX(t *testing.T) {}\n' $p >internal/$p/x_test.go; done
for w in posix maelstrom getting-started; do printf 'on:\n  push:\n    paths:\n      - none\n' >.github/workflows/$w.yml; done
: >scripts/seed-times.tsv; : >scripts/model-times.tsv; : >scripts/conform-paths
cat >scripts/gate-changes.sh <<'S'
#!/bin/bash
git diff --name-only "$2" HEAD >"$1/changed"; : >"$1/seeds.diff"; echo code=true; echo conform=false
S
cat >scripts/gate-plan.sh <<'S'
#!/bin/bash
case $1 in
--tests) echo "gate-plan: jq: error" >&2; exit 1 ;;
--seeds) echo "${SEEDS_PLAN:-[]}" ;;
esac
S
printf '#!/bin/bash\n' >scripts/gate-test.sh; chmod +x scripts/*.sh
git add -A; git commit -qm base; git remote add origin "$t/origin"; git push -q origin main
git checkout -qb lane; echo '// a rule every package depends on' >>scripts/gate-test.sh; git commit -qam 'a script the gate runs every test for'
planned() { # planned WHAT: pregate.sh ended with an error, or plans both packages' tests
	if scripts/dev/pregate.sh --dry >"$t/out" 2>&1 && ! grep -q 'gate-test.sh .*internal/a' "$t/out"; then
		echo "pregate-plan-selftest: $1, and the plan leaves internal/a out with exit 0:" >&2; cat "$t/out" >&2; exit 1
	fi
}
planned "a change that reaches every package"
p=$(git rev-parse HEAD); mkdir -p "$t/state/runs/pregate"; printf 'test ./internal/a\t%s\t1\ntest ./internal/b\t%s\t1\n' "$p" "$p" >"$t/state/runs/pregate/lane.tsv"
echo 'var Broken = 1' >>internal/a/a.go; git commit -qam 'a change of package a'
planned "a change of internal/a since its pass"
# Seeds past what the box takes at once still go through boxrun, never tryrun, which waits behind every gate on hosted.
printf './internal/a\tTestX\t30000\n' >scripts/seed-times.tsv; git commit -qam 'a long seeded test'
rm "$t/state/runs/pregate/lane.tsv"
SEEDS_PLAN='[{"units": "./internal/a TestX"}]' scripts/dev/pregate.sh --dry >"$t/out" 2>&1
grep -q '^  seeds-1 .*boxrun[.]sh KEEP_GOING=1 scripts/seeds.sh TestX$' "$t/out" && ! grep -q tryrun "$t/out" ||
	{ echo "pregate-plan-selftest: long seeds not planned as a boxrun:" >&2; cat "$t/out" >&2; exit 1; }
echo "pregate-plan-selftest: ok"
