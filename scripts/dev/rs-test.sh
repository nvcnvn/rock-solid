#!/bin/bash
# rs-test.sh up|down|status: the Mac's Linux test runner for boxrun.sh, a Lima VM (rs-test.yaml).
# Its 16 GB and 1 cpu stay reserved in the resource ledger for as long as it runs; boxrun.sh
# reserves each run's cpu only while it runs.
#   up      reserve, then create/start the VM once the reservation fits; returns at once
#   down    wait until no boxrun run is in the VM, then stop it; the reservation ends with it
#   status  the VM's state and the ledger's view
set -euo pipefail
H=$(cd "$(dirname "$0")" && pwd)
. "$H/env.sh"
log=$HOME/.lima/rs-test.log lock=$HOME/.lima/rs-test.hold.lock
# inside: a short question to the guest, under a time limit, as a limactl shell can hang before it reaches it.
inside() { dev_limit 60 limactl shell --workdir / rs-test "$@"; }
# running: Lima calls a VM Broken when its host agent answers late, as under load, so an answer but Stopped counts from the third.
running() {
	local s
	for _ in 1 2 3; do
		s=$(limactl list --format '{{.Status}}' rs-test) || true
		case $s in Running) return 0 ;; Stopped) return 1 ;; esac
		sleep 10
	done
	return 1
}
# stop: once no boxrun run is in the VM (pgrep's 1; any failure to tell counts as busy), but at once when ssh no longer
# reaches the guest.
stop() {
	local rc
	while running && ! dev_gone inside true; do
		rc=0
		inside pgrep -f 'runs/res run' >/dev/null || rc=$?
		[ $rc != 1 ] || break
		echo "rs-test: $(date): a boxrun run is running, or limactl gives no answer; stopping once idle"; sleep 30
	done
	! running || limactl stop rs-test
}
case ${1:-} in
up)
	nohup ~/.claude/bin/res run --cpu 1 --mem 16 --name "rock-solid: lima rs-test" -- "$H/rs-test.sh" hold > "$log" 2>&1 &
	echo "rs-test: reservation pid $!, waiting for 1 cpu / 16 GB; log $log" ;;
hold)
	# One hold at a time: a second one's failed start would stop the first one's VM.
	shlock -f "$lock" -p $$ || { echo "rs-test: another hold has the VM"; exit 0; }
	trap 'stop || true; rm -f "$lock"' EXIT
	trap exit TERM INT HUP
	grep -qx rs-test <<<"$(limactl list -q)" || limactl create --tty=false --name rs-test "$H/rs-test.yaml"
	limactl start --tty=false rs-test
	echo "rs-test: up $(date)"
	while running; do sleep 30 & wait $!; done ;;
down) stop ;;
status) limactl list rs-test; ~/.claude/bin/res ls | grep -F 'lima rs-test' || true ;;
*) echo "usage: $0 up|down|status" >&2; exit 2 ;;
esac
