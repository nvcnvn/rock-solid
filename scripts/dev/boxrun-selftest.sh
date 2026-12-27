#!/bin/bash
# boxrun-selftest.sh [boxrun.sh]: boxrun.sh's bookings and recorded peaks, with ssh and git push stubbed: nothing runs on a
# runner. Run it from a checkout of the repository.
set -u
here=$(cd "$(dirname "$0")" && pwd)
script=${1:-$here/boxrun.sh}
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/H/runs" "$T/home/.claude/bin"
export RS_DEV_STATE=$T/H RS_DEV_HOSTS=$T/hosts HOME=$T/home HOSTED_JOBS=20
: >"$HOME/.claude/bin/res" # boxrun sends it to the runner
echo "box dev@box.example" >"$T/hosts"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo "$PEAK" ;; esac\n' >"$T/bin/ssh"
# This checkout's own commits hold the made-up hosts below, so ghrun_push's private check gets none to read; ghrun-selftest.sh tests it.
printf '#!/bin/bash\n[ "$1 $2" != "merge-base origin/main" ] || { echo "$3"; exit; }\n[ "$1" = push ] || exec "$(type -ap git | sed -n 2p)" "$@"\n' >"$T/bin/git"
chmod +x "$T/bin/"*
# The stubs below are the machine; this one adds the last line a machine prints, unless the stub lost the connection (255) or $T/mute is there.
mkdir "$T/wrap"
cat >"$T/wrap/ssh" <<'EOF'
#!/bin/bash
"$(dirname "$0")/../bin/ssh" "$@"
rc=$?
end=$(grep -o 'boxrun-end [0-9-]* ' <<<"$*" | head -1)
[ -z "$end" ] || [ $rc = 255 ] || [ -e "$(dirname "$0")/../mute" ] || echo "$end$rc" >&2
exit $rc
EOF
chmod +x "$T/wrap/ssh"
export PATH=$T/wrap:$T/bin:$PATH BOXRUN_RUNNER=box
fail=0
check() { [ "$2" = "$3" ] && echo "ok   $1" || { echo "FAIL $1: got '$2', want '$3'"; tail -8 "$T/out" 2>/dev/null; fail=1; }; }
peaks=$T/H/runs/mem-peak.tsv
printf './a\t7000\tbox\t1\n./b\t1000\tbox\t1\n' >"$peaks"
dry() { BOXRUN_DRY=1 bash "$script" "$@" 2>&1 </dev/null | sed -nE 's/^boxrun: dry box: ([^,]*), [a-z ]*: (.*[^ ]) *$/\1; \2/p'; }
check "one package books one process, whatever -p" "$(dry go test -p 2 ./a)" "3 cpu 9 GB: 1 of 1 processes at 7.8 GB; go test -p 2 -p 2 ./a"
check "two packages book two" "$(dry go test -p 2 ./b ./c)" "3 cpu 5 GB: 2 of 2 processes at 1.9 GB; go test -p 2 -p 2 ./b ./c"
check "-p falls to the processes that fit" "$(dry go test -p 4 ./a ./b ./c)" "3 cpu 17 GB: 2 of 3 processes at 7.8 GB; go test -p 2 -p 2 ./a ./b ./c"
check "a pattern books -p" "$(dry go test -p 3 ./...)" "3 cpu 7 GB: 3 of 3 processes at 1.9 GB; go test -p 3 -p 3 ./..."
# Of the TLCs conform.sh runs at once each gets its share of the booking; models.sh's one gets all. $T/env: the environment a run was sent with.
heap() { : >"$T/env"; bash "$script" "$@" >"$T/out" 2>&1 </dev/null; echo "$(tail -1 "$T/H/runs/run-queue.tsv" | awk -F'\t' '{ print $5 " cpu " $6 " GB" }') $(tail -1 "$T/env")"; }
cp "$T/bin/ssh" "$T/ssh.was"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0 ;; esac\necho "$*" | grep -o "JOBS=[$]{JOBS:-[0-9]*} HEAP=[$]{HEAP:-[0-9a-z]*}" >>"%s"\nexit 0\n' "$T/env" >"$T/bin/ssh"
check "conform.sh's traces share 8 GB" "$(BOXRUN_MEM=8 heap JOBS=2 scripts/conform.sh)" '2 cpu 8 GB JOBS=${JOBS:-2} HEAP=${HEAP:-3072m}'
check "and book 2 GB each" "$(heap JOBS=3 scripts/conform.sh)" '3 cpu 8 GB JOBS=${JOBS:-3} HEAP=${HEAP:-2048m}'
check "as many as the cpu when no JOBS is named" "$(heap scripts/conform-part.sh gate sweep scripted)" '4 cpu 10 GB JOBS=${JOBS:-4} HEAP=${HEAP:-2048m}'
check "JOBS named in a string counts" "$(BOXRUN_MEM=8 heap bash -c 'JOBS=6 scripts/conform.sh')" '4 cpu 8 GB JOBS=${JOBS:-4} HEAP=${HEAP:-1024m}'
check "a HEAP of the command's own keeps the small booking" "$(heap HEAP=1500m JOBS=2 scripts/conform.sh | cut -d' ' -f1-4)" '2 cpu 4 GB'
check "models.sh's one TLC has it all" "$(BOXRUN_MEM=8 heap WORKERS=2 scripts/models.sh ci x/ci.cfg)" '2 cpu 8 GB JOBS=${JOBS:-2} HEAP=${HEAP:-6g}'
mv "$T/ssh.was" "$T/bin/ssh"

# Hosted refuses while try jobs fill tryrun's cap; the box admits on its third ask.
printf '#!/bin/bash\necho >>"%s"\n' "$T/sleeps" >"$T/bin/sleep"; : >"$T/sleeps"; : >"$T/H/runs/boxrun-results.tsv"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0; exit 0 ;; esac\n[ $(grep -c "" "%s") -ge 3 ] || exit 75\n' "$T/sleeps" >"$T/bin/ssh"
printf '#!/bin/bash\ncase "$*" in *ci-supply.py\\ --hosted*) echo no 5 0 0 9 9 0 ;; *) exec "%s" "$@" ;; esac\n' "$(type -ap python3 | sed -n 2p)" >"$T/bin/python3"
chmod +x "$T/bin/"*
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "hosted refuses past tryrun's cap" "$rc $(grep -c 'hosted has 9 try jobs queued or running, 1 more would pass the cap of 9' "$T/out") $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1)" "0 1 box	pass"

# ci-supply.py --hosted reads poll.py's file and gives 20 askers at one moment no more slots than the cap leaves: of 20 hosted jobs 15 try jobs, and 7
# once a gate has a job waiting. hub RUN...: the file, as poll.py writes it now; RUN is "id workflow branch minutes-old job-name:status:label...".
printf '#!/bin/bash\necho "$*" >>"%s"; exit 1\n' "$T/calls" >"$T/bin/gh"; : >"$T/calls"
# pgrep looks through the command lines in shipping.
printf '#!/bin/bash\n[ -e "%s" ] && grep -qE -- "${@: -1}" "%s"\n' "$T/shipping" "$T/shipping" >"$T/bin/pgrep"; chmod +x "$T/bin/"*
hub() { printf '%s\n' "$@" | jq -Rsc '(split("\n") | map(select(. != "") | split(" "))) as $r | {at: (now - '"${AGO:-0}"'), left: 4000, reset: 0, hours: {}, pulls: [], mac_runners: "", runners: [],
	runs: [$r[] | {id: (.[0] | tonumber), path: ".github/workflows/\(.[1]).yml", head_branch: .[2], display_title: "\(.[1]) \(.[2]) s", event: "push", status: "in_progress",
		created_at: (now - (.[3] | tonumber) * 60 | todate), run_started_at: (now - (.[3] | tonumber) * 60 | todate)}],
	jobs: ([$r[] | {key: .[0], value: [.[4:][] | split(":") | {name: .[0], status: .[1], labels: [.[2]], created_at: (now | todate)}]}] | from_entries)}' >"$T/H/runs/github.json"; }
py=$(type -ap python3 | sed -n 2p)
asks() { : >"$T/answers"; for _ in $(seq 20); do "$py" "$here/ci-supply.py" --hosted 1 >>"$T/answers" 2>&1 & done; wait; echo "$(grep -c ^yes "$T/answers") $(sort -k5n "$T/answers" | tail -1)"; }
fresh() { rm -f "$T/H/runs/hosted-claims.json"; hub "$@"; }
one="1 try try/x-box-1 5 try:in_progress:ubuntu-latest"
fresh "$one"; check "20 asks of an idle account" "$(asks)" "14 no 5 0 0 15 15 0"
fresh "$one"; check "the same of an account of 40" "$(HOSTED_JOBS=40 asks)" "20 yes 20 0 0 20 30 0"
main=$("$here/env.sh" | sed -n 's/^main=//p')
echo "/opt/x/Python.app/Contents/MacOS/Python $main/scripts/dev/lane.py ship bug12 --reviewed 4f2a91c" >"$T/shipping"; fresh "$one"; check "the same while lane.py ships a gate" "$(HOSTED_JOBS=40 asks)" "14 no 25 0 0 15 15 0"
printf '%s\n' '/bin/zsh -c python3 scripts/dev/lane.py ship bug12' 'claude -p then run scripts/dev/lane.py batch b1 a:1' 'python3 scripts/dev/lane.py listen' 'python3 /x/res run -- scripts/dev/lane.py ship bug12' 'python3 /var/folders/T/tmp.x1/repo/scripts/dev/lane.py ship twin' >"$T/shipping"
fresh "$one"; check "a shell that only names lane.py ship, and a copy in a temporary folder, ship nothing" "$(HOSTED_JOBS=40 asks)" "20 yes 20 0 0 20 30 0"; rm "$T/shipping"
echo "python3 $main/.claude/worktrees/x/scripts/dev/lane.py plan --go" >"$T/shipping"; fresh "$one"; check "a ship from a worktree counts" "$(HOSTED_JOBS=40 asks | cut -d' ' -f1)" 14
echo "python3 -u -B $main/.claude/worktrees/a lane/scripts/dev/lane.py ship x" >"$T/shipping"; fresh "$one"; check "so does one with flags, from a folder with a space" "$(HOSTED_JOBS=40 asks | cut -d' ' -f1)" 14
echo "python3 $main/scripts/dev/poll.py run scripts/dev/lane.py ship x" >"$T/shipping"; fresh "$one"; check "another script told of lane.py ships nothing" "$(HOSTED_JOBS=40 asks | cut -d' ' -f1)" 20; rm "$T/shipping"
fresh "$one"; asks >/dev/null; hub "$one"; check "a pass of the poller just after does not give their slots again" "$(asks)" "0 no 5 0 0 15 15 0"
fresh "$one"; asks >/dev/null; sed -i.bak -E 's/\[[0-9]+\.[0-9]+/[1000.0/g' "$T/H/runs/hosted-claims.json"
check "a later pass counts by what GitHub says" "$(asks)" "14 no 5 0 0 15 15 0"
first="3 gate gate/x 9 changes:completed:self-hosted seeds:in_progress:ubuntu-latest"
fresh "$one" "$first"; check "a gate in its first stage, whose second is to come" "$(HOSTED_JOBS=40 asks)" "14 no 24 0 0 15 15 0"
fresh "$one" "$first first:completed:self-hosted plan:completed:self-hosted"; check "a gate whose jobs all run" "$(HOSTED_JOBS=40 asks)" "20 yes 19 0 0 20 30 0"
fresh "$one" "$first first:completed:self-hosted wait:in_progress:ubuntu-latest"; check "a gate whose plan waits on an earlier one" "$(HOSTED_JOBS=40 asks)" "20 yes 18 0 0 20 30 0"
fresh "$one" "3 try try/y 1"; check "a tryrun just dispatched holds 3 slots before GitHub lists its jobs" "$(asks)" "11 no 5 3 0 15 15 0"
fresh "$one" "3 try main 20000"; check "a try run queued for good with no job holds no slot" "$(asks)" "14 no 5 0 0 15 15 0"
echo 'python3 scripts/dev/lane.py batch b1 a:1' >"$T/shipping"; fresh "$one"; check "20 asks while lane.py ships a gate" "$(asks)" "6 no 13 0 0 7 7 0"; rm "$T/shipping"
g="2 gate gate/x 5"
fresh "$one" "$g test:queued:ubuntu-latest"; check "no slot while a gate's job waits" "$(asks)" "0 no 18 1 0 1 7 1"
fresh "$one" "$g changes:in_progress:sys2-gate"; check "a gate still planning keeps the low cap" "$(asks)" "6 no 13 0 0 7 7 0"
fresh "$one" "$g first:completed:sys2-gate plan:completed:sys2-gate test:in_progress:ubuntu-latest"; check "a gate whose jobs all run does not" "$(asks)" "14 no 4 0 0 15 15 0"
fresh "$one" "4 sweep main 5 a:in_progress:ubuntu-latest b:in_progress:ubuntu-latest $(printf 'c%s:in_progress:ubuntu-latest ' $(seq 17) | sed 's/ $//')"
check "the sweep yields" "$("$py" "$here/ci-supply.py" --hosted 1) $("$py" "$here/ci-supply.py" --hosted 1 | cut -d' ' -f1-4)" "sweep 0 0 19 1 15 0 yes 18 0 0"
# The line: supply N JOBS:MINUTES-WAITED... is the answer to N jobs behind those tryruns, with 40 hosted jobs of which 28 are try jobs, so 2 are left.
supply() {
	local n=$1 t; shift; rm -rf "$T/H/runs/try-line"; mkdir "$T/H/runs/try-line"
	# shellcheck disable=SC2046 # a word each
	set -- $(for t in "$@"; do f=$(($(date +%s) - ${t#*:} * 60))-1; echo "${t%:*} hosted" >"$T/H/runs/try-line/$f"; echo "$f"; done)
	HOSTED_JOBS=40 "$py" "$here/ci-supply.py" --hosted "$n" queue mine=me "$@" | cut -d' ' -f1,5; }
busy="1 try try/x 5 $(printf 'c%s:in_progress:ubuntu-latest ' $(seq 28) | sed 's/ $//')"
fresh "$busy"; check "an older run of 2 is left the last 2 slots" "$(supply 1 2:1)" "behind 28"
fresh "$busy"; check "an older run of 1 leaves one" "$(supply 1 1:1)" "yes 28"
fresh "$busy"; check "an older run of 3 that cannot go is passed" "$(supply 1 3:9)" "yes 28"
fresh "$busy"; check "but not once it asked 10 minutes ago" "$(supply 1 3:11)" "behind 28"
fresh "$busy"; check "nor when a younger one waits too" "$(supply 1 3:11 3:1)" "behind 28"
fresh "$busy"; check "of those behind one that is passed, the older comes first" "$(supply 1 3:9 2:8)" "behind 28"
fresh "$busy"; check "with no slot left anyway it is the cap that refuses" "$(supply 3 3:9)" "no 28"
fresh "$busy"; touch "$T/H/runs/try-line/me"; HOSTED_JOBS=40 "$py" "$here/ci-supply.py" --hosted 2 queue mine=me gone-1 >/dev/null
check "a run given slots leaves the line with them" "$(ls "$T/H/runs/try-line/me" 2>/dev/null) $(HOSTED_JOBS=40 "$py" "$here/ci-supply.py" --hosted 1 queue me | cut -d' ' -f1,5)" " no 30"
AGO=200 fresh "$one"; check "no slot, and no request, from an old file" "$(asks | cut -c1-47) $(cat "$T/calls")" "0 ci-supply: runs/github.json is 3 min old: is  "
rm -f "$T/bin/pgrep"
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
ended() { jq -n --arg s "$1" '{at: (now + 3600), runs: [{id: 77, path: ".github/workflows/try.yml", head_branch: "main", status: $s}], jobs: {}}' >"$T/H/runs/github.json"; }
ended completed
cat >"$T/bin/gh" <<'EOF'
#!/bin/bash
case "$*" in
*contents/.github/workflows/*) printf 'on:\n  workflow_dispatch:\n    inputs:\n      sha:\n' ;;
"workflow run"*) echo >>"$RS_DEV_STATE/dispatches" ;;
"run list"*) echo 77 ;;
"api repos/"*"/actions/runs/77") [ -e "$RS_DEV_STATE/rerun-done" ] && echo '{"status": "completed", "conclusion": "success"}' || echo '{"status": "completed", "conclusion": "cancelled"}' ;;
"api repos/"*"/actions/runs/77/jobs"*) echo '{"jobs": []}' ;;
"run view 77 --log") [ -e "$RS_DEV_STATE/nolog" ] || printf 'try (0)\tRun .ci/scripts/try-part.sh "$COMMAND"\t2026Z %s\n' "part 0 of 1: true" "its output" "part 0 of 1 passed" ;;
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
# A hosted run GitHub calls passed, whose log does not say that the command did, has no result: it is placed again, off hosted.
touch "$T/H/nolog"; : >"$T/sleeps"; : >"$T/H/dispatches"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0 ;; *) [ -s "%s" ] || exit 75 ;; esac\n' "$T/H/dispatches" >"$T/bin/ssh"
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "a hosted run without the last line did not pass" "$rc $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -2 | xargs) $(grep -c '' "$T/H/dispatches")" "0 hosted lost box pass 1"
: >"$T/sleeps"; : >"$T/H/dispatches"; rc=0
BOXRUN_RUNNER=hosted perl -e 'alarm 60; exec @ARGV' bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "a run for hosted alone that stays without its last line is given up at the third loss" "$rc $(grep -c 'given up' "$T/out") $(grep -c '' "$T/H/dispatches")" "255 1 3"
rm "$T/H/nolog"

# With no BOXRUN_RUNNER the list's machines, a line each, come before hosted, which is asked all the same.
printf '#!/bin/bash\ncase "$*" in *"res run --now"*) exit 75 ;; esac\n' >"$T/bin/ssh"; : >"$T/sleeps"
cp "$T/bin/sleep" "$T/sleep.was"; echo 'box server 8 20 - -' >"$T/one"
printf '#!/bin/bash\necho >>"%s"; [ $(grep -c "" "%s") -lt 5 ] || kill -TERM $PPID\n' "$T/sleeps" "$T/sleeps" >"$T/bin/sleep"
printf '#!/bin/bash\ncase "$*" in *ci-supply.py\\ --hosted*) echo no 0 3 0 0 15 0 ;; *) exec "%s" "$@" ;; esac\n' "$(type -ap python3 | sed -n 2p)" >"$T/bin/python3"
RS_DEV_MACHINES=$T/one BOXRUN_RUNNER='' BOXRUN_SPILL=0 bash "$script" true >"$T/out" 2>&1 </dev/null; mv "$T/sleep.was" "$T/bin/sleep"
check "hosted is asked by default" "$(grep -c 'hosted has 0 free slots' "$T/out")" 1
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

# The laptop is a runner whenever it answers, and is asked for nothing more when it does not.
away() { printf '#!/bin/bash\ncase "$*" in *lap.example*) echo >>"%s"; exit %s ;; *"; kb="*) echo 0 ;; esac\n' "$T/lapasks" "$1" >"$T/bin/ssh"; : >"$T/lapasks"; }
away 0; check "a laptop that answers is tried" "$(BOXRUN_RUNNER='' BOXRUN_DRY=1 bash "$script" true 2>&1 </dev/null | grep -c '^boxrun: dry lap: ')" 1
away 255; check "one that is away is asked once" "$(BOXRUN_RUNNER='' BOXRUN_DRY=1 bash "$script" true 2>&1 </dev/null | grep -c '^boxrun: dry lap: ') $(grep -c '' "$T/lapasks")" "0 1"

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
# A machine that is away costs one push a pass, not three and the pauses between them, unless the run is for it alone; a connection dropped by a
# busy sshd is tried again.
mkdir "$T/was"; cp "$T/bin/git" "$T/bin/sleep" "$T/was/"
printf '#!/bin/bash\n[ "$1" != push ] || { echo >>"%s"; echo "$SAYS" >&2; exit 1; }\nexec "%s" "$@"\n' "$T/pushes" "$T/was/git" >"$T/bin/git"; printf '#!/bin/bash\n' >"$T/bin/sleep"
for c in "2:ssh: connect to host lap.example port 22: Operation timed out" "2:ssh: Could not resolve hostname lap.example" "6:kex_exchange_identification: read: Connection reset by peer" "3:ssh: connect to host lap.example port 22: Connection refused"; do
	on="lap box"; [[ $c != 3:* ]] || on=lap
	: >"$T/pushes"; rc=0; SAYS=${c#*:} BOXRUN_RUNNER=$on bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
	check "pushes to a machine that says ${c#*:}" "$rc $(grep -c '' "$T/pushes") $(grep -c "^${c#*:}$" "$T/out")" "255 ${c%%:*} ${c%%:*}"
done
cp "$T/was/"* "$T/bin/"
# A run dropped before it said where it runs never started, though no one can be asked: it goes on waiting. One dropped later is lost.
# Asks share a connection; the run has its own.
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *"|| exit 3"*) echo "kex_exchange_identification: Connection reset by peer" >&2; exit 255 ;; *"res run --now"*) ;; *) exit 0 ;; esac
case "\$*" in *"-- true; rc="*) echo "\$*" | grep -o 'ControlPath=[^ ]*' >>"$T/asked"; exit 0 ;; esac
echo "\$*" | grep -o 'ControlPath=[^ ]*' >>"$T/ran"
[ ! -e "$T/late" ] || { echo "boxrun: box (b) at x, waited 0 s, y" >&2; exit 255; }
[ \$(wc -l <"$T/ran") -ge 2 ] || { echo "Connection closed by 192.0.2.1 port 22" >&2; exit 255; }
EOF
printf '#!/bin/bash\n:\n' >"$T/bin/sleep"
rc=0; BOXRUN_RETRY=0 bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "a run dropped before it started goes on waiting" "$rc $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -1) $(sort -u "$T/asked") $(sort -u "$T/ran")" "0 box	pass ControlPath=~/.ssh/boxrun-%C ControlPath=none"
touch "$T/late"; rc=0; BOXRUN_RETRY=0 bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "a run dropped once under way is lost, placed again, and given up at the third" "$rc $(cut -f3,6 "$T/H/runs/boxrun-results.tsv" | tail -3 | xargs)" "255 box lost box lost box lost"

# A pass needs the machine's own last line. ends HOW...: what each attempt in turn gives, ssh saying 0 each time: nothing, only the first line, the
# first line and output, all of it glued to a line cut short, or all with the exit code N.
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *"res run --now"*) ;; *) exit 0 ;; esac
end=\$(grep -o 'boxrun-end [0-9-]* ' <<<"\$*" | head -1)
case "\$*" in *"-- true; rc="*) [ ! -e "$T/noprobe" ] || { rm "$T/noprobe"; exit 0; }; echo "\${end}0" >&2; exit 0 ;; esac
how=\$(head -1 "$T/how"); sed -i.bak 1d "$T/how"
[ "\$how" = nothing ] || echo "boxrun: box (b) at x, waited 0 s, y" >&2
case "\$how" in nothing | first) ;; middle) echo "half the output" ;; glued) printf 'cut short%s0\n' "\$end" >&2 ;; *) echo "\$end\$how" >&2 ;; esac
EOF
touch "$T/mute"
ends() { printf '%s\n' "$@" >"$T/how"; : >"$T/H/runs/boxrun-results.tsv"; rc=0; BOXRUN_RETRY=0 bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?; echo "$rc $(sed 1d "$T/H/runs/boxrun-results.tsv" | cut -f6 | xargs)"; }
check "ssh gives 0 and nothing ran" "$(ends nothing 0) $(grep -c 'dropped the connection before the run started' "$T/out")" "0 pass 1"
check "ssh gives 0 and the run died in the middle" "$(ends middle 0)" "0 lost pass"
check "ssh gives 0 and the last line is lost" "$(ends first 7)" "7 lost fail"
check "the machine's exit code counts, not ssh's" "$(ends 7) $(ends 255) $(ends 75)" "7 fail 255 fail 75 fail"
check "the last line after one cut short" "$(ends glued) $(grep -c '^cut short$' "$T/out") $(grep -c boxrun-end "$T/out")" "0 pass 1 0"
touch "$T/noprobe"; check "ssh gives 0 to the question whether the run fits" "$(ends 0) $(grep -c 'dropped the connection before the run started' "$T/out")" "0 pass 1"
# The ledger's program that did not arrive whole is not put in place.
printf '#!/bin/bash\nprintf "head\\n/ 0 0 99999999\\n"\n' >"$T/bin/df"; chmod +x "$T/bin/df"
printf '#!/bin/bash\necho 1\n' >"$HOME/.claude/bin/res"; mkdir -p "$T/far/rock-solid" "$T/far/runs"; git init -q "$T/far/rock-solid"; echo old >"$T/far/runs/res"; : >"$T/how"; : >"$T/naps"
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"mv ~/runs/res."*) echo >>"$T/how"; [ \$(wc -l <"$T/how") -ge 2 ] || exec </dev/null
	printf '#!/bin/bash\n' >"$T/bin/flock"; chmod +x "$T/bin/flock"; HOME="$T/far" bash -c "\${@: -1}"; rc=\$?; cp "$T/far/runs/res" "$T/res.\$(wc -l <"$T/how" | tr -d ' ')"; exit \$rc ;; *"; kb="*) echo 0 ;; esac
EOF
rm "$T/mute"; rc=0; bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "half a ledger program is not installed" "$rc $(cat "$T/res.1") $(cmp "$T/res.2" "$HOME/.claude/bin/res" && echo whole) $(grep -c "did not arrive whole on box" "$T/out")" "0 old whole 1"
rm "$T/bin/flock" "$T/bin/df"

# The Mac's ledger is asked only for a run its VM has room for, so one that waits for the VM's memory holds up nobody there; seeds.sh
# takes the cpu that is free on the Mac.
cat >"$HOME/.claude/bin/res" <<EOF
#!/bin/bash
[ "\$1" != ls ] || { echo "capacity 12 cpu 52 GB; running 9 cpu 1 GB; free \$(cat "$T/free") cpu 51 GB"; exit 0; }
echo "\$4" >>"$T/booked"
while [ "\$1" != -- ]; do shift; done; shift; exec "\$@"
EOF
chmod +x "$HOME/.claude/bin/res"; echo 3 >"$T/free"; : >"$T/booked"; : >"$T/naps"
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *"res run --now"*) ;; *) exit 0 ;; esac
[ ! -e "$T/full" ] || exit 75
echo "\$*" | grep -o 'env JOBS=[0-9]* scripts/seeds.sh' >>"$T/cmd"; exit 0
EOF
printf '#!/bin/bash\necho >>"%s"; [ $(grep -c "" "%s") -lt 5 ] || rm -f "%s"\n' "$T/naps" "$T/naps" "$T/full" >"$T/bin/sleep"
touch "$T/full"; rc=0; BOXRUN_RUNNER=rs-test bash "$script" JOBS=4 scripts/seeds.sh TestA >"$T/out" 2>&1 </dev/null || rc=$?
check "a full VM's waiters take no place on the Mac, and seeds take its free cpu" "$rc $(xargs <"$T/booked") $(tail -1 "$T/cmd")" "0 3 env JOBS=3 scripts/seeds.sh"
echo 1 >"$T/free"; : >"$T/booked"; BOXRUN_RUNNER=rs-test bash "$script" JOBS=4 scripts/seeds.sh TestA >"$T/out" 2>&1 </dev/null
check "but under half of what they want not at once" "$(xargs <"$T/booked")" 4
# A VM nobody booked books the run's memory on the Mac. With BOXRUN_WAIT a run that finds no room gives up, and says it did not run.
cp "$HOME/.claude/bin/res" "$T/res.was"
printf '#!/bin/bash\n[ "$1" != ls ] || { echo free 9 cpu 9 GB; cat "%s"; exit 0; }\necho "$6" >>"%s"\nwhile [ "$1" != -- ]; do shift; done; shift; exec "$@"\n' "$T/holds" "$T/booked" >"$HOME/.claude/bin/res"
: >"$T/booked"; : >"$T/holds"; BOXRUN_MEM=8 BOXRUN_RUNNER=rs-test bash "$script" true >"$T/out" 2>&1 </dev/null
echo "running 1 cpu 16 GB rock-solid: lima rs-test" >"$T/holds"; BOXRUN_MEM=8 BOXRUN_RUNNER=rs-test bash "$script" true >"$T/out" 2>&1 </dev/null; check "a VM started by hand has its run's memory booked on the Mac" "$(xargs <"$T/booked")" "8 1"
printf '#!/bin/bash\n' >"$T/bin/sleep"; touch "$T/full"; rc=0; BOXRUN_WAIT=1 BOXRUN_RUNNER=rs-test bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?; rm "$T/full"
check "a run gives up after BOXRUN_WAIT" "$rc $(tail -1 "$T/out")" "75 boxrun: not run: no room for 1 s on rs-test"
cp "$T/res.was" "$HOME/.claude/bin/res"
# rs-ci lends a run the memory of one of its GitHub runners while they are idle and no gate plans; m is what the VM keeps back.
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *"res run --now"*) ;; *) exit 0 ;; esac
case "\$*" in *" m=6"*) exit 0 ;; *) exit 75 ;; esac
EOF
printf '#!/bin/bash\ncase "$*" in *lane*) exit 1 ;; esac\n' >"$T/bin/pgrep"; chmod +x "$T/bin/pgrep"
printf '#!/bin/bash\necho >>"%s"; [ $(grep -c "" "%s") -lt 5 ] || kill -TERM $PPID\n' "$T/naps" "$T/naps" >"$T/bin/sleep"
mkdir -p "$HOME/.cache/rock-solid"; touch "$HOME/.cache/rock-solid/rs-ci.ready"
lent() { : >"$T/booked"; : >"$T/naps"; rc=0; BOXRUN_RUNNER=rs-ci bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?; echo "$rc $(grep -c '' "$T/booked")"; }
hub "2 gate gate/x 5 plan:completed:sys2-gate test:in_progress:ubuntu-latest"; check "an idle runner's memory is lent" "$(lent)" "0 1"
hub "2 gate gate/x 5 changes:completed:sys2-gate seeds:in_progress:ubuntu-latest"; check "not before a gate plans its second stage" "$(lent)" "130 0"
hub "2 gate gate/x 5 plan:in_progress:sys2-gate"; check "not while a gate plans" "$(lent)" "130 0"
hub "2 try try/x 5 try:queued:rs-mac"; check "not while a job wants the runner" "$(lent)" "130 0"
rm "$T/bin/pgrep"; ended completed
# The laptop's night sweep waits for our runs and our runs for its job to end, so a run that fits cancels it, also beside another run
# that holds the heavy lock; one that does not fit leaves it.
echo "lap dev@lap.example" >>"$T/hosts"; mkdir -p "$T/bin.was"; cp "$T/bin/gh" "$T/bin.was/"
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *"flock -n "*"true && pgrep"*) exit 1 ;; *"-- true; rc="*) [ ! -e "$T/full" ] || exit 75; exit 0 ;;
*"res run --now"* | *"pgrep -x Runner.Worker >/dev/null") ;; *) exit 0 ;; esac
case "\$*" in *"res run --now"*) [ ! -e "$T/worker" ] || exit 75 ;; *) [ -e "$T/worker" ] ;; esac
EOF
printf '#!/bin/bash\ncase "$*" in "run view"*) echo "sweep-night main" ;; "run cancel 9") rm "%s" ;; *) exit 1 ;; esac\n' "$T/worker" >"$T/bin/gh"
printf '#!/bin/bash\necho >>"%s"; [ $(grep -c "" "%s") -lt 5 ] || kill -TERM $PPID\n' "$T/naps" "$T/naps" >"$T/bin/sleep"
night() { hub "9 sweep-night main 5 seeds:in_progress:night"; touch "$T/worker"; : >"$T/naps"; rc=0; BOXRUN_RUNNER=lap bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?; echo "$rc $(ls "$T/worker" 2>/dev/null | wc -l | tr -d ' ')"; }
check "a run that fits cancels the night sweep, whoever holds the lock" "$(night)" "0 0"
touch "$T/full"; check "one that does not fit leaves it" "$(night)" "130 1"; rm "$T/full" "$T/worker"; cp "$T/bin.was/gh" "$T/bin/gh"; ended completed

# TLC takes the workers the Mac has free, from half of what it asks; a long one takes the Mac's VM last.
printf '#!/bin/bash\n' >"$T/bin/pgrep"; chmod +x "$T/bin/pgrep" # its VM is up, whatever machine this runs on
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0 ;; esac\n' >"$T/bin/ssh"
tlc() { BOXRUN_RUNNER=$1 BOXRUN_DRY=1 bash "$script" "${@:2}" 2>&1 </dev/null | sed -nE 's/^boxrun: dry rs-ci: ([^,]*), [a-z ]*: (.*[^ ]) *$/\1; \2/p'; }
echo 3 >"$T/free"; check "TLC takes the Mac's free cpu" "$(tlc rs-ci WORKERS=4 scripts/models.sh ci x/ci.cfg)" "3 cpu 6 GB; env WORKERS=3 scripts/models.sh ci x/ci.cfg"
echo 1 >"$T/free"; check "but not under half" "$(tlc rs-ci WORKERS=4 scripts/models.sh ci x/ci.cfg)" "4 cpu 6 GB; env WORKERS=4 scripts/models.sh ci x/ci.cfg"
echo 3 >"$T/free"; check "nor does another command" "$(tlc rs-ci JOBS=4 scripts/lint.sh)" "4 cpu 6 GB; env JOBS=4 scripts/lint.sh"
cat >"$T/bin/ssh" <<EOF
#!/bin/bash
case "\$*" in *"; kb="*) echo 0; exit 0 ;; *"res run --now"*) ;; *) exit 0 ;; esac
case "\$*" in *lima-rs-ci*) echo rs-ci >>"$T/asks" ;; *) echo other >>"$T/asks"; exit 75 ;; esac
EOF
printf '#!/bin/bash\ncase "$*" in *ci-supply.py\\ --hosted*) echo hosted >>"%s"; echo no 0 3 0 0 15 0 ;; *) exec "%s" "$@" ;; esac\n' "$T/asks" "$(type -ap python3 | sed -n 2p)" >"$T/bin/python3"
printf '#!/bin/bash\necho >>"%s"; [ $(grep -c "" "%s") -lt 60 ] || kill -TERM $PPID; /bin/sleep 1\n' "$T/naps" "$T/naps" >"$T/bin/sleep"
chmod +x "$T/bin/"*
first() { : >"$T/asks"; : >"$T/naps"; BOXRUN_RUNNER='' BOXRUN_SPILL=2 bash "$script" "$@" >"$T/out" 2>&1 </dev/null; uniq "$T/asks" | xargs; }
check "a short TLC run takes the Mac's VM at once" "$(first scripts/models.sh ci compare/ci.cfg)" "rs-ci"
check "called from a directory below the root too" "$(cd "$here" && first scripts/models.sh ci compare/ci.cfg)" "rs-ci"
check "a long one once hosted refused it" "$(first scripts/models.sh ci compare/ci.cfg none/ci.cfg)" "other hosted rs-ci"
# Interrupted while its hosted run is held, boxrun cancels the run and lifts the hold, so preempt.py does not rerun it.
ended in_progress; rm -f "$held" "$T/H/rerun-done"
printf '#!/bin/bash\ncase "$*" in *"; kb="*) echo 0; exit 0 ;; esac\nexit 75\n' >"$T/bin/ssh"
printf '#!/bin/bash\ncase "$*" in *ci-supply.py\\ --hosted*) echo yes 1 0 0 0 15 0 ;; *) exec "%s" "$@" ;; esac\n' "$(type -ap python3 | sed -n 2p)" >"$T/bin/python3"
printf '#!/bin/bash\ntouch "%s"; kill -TERM $PPID\n' "$held" >"$T/bin/sleep"
rc=0; BOXRUN_RUNNER="box hosted" bash "$script" true >"$T/out" 2>&1 </dev/null || rc=$?
check "an interrupted boxrun lifts its hosted run's hold" "$rc $(ls "$held" 2>/dev/null)" "130 "

[ $fail = 0 ] || cat "$T/out"
exit $fail
