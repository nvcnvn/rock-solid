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
grep -q . "$CHANGED_FILE" && cat "$T/plan"
S
# tryrun.sh: a line of $T/tried a call, then the next answer: $T/answer.N of the N-th call, else a pass; the log is $T/log.
cat >scripts/dev/tryrun.sh <<'S'
#!/bin/bash
echo "${JOBS:-} ${RUNNER:-} ${TRY_SUFFIX:-} $*" >>"$T/tried"
n=$(grep -c . "$T/tried")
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
. "$T/main.$2"
S
printf '#!/bin/bash\n[ "$1" != ls ] || { echo "capacity 4 cpu 13 GB"; exit; }\necho "$*" >>"$T/res"\nwhile [ "$1" != -- ]; do shift; done\nshift\nexec "$@"\n' >"$HOME/.claude/bin/res"
chmod +x "$T/bin/"* "$HOME/.claude/bin/res" scripts/*.sh scripts/dev/*.sh
export PATH=$T/bin:$PATH
git add -A; git commit -qm base; git remote add origin "$T/origin"; git push -q origin main
git checkout -qb lane/x; echo 'package a' >internal/a/a.go; git add -A; git commit -qm 'a change'
main=$(git rev-parse origin/main) head=$(git rev-parse HEAD) passes=$T/state/runs/pregate/lane-x.tsv
printf '[{"units": "internal/a TestOne 0/2 77\\ninternal/a TestOne 1/2 77\\ninternal/a TestTwin 0/1"}, {"units": "internal/b TestTwin 0/1 77\\ninternal/b TestLast 0/1"}]' >"$T/plan"
rc=0
round() { rm -f "$T/tried" "$T/res" "$T/gh" "$T/boxed" "$T/bins"; rc=0; scripts/dev/round.sh "$@" >"$T/out" 2>&1 || rc=$?; rm -f "$T"/answer.*; }
recorded() { cut -f1,2,4,5 "$passes" 2>/dev/null | tr '\t' ' ' | paste -s -d, -; rm -f "$passes"; }
# log JOB... : the run's log as gh prints it, each argument a job's output.
log() { local j=0 l; : >"$T/log"; for l; do printf '%b\n' "$l" | sed $'s/^/try ('$j$')\tRun x\t2026-12-24T00:00:00.1Z /' >>"$T/log"; j=$((j + 1)); done; }
end='part 0/1 of 9 seeds in 3 s'
replay() { echo "    x_test.go:3: replay: go test ./internal/$1 -run '^$2\$' -seed $3 -seeds.first=5"; }

# What it takes and how it deals it: a name of two packages once, with the seconds of both; at scale 6, 24,000 of the most a group takes too.
round --dry; [ $rc = 0 ] || bad "--dry: exit $rc"
says "the plan" "^round: 4 seeded tests at .* SEEDS_SCALE=2, 1 groups on hosted$"; says "one name, once" 'in 3 jobs: TestTwin TestOne TestLast$'
[ ! -e "$T/tried" ] && [ -z "$(recorded)" ] || bad "--dry ran or recorded something"
drawn=$(sed -n 's/.*SEEDS_RANGE=\([0-9]*\) .*/\1/p' "$T/out")
((drawn >= 1 << 31 && drawn < (1 << 31) + (1 << 20))) || bad "the range drawn is $drawn"
round --dry; [ "$(sed -n 's/.*SEEDS_RANGE=\([0-9]*\) .*/\1/p' "$T/out")" != "$drawn" ] || bad "two rounds drew one range"
round --dry --scale 4; says "two groups" '^  group 1: .* in 3 jobs: TestTwin$'; says "two groups" '^  group 2: .* in 3 jobs: TestOne TestLast$'
round --dry --scale 5; [ $rc = 2 ] || bad "a test past its hour: exit $rc"; says "the largest scale" 'at --scale 5 TestTwin alone .*: --scale 4 at most'
round --dry TestLast; says "a short group" 'in 1 jobs: TestLast$'
round TestNone; [ $rc = 2 ] || bad "a test not in the list: exit $rc"
for a in "--scale 0" "--range x" "--on lap" internal/a; do round $a; [ $rc = 2 ] || bad "$a is taken: exit $rc"; done
touch "$T/noplan"; round; rm "$T/noplan"; [ $rc = 1 ] && [ ! -e "$T/tried" ] || bad "no plan: exit $rc, or something ran"

# A round that passes is recorded with its range and scale; its groups run side by side under names of their own.
round --range 900 --scale 4; [ $rc = 0 ] || bad "a round that passes: exit $rc"
[ "$(sort "$T/tried")" = "3 hosted r1 SEEDS_SCALE=4 SEEDS_RANGE=900 KEEP_GOING=1 scripts/seeds.sh TestTwin
3 hosted r2 SEEDS_SCALE=4 SEEDS_RANGE=900 KEEP_GOING=1 scripts/seeds.sh TestOne TestLast" ] || { cat "$T/tried"; bad "the groups' commands"; }
[ "$(recorded)" = "round $head 900 4" ] || bad "a round that passed is not recorded"
round TestLast; [ $rc = 0 ] && [ -z "$(recorded)" ] || bad "tests named by hand count as a round"

# A failing seed is main's when main's tip fails the test too, the change's when main passes it or cannot run it.
echo 'echo "--- FAIL: TestOne (0.1s)"; exit 1' >"$T/main.501"; echo 'echo ok' >"$T/main.502"; echo 'echo "ok x [no tests to run]"' >"$T/main.503"; echo 'echo "build failed"; exit 1' >"$T/main.504"
one=$(replay a TestOne 501)
echo 1 >"$T/answer.1"; log "$one\nFAIL internal/a TestOne over part 0/3 of 200 seeds\nok internal/a TestTwin: part 0/3 of 9 seeds in 1 s\npart 0/3 of 9 seeds in 3 s" "$end" "$end"; round --range 900
[ $rc = 0 ] && [ "$(recorded)" = "round $head 900 2" ] || bad "main's own failure stops the round: exit $rc"
says "main's bug" "^FAIL internal/a TestOne seed 501: main's tip fails it too"; says "its replay" "^     go test ./internal/a -run '\^TestOne\\$' -seed 501 -seeds.first=5$"
[ "$(sed -n 2p "$T/boxed")" = "$main" ] && [ "$(head -1 "$T/boxed")" != "$PWD" ] || bad "the replay did not run at main's tip"
[ "$(git worktree list | grep -c .)" = 1 ] || bad "a worktree is left"
echo 1 >"$T/answer.1"; log "$one\n$(replay b TestTwin 502)\nFAIL internal/a TestOne over 200 seeds\nFAIL internal/b TestTwin over 200 seeds\n$end" "$(replay a TestOne 503)\n$(replay a TestOne 504)\nFAIL internal/a TestOne over 200 seeds\n$end" "$end"; round --range 900
[ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a failure of the change: exit $rc, or recorded"
says "the change's" "^FAIL internal/b TestTwin seed 502: main's tip passes it: the change's$"
says "a test main lacks" "seed 503: main's tip cannot run it: the change's"; says "a build main fails" "seed 504: main's tip cannot run it"
says "the count" "SEEDS_RANGE=900 SEEDS_SCALE=2: 3 failures of the change's own, 1 of main's, 0 groups not"; says "again" 'the same seeds again: .*round.sh --scale 2 --range 900$'
touch "$T/boxlost"; echo 1 >"$T/answer.1"; log "$one\nFAIL internal/a TestOne over 200 seeds\n$end" "$end" "$end"; round; rm "$T/boxlost"
[ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a failure nobody judged: exit $rc, or recorded"; says "not judged" 'seed 501: NOT JUDGED'
# A failure that names no seed is the change's, also beside a seed main fails too, in the same job or another.
for l in "FAIL internal/a TestTwin over 200 seeds" "$one\ninternal/a TestOne: process 2 of 4 failed and named no seed\nFAIL internal/a TestOne over 200 seeds" "FAIL internal/a TestOne over 200 seeds"; do
	echo 1 >"$T/answer.1"; log "$l\n$end" "$one\nFAIL internal/a TestOne over 200 seeds\n$end" "$end"; round
	[ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a failure with no seed: exit $rc, or recorded: $l"; says "no seed" 'a process of it failed and named no seed'
done
# A job cut short, or a run with no result three times, is no pass; one run again is.
echo 1 >"$T/answer.1"; log "$one\nFAIL internal/a TestOne over 200 seeds\n$end" "$end" "ok internal/a TestOne: 9 seeds in 3 s"; round
[ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a job cut short: exit $rc, or recorded"; says "cut short" '^LOST group 1 did not run every test to its end: TestTwin TestOne TestLast; '; says "what it did find" 'TestOne seed 501: main'
echo 1 >"$T/answer.1"; log "$end" "$end" "$end"; round; [ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a failed run that names nothing: exit $rc, or recorded"
for n in 1 2 3; do echo 255 >"$T/answer.$n"; done; round; [ $rc = 1 ] && [ "$(grep -c . "$T/tried")" = 3 ] && [ -z "$(recorded)" ] || bad "a run lost three times: exit $rc"
for n in 1 2; do echo 255 >"$T/answer.$n"; done; round; [ $rc = 0 ] && [ -n "$(recorded)" ] || bad "a run lost twice and then passed: exit $rc"
# On a cloud machine the groups go one after another under one name, as its branches stay.
RS_DEV_CLOUD=1 round --scale 4; [ "$(cut -d' ' -f3 "$T/tried" | paste -s -d' ' -)" = "r1 r1" ] || bad "a cloud machine's groups"; recorded >/dev/null

# On this machine: seeds.sh itself at the commit, in its ledger, past a failure; a process that dies names its test.
echo "[ \"\${@: -1}\" != 1/4 ] || { echo \"$one\"; exit 1; }" >"$T/bin.TestOne"
echo 'file edited since' >scripts/seed-times.tsv; round --on mac; [ $rc = 2 ] || bad "uncommitted changes: exit $rc"; git checkout -q scripts/seed-times.tsv
round --on mac --range 900; [ $rc = 0 ] && [ "$(recorded)" = "round $head 900 2" ] || bad "a round on this machine: exit $rc"
says "a seed found here" "internal/a TestOne seed 501: main's tip fails it too"; [ ! -e "$T/tried" ] && [ ! -e "$T/boxed" ] || bad "--on mac went to another machine"
[ "$(grep -c '^run --cpu 4 --mem 6 ' "$T/res")" = 2 ] || bad "the round and its replay are not both booked"
[ "$(grep -c -- '-seeds 200 -seeds.first 90000 ' "$T/bins")" = 16 ] && ! grep -q "^$PWD/" "$T/bins" || bad "not 4 processes a test at its range, away from the worktree"
echo '[ "${@: -1}" != 2/4 ] || kill -9 $$' >"$T/bin.TestLast"; round --on mac; [ $rc = 1 ] && [ -z "$(recorded)" ] || bad "a killed process: exit $rc, or recorded"
says "a killed process" '^FAIL internal/b TestLast: a process of it failed and named no seed'

# A change of documents, or of code no seeded test holds, has nothing to run, which is a round.
echo '[]' >"$T/plan"; round; [ $rc = 0 ] && [ "$(recorded | cut -d' ' -f1,2)" = "round $head" ] || bad "code that no seeded test reaches: exit $rc"; says "why" 'reaches no seeded test$'
git checkout -q main; round; says "main itself" 'no change from main'; [ -z "$(recorded)" ] || bad "main is recorded"
[ $fail = 0 ] || exit 1
echo "round-selftest: ok"
