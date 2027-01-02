#!/bin/bash
# Tests how scripts/conform.sh plants lease judges the lease plants, on seed 0 with go, leasedata and java stubbed: a
# trace's content names the verdict the stub TLC gives it (pass, reject, crash), "nodata" has leasedata fail, and a
# plant the go stub's STUB map names "missing" leaves no trace. A plant is caught only by a real violation; a missing
# trace, no data or a TLC crash fails it, and each seed's verdict prints. And that scripts/conform.sh actions names an action
# added to a model's Next, and one taken from it, until the lists follow.
set -euo pipefail
cd "$(dirname "$0")/.."
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
mkdir -p "$d/bin" "$d/cache/rock-solid"
: >"$d/cache/rock-solid/tla2tools-$(sed -n 's/^version=//p' scripts/models.sh).jar"
cat >"$d/bin/go" <<'EOF'
#!/bin/bash
case $1 in
test)
	echo base >"$CONFORM_DIR/lease-0.trace"
	for p in $STUB; do
		case ${p#*=} in
		missing) ;;
		same) echo base >"$CONFORM_DIR/lease-plant-${p%%=*}-0.trace" ;;
		*) echo "${p#*=}" >"$CONFORM_DIR/lease-plant-${p%%=*}-0.trace" ;;
		esac
	done
	;;
build) printf '#!/bin/sh\n[ -f "$1" ] && ! grep -q nodata "$1" || exit 1\nprintf "Trace == <<\\n%%s\\n>>\\n====\\n" "$(cat "$1")"\n' >"$3" && chmod +x "$3" ;;
esac
EOF
cat >"$d/bin/java" <<'EOF'
#!/bin/sh
case $(cat trace_data.tla) in
*crash*) echo "Exception in thread main"; exit 3 ;;
*reject*) printf 'Error: Invariant LeaseSafe is violated.\n/\\ line = 2\n' ;;
*nostep*) printf 'Error: Deadlock reached.\n/\\ line = 1\n' ;;
*slow*) sleep 2; touch "$SURVIVED"; echo "Error: Invariant TraceIncomplete is violated." ;;
*killed*) echo x >>"$KILLS"; [ "$(wc -l <"$KILLS")" -gt "$TIMES" ] || kill -9 $$; echo "Error: Invariant TraceIncomplete is violated." ;;
*) echo "Error: Invariant TraceIncomplete is violated." ;;
esac
EOF
chmod +x "$d/bin"/*
failed=0
# lease STUB WANT_STATUS PATTERN...: conform.sh plants lease on the plants STUB names exits WANT_STATUS and prints a line
# matching each grep -E pattern.
lease() {
	local stub=$1 want=$2 out rc=0
	shift 2
	out=$(env PATH="$d/bin:$PATH" XDG_CACHE_HOME="$d/cache" STUB="$stub" PLANTS="$(sed "s/=[a-z]*//g" <<<"$stub")" FIRST=0 COUNT=1 \
		scripts/conform.sh plants lease 2>&1) || rc=$?
	[ "$rc" = "$want" ] || { echo "conform-test: $stub: exit $rc, want $want:"$'\n'"$out" >&2; failed=1; }
	for p in "$@"; do
		grep -qE -- "$p" <<<"$out" || { echo "conform-test: $stub: no \"$p\" in:"$'\n'"$out" >&2; failed=1; }
	done
}
# actions SED FILE WANT_STATUS PATTERN: conform.sh actions, in a copy whose FILE SED changed, exits WANT_STATUS and prints PATTERN.
actions() {
	local out rc=0
	rm -rf "$d/copy"
	mkdir -p "$d/copy/scripts"
	cp scripts/conform.sh scripts/next-actions.py scripts/conform-untaken.tsv "$d/copy/scripts"
	cp -R models "$d/copy"
	perl -pi -e "$1" "$d/copy/$2"
	out=$("$d/copy/scripts/conform.sh" actions 2>&1) || rc=$?
	[ "$rc" = "$3" ] && grep -q -- "$4" <<<"$out" || { echo "conform-test: actions after $1: exit $rc, want $3 and \"$4\":"$'\n'"$out" >&2; failed=1; }
}
actions '' models/voters/voters.tla 0 ''
actions 's/^Hang\(r\) ==/Stall(r) ==/; s/\bHang\(r\)/Stall(r)/' models/voters/voters.tla 1 "voters's Next takes Stall,"
actions 's/ promote Promote / /' scripts/conform.sh 1 "voters's Next takes Promote,"
actions 's/^epoch\tRotHeader\t.*//' scripts/conform-untaken.tsv 1 "epoch's Next takes RotHeader,"
actions 's/^(epoch\tRotHeader\t-\t).*/$1/' scripts/conform-untaken.tsv 1 "epoch's Next takes RotHeader,"
actions 's/ RotHeader\(d, c\)$/ TRUE/' models/epoch/epoch.tla 1 "RotHeader is no action of epoch's Next"
lease "slowerClock=reject noResumedEnd=same" 0 "^lease slowerClock: caught, rejected on 1 of the 1 " \
	"^lease-plant-slowerClock-0: rejected, invariant LeaseSafe broken by line 1 of 1" "^lease-plant-noResumedEnd-0: not fired$"
lease "halfStep=nostep" 0 "^lease halfStep: caught, rejected on 1 of the 1 " "^lease-plant-halfStep-0: rejected, no step for line 1 of 1"
lease "slowerClock=pass" 1 "^FAIL lease slowerClock: fired on 1 seeds and rejected on none" "^lease-plant-slowerClock-0: PASSED"
lease "slowerClock=missing" 1 "^FAIL lease slowerClock: no data or no verdict on 1 seeds" "^lease-plant-slowerClock-0: NO VERDICT, no data"
lease "fasterClock=nodata" 1 "^FAIL lease fasterClock: no data or no verdict on 1 seeds"
lease "beforeBound=crash" 1 "^FAIL lease beforeBound: no data or no verdict on 1 seeds" \
	"^lease-plant-beforeBound-0: NO VERDICT, no verdict: TLC exited 3"
lease "noResumedEnd=crash" 1 "^FAIL lease noResumedEnd: no data or no verdict"
# With FAIL_FAST, the gate's, a trace's failure ends the run at once, the checks still running too: here a slow trace's,
# which would end after 2 s.
mkdir "$d/fast"
echo slow >"$d/fast/a-slow.trace"
echo reject >"$d/fast/b-reject.trace"
rc=0
out=$(env PATH="$d/bin:$PATH" XDG_CACHE_HOME="$d/cache" SURVIVED="$d/survived" FAIL_FAST=1 JOBS=2 scripts/conform.sh "$d/fast"/*.trace 2>&1) || rc=$?
sleep 3
[ "$rc" != 0 ] && grep -q '^FAIL b-reject: invariant LeaseSafe broken by line 1 of 1' <<<"$out" && [ ! -e "$d/survived" ] ||
	{ echo "conform-test: FAIL_FAST: exit $rc, $([ -e "$d/survived" ] && echo "the slow check ran on, ")output:"$'\n'"$out" >&2; failed=1; }
# A failure expected excuses does not end the run.
rc=0
out=$(env PATH="$d/bin:$PATH" XDG_CACHE_HOME="$d/cache" SURVIVED="$d/survived" FAIL_FAST=1 JOBS=2 \
	CONFORM_EXPECTED="b-reject: invariant LeaseSafe|#0, conform-test" scripts/conform.sh "$d/fast"/*.trace 2>&1) || rc=$?
[ "$rc" = 0 ] && grep -q '^expected failure: b-reject' <<<"$out" && grep -q '^ok   a-slow' <<<"$out" ||
	{ echo "conform-test: FAIL_FAST, an expected failure: exit $rc, output:"$'\n'"$out" >&2; failed=1; }
# A TLC that is killed, as for memory, is run once more.
echo killed >"$d/fast/c-killed.trace"
for times in 1 2; do
	rc=0
	out=$(env PATH="$d/bin:$PATH" XDG_CACHE_HOME="$d/cache" KILLS="$d/kills$times" TIMES=$times scripts/conform.sh "$d/fast/c-killed.trace" 2>&1) || rc=$?
	case $times:$rc:$out in
	1:0:*"ok   c-killed"* | 2:1:*"FAIL c-killed: no verdict: TLC exited 137"*) ;;
	*) echo "conform-test: TLC killed $times times: exit $rc, output:"$'\n'"$out" >&2; failed=1 ;;
	esac
done
# Plants ignore FAIL_FAST: their traces are meant to fail.
FAIL_FAST=1 lease "slowerClock=reject" 0 "^lease slowerClock: caught"
# With no jar it asks for one by models-fetch.sh, which waits between its five tries.
mkdir "$d/nojar"
printf '#!/bin/sh\nexit 22\n' >"$d/nojar/curl"
printf '#!/bin/sh\necho "$1" >>"$WAITS"\n' >"$d/nojar/sleep"
chmod +x "$d/nojar"/*
env PATH="$d/nojar:$d/bin:$PATH" XDG_CACHE_HOME="$d/nocache" WAITS="$d/waits" scripts/conform.sh "$d/fast/b-reject.trace" >/dev/null 2>&1 &&
	{ echo "conform-test: no jar, and no failure" >&2; failed=1; }
[ "$(paste -s -d' ' "$d/waits")" = "5 15 30 60" ] || { echo "conform-test: a jar that can't be fetched was not asked for again: waits $(cat "$d/waits")" >&2; failed=1; }
exit $failed
