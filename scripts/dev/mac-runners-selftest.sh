#!/bin/bash
# mac-runners-selftest.sh: ../mac-runners.sh with a limactl that hangs: up gives up, and the heartbeat outlives one silence or two, not three
# in a row, offering no runner meanwhile. gh, the ledger and sleep are stubbed.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/home/.claude/bin" "$T/home/Library/Logs"
export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/none PATH=$T/bin:$PATH PROBE_SECONDS=1
fail=0
check() { [ "$2" = "$3" ] || { echo "FAIL $1: got '$2', want '$3'"; fail=1; }; }
# limactl answers the nth call by the nth letter of $T/answers: h hangs, o is yes, anything else (the end too) is no.
cat >"$T/bin/limactl" <<'S'
#!/bin/bash
echo "$*" >>"$T/limactl"
n=$(wc -l <"$T/limactl")
case $(cut -c$((n)) "$T/answers") in h) trap '' ALRM TERM; /bin/sleep 30 ;; o) exit 0 ;; *) exit 3 ;; esac
S
cat >"$T/bin/gh" <<'S'
#!/bin/bash
case "$*" in "variable set"*) echo "$*" >>"$T/offers" ;; esac
S
mkdir -p "$T/state/runs"
jq -n '{at: now, runs: [], jobs: {}, runners: [range(2) | {status: "online", labels: [{name: "rs-mac"}, {name: "rs-ci"}]}]}' >"$T/state/runs/github.json"
printf '#!/bin/bash\necho "$1" >>"$T/slept"\n' >"$T/bin/sleep"
printf '#!/bin/bash\necho "capacity 12 cpu 52 GB; running 0 cpu 0 GB; free 12 cpu 52 GB"\n' >"$HOME/.claude/bin/res"
chmod +x "$T/bin/"* "$HOME/.claude/bin/res"
# heartbeat ANSWERS: its exit code, the calls to the VM and the offers it made.
heartbeat() {
	echo "$1" >"$T/answers"; : >"$T/limactl"; : >"$T/offers"
	bash "$here/../mac-runners.sh" heartbeat >"$T/out" 2>&1
	echo "$? $(wc -l <"$T/limactl" | tr -d ' ') $(wc -l <"$T/offers" | tr -d ' ')"
}
check "three silences in a row" "$(heartbeat hhho)" "1 3 0"
check "it says why, each time" "$(grep -c 'did not answer in 1 s; launchd may have no right to read its folder' "$T/out")" 3
check "two, an answer, and two more" "$(heartbeat hhohhoon)" "1 8 3"
check "a runner that stopped" "$(heartbeat onoo)" "1 2 1"
echo h >"$T/answers"; : >"$T/limactl"; : >"$T/slept"; rc=0
bash "$here/../mac-runners.sh" up >"$T/out" 2>&1 || rc=$?
check "up on a VM that does not answer" "$rc $(wc -l <"$T/limactl" | tr -d ' ') $(grep -c 'rs-ci did not answer' "$T/out") $(wc -l <"$T/slept" | tr -d ' ')" "1 1 1 0"
[ $fail = 0 ] && echo "mac-runners-selftest: ok"
exit $fail
