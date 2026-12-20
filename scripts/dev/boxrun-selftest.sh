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
printf '#!/bin/bash\ncase "$*" in *ci-supply.py\\ --hosted) echo 5 0 0 9 ;; *) exec "%s" "$@" ;; esac\n' "$(type -ap python3 | sed -n 2p)" >"$T/bin/python3"
chmod +x "$T/bin/"*
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "hosted refuses past tryrun's cap" "$rc $(grep -c 'hosted has 9 try jobs queued or running, at the cap of 9' "$T/out") $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1)" "0 1 box	pass"

# ci-supply.py --hosted asks GitHub once a minute for every boxrun waiting on it: five asks are one list of each state and one
# job list per run under way. A try job queued or running counts toward tryrun's cap.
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
for _ in 1 2 3 4 5; do "$py" "$here/ci-supply.py" --hosted >>"$T/answers" & done; wait
check "five asks of hosted's slots" "$(sort -u "$T/answers") $(grep -c '' "$T/calls")" "19 0 0 1 3"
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
[ $fail = 0 ] || cat "$T/out"
exit $fail
