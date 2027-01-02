#!/bin/bash
# after-selftest.sh: after.sh: nothing before the last log's writer has gone, whether or not it told its result; a run at GitHub by poll.py's file, its log fetched once.
set -uo pipefail
. "$(dirname "$0")/go-testbed.sh"
cat >"$T/bin/gh" <<'G'
#!/bin/bash
echo "$*" >>"$T/asked"
case "$*" in
*--log*) printf 'job\tstep\t2027-01-01T00:00:00.1Z %s\n' '--- FAIL: TestFar (0.1s)' '    x_test.go:1: far' "FAIL	github.com/o/r/internal/b	1s" ;;
*"run view"*) printf 'completed\t1\tfailure\ttry\n' ;;
*jobs*) echo '{"jobs":[]}' ;;
*) echo '{"status":"completed","conclusion":"failure"}' ;;
esac
G
chmod +x "$T/bin/gh"
echo "{\"at\": $(date +%s), \"runs\": [{\"id\": 77, \"status\": \"completed\"}]}" >"$T/state/runs/github.json"
go test ./internal/a >"$T/green.log" 2>&1
bash -c 'echo begun; sleep 2; cat "$T/green.log"' >"$T/one.log" & (sleep 1; bash -c 'echo cut; kill -9 $$' >"$T/two.log") 2>/dev/null &
sleep 0.3; tail -f "$T/one.log" >/dev/null & reader=$!
out=$(dev/after.sh "$T/one.log" "$T/two.log" 77 2>&1); rc=$?
kill $reader; wait 2>/dev/null
[ $rc = 1 ] || bad "after: exit $rc for a log cut off"
has "the log whose writer took its time" '^packages: 1 ok'; has "the log cut off" '^cut$'; has "the run" '^failed: TestFar \(internal/b\)$'
dev/testsum.sh 77 >/dev/null; [ "$(grep -c -- --log "$T/asked")" = 1 ] || bad "a run's log was fetched again"
printf 'round: group 1 passed\nFAIL a TestA seed 1: own\nround: SEEDS_RANGE=7 scale 1: 1 failures of the change'"'"'s own\n' >"$T/round.log"
out=$(dev/after.sh "$T/round.log"); [ $? = 1 ] || bad "after: a red round passes"
has "a round's failure" '^FAIL a TestA'; ! grep -q 'group 1 passed' <<<"$out" || bad "after prints a round's groups that passed"
echo 'lint: 1 script tests' >"$T/l1.log"; { cat "$T/l1.log"; echo 'lint: every check passed'; } >"$T/l2.log"
out=$(dev/after.sh "$T/l2.log") || bad "after: a green lint fails"
out=$(dev/after.sh "$T/l1.log") && bad "after: a lint cut off passes"; has "a lint cut off" '^no ending'
printf 'a  SURVIVED  1 s\nmutants: 1: 1 SURVIVED\n' >"$T/m.log"; out=$(dev/after.sh "$T/m.log") && bad "after: a survivor passes"; has "a survivor" '^a  SURVIVED'
out=$(AFTER_START=1 dev/after.sh "$T/never.log"); has "no log" 'nobody wrote it'
# A run that did not pass is never an exit 0, though no test of it is named as failed.
red() { out=$(dev/after.sh "$2" 2>&1) && bad "after: exit 0 for $1"; }
printf 'signal: killed\nFAIL\tgithub.com/o/r/internal/a\t312.4s\nFAIL\n' >"$T/oom.log"; red "a package killed for its memory" "$T/oom.log"
printf 'FAIL recall/neg-own-commit-kept.cfg: passed, but must violate LockCarriesWrites\n' >"$T/neg.log"; red "a negative configuration that passed" "$T/neg.log"
printf 'ok internal/a TestA: 2000 seeds in 11 s\nboxrun: OOM at 6.0 GB on box (booked 4 cpu 6 GB), rebook: recorded 1920 MB a process for the next run\n' >"$T/boxoom.log"; red "a boxrun cut off for its memory" "$T/boxoom.log"
printf 'ok internal/a TestA: 2000 seeds in 11 s\n##[error]The operation was canceled.\nboxrun: the hosted run ended cancelled: the command'"'"'s result is unknown\n' >"$T/boxcancel.log"; red "a boxrun cancelled at GitHub" "$T/boxcancel.log"
printf 'pregate: bug1 at 3dfb9d8fb, change from ddd4b6067: 7 files, code=true\ncheck   where   seconds  result\nlint    local   100  ok\n' >"$T/cutpre.log"; red "a pregate cut off" "$T/cutpre.log"
printf 'round: 3 seeded tests at 3dfb9d8fb\nround: 07:11: group 1 passed\n' >"$T/cutround.log"; red "a round cut off" "$T/cutround.log"
{ cat "$T/boxcancel.log"; printf 'boxrun: placing the run again\nok  \tgithub.com/o/r/internal/a\t1s\n'; } >"$T/again.log"
out=$(dev/after.sh "$T/again.log") || bad "after: a run placed again fails though it passed then"
printf 'pregate: b at 3, change from d\nlint    local   100  ok\nwall 100 s; passes recorded in x\n' >"$T/pre.log"; out=$(dev/after.sh "$T/pre.log") || bad "after: a green pregate fails"
printf "FAIL a TestA seed 1: main's tip fails it too: main's bug, not the change's\nround: SEEDS_RANGE=7 scale 1: 0 failures of the change's own, 1 of main's\nround: recorded for 3\n" >"$T/mains.log"
out=$(dev/after.sh "$T/mains.log") || bad "after: a round that passed fails for a bug of main"
cat >"$T/bin/gh" <<'G'
#!/bin/bash
case "$*" in
*--log*) printf 'job\tstep\t2027-01-01T00:00:00.1Z %s\n' 'ok internal/a TestA: 2000 seeds in 11 s' '##[error]The operation was canceled.' ;;
*"run view"*) printf 'completed\t1\tcancelled\ttry\n' ;;
*jobs*) echo '{"jobs":[]}' ;;
*) echo '{"status":"completed","conclusion":"cancelled"}' ;;
esac
G
echo "{\"at\": $(date +%s), \"runs\": [{\"id\": 78, \"status\": \"completed\"}]}" >"$T/state/runs/github.json"
red "a run cancelled at GitHub" 78
ok
