#!/bin/bash
# rs-ci-selftest.sh [rs-ci.sh]: stubbed check of rs-ci.sh vm (no VM, no API): one vm at a time, no stop while a runner job runs, an unreachable guest stops.
set -u
script=${1:-$(dirname "$0")/rs-ci.sh}
T=$(mktemp -d); mkdir -p $T/bin $T/home/.cache/rock-solid
cat >$T/bin/pgrep <<S
#!/bin/bash
case "\$*" in *"limactl hostagent"*) [ -e $T/vmrunning ] ;; *) exit 1 ;; esac
S
cat >$T/bin/limactl <<S
#!/bin/bash
case \$1 in
start) touch $T/vmrunning; [ ! -e $T/startfail ] ;;
stop) echo stop >>$T/stops; rm -f $T/vmrunning ;;
shell) shift 4; [ ! -e $T/hang ] || exec /bin/sleep 30; [ -e $T/unreachable ] && exit 255
	case "\$*" in "pgrep -x Runner.Worker") [ -e $T/job ] ;; pgrep*) exit 1 ;; *) exit 0 ;; esac ;;
esac
S
printf '#!/bin/bash\nexit 0\n' >$T/bin/gh
printf '#!/bin/bash\n/bin/sleep 0.1\n' >$T/bin/sleep
# Linux has no shlock; the scripts are the Mac's, the test is not.
command -v shlock >/dev/null || printf '#!/bin/sh\n[ ! -e "$2" ] || ! kill -0 "$(cat "$2")" 2>/dev/null || exit 1\necho "$4" >"$2"\n' >$T/bin/shlock
chmod +x $T/bin/*
run() { HOME=$T/home PATH=$T/bin:$PATH exec bash "$script" vm >>$T/out 2>&1; }
fail=0
check() { [ "$2" = "$3" ] && echo "ok   $1" || { echo "FAIL $1: got '$2', want '$3'"; fail=1; }; }
stops() { cat $T/stops 2>/dev/null | wc -l | tr -d " "; }
# 1. a second vm while one holds the VM leaves it alone.
run & a=$!; /bin/sleep 1
touch $T/job; run & b=$!; /bin/sleep 2
if kill -0 $b 2>/dev/null; then check "second vm exits" running exited; kill -9 $b; kill -9 $a; rm -rf $T; exit 1; fi
wait $b; check "second vm exits" "$?" 0
check "second vm stops nothing" "$(stops)" 0
# 2. the holder's exit (TERM) waits for the runner job, then stops.
kill $a; /bin/sleep 1
check "no stop while a job runs" "$(stops)" 0
rm $T/job; wait $a; check "stopped once idle" "$(stops)" 1
check "lock released" "$(ls $T/home/.cache/rock-solid/rs-ci.vm.lock 2>/dev/null)" ""
# 3. a failed start with a job running in the guest does not stop it until the job ends.
rm -f $T/stops; touch $T/startfail $T/job
run & a=$!; /bin/sleep 1
check "failed start keeps a busy VM" "$(stops)" 0
rm $T/job; wait $a; check "failed start stops once idle" "$(stops)" 1
# 4. an unreachable guest is stopped at once.
rm -f $T/stops $T/startfail; touch $T/job
run & a=$!; /bin/sleep 1; touch $T/unreachable; kill $a; wait $a
check "unreachable guest stopped" "$(stops)" 1
# 5. a probe that hangs counts as busy and ends: tick returns, and the VM stays up.
rm -f $T/stops $T/unreachable $T/job; touch $T/vmrunning $T/hang $T/home/.cache/rock-solid/rs-ci.ready
echo $$ >$T/home/.cache/rock-solid/mac-runners-heartbeat.pid
t0=$(date +%s); HOME=$T/home PATH=$T/bin:$PATH PROBE_SECONDS=1 bash "$script" tick >>$T/out 2>&1
check "tick outlives a hung probe" "$? $(($(date +%s) - t0 < 10)) $(stops)" "0 1 0"
# 6. a limactl that hangs while a runner job runs is not the guest gone: the vm's end waits for the job.
rm -f $T/stops $T/hang $T/vmrunning $T/home/.cache/rock-solid/{rs-ci.ready,mac-runners-heartbeat.pid}; touch $T/job
export PROBE_SECONDS=1
run & a=$!; /bin/sleep 1; touch $T/hang; kill $a; /bin/sleep 4
check "no stop while a job runs and limactl hangs" "$(stops)" 0
rm -f $T/hang $T/job; wait $a; check "stopped once it answers idle" "$(stops)" 1
[ $fail = 0 ] || cat $T/out
rm -rf $T; exit $fail
