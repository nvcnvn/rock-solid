#!/bin/bash
# Checks what a gate leaves out after a fix of test files alone (scripts/gate-keep.sh): in a small module with the gate's own planner and GitHub stubbed, each
# way that a run or a change does not count, and then the lists of a real fix, 71c23d645 to b78669871.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'git -C "$root" worktree remove --force "$T/real" 2>/dev/null || true; rm -rf "${T:?}"' EXIT
fail() { echo "gate-keep-test: $*" >&2; exit 1; }
export T HOSTED_JOBS=20 GH_REPO=o/r EVENT=push GITHUB_RUN_ID=900 KEEP_WAIT=0 GITHUB_STEP_SUMMARY=$T/summary
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
unset KEPT CHANGED_FILE SEEDS_DIFF STAGE
# gh answers through the caller's filter, from $gh: the run list and a run from runs/, a run's jobs from jobs/ and a job's log from log/, each by its id.
gh=$T/gh
export gh
mkdir -p "$T/bin" "$T/d" "$gh/runs" "$gh/jobs" "$gh/log"
cat >"$T/bin/gh" <<'GH'
#!/bin/bash
[ ! -e "$T/down" ] || exit 1
[ "$1" = api ] || exit 0
q=. path=
while [ $# -gt 0 ]; do case $1 in -q) q=$2; shift ;; repos/*) path=$1 ;; esac; shift; done
id=$(cut -d/ -f6 <<<"$path")
case $path in
*/workflows/gate.yml/runs*) jq -s '{workflow_runs: sort_by(-.id)}' "$gh"/runs/* | jq -r "$q" ;;
*/logs) cat "$gh/log/$id" ;;
*/jobs?*) jq -r "$q" "$gh/jobs/$id" ;;
*/actions/runs/*) jq -r "$q" "$gh/runs/$id" ;;
esac
GH
printf '#!/bin/sh\nexit 0\n' >"$T/bin/systemctl"
chmod +x "$T"/bin/*
export PATH=$T/bin:$PATH
# ran ID COMMIT: gate run ID at COMMIT; job ID NAME CONCLUSION: a job of it; both as GitHub gives them.
ran() {
	jq -n --argjson id "$1" --arg sha "$2" '{id: $id, head_sha: $sha, event: "push", path: ".github/workflows/gate.yml", head_branch: "gate/x", repository: {id: 7}, head_repository: {id: 7}}' >"$gh/runs/$1"
	echo '{"jobs": []}' >"$gh/jobs/$1"
}
n=0
job() {
	n=$((n + 1))
	jq --arg n "$2" --arg c "$3" --argjson i $n '.jobs += [{id: $i, name: $n, conclusion: $c, status: "completed"}]' "$gh/jobs/$1" >"$T/j"
	mv "$T/j" "$gh/jobs/$1"
}
# ok PACKAGE TEST PART COUNT: a line of the newest job's log.
ok() { echo "2026-12-27T12:00:00.1Z ok $1 $2: part $3 of $4 seeds from 77 in 9 s" >>"$gh/log/$n"; }

git init -q --bare -b main "$T/origin"
git init -q -b main "$T/m"
cd "$T/m"
git config core.hooksPath /dev/null
mkdir -p scripts docs/operator
cp "$root"/scripts/{gate-plan,gate-changes,gate-keep,tidy}.sh scripts/
printf 'module example.com/m\n\ngo 1.24\n' >go.mod
printf 'tests="\ninternal/chunkstore TestStore 10\ninternal/chunkstore TestLong 40\ninternal/meta TestMeta 10\ncmd/rock-solid TestCmd 10\n"\n' >scripts/seeds.sh
printf '%s\n' 'internal/chunkstore/**' 'internal/meta/**' >scripts/conform-paths
echo page >docs/operator/x.md
echo page >docs/y.md
for p in internal/chunkstore internal/lsm internal/fsclient internal/meta internal/csi internal/ops cmd/rock-solid; do
	mkdir -p $p
	b=${p##*/} b=${b//-/}
	echo "package $b" >$p/a.go
	for x in A B; do printf 'package %s\n\nimport "testing"\n\nfunc Test%s(t *testing.T) {}\n' "$b" $x >"$p/$(tr AB ab <<<$x)_test.go"; done
done
# As internal/ops's own, which reads the repository's test files.
printf 'package ops\n\nfunc walk() { WalkDir("../..") }\n' >internal/ops/audit_test.go
echo 'const page = "../../docs/operator"' >>cmd/rock-solid/a_test.go
commit() { git add -A; git commit -qm "$1"; }
commit base
git remote add origin "$T/origin"
git push -q origin main
git fetch -q origin
git checkout -qb lane
echo 'var X = 1' >>internal/chunkstore/a.go
commit 'the change'
P=$(git rev-parse HEAD) base=$(git rev-parse main)
back() { git checkout -q -B lane "$P"; }
# keeps WHAT UNITS: what HEAD's gate leaves out, "kind unit@run" by commas.
keeps() {
	local got
	scripts/gate-keep.sh --find "$T/d" 2>"$T/err" || fail "$1: --find fails: $(cat "$T/err")"
	got=$(awk -F'\t' '{ print $1 " " $2 "@" $4 }' "$T/d/kept" | LC_ALL=C sort | paste -s -d, -)
	[ "$got" = "$2" ] || fail "$1: keeps \"$got\", want \"$2\""
}
# A gate run in which every job passed but cmd/rock-solid's tests.
ran 100 "$P"
job 100 changes success
job 100 lint success
for j in ./internal/chunkstore#{1,2,3}/3 ./internal/fsclient#{1,2}/2 rest; do job 100 "test ($j)" success; done
job 100 'test (./cmd/rock-solid)' failure
for j in 'sweep scripted' 'sweep 0-6' 'plants slow'; do job 100 "conform / traces ($j)" success; done
job 100 'seeds (1.1)' success
ok internal/chunkstore TestStore 0/1 10
ok internal/chunkstore TestLong 0/2 40
ok cmd/rock-solid TestCmd 0/1 10
job 100 'seeds (2.1 sys2)' success
ok internal/chunkstore TestLong 1/2 40
ok internal/meta TestMeta 0/1 10
conform='conform plants slow@100,conform sweep 0-6@100,conform sweep scripted@100'
cmd='seeds cmd/rock-solid TestCmd@100'
chunk='seeds internal/chunkstore TestLong@100,seeds internal/chunkstore TestStore@100'
meta='seeds internal/meta TestMeta@100'
store='test ./internal/chunkstore#1/3@100,test ./internal/chunkstore#2/3@100,test ./internal/chunkstore#3/3@100' fs='test ./internal/fsclient#1/2@100,test ./internal/fsclient#2/2@100'
# rest runs again after any fix, for internal/ops, whose test reads every package's test files.
all="$conform,$chunk,$meta,$store,$fs"

keeps "the same commit again" ""
echo '// fix' >>cmd/rock-solid/a_test.go; commit fix
keeps "a test file of cmd/rock-solid" "$all"
[ "$(awk -F'\t' '$2 ~ /TestLong/ { print $3, $5 }' "$T/d/kept")" = "$P seeds (1.1)|seeds (2.1 sys2)" ] || fail "the jobs of a test in two parts: $(cat "$T/d/kept")"
# The plan drops just those, and names them.
git diff --name-only origin/main HEAD >"$T/changed"
for stage in 1 2; do
	got=$(CHANGED_FILE=$T/changed KEPT=$T/d/kept CONFORM=true STAGE=$stage scripts/gate-plan.sh --conform | jq -r '.[] | "\(.mode) \(.part)"' | paste -s -d, -)
	want='sweep 7-13,sweep 14-20,sweep 21-27,sweep 28-33,sweep 34-39'
	[ $stage = 1 ] || want='plants rest1,plants rest2,plants resend'
	[ "$got" = "$want" ] || fail "stage $stage's conformance after a kept one: $got"
done
got=$(CHANGED_FILE=$T/changed KEPT=$T/d/kept scripts/gate-plan.sh --tests)
[ "$got" = '["./cmd/rock-solid","rest"]' ] || fail "the test jobs after kept ones: $got"
grep -q '^conform	sweep 0-6	' "$T/d/kept.out" && grep -q '^test	./internal/chunkstore#2/3	' "$T/d/kept.out" || fail "what was left out is not named: $(cat "$T/d/kept.out")"
got=$(CHANGED_FILE=$T/changed scripts/gate-plan.sh --tests)
[ "$got" = '["./internal/chunkstore#1/3","./internal/chunkstore#2/3","./internal/chunkstore#3/3","./cmd/rock-solid","rest"]' ] || fail "the test jobs with nothing kept: $got"
echo 'var Y = 1' >>cmd/rock-solid/a.go; commit product; keeps "a product file beside it" ""; back

mkdir internal/csi/testdata; echo x >internal/csi/testdata/x; echo '// fix' >>internal/csi/a_test.go; commit testdata; keeps "a file of testdata" ""; back
mkdir internal/csi/testdata; echo x >internal/csi/testdata/x_test.go; commit testdata; keeps "a _test.go under testdata" ""; back
for f in go.mod scripts/seeds.sh scripts/gate-plan.sh; do echo '# or //' >>$f; echo '// fix' >>internal/csi/a_test.go; commit "$f"; keeps "$f with it" ""; back; done
echo '// fix' >>internal/csi/a_test.go; chmod +x internal/csi/a_test.go; commit mode; keeps "a test file made executable" ""; back
git mv cmd/rock-solid/b_test.go cmd/rock-solid/c_test.go; commit rename; keeps "a renamed test file" "$all"; back
git rm -q cmd/rock-solid/b_test.go; commit gone; keeps "a deleted test file" "$all"; back
git mv cmd/rock-solid/b_test.go cmd/rock-solid/b.go; commit product; keeps "a test file that turns product code" ""; back
git rm -q internal/meta/a_test.go internal/meta/b_test.go; commit gone; keeps "a seeded package's last test files" ""; back
printf 'package meta\n\nvar Z = 1\n' >internal/meta/export_test.go; commit export; keeps "an export_test.go" "$cmd,$chunk,$store,$fs"; back
echo '// fix' >>internal/chunkstore/a_test.go; commit fix; keeps "a file that conformance and the plants run" "$cmd,$meta,$fs"; back
echo '// fix' >>internal/csi/a_test.go; commit fix
rest="$conform,$cmd,$chunk,$meta,$store,$fs"
keeps "a package of rest with no seeded test" "$rest"
echo internal/csi/a_test.go >"$T/changed"
got=$(scripts/gate-keep.sh --reached "$T/changed" | paste -s -d, -)
[ "$got" = internal/csi,internal/ops ] || fail "--reached a test file of internal/csi: $got"
seeded() {
	printf '%s\n' "${@:2}" >"$T/changed"
	got=$(scripts/gate-keep.sh --seeded "$T/changed" | paste -s -d, -)
	[ "$got" = "$1" ] || fail "--seeded ${*:2}: \"$got\", want \"$1\""
}
seeded "" internal/csi/a_test.go
seeded internal/meta internal/csi/a_test.go internal/meta/a_test.go
seeded all internal/csi/a.go internal/csi/a_test.go
seeded all docs/y.md
seeded all ""
mkdir _off; echo 'package off' >_off/x_test.go; echo '// fix' >>internal/csi/a_test.go; commit off; keeps "a _test.go of no package" ""; back
printf '#!/bin/bash\necho "packages with tests the change reaches: internal/csi" >>"$GITHUB_STEP_SUMMARY"; exit 1\n' >scripts/gate-plan.sh; seeded all internal/csi/a_test.go
printf '#!/bin/bash\necho "[]"\n' >scripts/gate-plan.sh; seeded all internal/csi/a_test.go; git checkout -q scripts/gate-plan.sh

# A read of another package's files that the planner can't follow: the reader runs again after any change, and lint names the line.
jobs() { echo "$1" >"$T/changed"; CHANGED_FILE=$T/changed scripts/gate-plan.sh --tests; }
quiet() { scripts/gate-plan.sh --unseen >"$T/out" 2>&1 || fail "$1: lint names $(cat "$T/out")"; }
reader=internal/fsclient/probe_test.go
unseen() {
	printf 'package fsclient\n\n%s\n' "$2" >$reader
	for f in internal/meta/a_test.go internal/meta/a.go; do [[ $(jobs $f) == *internal/fsclient* ]] || fail "$1: a change of $f leaves out the test that reads it"; done
	! scripts/gate-plan.sh --unseen >"$T/out" 2>&1 && grep -q "^  ${named:-$reader}:[0-9]*: " "$T/out" || fail "$1: lint does not name it: $(cat "$T/out")"
	rm $reader
}
for f in internal/meta/a_test.go internal/meta/a.go; do [[ $(jobs $f) != *internal/fsclient* ]] || fail "internal/fsclient reads internal/meta before it does"; done
quiet "a tree with no such read"
unseen "a Join of a variable" 'var p = filepath.Join("..", dir, "a_test.go")'
unseen "a walk of the folder above" 'var _ = filepath.WalkDir("..", nil)'
unseen "a walk of the root" 'var _ = filepath.WalkDir("../..", nil)'
unseen "a path from Getwd" 'func p() string { d, _ := os.Getwd(); return filepath.Join(filepath.Dir(d), "meta/a_test.go") }'
unseen "a path from the working directory" 'func p() string { d, _ := filepath.Abs("."); return filepath.Join(filepath.Dir(d), "meta/a_test.go") }'
unseen "a path from the source file" 'var _, file, _, _ = runtime.Caller(0)'
unseen "a path in back quotes" 'const p = `../meta/a_test.go`'
unseen "a path cut short" 'const p = "../me" + "ta/a_test.go"'
unseen "go test in the root" 'var c = exec.Command("sh", "-c", "cd ../.. && go test ./internal/meta")'
unseen "go test by import path" 'var c = exec.CommandContext(ctx, "go", "test",
	"example.com/m/internal/meta")'
unseen "a shell in the folder above" 'var c = exec.Command("sh", "-c", "cd .. && cat meta/a_test.go")'
unseen "a package found by import path" 'var p, _ = build.Import("example.com/m/internal/meta", "", 0)'
unseen "packages by import path" 'var c, _ = packages.Load(cfg, "example.com/m/internal/meta")'
echo 'const Path = "../meta/a_test.go"' >>internal/csi/a.go; named=internal/csi/a.go unseen "a path that an imported package holds" 'import _ "example.com/m/internal/csi"'; git checkout -q internal/csi/a.go
printf 'package fsclient\n\n// Not ".." or os.Getwd here.\nvar p = fmt.Sprintf("../%%s/a_test.go", dir)\n' >$reader; quiet "a path with a verb"
[[ $(jobs internal/meta/a_test.go) == *internal/fsclient* ]] || fail "a path with a verb is taken for a name"
echo 'package fsclient' >$reader; echo 'var up = name == ".."' >>internal/fsclient/a.go; quiet "the name of a parent folder"
echo 'var up = filepath.Join("..", dir)' >>internal/fsclient/a.go; ! scripts/gate-plan.sh --unseen 2>"$T/out" && grep -q '^  internal/fsclient/a.go:3: ' "$T/out" || fail "a read beside an excused line: $(cat "$T/out")"
back; git checkout -q .; rm $reader
# A tool runs in the root, where a path to another package has no "..".
mkdir -p tools/t
for l in 'filepath.WalkDir(".", nil)' 'os.ReadDir("internal/meta")' 'filepath.Glob("*/*/*_test.go")'; do
	printf 'package main\n\nvar _, _ = %s\n' "$l" >tools/t/main.go; ! scripts/gate-plan.sh --unseen 2>"$T/out" && grep -q '^  tools/t/main.go:3: ' "$T/out" || fail "a tool with $l: $(cat "$T/out")"
done
rm -r tools
echo 'cat internal/meta/a_test.go' >scripts/new.sh; ! scripts/gate-plan.sh --unseen 2>"$T/out" && grep -qx scripts/new.sh "$T/out" || fail "a script that reads a test file: $(cat "$T/out")"; rm scripts/new.sh
echo '// fix' >>internal/csi/a_test.go; commit fix

# A job counts by its own conclusion there, and a seeded test by all its parts over all its seeds.
cp "$gh/jobs/100" "$T/jobs"
edit() { jq --arg n "$1" --arg c "$2" '(.jobs[] | select(.name == $n)).conclusion = $c' "$T/jobs" >"$gh/jobs/100"; }
for c in cancelled skipped failure; do
	edit 'test (./internal/chunkstore#1/3)' $c; keeps "a test job $c there" "$conform,$cmd,$chunk,$meta,${store#*,},$fs"
	edit 'conform / traces (sweep 0-6)' $c; keeps "a trace job $c there" "${rest/conform sweep 0-6@100,/}"
	edit 'seeds (2.1 sys2)' $c; keeps "a seeds job $c there, with a part of a test" "$conform,$cmd,seeds internal/chunkstore TestStore@100,$store,$fs"
done
cp "$T/jobs" "$gh/jobs/100"
cp -R "$gh/log" "$T/log"
for e in 's/of 40 seeds/of 39 seeds/' 's/of 40 seeds/of 40 fresh seeds/' 's/part 1\/2 of 40/part 0\/2 of 40/' 's/Z ok \(.* of 40 \)/Z FAIL \1/'; do
	for f in "$T"/log/*; do sed "$e" "$f" >"$gh/log/${f##*/}"; done
	keeps "a seeded test whose log lines are changed by $e" "${rest/seeds internal\/chunkstore TestLong@100,/}"
done
cp "$T"/log/* "$gh/log/"

# Only a push of this repository to a gate/ branch, run before this one.
cp "$gh/runs/100" "$T/run"
for e in '.event = "workflow_dispatch"' '.head_branch = "try/x"' '.head_repository.id = 8' '.head_repository = null' '.head_repository = null | .repository = null' '.path = ".github/workflows/try.yml"'; do
	jq "$e" "$T/run" >"$gh/runs/100"; keeps "a run with $e" ""
done
cp "$T/run" "$gh/runs/100"
GITHUB_RUN_ID=100 keeps "the run itself" ""
EVENT=pull_request keeps "a pull request" ""
EVENT=workflow_dispatch keeps "a dispatched gate, which runs whole" ""
touch "$T/down"; keeps "GitHub not answering" ""; mv "$T/down" "$T/up"

# The gate's last job asks GitHub again.
keeps "again" "$rest"
good=$(jq -Rnc '[inputs]' "$T/d/kept")
check() { KEPT=${1-$good} scripts/gate-keep.sh --check >"$T/out" 2>&1; }
refused() { ! check "${2-$good}" || fail "--check takes $1: $(cat "$T/out")"; }
check || fail "--check of what passed: $(cat "$T/out")"
check '[]' && check '' || fail "--check of nothing left out"
for j in 'test (./internal/chunkstore#1/3)' 'conform / traces (plants slow)' 'seeds (2.1 sys2)'; do for c in cancelled skipped; do edit "$j" $c; refused "$j, $c"; done; done
cp "$T/jobs" "$gh/jobs/100"
jq '.head_branch = "try/x"' "$T/run" >"$gh/runs/100"; refused "a run of a try/ branch"; cp "$T/run" "$gh/runs/100"
refused "another commit" "${good//$P/$(git rev-parse HEAD)}"
refused "one job's pass for another" "$(jq -nc --arg p "$P" '["test\t./cmd/rock-solid\t\($p)\t100\ttest (rest)"]')"
refused "one trace job's pass for another" "$(jq -nc --arg p "$P" '["conform\tsweep 0-6\t\($p)\t100\tconform / traces (plants slow)"]')"
refused "a kind of its own" "$(jq -nc --arg p "$P" '["model\tm/ci.cfg\t\($p)\t100\ttest (rest)"]')"
refused "a line that names no job" "$(jq -nc --arg p "$P" '["seeds\tinternal/meta TestMeta\t\($p)\t100\t"]')"
touch "$T/down"; refused "what GitHub does not confirm"; mv "$T/down" "$T/up"
back

# Main moved under the fix: pages alone leave the passes, but one that the branch changes too, or a script, does not.
onto() {
	git checkout -q main
	echo "$2" >>"$1"
	commit "main: $1"
	git push -q origin main
	git checkout -q lane
	git rebase -q main
}
onto docs/operator/x.md first; keeps "a rebase over a page, with no fix" ""
unmoved() { git checkout -q -B main "$base"; git push -qf origin main; back; }
unmoved
echo '// fix' >>internal/meta/a_test.go; commit fix
onto docs/y.md more; keeps "a rebase over a page" "$cmd,$chunk,$store,$fs"
onto docs/operator/x.md more; keeps "a rebase over a page that cmd/rock-solid's tests read" "$chunk,$store,$fs"
at=$(git rev-parse HEAD)
echo mine >>docs/y.md; commit page; keeps "a page the fix changes" ""; git reset -q --hard "$at"
onto scripts/new.sh x; keeps "a rebase over a script" ""
unmoved; echo mine >>docs/y.md; commit page; ran 102 "$(git rev-parse HEAD)"; job 102 'test (./internal/chunkstore#1/3)' success
git revert --no-edit HEAD >/dev/null; echo '// fix' >>internal/csi/a_test.go; commit fix
keeps "a page the fix takes back" "$rest"
mv "$gh/runs/102" "$T/run102"
unmoved
git checkout -q --orphan alone "$P"; echo mine >>docs/y.md; commit alone; ran 103 "$(git rev-parse HEAD)"; job 103 'test (./internal/chunkstore#1/3)' success
back; echo '// fix' >>internal/csi/a_test.go; commit fix; keeps "a commit of another history, whose own pages nothing tells" "$rest"; rm "$gh/runs/103"
back

# A test the fix drops or renames is named, one that moved to another file of its package is not.
git mv internal/meta/b_test.go internal/meta/c_test.go; sed 's/TestA/TestRenamed/' internal/meta/a_test.go >"$T/x"; cat "$T/x" >internal/meta/a_test.go
printf 'package csi\n\nfunc TestMain(m *testing.M) {}\n\nfunc Testify(n int) {}\n' >internal/csi/b_test.go; commit drop; scripts/gate-keep.sh --find "$T/d"
[ "$(cat "$T/d/gone")" = "$(printf 'internal/csi\tTestB\t%s\t100\ninternal/meta\tTestA\t%s\t100' "$P" "$P")" ] || fail "the tests a fix drops: $(cat "$T/d/gone")"
[ "$(scripts/gate-keep.sh --gone HEAD "$P")" = $'internal/meta\tTestRenamed' ] || fail "the tests a fix adds: $(scripts/gate-keep.sh --gone HEAD "$P")"
back

# Two fixes in a row: each unit by the run it ran in, none by the run that left it out.
echo '// fix' >>internal/meta/a_test.go; commit one
ran 101 "$(git rev-parse HEAD)"
job 101 'test (rest)' success
job 101 'test (./cmd/rock-solid)' failure
job 101 'conform / traces (sweep 0-6)' success
job 101 'conform / traces (plants slow)' cancelled
job 101 'seeds (1.1)' success
ok internal/meta TestMeta 0/1 10
echo '// fix' >>cmd/rock-solid/a_test.go; commit two
keeps "a second fix" "conform sweep 0-6@101,$chunk,seeds internal/meta TestMeta@101,$store,$fs"

# A real fix on the real tree. Run 52105191963 of 71c23d645: cmd/rock-solid failed, which cancelled the other test jobs and the slow plants.
cd "$root"
p=71c23d645efb7cb37b891d7761a63c7018676467
fix=$(git rev-parse -q --verify "b78669871^{commit}") && git cat-file -e "$p^{commit}" || fail "no history to take the real fix from"
git worktree add -q --detach "$T/real" "$fix"
cd "$T/real"
for f in gate-plan.sh gate-changes.sh gate-keep.sh tidy.sh conform-paths; do cp "$root/scripts/$f" scripts/; done
export gh=$T/gh2
mkdir -p "$gh/runs" "$gh/jobs" "$gh/log"
ran 100 $p
# A test it renames is one more thing the plan has to say.
gone=$(sed -n 's/^func \(Test[A-Za-z0-9]*\)(t .*/\1/p' cmd/rock-solid/status_test.go | head -1)
sed "s/^func $gone(/func ${gone}Renamed(/" cmd/rock-solid/status_test.go >"$T/x"; cat "$T/x" >cmd/rock-solid/status_test.go; git -c core.hooksPath=/dev/null commit -qm rename cmd/rock-solid/status_test.go
for j in ./internal/chunkstore#{1,2,3}/3 ./cmd/rock-solid ./internal/fsclient#{1,2}/2 ./internal/disklog ./internal/node rest; do job 100 "test ($j)" cancelled; done
for j in 'sweep scripted' 'sweep 0-6' 'sweep 7-13' 'sweep 14-20' 'sweep 21-27' 'sweep 28-33' 'sweep 34-39' 'plants rest1' 'plants rest2' 'plants resend'; do job 100 "conform / traces ($j)" success; done
job 100 'conform / traces (plants slow)' cancelled
job 100 'seeds (1.1)' success
sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3 { print "2026-12-27T12:00:00.1Z ok " $1 " " $2 ": part 0/1 of " $3 " seeds from 77 in 9 s" }' >"$gh/log/$n"
scripts/gate-changes.sh "$T/d" "$fix~6" >"$T/kind"
grep -qx conform=true "$T/kind" || fail "the real fix's change has no conformance"
CODE=true CONFORM=true MAC_RUNNERS='' SYS2_LOAD=9 scripts/gate-changes.sh --jobs "$T/d" >"$T/lists" 2>"$T/err" || fail "the real fix's lists: $(tail -3 "$T/err")"
list() { sed -n "s/^$1=//p" "$T/lists"; }
got=$(list tests; { list seeds; list moreseeds; } | jq -sc '[.[][].units | split("\n")[] | split(" ")[0]] | unique'; list sweeps; list plants)
[ "$got" = '["./internal/chunkstore#1/3","./internal/chunkstore#2/3","./internal/chunkstore#3/3","./cmd/rock-solid","./internal/fsclient#1/2","./internal/fsclient#2/2","./internal/node","rest"]
["cmd/rock-solid"]
[]
[{"mode":"plants","part":"slow"}]' ] || fail "the real fix runs: $got"
grep -q "^left out: seeds internal/node [A-Za-z0-9]*, which passed at $p in run 100$" "$T/err" || fail "the plan does not say what it left out: $(head -3 "$T/err")"
grep -qE "^TEST GONE: cmd/rock-solid $gone, which (main has|the gate at $p had, run 100)$" "$T/err" && grep -q "^TEST GONE: cmd/rock-solid $gone, " "$GITHUB_STEP_SUMMARY" || fail "the plan does not say that a test is gone: $(grep GONE "$T/err")"
[ "$(list kept | jq length)" = "$(grep -c '^left out: ' "$T/err")" ] || fail "the gate job is told of other units than the plan left out"
cd "$root"
# Lint reads test files as text, so nothing excuses it, and the verdict comes after the check of what was left out.
[ -z "$(sed -n '/^  lint:$/,/^    steps:$/p' .github/workflows/gate.yml | grep -E '^    if:' || true)" ] || fail "gate.yml's lint job has a condition"
# The whole step, so that no if:, continue-on-error or "|| true" makes it one that can't fail.
[ "$(sed -n '/^  gate:$/,$p' .github/workflows/gate.yml | sed -n '/gate-keep[.]sh/,/gate-verdict[.]sh/p')" = '      - run: scripts/gate-keep.sh --check
        env:
          GH_TOKEN: ${{ github.token }}
          GH_REPO: ${{ github.repository }}
          KEPT: ${{ needs.changes.outputs.kept }}
      - run: scripts/gate-verdict.sh' ] || fail "gate.yml's gate job does not check what the plan left out"
echo "gate-keep-test: ok"
