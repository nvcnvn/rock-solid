#!/bin/bash
# rs-test-selftest.sh [rs-test.sh]: stubbed check of rs-test.sh hold (no VM): one hold at a time, no stop while a boxrun run is in
# the VM, an unreachable guest is stopped at once.
set -u
script=${1:-$(dirname "$0")/rs-test.sh}
T=$(mktemp -d); mkdir -p $T/bin $T/home/.lima
cat >$T/bin/limactl <<S
#!/bin/bash
case \$1 in
list) [ "\$2" = -q ] && echo rs-test || { rm $T/broken 2>/dev/null && echo Broken || { [ -e $T/vm ] && echo Running || echo Stopped; }; } ;;
start) [ ! -e $T/vm ] || exit 1; touch $T/vm; [ ! -e $T/startfail ] ;;
stop) echo stop >>$T/stops; rm -f $T/vm ;;
shell) [ ! -e $T/unreachable ] || exit 255
	[ ! -e $T/hang ] || exit 124
	case "\$*" in *pgrep*) [ -e $T/run ] ;; esac ;;
esac
S
printf '#!/bin/bash\n/bin/sleep 0.1\n' >$T/bin/sleep
# Linux has no shlock; the scripts are the Mac's, the test is not.
command -v shlock >/dev/null || printf '#!/bin/sh\n[ ! -e "$2" ] || ! kill -0 "$(cat "$2")" 2>/dev/null || exit 1\necho "$4" >"$2"\n' >$T/bin/shlock
chmod +x $T/bin/*
hold() { HOME=$T/home PATH=$T/bin:$PATH exec bash "$script" hold >>$T/out 2>&1; }
fail=0
check() { [ "$2" = "$3" ] && echo "ok   $1" || { echo "FAIL $1: got '$2', want '$3'"; fail=1; }; }
stops() { cat $T/stops 2>/dev/null | wc -l | tr -d " "; }
hold & a=$!; /bin/sleep 1
touch $T/run; hold & b=$!; wait $b
check "a second hold stops nothing" "$(stops)" 0
touch $T/broken; /bin/sleep 1; rm $T/run; /bin/sleep 1; touch $T/run
check "one late answer of the host agent ends nothing" "$(stops) $(ls $T/broken 2>/dev/null)" "0 "
kill $a; /bin/sleep 1
check "no stop while a run is in the VM" "$(stops)" 0
rm $T/run; wait $a; check "stopped once idle" "$(stops)" 1
rm -f $T/stops; touch $T/run; hold & a=$!; /bin/sleep 1; touch $T/unreachable; kill $a; wait $a
check "an unreachable guest is stopped" "$(stops)" 1
# dev_limit's 124, a limactl that hung, is not the guest gone.
rm -f $T/stops $T/unreachable; touch $T/run $T/vm $T/hang
HOME=$T/home PATH=$T/bin:$PATH bash "$script" down >>$T/out 2>&1 & a=$!; /bin/sleep 2
check "down: no stop while a run is in the VM and limactl hangs" "$(stops)" 0
rm -f $T/hang $T/run; wait $a; check "down: stopped once it answers idle" "$(stops)" 1
# No room beside the kernel tests, by their script or one of their programs started by hand; pgrep's own, on a table of this test.
rm $T/bin/limactl; printf '#!/bin/bash\n[ "$1" = -x ] && set -- -x "^$2\\$"; grep -qE -- "$2" "%s"\n' $T/ps >$T/bin/pgrep; chmod +x $T/bin/pgrep
printf 'rs-test vm 6 14 - -\n' >$T/machines
room() { printf '%s\n' "$1" >$T/ps; (export HOME=$T/home RS_DEV_MACHINES=$T/machines RS_DEV_STATE=$T/state; . "$(dirname "$script")/env.sh"; PATH=$T/bin:$PATH; eval "$(dev_room rs-test)"; echo "$RES_CPU $RES_MEM_GB"); }
check "room in the VM" "$(room 'bash -lc a program')" "6 14"
check "none beside the suite" "$(room fuse-review.sh)" "0 0"
check "none beside one of its programs" "$(room 'sudo env CI=true RS_FUSE_DIR=/x ../cmd.test -test.run ^TestX$')" "0 0"
[ $fail = 0 ] || cat $T/out
rm -rf $T; exit $fail
