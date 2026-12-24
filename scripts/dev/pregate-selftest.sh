#!/bin/bash
# pregate-selftest.sh: pregate-run.sh on stubbed checks: a pass, a lost runner, a check killed before it writes its .rc, a
# failure that prints nothing, gate-test.sh killed before its race run, a test failure beside a passed package, and a pass after them all.
set -euo pipefail
H=$(cd "$(dirname "$0")" && pwd)
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
cd "$t"
echo 'module example.com/m' >go.mod
mkdir logs
row() { printf '%s\t1\t%s\t%s\n' "$@" >>runs; }
row lint true lint
row test-lost 'printf "ok  \texample.com/m/x\t1s\nboxrun: lap (l) at 1, waited\n"; exit 255' 'test ./x'
row seeds-dead 'kill -9 $PPID' 'seed ./x TestX'
row models-mute false 'model a.cfg'
row seeds-bad 'echo "ok ./y TestY: 5 seeds in 1 s"; exit 1; : SEEDS_RANGE=7 scripts/seeds.sh TestY TestZ' 'seed ./y TestY 7|seed ./y TestZ 7'
row test-bad 'printf "ok  \texample.com/m/a\t1s\n--- FAIL: TestB (0s)\nFAIL\texample.com/m/b\t1s\ngate-test: every run ended\n"; exit 1' 'test ./a|test ./b'
row test-killed 'printf "ok  \texample.com/m/cmd/rock-solid\t90s\n"; exit 137' 'test ./cmd/rock-solid'
row conform-last true 'conform 0-39'
rc=0
(logs=$t/logs ledger=$t/ledger head=abc branch=b full='' whole=1 est=7 walls=$t/walls gate_only='NOT checked here: x'; . "$H/pregate-run.sh") >out 2>err || rc=$?
bad() { echo "pregate-selftest: $1" >&2; cat out err >&2; exit 1; }
[ $rc = 1 ] || bad "exit $rc, want 1"
want() { grep -qE "$1" out || bad "no row like: $1"; }
want '^lint +mac +[0-9]+  ok$'
want '^test-lost +lap +[0-9]+  lost, not run: printf .*exit 255; .*/test-lost.log$'
want '^seeds-dead +[?] +[?]  lost, not run: kill -9 [$]PPID; '
want '^models-mute .*  FAIL see the log; '
want "^test-bad .*  FAIL go test -count=1 -run '.*TestB.*' ./b; "
want '^conform-last .*  ok$'
[ "$(tail -1 out)" = 'NOT checked here: x' ] || bad "the end does not name what was left to the gate"
[ "$(cut -f2-7 walls)" = "$(printf 'b\tabc\t\t0\t7\t1')" ] || { cat walls >&2; bad "no line of its minutes"; }
[ "$(cut -f1 ledger)" = "$(printf '%s\n' lint 'seed ./y TestY 7' 'test ./a' 'conform 0-39')" ] || { cat ledger >&2; bad "the wrong passes recorded"; }
# The kernel suite passes by its log alone: every test program ended with PASS. A stopped VM, no room, an empty log or one cut off is "not run" there and in
# the ledger, whatever the exit code, and no full pass.
mkdir scripts; printf 'go test -c -o a ./a\ngo test -c -o b ./b\n' >scripts/fuse-review.sh
kernel() { # kernel NAME COMMAND RESULT-PATTERN LEDGER
	mkdir "k$1"; printf 'kernel\t1\t%s\tkernel\n' "$2" >"k$1/runs"; rc=0
	(logs=$t/logs ledger=$t/k$1/ledger head=abc whole=1; t=$t/k$1; . "$H/pregate-run.sh") >out 2>err || rc=$?
	want "^kernel +$3"; [ "$(cut -f1,4 "k$1/ledger" | tr '\t' ' ' | paste -s -d, -)" = "$4" ] || { cat "k$1/ledger" >&2; bad "the kernel suite, $1, is recorded so"; }
	[ "$rc" = "$([[ $4 == *full* ]] && echo 0 || echo 1)" ] || bad "the kernel suite, $1: exit $rc"
}
kernel passed 'printf "boxrun: rs-test (x) at 1, waited 2 s\n--- PASS: TestA (0s)\nPASS\n--- PASS: TestB (0s)\n    PASS\nPASS\n"' 'rs-test +[0-9]+  ok$' 'kernel,full'
kernel stopped 'echo "kernel: the VM is stopped"; exit 255' '.*  NOT RUN: kernel: the VM is stopped; ' 'kernel-not-run kernel: the VM is stopped'
kernel full 'echo "boxrun: not run: no room"; exit 75' '.*  NOT RUN: boxrun: not run: no room; ' 'kernel-not-run boxrun: not run: no room'
kernel empty true '.*  NOT RUN: its log ends after 0 of 2 ' 'kernel-not-run its log ends after 0 of 2 test programs (exit 0)'
kernel cut 'printf "boxrun: x\n--- PASS: TestA (0s)\nPASS\n"; exit 255' '.*  NOT RUN: its log ends after 1 of 2 ' 'kernel-not-run its log ends after 1 of 2 test programs (exit 255)'
kernel failed 'printf "PASS\n--- FAIL: TestB (0s)\nFAIL\n"' '.*  FAIL --- FAIL: TestB ' ''
# Only a --full run with nothing failed is recorded as one.
for w in 1 ''; do
	mkdir "w$w"; printf 'lint\t1\ttrue\tlint\n' >"w$w/runs"
	(logs=$t/logs ledger=$t/w$w/ledger head=abc whole=$w; t=$t/w$w; . "$H/pregate-run.sh") >out 2>err || bad "a pass alone failed"
	[ "$(cut -f1 "w$w/ledger" | paste -s -d' ' -)" = "lint${w:+ full}" ] || { cat "w$w/ledger" >&2; bad "whole=$w recorded so"; }
done
# Two runs of one branch at once: the older one's late pass is not the newer one's result.
one() { # one HEAD SECONDS-OF-SEEDS RC-OF-SEEDS SECONDS-OF-LINT
	mkdir "$1"
	printf 'seeds-1\t1\tsleep %s; exit %s\tseed ./x TestX\nlint\t1\tsleep %s\tlint\n' "$2" "$3" "$4" >"$1/runs"
	(logs=$t/logs ledger=$t/ledger head=$1; t=$t/$1; . "$H/pregate-run.sh") >"$1/out" 2>&1
}
one A 3 0 0 &
sleep 1
! one B 0 1 4 || bad "B passed"
wait
grep -qE '^seeds-1 .* FAIL ' B/out || { cat B/out >&2; bad "A's late pass replaced B's failure"; }
! grep -q 'TestX.B' ledger || bad "B's failed seeds recorded as passed"
echo "pregate-selftest: ok"
