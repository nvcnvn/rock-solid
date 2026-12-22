#!/bin/bash
# boxrun-selftest.sh [boxrun.sh]: boxrun.sh's bookings and recorded peaks, with ssh and git push stubbed: nothing runs on a
# runner. Run it from a checkout of the repository.
set -u
here=$(cd "$(dirname "$0")" && pwd)
script=${1:-$here/boxrun.sh}
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/H/runs" "$T/home/.claude/bin"
export RS_DEV_STATE=$T/H RS_DEV_HOSTS=$T/hosts HOME=$T/home
: >"$HOME/.claude/bin/res" # boxrun sends it to the runner
echo "box dev@box.example" >"$T/hosts"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo "$PEAK" ;; esac\n' >"$T/bin/ssh"
printf '#!/bin/bash\n[ "$1" = push ] || exec "$(type -ap git | sed -n 2p)" "$@"\n' >"$T/bin/git"
chmod +x "$T/bin/"*
export PATH=$T/bin:$PATH BOXRUN_RUNNER=box
fail=0
check() { [ "$2" = "$3" ] && echo "ok   $1" || { echo "FAIL $1: got '$2', want '$3'"; fail=1; }; }
peaks=$T/H/runs/mem-peak.tsv
printf './a\t7000\tbox\t1\n./b\t1000\tbox\t1\n' >"$peaks"
dry() { BOXRUN_DRY=1 bash "$script" "$@" 2>&1 </dev/null | sed -nE 's/^boxrun: dry box: ([^,]*), [a-z ]*: (.*[^ ]) *$/\1; \2/p'; }
check "one package books one process, whatever -p" "$(dry go test -p 2 ./a)" "3 cpu 9 GB: 1 of 1 processes at 7.8 GB; go test -p 2 -p 2 ./a"
check "two packages book two" "$(dry go test -p 2 ./b ./c)" "3 cpu 5 GB: 2 of 2 processes at 1.9 GB; go test -p 2 -p 2 ./b ./c"
check "-p falls to the processes that fit" "$(dry go test -p 4 ./a ./b ./c)" "3 cpu 17 GB: 2 of 3 processes at 7.8 GB; go test -p 2 -p 2 ./a ./b ./c"
check "a pattern books -p" "$(dry go test -p 3 ./...)" "3 cpu 7 GB: 3 of 3 processes at 1.9 GB; go test -p 3 -p 3 ./..."

# Hosted refuses while try jobs fill tryrun's cap; the box admits on its third ask.
printf '#!/bin/bash\necho >>"%s"\n' "$T/sleeps" >"$T/bin/sleep"; : >"$T/sleeps"; : >"$T/H/runs/boxrun-results.tsv"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0; exit 0 ;; esac\n[ $(grep -c "" "%s") -ge 3 ] || exit 75\n' "$T/sleeps" >"$T/bin/ssh"
printf '#!/bin/bash\ncase "$*" in *ci-supply.py\\ --hosted*) echo no 5 0 0 9 9 0 ;; *) exec "%s" "$@" ;; esac\n' "$(type -ap python3 | sed -n 2p)" >"$T/bin/python3"
chmod +x "$T/bin/"*
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "hosted refuses past tryrun's cap" "$rc $(grep -c 'hosted has 9 try jobs queued or running, 1 more would pass the cap of 9' "$T/out") $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1)" "0 1 box	pass"

# ci-supply.py --hosted asks GitHub once a minute for every boxrun waiting on it: 20 asks at one moment are one list of each state and one
# job list per run under way, and get no more slots than the cap leaves: 15, and 9 once a gate has a job waiting.
: >"$T/calls"
cat >"$T/bin/gh" <<EOF
#!/bin/bash
echo "\$*" >>"$T/calls"
case "\$*" in
*"--status in_progress"*) echo '[{"databaseId": 1, "workflowName": "try", "headBranch": "main", "displayTitle": "try try/x-box-1 s", "event": "workflow_dispatch", "status": "in_progress", "createdAt": "2026-12-21T00:00:00Z"}]' ;;
"run list"*) echo '[]' ;;
*runs/1/jobs*) echo '{"jobs": [{"status": "in_progress", "labels": ["ubuntu-latest"], "name": "try (0)", "created_at": "2026-12-21T00:00:00Z"}]}' ;;
*) exit 1 ;;
esac
EOF
chmod +x "$T/bin/gh"
py=$(type -ap python3 | sed -n 2p)
printf '#!/bin/bash\n[ -e "%s" ]\n' "$T/shipping" >"$T/bin/pgrep"; chmod +x "$T/bin/pgrep"
asks() { : >"$T/answers"; : >"$T/calls"; for _ in $(seq 20); do "$py" "$here/ci-supply.py" --hosted 1 >>"$T/answers" & done; wait; echo "$(grep -c ^yes "$T/answers") $(sort -k5n "$T/answers" | tail -1) $(grep -c '' "$T/calls")"; }
check "20 asks of an idle account" "$(asks)" "14 no 5 0 0 15 15 0 3"
rm "$T/H/runs/hosted-slots.txt"
check "a later ask reads a started try run's jobs from the file" "$(asks)" "14 no 5 0 0 15 15 0 2"
rm "$T/H/runs/hosted-slots.txt"; touch "$T/shipping"
check "20 asks while lane.py ships a gate" "$(asks)" "8 no 11 0 0 9 9 0 2"
rm "$T/H/runs/hosted-slots.txt" "$T/shipping"
now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
gate() { rm -rf "$T/H/runs/hosted-slots.txt" "$T/H/runs/jobs"; sed -i.bak -e '/runs\/2\/jobs/d' -e "s|^\"run list\"\*) .*|\"run list\"*) echo '[{\"databaseId\": 2, \"workflowName\": \"gate\", \"headBranch\": \"gate/x\", \"displayTitle\": \"x\", \"event\": \"push\", \"status\": \"queued\", \"createdAt\": \"$now\", \"startedAt\": \"$now\"}]' ;;\n*runs/2/jobs*) echo '{\"jobs\": [$1]}' ;;|" "$T/bin/gh"; }
job() { echo "{\\\"status\\\": \\\"$2\\\", \\\"labels\\\": [\\\"$3\\\"], \\\"name\\\": \\\"$1\\\", \\\"created_at\\\": \\\"$now\\\"}" | sed 's/\\//g'; }
rm -f "$T/H/runs/hosted-slots.txt"; cp "$T/bin/gh" "$T/gh.was"; sed -i.bak 's|^"run list"\*) .*|"run list"*) echo '"'"'[{"databaseId": 3, "workflowName": "try", "headBranch": "main", "displayTitle": "try", "event": "workflow_dispatch", "status": "queued", "createdAt": "2026-12-07T19:20:54Z"}]'"'"' ;;\n*runs/3/jobs*) echo '"'"'{"jobs": []}'"'"' ;;|' "$T/bin/gh"
check "a try run queued for good with no job holds no slot" "$(asks | cut -d' ' -f1-8)" "14 no 5 0 0 15 15 0"
mv "$T/gh.was" "$T/bin/gh"
gate "$(job 'test (a)' queued ubuntu-latest)"
check "no slot while a gate's job waits" "$(asks | cut -d' ' -f1-8)" "0 no 18 1 0 1 9 1"
gate "$(job changes in_progress sys2-gate)"
check "a gate still planning keeps the low cap" "$(asks | cut -d' ' -f1-8)" "8 no 11 0 0 9 9 0"
gate "$(job 'test (a)' in_progress ubuntu-latest)"
check "a gate whose jobs all run does not" "$(asks | cut -d' ' -f1-8)" "14 no 4 0 0 15 15 0"
rm -f "$T/bin/pgrep" "$T/bin/gh.bak"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo "$PEAK" ;; esac\n' >"$T/bin/ssh"
rm "$T/bin/sleep" "$T/bin/python3" "$T/bin/gh"

last() { awk -F'\t' -v k="$1" '$1 == k { v = $2 } END { print v }' "$peaks"; }
: >"$T/H/runs/run-queue.tsv"; : >"$T/H/runs/boxrun-results.tsv" # health.py and pregate.sh make them empty on a new machine
run() { bash "$script" "$@" >"$T/out" 2>&1 </dev/null; }
export PEAK=$((7500 * 1024)); run go test ./a ./b ./c
check "a shared run's new high goes to the largest" "$(last ./a) $(last ./b) $(last ./c)" "7500 1000 7500"
PEAK=$((900 * 1024)); run go test ./b ./c
check "an empty table gets its header" "$(head -1 "$T/H/runs/run-queue.tsv" | cut -f1) $(head -1 "$T/H/runs/boxrun-results.tsv" | cut -f1)" "asked ended"
check "a run without it lowers the others" "$(last ./a) $(last ./b) $(last ./c)" "7500 900 900"
PEAK=$((2000 * 1024)); run go test ./b
check "a run alone sets its own" "$(last ./b)" 2000
PEAK="$((900 * 1024)) oom $((4 << 30))"; run go test ./b ./c
check "an OOM raises every key" "$(($(last ./b) > 2000)) $(last ./b)" "1 $(last ./c)"

# A hosted run preempt.py cancels for a gate (it holds the run) is placed again on a runner, here the box, which had no room
# before: the box admits once boxrun has lifted the hold. sleep counts its calls and lifts the hold after 200, so a boxrun that
# waits on the hold ends too, and fails the check.
held=$T/H/runs/preempt-held/77
mkdir -p "$T/H/runs/preempt-held"; touch "$held"; : >"$T/sleeps"
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"; kb="*) echo 0; exit 0 ;; esac
[ ! -e "$held" ] || exit 75
EOF
cat >"$T/bin/sleep" <<EOF
#!/bin/bash
echo >>"$T/sleeps"; [ \$(wc -l <"$T/sleeps") -lt 200 ] || ! rm "$held" 2>/dev/null || touch "$T/sleep-lifted"
[ \$(wc -l <"$T/sleeps") -lt 20 ] || ! rm "$held.rerun" 2>/dev/null || touch "$T/H/rerun-done"
EOF
cat >"$T/bin/python3" <<EOF
#!/bin/bash
case "\$*" in *ci-supply.py\ --hosted*) echo yes 1 0 0 0 15 0 ;; *) exec "$(command -v python3)" "\$@" ;; esac
EOF
cat >"$T/bin/gh" <<'EOF'
#!/bin/bash
case "$*" in
*contents/.github/workflows/*) printf 'on:\n  workflow_dispatch:\n    inputs:\n      sha:\n' ;;
"workflow run"*) echo >>"$RS_DEV_STATE/dispatches" ;;
"run list"*) echo 77 ;;
"api repos/"*"/actions/runs?per_page=100") [ -e "$RS_DEV_STATE/inprog" ] && echo '{"workflow_runs": [{"id": 77, "path": ".github/workflows/try.yml", "head_branch": "main", "head_sha": "x", "status": "in_progress", "conclusion": null}]}' || echo '{"workflow_runs": [{"id": 77, "path": ".github/workflows/try.yml", "head_branch": "main", "head_sha": "x", "status": "completed", "conclusion": "cancelled"}]}' ;;
"api repos/"*"/actions/runs/77") [ -e "$RS_DEV_STATE/rerun-done" ] && echo '{"status": "completed", "conclusion": "success"}' || echo '{"status": "completed", "conclusion": "cancelled"}' ;;
"api repos/"*"/actions/runs/77/jobs"*) echo '{"jobs": []}' ;;
*) exit 0 ;;
esac
EOF
chmod +x "$T/bin/"*
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "a preempted hosted run is placed again" "$rc $(grep -c 'placing it again' "$T/out") $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1) $(ls "$T/sleep-lifted" 2>/dev/null)$(grep -c '' "$T/H/dispatches")" "0 1 box	pass 1"
# preempt.py taking the hold first (renaming it <id>.rerun, as rm runs here) keeps the run for its rerun: boxrun waits for that.
touch "$held"; : >"$T/sleeps"; : >"$T/H/dispatches"
printf '#!/bin/bash\ncase "$*" in *preempt-held/77) mv "%s" "%s.rerun"; exit 1 ;; esac\nexec /bin/rm "$@"\n' "$held" "$held" >"$T/bin/rm"; chmod +x "$T/bin/rm"
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
/bin/rm "$T/bin/rm"
check "a preempted hosted run preempt.py reruns is waited for" "$rc $(grep -c 'placing it again' "$T/out") $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1) $(grep -c '' "$T/H/dispatches")" "0 0 hosted	pass 1"

# Hosted refusing says why, at first and every 5 minutes.
: >"$T/sleeps"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0; exit 0 ;; esac\n[ $(wc -l <"%s") -ge 3 ] || exit 75\n' "$T/sleeps" >"$T/bin/ssh"
printf '#!/bin/bash\ncase "$*" in *ci-supply.py\\ --hosted*) echo no 0 3 0 0 15 0 ;; *) exec "%s" "$@" ;; esac\n' "$(type -ap python3 | sed -n 2p)" >"$T/bin/python3"
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "hosted says why it refuses" "$rc $(grep -c 'hosted has 0 free slots for 1 jobs: 3 jobs queued for its 20' "$T/out") $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1)" "0 1 box	pass"

# A run waits on no one runner: each pass asks each runner again, so it starts on the first that has room, here the box on
# its third ask while lap keeps refusing.
echo "lap dev@lap.example" >>"$T/hosts"; : >"$T/asks"
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *"res run --now"*) ;; *) exit 0 ;; esac
case "\$*" in *lap.example*) exit 75 ;; esac
echo >>"$T/asks"; [ \$(wc -l <"$T/asks") -ge 3 ] || exit 75
EOF
rc=0; BOXRUN_RUNNER="lap box" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "a run starts on the runner that frees" "$rc $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1)" "0 box	pass"

# An attempt whose ssh never connected (ssh's own message, in its -E log) never started: the run goes to the next runner, even
# when the runner is not reachable to stop it.
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
log=/dev/null a=("\$@"); for ((i = 0; i < \$#; i++)); do [ "\${a[i]}" != -E ] || log=\${a[i + 1]}; done
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *lap.example*"res run --now"*) echo "Connection timed out during banner exchange" >>"\$log"; exit 255 ;; *lap.example*"|| exit 3"*) exit 255 ;; esac
EOF
rc=0; BOXRUN_RUNNER="lap box" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "a run whose ssh never connected goes on" "$rc $(grep -c 'lap could not be reached; the run never started there' "$T/out") $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1)" "0 1 box	pass"
# A runner that did not answer is tried again: lap drops the first connection, the box never has room.
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
log=/dev/null a=("\$@"); for ((i = 0; i < \$#; i++)); do [ "\${a[i]}" != -E ] || log=\${a[i + 1]}; done
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *"res run --now"*) ;; *) exit 0 ;; esac
case "\$*" in *lap.example*) ;; *) exit 75 ;; esac
echo >>"$T/laps"; [ \$(wc -l <"$T/laps") -ge 2 ] || { echo "Connection timed out during banner exchange" >>"\$log"; exit 255; }
EOF
printf '#!/bin/bash\necho >>"%s"; [ $(grep -c "" "%s") -lt 5 ] || kill -TERM $PPID\n' "$T/naps" "$T/naps" >"$T/bin/sleep"; chmod +x "$T/bin/sleep"
rc=0; BOXRUN_RETRY=0 BOXRUN_RUNNER="lap box" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "a runner that did not answer is tried again" "$rc $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1)" "0 lap	pass"
# Interrupted while its hosted run is held, boxrun cancels the run and lifts the hold, so preempt.py does not rerun it.
touch "$T/H/inprog"; rm -f "$held" "$T/H/rerun-done" "$T/H/runs/gh-runs.json"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0; exit 0 ;; esac\nexit 75\n' >"$T/bin/ssh"
printf '#!/bin/bash\ncase "$*" in *ci-supply.py\\ --hosted*) echo yes 1 0 0 0 15 0 ;; *) exec "%s" "$@" ;; esac\n' "$(type -ap python3 | sed -n 2p)" >"$T/bin/python3"
printf '#!/bin/bash\ntouch "%s"; kill -TERM $PPID\n' "$held" >"$T/bin/sleep"
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "an interrupted boxrun lifts its hosted run's hold" "$rc $(ls "$held" 2>/dev/null)" "130 "

[ $fail = 0 ] || cat "$T/out"
exit $fail
