#!/bin/bash
# pregate-plan-selftest.sh: pregate.sh --dry in a throwaway module whose gate-plan.sh --tests fails: it ends with an error or runs the
# tests, and never says that the change reaches none or that a changed package is untouched. Then what the default leaves to the gate, and
# that it says so, against --full.
unset PREGATE_BASE; here=$(cd "$(dirname "$0")" && pwd)
t=$(cd "$(mktemp -d)" && pwd -P); trap 'rm -rf "$t"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x RS_DEV_STATE=$t/state RS_DEV_HOSTS=$t/none GOWORK=off GOFLAGS=-mod=mod
git init -q --bare -b main "$t/origin"; git init -q -b main "$t/r"; cd "$t/r" || exit
mkdir -p scripts .github/workflows internal/a internal/b
cp -R "$here" scripts/dev; cp "$here/../gate-keep.sh" scripts/; printf 'module example.com/m\n\ngo 1.24\n' >go.mod
echo 'package a' >internal/a/a.go; printf 'package b\nimport _ "example.com/m/internal/a"\n' >internal/b/b.go
for p in a b; do printf 'package %s\nimport "testing"\nfunc TestX(t *testing.T) {}\n' $p >internal/$p/x_test.go; done
for w in posix maelstrom getting-started; do printf 'on:\n  push:\n    paths:\n      - none\n' >.github/workflows/$w.yml; done
: >scripts/seed-times.tsv; : >scripts/model-times.tsv; : >scripts/conform-paths
cat >scripts/gate-changes.sh <<'S'
#!/bin/bash
[ "$1" != --ledger ] || { [ -z "${NO_LEDGER:-}" ] && echo rows >"$2/ledger.tsv"; exit; }
git diff --name-only "$2" HEAD >"$1/changed"; : >"$1/seeds.diff"; echo code=true; echo conform=false
S
cat >scripts/gate-plan.sh <<'S'
#!/bin/bash
case $1 in
--tests) [ -n "${TESTS_PLAN:-}" ] || { echo "gate-plan: jq: error" >&2; exit 1; }; echo "packages with tests the change reaches: $TESTS_PLAN" >>"$GITHUB_STEP_SUMMARY" ;;
--seeds) echo "regression range $(if [ -s "$LEDGER" ]; then echo '900; held back by a failure on main: TestOld 800'; else echo 0; fi)" >>"$GITHUB_STEP_SUMMARY"; echo "${SEEDS_PLAN:-[]}" ;;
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
TESTS_PLAN=internal/a SEEDS_PLAN='[{"units": "./internal/a TestX"}]' scripts/dev/pregate.sh --full --dry >"$t/out" 2>&1
grep -q '^  seeds-1 .*boxrun[.]sh KEEP_GOING=1 SEEDS_RANGE=0 scripts/seeds.sh TestX$' "$t/out" && ! grep -q tryrun "$t/out" ||
	{ echo "pregate-plan-selftest: long seeds not planned as a boxrun:" >&2; cat "$t/out" >&2; exit 1; }
# The seeds are the units of the gate's plan, less the random ones an older branch's still has, at its ranges, which a pass names; a --full pass is recorded for a change
# since main, and with no sweep ledger the seeds run at range 0, said so.
full() {
	local plan='[{"units": "./internal/a TestX 0/2 4294967328\n./internal/a TestX 1/2 4294967328\n./internal/a TestX 0/1 99 5"}, {"units": "./internal/b TestOld 0/1 800"}]'
	SEEDS_PLAN=${PLAN:-$plan} TESTS_PLAN=internal/a scripts/dev/pregate.sh --full "$@" >"$t/out" 2>&1
}
line() { grep -qE -- "$1" "$t/out" || { echo "pregate-plan-selftest: nothing says $1:" >&2; cat "$t/out" >&2; exit 1; }; }
full --dry; line 'SEEDS_RANGE=4294967328 scripts/seeds.sh TestX$'; line 'SEEDS_RANGE=800 scripts/seeds.sh TestOld$'; line "the seeds are the gate's, of range 900; held back by"
line "^  lint .* LINT_PASSES='$t/state/runs/pregate/lint-passes' scripts/lint.sh$"
RS_DEV_CLOUD=1 full --dry; line "^  lint .* LINT_PASSES='' scripts/lint.sh$"; full --dry # A cloud machine keeps no pass of a script test.
[ "$(grep -c '^  seeds-' "$t/out")" = 2 ] || { echo "pregate-plan-selftest: not two seed runs:" >&2; cat "$t/out" >&2; exit 1; }
p=$(git rev-parse HEAD); passed() { printf "$1\t$p\t1\n" >>"$t/state/runs/pregate/lane.tsv"; }
passed 'seed ./internal/a TestX 0'; passed 'seed ./internal/b TestOld 800'; full --dry
line 'SEEDS_RANGE=4294967328 scripts/seeds.sh TestX$'; ! grep -q 'seeds.sh TestOld' "$t/out" || { echo "pregate-plan-selftest: TestOld runs again" >&2; exit 1; }
passed 'seed ./internal/a TestX 4294967328'; passed 'test ./internal/a'; passed 'test ./internal/b'; passed lint
whole() { grep -c '^full' "$t/state/runs/pregate/lane.tsv"; }
full --dry; [ "$(whole)" = 0 ] || { echo "pregate-plan-selftest: --dry recorded a full pass" >&2; exit 1; }
passed 'seed ./internal/b TestOld 0'; passed 'seed ./internal/a TestX 0'
NO_LEDGER=1 PLAN='[{"units": "./internal/a TestX 0/1"}]' full; line 'nothing to run'; line 'NO SWEEP LEDGER: the seeds run at range 0'
PREGATE_BASE=$(git rev-parse HEAD^) full; line 'nothing to run'
[ "$(whole)" = 0 ] || { echo "pregate-plan-selftest: a full pass without the ledger, or from a base main lacks" >&2; exit 1; }
full; line 'nothing to run'; [ "$(whole)" = 1 ] || { echo "pregate-plan-selftest: all of --full passed and is not recorded:" >&2; cat "$t/out" >&2; exit 1; }
# The kernel tests run with --full when the change triggers posix, and a pass of them holds until a file of posix's paths changes.
kernels() { grep -c '^  kernel .*BOXRUN_RUNNER='\''rs-test hosted'\'' BOXRUN_SPILL=600 .*boxrun[.]sh CI=true scripts/fuse-review[.]sh kernel$' "$t/out"; }
[ "$(kernels)" = 0 ] || { echo "pregate-plan-selftest: kernel tests for a change that does not trigger posix" >&2; exit 1; }
sed -i.bak 's/- none/- internal\/a\/**/' .github/workflows/posix.yml; rm .github/workflows/*.bak; git commit -qam 'posix reads package a'
full --dry; [ "$(kernels)" = 1 ] || { echo "pregate-plan-selftest: no kernel tests:" >&2; cat "$t/out" >&2; exit 1; }; line 'left to the gate:.* posix workflow but for its kernel tests;'
TESTS_PLAN=internal/a scripts/dev/pregate.sh --dry >"$t/out" 2>&1; [ "$(kernels)" = 0 ] || { echo "pregate-plan-selftest: kernel tests without --full" >&2; exit 1; }; line 'left to the gate:.* posix workflow;'
p=$(git rev-parse HEAD); passed kernel; echo new >scripts/new; git add -A; git commit -qm 'a script'; full --dry; [ "$(kernels)" = 0 ] || { echo "pregate-plan-selftest: a pass of the kernel tests does not hold" >&2; exit 1; }
echo '// new' >>internal/a/a.go; git commit -qam 'package a'; full --dry; [ "$(kernels)" = 1 ] || { echo "pregate-plan-selftest: the kernel tests' pass holds over a change they read" >&2; exit 1; }
# Of test files alone, only those of the packages whose tests the kernel suite builds end its pass.
printf '#!/bin/bash\ngo test -c -o "$work/b.test" ./internal/b\n' >scripts/fuse-review.sh; git add -A; git commit -qm suite; p=$(git rev-parse HEAD); passed kernel
sed -i.bak 's/internal\/a/internal/' .github/workflows/posix.yml; rm .github/workflows/*.bak; git commit -qam 'posix reads every package'; p=$(git rev-parse HEAD); passed kernel
for c in "a 0" "b 1"; do
	echo '// new' >>internal/${c% *}/x_test.go; git commit -qam 'a test file'; TESTS_PLAN=internal/${c% *} SEEDS_PLAN='[]' scripts/dev/pregate.sh --full --dry >"$t/out" 2>&1
	[ "$(kernels)" = "${c#* }" ] || { echo "pregate-plan-selftest: a test file of internal/${c% *}: $(kernels) runs of the kernel tests, want ${c#* }" >&2; cat "$t/out" >&2; exit 1; }
	p=$(git rev-parse HEAD); passed kernel
done
# --left names what a run would not skip, lint apart; none is left over a rebase that brought other packages, but with main's new code in the change's own all is.
rm "$t/state/runs/pregate/lane.tsv"; SEEDS_PLAN='[]'; export SEEDS_PLAN
left() { TESTS_PLAN=${REACH:-internal/a internal/b} scripts/dev/pregate.sh --left >"$t/out" 2>"$t/err" || { cat "$t/err" >&2; exit 1; }; paste -s -d, "$t/out"; }
wants() { [ "$2" = "$3" ] || { echo "pregate-plan-selftest: left $1: '$2', want '$3'" >&2; exit 1; }; }
wants "with no pass" "$(left)" "test ./internal/a,test ./internal/b,kernel"
p=$(git rev-parse HEAD); for c in kernel 'test ./internal/a' 'test ./internal/b'; do passed "$c"; done; wants "after them" "$(left)" ""
wants "without the ledger" "$(NO_LEDGER=1 left)" "the seeds at the gate's range: NO SWEEP LEDGER: the seeds run at range 0, not at the gate's, which is no --full pass"
onmain() { git checkout -q main; mkdir -p "$(dirname "$1")"; echo "$2" >>"$1"; git add -A; git commit -qm "main: $1"; git push -q origin main; git checkout -q lane; git rebase -q main; }
onmain internal/z/z.go 'package z'; wants "after a rebase over another package" "$(left)" ""
echo '// more' >>internal/a/a.go; git commit -qam 'a again'; wants "after a new commit" "$(REACH=internal/a left)" "test ./internal/a,kernel"
git reset -q --hard HEAD^; onmain internal/a/new.go 'package a'; wants "after a rebase over the change's own package" "$(left)" "test ./internal/a,test ./internal/b,kernel"
git reset -q --hard "$p"
# --passes prints them as a report holds them, less a round before one that found a failure.
printf 'round\tr1\t1\t2147483700\t2\nround-owes\tr1\t1\t2147483700\t2\tx\nround\tr2\t1\t2147483701\t3\nkernel-not-run\tr2\t1\twhy\n' >>"$t/state/runs/pregate/lane.tsv"
wants "passes" "$(scripts/dev/pregate.sh --passes | sed "s/$p/P/" | paste -s -d, -)" "PASS kernel P,PASS round r2 2147483701 3,PASS test ./internal/a P,PASS test ./internal/b P"
! scripts/dev/pregate.sh --passes --full >"$t/out" 2>&1 || { echo "pregate-plan-selftest: --passes --full is taken" >&2; exit 1; }
unset SEEDS_PLAN; rm "$t/state/runs/pregate/lane.tsv"
# A protocol change: test TestMine edited, TestReached only reached; the spec's Merge edited, which holds the plants of two rules (one named in Bugs, one
# a switch), and its comment and list of constants name a third; Go's plant of a fourth in an edited function, of a fifth in another.
git checkout -q main; git checkout -qb proto
cat >scripts/gate-changes.sh <<'S'
#!/bin/bash
[ "$1" != --ledger ] || { [ -z "${NO_LEDGER:-}" ] && echo rows >"$2/ledger.tsv"; exit; }
git diff --name-only "$2" HEAD >"$1/changed"; : >"$1/seeds.diff"; echo code=true; echo conform=true
S
cat >scripts/gate-plan.sh <<'S'
#!/bin/bash
case ${1:-} in
--tests) echo "packages with tests the change reaches: internal/a internal/b" >>"$GITHUB_STEP_SUMMARY" ;;
--seeds) echo '[{"units": "./internal/a TestMine"}, {"units": "./internal/b TestReached"}]' ;;
"") printf '[{"configs": "%s"}]' "$(cd models && ls m/*.cfg | paste -s -d" " -)" ;;
esac
S
mkdir -p models/m
printf 'Constants\nCONSTANT Bugs, Cut, Never\n\\* NamedInAComment\nMerge ==\n  /\\ Bug("InBugs")\n  /\\ Cut\n  /\\ x = 1 \\* NamedInAComment\nOther ==\n  Bug("Elsewhere")\n' >models/m/m.tla
for c in ci-slow ci-fast ci-mid ci-new neg-bugs neg-cut neg-comment neg-elsewhere neg-go neg-go-elsewhere; do printf 'Bugs = {}\nCut = TRUE\nNever = FALSE\n' >models/m/$c.cfg; done
bug() { sed -i.bak "s/{}/{\"$2\"}/" models/m/$1.cfg; }
bug neg-bugs InBugs; bug neg-comment NamedInAComment; bug neg-elsewhere Elsewhere; sed -i.bak 's/Cut = TRUE/Cut = FALSE/' models/m/neg-cut.cfg; sed -i.bak 's/Never = FALSE/Never = TRUE/' models/m/neg-comment.cfg; rm models/m/*.bak
printf 'm/neg-go\ta.goPlant,other\tTestX\nm/neg-go-elsewhere\ta.farPlant\tTestX\nm/neg-cut\topen\t"x"\n' >scripts/model-rules.tsv
printf 'm/%s.cfg\t%s\n' ci-slow 900 ci-fast 10 ci-mid 20 neg-bugs 60 neg-cut 90 neg-comment 5 neg-elsewhere 5 neg-go 30 neg-go-elsewhere 5 >scripts/model-times.tsv
printf 'package a\nfunc near() {\n\tif p.goPlant {\n\t}\n\tx := 1\n\t_ = x\n}\nfunc far() { _ = p.farPlant }\nvar p struct{ goPlant, farPlant bool }\n' >internal/a/p.go
printf 'package a\nimport "testing"\nfunc TestMine(t *testing.T) {\n\tt.Log()\n\tt.Log(1)\n}\n' >internal/a/mine_test.go
git add -A; git commit -qm protocol; from=$(git rev-parse HEAD)
sed -i.bak 's/x = 1/x = 2/; s/NamedInAComment/NamedInAComment too/; s/Never$/Never, More/' models/m/m.tla; sed -i.bak 's/x := 1/x := 2/' internal/a/p.go; sed -i.bak 's/Log(1)/Log(2)/' internal/a/mine_test.go
echo '\* new' >>models/m/ci-new.cfg; rm models/m/*.bak internal/a/*.bak; git commit -qam 'the change'
export PREGATE_BASE=$from
plan() { scripts/dev/pregate.sh --dry "$@" >"$t/out" 2>&1 || { echo "pregate-plan-selftest: --dry $*:" >&2; cat "$t/out" >&2; exit 1; }; }
ran() { grep -E '^  (seeds|conform|models)-' "$t/out" | grep -oE 'Test[A-Z][a-z]+|(sweep|plants) [a-z0-9-]+|m/[a-z-]+[.]cfg' | sed -E 's/^(sweep|plants) //' | LC_ALL=C sort | paste -s -d' ' -; }
want() { [ "$(ran)" = "$2" ] || { echo "pregate-plan-selftest: $1 runs: $(ran); want: $2" >&2; cat "$t/out" >&2; exit 1; }; }
says() { grep -qE -- "$1" "$t/out" || { echo "pregate-plan-selftest: nothing says $1:" >&2; cat "$t/out" >&2; exit 1; }; }
plan; want "the default" "TestMine m/ci-fast.cfg m/ci-mid.cfg m/ci-new.cfg m/neg-bugs.cfg m/neg-cut.cfg m/neg-go.cfg scripted"
says 'NOT checked here, left to the gate:.* 1 seeded tests it neither adds nor edits .* conform seeds 0 to 39; the conformance plants; 4 model configurations'
says 'by default [0-9]+ cpu-min [(]1 of 6 model configurations guessed at 600 s[)], with --full [0-9]+ [(]1 of 10 '
TOUCHED_CAP=7 plan; want "a cap of 7 minutes" "TestMine m/ci-fast.cfg m/ci-mid.cfg m/ci-new.cfg m/neg-bugs.cfg m/neg-go.cfg scripted"
says 'past TOUCHED_CAP 7: m/neg-cut.cfg;?'
all="0-39 TestMine TestReached m/ci-fast.cfg m/ci-mid.cfg m/ci-new.cfg m/ci-slow.cfg m/neg-bugs.cfg m/neg-comment.cfg m/neg-cut.cfg m/neg-elsewhere.cfg m/neg-go-elsewhere.cfg m/neg-go.cfg resend rest1 rest2 scripted slow"
plan --full; want "--full" "$all"
MODELS_CAP=1 plan --full; want "--full past its cap" "0-39 TestMine TestReached m/ci-fast.cfg m/ci-mid.cfg m/ci-new.cfg m/neg-bugs.cfg m/neg-cut.cfg m/neg-go.cfg resend rest1 rest2 scripted slow"
# --models runs those named and nothing else, on hosted alone, though the ledger has their pass; a wrong name, or none, runs nothing.
printf 'model m/ci-mid.cfg\t%s\t1\n' "$(git rev-parse HEAD)" >"$t/state/runs/pregate/proto.tsv"
plan --models m/ci-mid.cfg models/m/neg-elsewhere.cfg; want "--models" "m/ci-mid.cfg m/neg-elsewhere.cfg"; says '^  models-1 .* BOXRUN_RUNNER=hosted .*/boxrun[.]sh scripts/models[.]sh ci m/'; rm "$t/state/runs/pregate/proto.tsv"
for a in "" m m/deep.cfg m/ci-none.cfg "--full m/ci-mid.cfg"; do ! scripts/dev/pregate.sh --dry --models $a >"$t/out" 2>&1 || { echo "pregate-plan-selftest: --models $a is taken:" >&2; cat "$t/out" >&2; exit 1; }; done
# A seeded test the change adds, and one it enters in seeds.sh's list, are its own as an edited one is.
git checkout -qb adds; printf 'package b\nimport "testing"\nfunc TestReached(t *testing.T) {}\n' >internal/b/reached_test.go; git add -A; git commit -qm 'a new seeded test'
plan; want "a seeded test it adds" "TestMine TestReached m/ci-fast.cfg m/ci-mid.cfg m/ci-new.cfg m/neg-bugs.cfg m/neg-cut.cfg m/neg-go.cfg scripted"
# A test it adds runs on a hosted runner too, not one that only moved or was edited, and its pass holds until its package is reached.
says "^  new-tests .* BOXRUN_RUNNER=hosted [^ ]*/boxrun[.]sh go test -count=1 -timeout 50m -run '\^[(]TestReached[)][$]' [.]/internal/b$"
p=$(git rev-parse HEAD); printf 'new ./internal/b TestReached\t%s\t1\n' "$p" >"$t/state/runs/pregate/adds.tsv"; news() { grep -c '^  new-tests ' "$t/out"; }
echo '// x' >>internal/a/p.go; git commit -qam 'package a'; plan; [ "$(news)" = 1 ] || { echo "pregate-plan-selftest: a hosted pass of a new test holds over a change its package reaches" >&2; exit 1; }
git mv internal/b/reached_test.go internal/b/moved_test.go; git commit -qm 'the file moved'; p=$(git rev-parse HEAD); printf 'new ./internal/b TestReached\t%s\t1\n' "$p" >"$t/state/runs/pregate/adds.tsv"
plan; [ "$(news)" = 0 ] || { echo "pregate-plan-selftest: a new test runs on hosted again after its pass" >&2; exit 1; }
rm "$t/state/runs/pregate/adds.tsv"; PREGATE_BASE=$(git rev-parse HEAD^) plan; [ "$(news)" = 0 ] || { echo "pregate-plan-selftest: a test that moved to another file is taken for a new one" >&2; exit 1; }
printf 'package b\nimport "testing"\nfunc TestMain(m *testing.M) {}\nfunc Testify(n int) {}\n' >internal/b/main_test.go; printf 'package b\nimport "testing"\nfunc TestMacOnly(t *testing.T) {}\n' >internal/b/mac_darwin_test.go
printf '//go:build !linux\n\npackage b\nimport "testing"\nfunc TestNotLinux(t *testing.T) {}\n' >internal/b/other_test.go; git add -A; git commit -qm 'nothing Linux runs'
PREGATE_BASE=$(git rev-parse HEAD^) plan; [ "$(news)" = 0 ] || { echo "pregate-plan-selftest: TestMain, a helper or a test that Linux does not build is run as a new test:" >&2; grep '^  new-tests' "$t/out" >&2; exit 1; }
git checkout -q proto; git checkout -qb lists; sed -i.bak 's/: >"$1\/seeds.diff"/echo "+internal\/b TestReached 5" >"$1\/seeds.diff"/' scripts/gate-changes.sh; rm scripts/*.bak; git commit -qam 'a test entered in the list'
plan; want "a seeded test it enters in the list" "TestMine TestReached m/ci-fast.cfg m/ci-mid.cfg m/ci-new.cfg m/neg-bugs.cfg m/neg-cut.cfg m/neg-go.cfg scripted"
# A package that reaches the change through another (c imports b, which imports a) is named as left to the gate, and run with --full or when
# go.mod or gate-test.sh changes; a changed file that a package embeds, also one now gone, is a change of that package.
git checkout -q proto; mkdir -p internal/c/ui; printf 'package c\nimport _ "example.com/m/internal/b"\n' >internal/c/c.go; cp internal/b/x_test.go internal/c/; sed -i.bak 's/^package b/package c/' internal/c/x_test.go; rm internal/c/*.bak
echo 1 >internal/c/ui/a.js; echo 1 >internal/c/ui/b.js; mkdir internal/d; echo 'package d' >internal/d/d.go; sed 's/^package b/package d/' internal/b/x_test.go >internal/d/x_test.go
sed -i.bak 's/internal\/a internal\/b"/${REACHED:-internal\/a internal\/b internal\/c}"/' scripts/gate-plan.sh; rm scripts/*.bak; git add -A; git commit -qm 'packages c and d'
PREGATE_BASE=$(git rev-parse HEAD)
tested() { sed -n 's/^  test-.*gate-test[.]sh //p' "$t/out" | tr ' ' '\n' | LC_ALL=C sort | paste -s -d' ' -; }
tests() { [ "$(tested)" = "$2" ] || { echo "pregate-plan-selftest: $1 tests: $(tested); want: $2" >&2; cat "$t/out" >&2; exit 1; }; }
all="./internal/a ./internal/b ./internal/c ./internal/d"
echo '// a change' >>internal/a/p.go; git commit -qam 'a change of a'
plan; tests "a change of a" "./internal/a ./internal/b"; says 'left to the gate:.* the go tests of 1 packages it reaches through others: ./internal/c(;|$)'
plan --full; tests "--full" "./internal/a ./internal/b ./internal/c"
REACHED=all plan; tests "a change of a beside one that reaches all" "./internal/a ./internal/b"; says 'the go tests of 2 packages it reaches through others: ./internal/c ./internal/d(;|$)'
for f in go.mod scripts/gate-test.sh; do
	git checkout -q --detach "$PREGATE_BASE"; echo '// a change' >>internal/a/p.go; { [ $f = go.mod ] && echo '// new' || echo '# new'; } >>$f; git commit -qam "$f and a"
	REACHED=all plan; tests "$f" "$all"
done
git checkout -q --detach "$PREGATE_BASE"; echo 2 >internal/c/ui/a.js; git rm -q internal/c/ui/b.js; echo '// a change' >>internal/d/d.go; git commit -qam 'an embedded file changed, one gone, beside package d'
REACHED='internal/c internal/d' plan; tests "embedded files beside another package" "./internal/c ./internal/d"
# A change of scripts that reaches no package plans no go test.
git checkout -q --detach "$PREGATE_BASE"; echo '# new' >>scripts/other.sh; git add -A; git commit -qm 'a script'
REACHED=' ' plan; tests "a script" ""; says 'no go test: the change reaches no package'
# Model runs are even and hold about 600 s of the Mac's times, at most 4 of them until they pass 900 s each.
git checkout -q --detach "$PREGATE_BASE"; for i in 1 2 3 4 5 6 7 8 9; do echo "\* new $i" >>models/m/ci-$i.cfg; done; git add -A; git commit -qm 'nine configurations'
packs() { for i in 1 2 3 4 5 6 7 8 9; do printf 'm/ci-%s.cfg\t%s\n' $i $1; done >scripts/model-times.tsv; git commit -qam "$1 s each"; plan; sed -nE 's/^  models-[0-9]+ +([0-9]+) .*/\1/p' "$t/out" | paste -s -d' ' -; }
for c in "60:36" "100:33 27" "300:60 40 40 40"; do got=$(packs ${c%%:*}); [ "$got" = "${c#*:}" ] || { echo "pregate-plan-selftest: nine configurations of ${c%%:*} s: model runs of $got cpu-min, want ${c#*:}" >&2; cat "$t/out" >&2; exit 1; }; done
[ "$(packs 700 | wc -w)" -eq 7 ] || { echo "pregate-plan-selftest: model runs past 900 s each:" >&2; cat "$t/out" >&2; exit 1; }
echo "pregate-plan-selftest: ok"
