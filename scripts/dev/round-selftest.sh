#!/bin/bash
# round-selftest.sh: round.sh in a scratch checkout, with tryrun.sh, boxrun.sh, gh, go and the ledger stubbed: which tests it takes and how it
# deals them, what it makes of each way a run ends, whose a failure is by its replay at main's tip, and when a round is recorded.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$T"' EXIT
export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/none RS_DEV_CLOUD='' GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
unset JOBS RUNNER TRY_SUFFIX SEEDS_RANGE SEEDS_SCALE
mkdir -p "$T/bin" "$HOME/.claude/bin" "$T/r/scripts"
fail=0
bad() { echo "FAIL round-selftest: $1"; sed 's/^/     /' "$T/out"; fail=1; }
says() { grep -qE -- "$2" "$T/out" || bad "$1: nothing says /$2/"; }
quiet() { ! grep -qE -- "$2" "$T/out" || bad "$1: it says /$2/"; }

git init -q --bare -b main "$T/origin"; git init -q -b main "$T/r"; cd "$T/r" || exit
cp -R "$here" scripts/dev
printf 'module example.com/m\n\ngo 1.24\ntoolchain go1.24.0\n' >go.mod
# TestTwin is a test of two packages. The list is the scratch repository's, the rest of seeds.sh the real one.
awk '/^tests="$/ { print; print "internal/a TestOne 100\ninternal/a TestTwin 100\ninternal/b TestTwin 100\ninternal/b TestLast 100"; skip = 1; next } skip && /^"$/ { skip = 0 } !skip' \
	"$here/../seeds.sh" >scripts/seeds.sh
printf 'internal/a\tTestOne\t3000\ninternal/a\tTestTwin\t2000\ninternal/b\tTestTwin\t2000\ninternal/b\tTestLast\t10\n' >scripts/seed-times.tsv
mkdir -p internal/a internal/b; echo 'package a' >internal/a/base.go; echo 'package b' >internal/b/base.go
cat >scripts/gate-changes.sh <<'S'
#!/bin/bash
git diff --name-only "$2" HEAD >"$1/changed"; : >"$1/seeds.diff"; grep -q '[.]go$' "$1/changed" && echo code=true || echo code=false; echo conform=false
S
cat >scripts/gate-plan.sh <<'S'
#!/bin/bash
[ ! -e "$T/noplan" ] || exit 1
[ "$1" != --tests ] || { echo "packages with tests the change reaches: $(sed 's|/[^/]*$||' "$CHANGED_FILE" | sort -u | paste -s -d' ' -)" >>"$GITHUB_STEP_SUMMARY"; echo '[]'; exit; }
[ "$*" = "--seeds 1 2" ] && grep -q . "$CHANGED_FILE" && cat "$T/plan"
S
# tryrun.sh: a line of $T/tried a call, then the next answer: $T/answer.N of the N-th call, else a pass; the log is $T/log.
cat >scripts/dev/tryrun.sh <<'S'
#!/bin/bash
echo "${JOBS:-} ${RUNNER:-} ${TRY_SUFFIX:-} $*" >>"$T/tried"; echo "$(basename "$PWD") $(git rev-parse HEAD)" >>"$T/at"
[ ! -e "$T/moves" ] || (cd "$T/r" && git commit -q --allow-empty -m moved)
n=$(grep -c . "$T/tried")
[ ! -e "$T/hangs" ] || { trap 'echo "$TRY_SUFFIX" >>"$T/stopped"; exit 130' TERM; echo >>"$T/hanging"; while :; do /bin/sleep 0.1; done; }
echo "tryrun: run 7$n on try/x-$TRY_SUFFIX at abc in $JOBS jobs on hosted: x" >&2
exit "$(cat "$T/answer.$n" 2>/dev/null || echo 0)"
S
printf '#!/bin/bash\npwd >>"$T/boxed"; git rev-parse HEAD >>"$T/boxed"\n[ ! -e "$T/boxlost" ] || exit 255\nexec "$@"\n' >scripts/dev/boxrun.sh
printf '#!/bin/bash\necho "$*" >>"$T/gh"\ncat "$T/log"\n' >"$T/bin/gh"
printf '#!/bin/bash\nexit 0\n' >"$T/bin/sleep"
# go test -c makes a test binary that does what $T/bin.TEST says; go test -run ... -seed N is main's replay, which does what $T/main.N says.
cat >"$T/bin/go" <<'S'
#!/bin/bash
if [ "$2" = -c ]; then
	printf '#!/bin/bash\nn=${2#^}; n=${n%%$}; echo "$PWD $*" >>"$T/bins"; [ ! -e "$T/bin.$n" ] || . "$T/bin.$n"\n' >"$4"; chmod +x "$4"; exit
fi
while [ "$1" != -seed ]; do shift; done
if [ "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" ]; then . "$T/main.$2"; else echo "$2" >>"$T/heads"; . "$T/head.$2"; fi
S
printf '#!/bin/bash\n[ "$1" != ls ] || { echo "capacity 4 cpu 13 GB"; exit; }\necho "$*" >>"$T/res"\nwhile [ "$1" != -- ]; do shift; done\nshift\nexec "$@"\n' >"$HOME/.claude/bin/res"
chmod +x "$T/bin/"* "$HOME/.claude/bin/res" scripts/*.sh scripts/dev/*.sh
export PATH=$T/bin:$PATH
git add -A; git commit -qm base; git remote add origin "$T/origin"; git push -q origin main
git checkout -qb lane/x; echo 'package a' >internal/a/a.go; git add -A; git commit -qm 'a change'
main=$(git rev-parse origin/main) head=$(git rev-parse HEAD) passes=$T/state/runs/pregate/lane-x.tsv
plan() { printf '[{"units": "internal/a TestOne 0/2 77\\ninternal/a TestOne 1/2 77\\ninternal/a TestTwin 0/1"}]\n[{"units": "internal/b TestTwin 0/1 77\\ninternal/b TestLast 0/1"}]\n' >"$T/plan"; }
plan
rc=0 R=2147483900
round() { rm -f "$T/tried" "$T/at" "$T/res" "$T/gh" "$T/boxed" "$T/bins" "$T/heads"; rc=0; scripts/dev/round.sh "$@" >"$T/out" 2>&1 || rc=$?; rm -f "$T"/answer.*; }
# recorded: the ledger's passes, "round commit range scale"; owes: what it holds of the rest, "package:test seeds seed"; both forget it.
recorded() { awk '$1 == "round" { print $1, $2, $4, $5 }' "$passes" 2>/dev/null | paste -s -d, -; rm -f "$passes"; }
owes() { awk -F'\t' '$1 == "round-owes" { print $6, $7, $8 }' "$passes" 2>/dev/null | paste -s -d, -; }
# log JOB... : the run's log as gh prints it, each argument a job's output.
log() { local j=0 l; : >"$T/log"; for l; do printf '%b\n' "$l" | sed $'s/^/try ('$j$')\tRun x\t2026-12-24T00:00:00.1Z /' >>"$T/log"; j=$((j + 1)); done; }
end='part 0/1 of 9 seeds in 3 s'
replay() { echo "    seeds.go:70: replay: go test ./internal/$1 -run '^$2\$' -seed $3 -seeds.first=5"; }
# broke TEST SEED WHAT: a failing seed's output.
broke() { printf -- '--- FAIL: %s (0.1s)\n    x_test.go:31: %s\n%s\n' "$2" "$4" "$(replay "$1" "$2" "$3")"; }

# What it takes and how it deals it: a test of a package the change touches (stage 1 of the gate's plan) for 600 s or --scale times its count,
# whichever is more, one of a package it reaches --scale times its count; a name of two packages is two tests.
echo 'internal/a	TestOne	100
internal/a	TestTwin	2000
internal/b	TestTwin	2000
internal/b	TestLast	10' >scripts/seed-times.tsv; git commit -qam 'faster'; head=$(git rev-parse HEAD)
round --dry; [ $rc = 0 ] || bad "--dry: exit $rc"
says "the plan" "^round: 4 seeded tests at .* scale 2, 1 groups on hosted$"; says "the floor" '^round: 2 of them of packages the change touches, each for at least 600 s$'
says "the seeds" ': internal/a:TestTwin=200 internal/b:TestTwin=200 internal/a:TestOne=600 internal/b:TestLast=200$'; says "the size" '^round: 1200 seeds in 2 jobs, about 72 job-minutes$'
[ ! -e "$T/tried" ] && [ ! -e "$passes" ] || bad "--dry ran or recorded something"
drawn=$(sed -n 's/.*SEEDS_RANGE=\([0-9]*\) .*/\1/p' "$T/out")
((drawn >= 1 << 31 && drawn < (1 << 31) + (1 << 20))) || bad "the range drawn is $drawn"
round --dry; [ "$(sed -n 's/.*SEEDS_RANGE=\([0-9]*\) .*/\1/p' "$T/out")" != "$drawn" ] || bad "two rounds drew one range"
# 40 fast tests of a touched package want 24,000 s and 8,000 of the others leave room; with 95,000 s of others there is none.
cp scripts/seeds.sh "$T/seeds.kept"
awk '/^tests="$/ { print; for (i = 1; i <= 40; i++) print "internal/a TestFast" i " 100"; for (i = 1; i <= 19; i++) print "internal/b TestSlow" i " 100"; next } { print }' "$T/seeds.kept" >scripts/seeds.sh
{ for i in $(seq 40); do printf 'internal/a\tTestFast%s\t1\n' "$i"; done; for i in $(seq 19); do printf 'internal/b\tTestSlow%s\t2500\n' "$i"; done; } >scripts/seed-times.tsv
units() { for i in $(seq "$3"); do printf '%s Test%s%s 0/1\\n' "$1" "$2" "$i"; done; }
printf '[{"units": "%s"}]\n[{"units": "%s"}]\n' "$(units internal/a Fast 40)" "$(units internal/b Slow 19)" >"$T/plan"
git commit -qam many; round --dry; says "the floor cut to the round's cap" '40 of them .* at least 150 s, cut from 600 s to stay within about 18 jobs$'; says "its seeds" 'TestFast1=15000( |$)'
printf '[{"units": "%s"}]\n[{"units": "%s"}]\n' "$(units internal/a Fast 40)" "$(units internal/b Slow 4)" >"$T/plan"
round --dry; says "a floor with room" 'at least 600 s$'; git reset -q --hard "$head"; plan
round --dry --scale 5; says "two groups" '^  group 1: .* in 2 jobs: internal/a:TestTwin=500 internal/a:TestOne=600$'; says "two groups" '^  group 2: .* in 2 jobs: internal/b:TestTwin=500 internal/b:TestLast=500$'
round --dry --scale 9; [ $rc = 2 ] || bad "a test past its hour: exit $rc"; says "the largest scale" 'at --scale 9 TestTwin alone .*: --scale 8 at most'
round --dry TestLast; says "a short group" 'in 1 jobs: internal/b:TestLast=200$'
round TestNone; [ $rc = 2 ] || bad "a test not in the list: exit $rc"
for a in "--scale 0" "--range x" "--on lap" internal/a; do round $a; [ $rc = 2 ] || bad "$a is taken: exit $rc"; done
touch "$T/noplan"; round; rm "$T/noplan"; [ $rc = 1 ] && [ ! -e "$T/tried" ] || bad "no plan: exit $rc, or something ran"

# A round that passes is recorded with its range and scale; its groups run side by side under names of their own, all at the commit it began
# at, though the branch moves on, in a folder of the worktree's name.
touch "$T/moves"; round --range $R --scale 5; rm "$T/moves"; [ $rc = 0 ] || bad "a round that passes: exit $rc"
with="SEEDS_RANGE=$R SEEDS_PAST=10 KEEP_GOING=1 TIMEOUT=50m scripts/seeds.sh"
[ "$(sort "$T/tried")" = "2 hosted r1 $with internal/a:TestTwin=500 internal/a:TestOne=600
2 hosted r2 $with internal/b:TestTwin=500 internal/b:TestLast=500" ] || { cat "$T/tried"; bad "the groups' commands"; }
[ "$(sort -u "$T/at")" = "r $head" ] || bad "a group ran at another commit"
[ "$(recorded)" = "round $head $R 5" ] || bad "a round that passed is not recorded"; git reset -q --hard "$head"
round TestLast; [ $rc = 0 ] && [ -z "$(recorded)" ] || bad "tests named by hand count as a round"
round --range $R --scale 1; [ $rc = 0 ] && [ -z "$(recorded)" ] || bad "a round of scale 1 is recorded: exit $rc"; says "why" 'not recorded: --scale 1 is less than 2'
for a in 5 4294967296; do round --range $a; [ $rc = 0 ] && [ -z "$(recorded)" ] || bad "range $a is recorded: exit $rc"; says "why" "not recorded: range $a is outside"; done
sed '/failed and named no seed/d' scripts/seeds.sh >"$T/older"; cat "$T/older" >scripts/seeds.sh; git commit -qam older; round; [ $rc = 2 ] && [ ! -e "$T/tried" ] || bad "a tree with an older seeds.sh: exit $rc"
says "why" 'is older than this script'; git reset -q --hard "$head"

# A failing seed is main's when main's tip fails the test too and says the same but for the numbers, the change's when main passes it, fails
# otherwise or cannot run it.
main_() { printf 'cat <<"E"\n%s\nE\nexit 1\n' "$(broke a TestOne "$1" "$2")" >"$T/main.$1"; }
main_ 501 'seed 501: 7 of 12 writes lost'; echo 'echo ok' >"$T/main.502"; echo 'echo "ok x [no tests to run]"' >"$T/main.503"; echo 'echo "build failed"; exit 1' >"$T/main.504"; main_ 505 'seed 505: a read of old bytes'
one="$(broke a TestOne 501 'seed 501: 3 of 12 writes lost')"
echo 1 >"$T/answer.1"; log "    x_test.go:9: an earlier seed's line\n$one\nFAIL internal/a TestOne over part 0/3 of 600 seeds\nok internal/a TestTwin: part 0/3 of 9 seeds in 1 s\npart 0/3 of 9 seeds in 3 s" "$end" "$end"; round --range $R
[ $rc = 0 ] && [ "$(recorded)" = "round $head $R 2" ] || bad "main's own failure stops the round: exit $rc"
says "main's bug" "^FAIL internal/a TestOne seed 501: main's tip fails it too: main's"; says "its replay" "^     go test ./internal/a -run '\^TestOne\\$' -seed 501 -seeds.first=5$"
[ "$(sed -n 2p "$T/boxed")" = "$main" ] && [ "$(head -1 "$T/boxed")" != "$PWD" ] || bad "the replay did not run at main's tip"
[ "$(git worktree list | grep -c .)" = 1 ] || bad "a worktree is left"
echo 1 >"$T/answer.1"; log "$one\n$(broke b TestTwin 502 gone)\nFAIL internal/a TestOne over 600 seeds\nFAIL internal/b TestTwin over 200 seeds\n$end" \
	"$(broke a TestOne 503 x)\n$(broke a TestOne 504 x)\n$(broke a TestOne 505 'seed 505: 1 write lost')\nFAIL internal/a TestOne over 600 seeds\n$end" "$end"; round --range $R
[ $rc = 1 ] || bad "a failure of the change: exit $rc"
says "the change's" "^FAIL internal/b TestTwin seed 502: main's tip passes it: the change's, or main fixed it|^FAIL internal/b TestTwin seed 502: main's tip passes it: the change's$"
says "a test main lacks" "seed 503: main's tip cannot run it: the change's"; says "a build main fails" "seed 504: main's tip cannot run it"
says "another failure at main" "seed 505: main's tip fails it otherwise: the change's$"; says "its message here" 'here: x_test.go:N: seed N: N write lost$'; says "and there" 'main: x_test.go:N: seed N: a read of old bytes$'
says "the count" "SEEDS_RANGE=$R scale 2: 4 failures of the change's own, 1 of main's, 0 groups not"; says "again" "the same seeds again: .*round.sh --scale 2 --range $R$"
[ "$(owes)" = "internal/b:TestTwin 200 502,internal/a:TestOne 600 503,internal/a:TestOne 600 504,internal/a:TestOne 600 505" ] || bad "what the failed round leaves: $(owes)"
[ "$(awk '$1 == "round-failed" { print $2, $4, $5 }' "$passes")" = "$head $R 2" ] && [ -z "$(recorded)" ] || bad "a failed round is not written, or as a pass"
# A panic, and a subtest's failure, whose message comes after the replay line.
printf 'printf -- "--- FAIL: TestOne (0s)\\n%%s\\npanic: index 9 of 3\\n" "%s"; exit 2\n' "$(replay a TestOne 506 | sed 's/\$/\\$/g')" >"$T/main.506"
echo 1 >"$T/answer.1"; log "--- FAIL: TestOne (0s)\n$(replay a TestOne 506)\npanic: index 8 of 2\nFAIL internal/a TestOne over 600 seeds\n$end" "$end" "$end"; round; [ $rc = 0 ] && [ -n "$(recorded)" ] || bad "one panic at both: exit $rc"
echo 1 >"$T/answer.1"; log "--- FAIL: TestOne (0s)\n$(replay a TestOne 506)\npanic: nil map\nFAIL internal/a TestOne over 600 seeds\n$end" "$end" "$end"; round; [ $rc = 1 ] && [ -z "$(recorded)" ] || bad "another panic than main's: exit $rc"
touch "$T/boxlost"; echo 1 >"$T/answer.1"; log "$one\nFAIL internal/a TestOne over 600 seeds\n$end" "$end" "$end"; round; rm "$T/boxlost"
[ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a failure nobody judged: exit $rc, or recorded"; says "not judged" 'seed 501: NOT JUDGED'
# A failure that names no seed is the change's, also beside a seed main fails too, in the same job or another.
for l in "FAIL internal/a TestTwin over 200 seeds" "$one\ninternal/a TestOne: process 2 of 4 failed and named no seed\nFAIL internal/a TestOne over 600 seeds" "FAIL internal/a TestOne over 600 seeds"; do
	echo 1 >"$T/answer.1"; log "$l\n$end" "$one\nFAIL internal/a TestOne over 600 seeds\n$end" "$end"; round
	[ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a failure with no seed: exit $rc, or recorded: $l"; says "no seed" 'a process of it failed and named no seed'
done
# Seeds left unrun behind main's failures: up to a tenth of a test's is a round, more is none, and either is printed.
for n in "20 20 0" "20 41 1"; do
	set -- $n; echo 1 >"$T/answer.1"
	log "$one\ninternal/a TestOne: left $1 of 600 seeds unrun after 10 failures\nFAIL internal/a TestOne over 600 seeds\n$end" "$one\ninternal/a TestOne: left $2 of 600 seeds unrun after 10 failures\nFAIL internal/a TestOne over 600 seeds\n$end" "$end"; round
	[ $rc = "$3" ] || bad "$n of 600 seeds unrun: exit $rc"; says "how many" "^LEFT internal/a TestOne: $(($1 + $2)) of its 600 seeds unrun"
	[ -z "$(owes)" ] && [ "$3" = "$([ -n "$(recorded)" ] && echo 0 || echo 1)" ] || bad "$n of 600 seeds unrun: recorded wrong"
done
# A job cut short, or a run with no result three times, is no pass; one run again is. Each group is judged by itself.
echo 1 >"$T/answer.1"; log "$one\nFAIL internal/a TestOne over 600 seeds\n$end" "ok internal/a TestOne: 9 seeds in 3 s"; round
[ $rc = 1 ] && [ -z "$(owes)" ] && [ -z "$(recorded)" ] || bad "a job cut short: exit $rc, or recorded"; says "cut short" '^LOST group 1 did not run every test to its end: '; says "what it did find" 'TestOne seed 501: main'
echo 1 >"$T/answer.1"; log "$end" "$end" "$end"; round; [ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a failed run that names nothing: exit $rc, or recorded"
cp "$T/bin/gh" "$T/gh.kept"; printf '#!/bin/bash\ncase "$*" in *71*) cat "$T/log" ;; *) sed "s/^/try (0)\tRun x\tZ /" "$T/log2" ;; esac\n' >"$T/bin/gh"; printf '%s\n%s\n%s\n' "$end" "$end" "$end" >"$T/log2"
RS_DEV_CLOUD=1; export RS_DEV_CLOUD; echo 1 >"$T/answer.1"; echo 1 >"$T/answer.2"; log "$one\nFAIL internal/a TestOne over 600 seeds\n$end" "$end" "$end"; round --scale 5
[ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a group that names nothing beside one of main's failures: exit $rc, or recorded"; says "which" '^LOST group 2 failed and its log names no test'
mv "$T/gh.kept" "$T/bin/gh"; export RS_DEV_CLOUD=''
for n in 1 2 3; do echo 255 >"$T/answer.$n"; done; round; [ $rc = 1 ] && [ "$(grep -c . "$T/tried")" = 3 ] && [ -z "$(recorded)" ] || bad "a run lost three times: exit $rc"
for n in 1 2; do echo 255 >"$T/answer.$n"; done; round; [ $rc = 0 ] && [ -n "$(recorded)" ] || bad "a run lost twice and then passed: exit $rc"
# A round that is stopped stops the runs it placed, which cancel theirs at GitHub, starts none of them again and records nothing.
touch "$T/hangs"; rm -f "$T/tried"; scripts/dev/round.sh --scale 5 >"$T/out" 2>&1 & pid=$!
until [ "$(grep -c '' "$T/hanging" 2>/dev/null)" = 2 ]; do /bin/sleep 0.1; done; kill $pid; wait $pid; rc=$?; rm "$T/hangs"
[ $rc = 130 ] && [ "$(sort "$T/stopped" | paste -s -d' ' -)" = "r1 r2" ] && [ "$(grep -c . "$T/tried")" = 2 ] && [ -z "$(recorded)" ] || bad "a stopped round: exit $rc, stopped $(cat "$T/stopped"), or it is recorded"
[ "$(git worktree list | grep -c .)" = 1 ] || bad "a stopped round leaves its worktree"
# On a cloud machine the groups go one after another under one name, as its branches stay.
RS_DEV_CLOUD=1 round --scale 5; [ "$(cut -d' ' -f3 "$T/tried" | paste -s -d' ' -)" = "r1 r1" ] || bad "a cloud machine's groups"; recorded >/dev/null

# What a round found is run first by the next, of this commit or a later one, until it passes: no other seeds hide it.
echo 1 >"$T/answer.1"; log "$(broke b TestTwin 502 gone)\nFAIL internal/b TestTwin over 200 seeds\n$end" "FAIL internal/b TestLast over 200 seeds\n$end" "$end"; round --range $R; [ $rc = 1 ] || bad "a failed round: exit $rc"
printf 'cat <<"E"\n%s\nE\nexit 1\n' "$(broke b TestTwin 502 gone)" >"$T/head.502"
round; [ $rc = 1 ] && [ ! -e "$T/tried" ] && [ "$(cat "$T/heads")" = 502 ] || bad "the same commit again: exit $rc, or it ran other seeds"; says "why" 'nothing else run: 1 seeds of an earlier round still fail'
git commit -q --allow-empty -m 'no fix'; round; [ $rc = 1 ] && [ ! -e "$T/tried" ] || bad "a later commit with no fix: exit $rc"
git checkout -qb lane/y; git commit -q --allow-empty -m other; round; [ $rc = 0 ] && [ -z "$(cat "$T/heads" 2>/dev/null)" ] || bad "another lane pays for this one: exit $rc"; git checkout -q lane/x; git branch -qD lane/y
echo 'echo ok' >"$T/head.502"; round --dry; says "a dry run says what comes first" "^  go test ./internal/b -run '\^TestTwin\\$' -seed 502"
round; [ $rc = 0 ] && [ "$(cat "$T/heads")" = 502 ] || bad "a fixed seed: exit $rc, or it was not run"; says "a failure of no seed, over its range" ", again over range $R: internal/b:TestLast=200$"
grep -q "SEEDS_RANGE=$R .* internal/b:TestLast=200$" "$T/tried" || bad "the test that named no seed did not run over its range"
round; [ $rc = 0 ] && [ ! -e "$T/heads" ] || bad "what a recorded round ran is run again: exit $rc"; recorded >/dev/null
git reset -q --hard "$head"
# Another branch at the commit it failed at runs it too; main failing it by now settles it.
printf 'round-owes\t%s\t1\t%s\t2\tinternal/a:TestOne\t600\t501\t%s\n' "$head" "$R" "$(replay a TestOne 501 | sed 's/.*replay: //')" >"$T/state/runs/pregate/else.tsv"
printf 'cat <<"E"\n%s\nE\nexit 1\n' "$one" >"$T/head.501"; round; [ $rc = 0 ] && [ "$(cat "$T/heads")" = 501 ] || bad "another branch's failure at this commit: exit $rc"; says "main's by now" "seed 501: main's tip fails it too"
rm "$T/state/runs/pregate/else.tsv"; recorded >/dev/null

# After a recorded round, a fix of test files alone runs the seeded tests of their packages, by the whole round alone, which a "round-part" names.
cp "$here/../gate-keep.sh" scripts/
part() { awk '$1 == "round" || $1 == "round-part" { print $1, $2, $6 }' "$passes" 2>/dev/null | tail -1; }
tested() { [ ! -e "$T/tried" ] || grep -o 'internal/[a-z]:Test[A-Za-z]*' "$T/tried" | sort | paste -s -d, -; }
git add -A; git commit -qm keep; from=$(git rev-parse HEAD); mkdir -p internal/c; printf 'round\t%s\t1\t%s\t2\n' "$from" $R >"$passes"
echo 'package b' >internal/b/x_test.go; git add -A; git commit -qm 'fix a test'; one_=$(git rev-parse HEAD); round
[ $rc = 0 ] && [ "$(tested)" = internal/b:TestLast,internal/b:TestTwin ] && [ "$(part)" = "round-part $one_ $from" ] || bad "a fix of a test file: exit $rc, ran $(tested), recorded $(part)"
says "what holds" "^round: only test files differ from ${from:0:9}, whose round holds for all but the seeded tests of: internal/b$"
echo 'package c' >internal/c/x_test.go; git add -A; git commit -qm 'fix another'; round
[ "$(tested)" = internal/b:TestLast,internal/b:TestTwin ] && [ "$(part)" = "round-part $(git rev-parse HEAD) $from" ] || bad "a second fix: ran $(tested), recorded $(part)"
git reset -q --hard "$from"; mkdir -p internal/c; echo 'package c' >internal/c/x_test.go; git add -A; git commit -qm 'no seeded test'; round
[ $rc = 0 ] && [ -z "$(tested)" ] && [ "$(part)" = "round-part $(git rev-parse HEAD) $from" ] || bad "a fix that no seeded test reads: exit $rc, ran $(tested), recorded $(part)"
all=internal/a:TestOne,internal/a:TestTwin,internal/b:TestLast,internal/b:TestTwin
echo '// more' >>internal/a/base.go; git commit -qam 'product too'; round; [ "$(tested)" = $all ] && [ "$(part)" = "round $(git rev-parse HEAD) " ] || bad "product code beside it: ran $(tested), recorded $(part)"
git reset -q --hard "$one_"; printf 'round-part\t%s\t1\t%s\t2\t%s\n' "$from" $R "$main" >"$passes"; round; [ "$(tested)" = $all ] || bad "a part of a round is taken for a whole one: ran $(tested)"
printf 'round\t%s\t1\t%s\t2\nround-owes\t%s\t1\t%s\t2\tinternal/b:TestGone\t9\t5\tgo test\n' "$from" $R "$from" $R >"$passes"; round; [ "$(tested)" = $all ] || bad "a round from before a failed one is taken: ran $(tested)"
git reset -q --hard "$from"; printf '#!/bin/bash\nexit 1\n' >scripts/gate-keep.sh; git commit -qam 'no answer'; printf 'round\t%s\t1\t%s\t2\n' "$(git rev-parse HEAD)" $R >"$passes"
echo 'package b' >internal/b/x_test.go; git add -A; git commit -qm 'fix a test'; round; [ "$(tested)" = $all ] || bad "gate-keep.sh failing leaves seeds out: ran $(tested)"
rm -f "$passes"; git reset -q --hard "$head"

# On this machine: seeds.sh itself at the commit, in its ledger, past a failing seed and on, whatever the caller's environment holds; a process
# that dies names its test. A test named with its package is that package's alone.
rm -f "$T/bins"; scripts/seeds.sh internal/b:TestTwin=8 >"$T/out" 2>&1 || bad "a test named with its package"; says "one package" '^ok internal/b TestTwin: 8 seeds'; quiet "the other" 'internal/a TestTwin'
! scripts/seeds.sh internal/a:TestLast >"$T/out" 2>&1 && ! scripts/seeds.sh TestLast=x >"$T/out" 2>&1 || bad "a test its package lacks, or a count that is none, is taken"
# TestOne's 600 seeds from K are 150 a process: the last one's fail at 3 seeds, and the rest of it runs after each.
K=$((R * 100)); for s in $((K + 450)) $((K + 460)) $((K + 599)); do main_ $s "seed $s: 1 of 12 writes lost"; done
cat >"$T/bin.TestOne" <<S
last=\${@: -1}; first=\$(sed 's/.*-seeds.first \([0-9]*\).*/\1/' <<<"\$*")
case \$last in 3/4) s=$((K + 450)) ;; $((K + 451))) s=$((K + 460)) ;; $((K + 461))) s=$((K + 599)) ;; *) exit 0 ;; esac
printf -- '--- FAIL: TestOne (0s)\n    x_test.go:31: seed %s: 1 of 12 writes lost\n    seeds.go:70: replay: go test ./internal/a -run '"'"'^TestOne\$'"'"' -seed %s\n' \$s \$s; exit 1
S
echo 'file edited since' >scripts/seed-times.tsv; round --on mac; [ $rc = 2 ] || bad "uncommitted changes: exit $rc"; git checkout -q scripts/seed-times.tsv
SEEDS=1 SHARDS=50 SHARD=1 TIMEOUT=1s round --on mac --range $R; [ $rc = 0 ] && [ "$(recorded)" = "round $head $R 2" ] || bad "a round on this machine: exit $rc"
[ "$(grep -c "^FAIL internal/a TestOne seed .*: main's tip fails it too" "$T/out")" = 3 ] || bad "not every failing seed of a process found"
grep -q -- "-seeds 138 -seeds.first $((K + 461))$" "$T/bins" || grep -q -- "-seeds 139 -seeds.first $((K + 461))$" "$T/bins" || bad "the rest of a stopped part did not run"
[ ! -e "$T/tried" ] && [ ! -e "$T/boxed" ] || bad "--on mac went to another machine"
[ "$(grep -c '^run --cpu 4 --mem 6 ' "$T/res")" = 2 ] || bad "the round and its replay are not both booked"
[ "$(grep -c -- "-seeds [26]00 -seeds.first $K -seeds.shard ./4$" "$T/bins")" = 16 ] && ! grep -q "^$PWD/" "$T/bins" || bad "not 4 processes a test at its range, away from the worktree"
for dies in '$$' '$PPID'; do # a test's process, and the shell that waits for it
echo "case \${@: -1} in 1/4) printf -- '%s\n' '$(sed "s/'/'\\\\''/g" <<<"$one")'; exit 1 ;; 2/4) kill -9 $dies ;; esac" >"$T/bin.TestOne"
round --on mac; [ $rc = 1 ] && [ "$(owes)" = "internal/a:TestOne 600 -" ] || bad "a killed process beside a seed main fails too: exit $rc, owes $(owes)"
[ -z "$(recorded)" ] || bad "a killed process is recorded"; says "a killed process" '^FAIL internal/a TestOne: a process of it failed and named no seed'
done
echo "printf -- '%s\n' '$(sed "s/'/'\\\\''/g" <<<"$one")'; exit 1" >"$T/bin.TestOne"; round --on mac; [ $rc = 1 ] && [ -z "$(owes)" ] && [ -z "$(recorded)" ] || bad "a seed of no part of its process: exit $rc"
says "nothing said of where it stopped" '^LEFT internal/a TestOne: 600 of its 600 seeds unrun'; rm "$T/bin.TestOne"

# A change of documents, or of code no seeded test holds, has nothing to run, which is a round.
printf '[]\n[]\n' >"$T/plan"; round; [ $rc = 0 ] && [ "$(recorded | cut -d' ' -f1,2)" = "round $head" ] || bad "code that no seeded test reaches: exit $rc"; says "why" 'reaches no seeded test$'
git checkout -q main; round; says "main itself" 'no change from main'; [ -z "$(recorded)" ] || bad "main is recorded"
[ $fail = 0 ] || exit 1
echo "round-selftest: ok"
