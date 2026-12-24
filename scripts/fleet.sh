#!/bin/bash
# Starts, stops or shows the fleet (tools/fleet), which keeps the idle cores of every host in its
# list of machines (scripts/dev/machines, read as the loop starts) sweeping seeds (docs/design/testing-fleet.md).
#   fleet.sh start [run flags]   builds tools/fleet from this checkout and runs its loop in the background
#   fleet.sh stop                ends the loop, which first ends every chunk it runs and records none
#   fleet.sh status              the loop binary's commit, and whether it runs, as launchd or the pid file says; per host: cores, idle now, what runs since when,
#                                seed-hours today and this week; each mutation run's progress
#   fleet.sh log                 the loop's last lines
#   fleet.sh mutate [-ref r] [-sites re] <model or package dir> [cfg or test ...]   queues a mutation
#                                run of a spec (tools/specmut) or a Go package (tools/gomut), which Linux
#                                hosts run in slices between sweep chunks; its report lands in the fleet
#                                directory
# FLEET_DIR (default ~/.cache/rock-solid/fleet) holds its state; FLEET_SSH_KEY (default
# the key scripts/dev/README.md's private file names) reaches GitHub.
set -euo pipefail
cd "$(dirname "$0")/.."
dir=${FLEET_DIR:-$HOME/.cache/rock-solid/fleet}
key=${FLEET_SSH_KEY:-$(scripts/dev/env.sh | sed -n 's/^key=//p')}
[ -z "$key" ] || export FLEET_SSH_KEY=$key
mkdir -p "$dir"
running() { [ -s "$dir/pid" ] && kill -0 "$(cat "$dir/pid")" 2>/dev/null; }
# On the Mac launchd runs the loop (scripts/dev/loops.sh), which writes no pid file: an old one there may name any program by now.
label=gui/$(id -u)/dev.rock-solid.fleet
launchds() { launchctl print "$label" 2>/dev/null | awk '$1 == "pid" && !p { p = $3 } END { if (p) print p; else exit 1 }'; }
case ${1:-status} in
start)
	shift
	! pid=$(launchds) || { echo "fleet: already running, pid $pid, by launchd (scripts/dev/loops.sh)" >&2; exit 1; }
	running && { echo "fleet: already running, pid $(cat "$dir/pid")" >&2; exit 1; }
	go build -buildvcs=true -o "$dir/fleet" ./tools/fleet
	nohup "$dir/fleet" run -dir "$dir" -repo "$PWD" "$@" >>"$dir/log" 2>&1 </dev/null &
	echo $! >"$dir/pid"
	echo "fleet: started, pid $!, log $dir/log"
	;;
stop)
	! pid=$(launchds) || { echo "fleet: launchd runs it, pid $pid, and would start it again: scripts/dev/loops.sh off fleet" >&2; exit 1; }
	running || { echo "fleet: not running" >&2; exit 1; }
	pid=$(cat "$dir/pid")
	kill "$pid"
	while kill -0 "$pid" 2>/dev/null; do sleep 1; done
	rm -f "$dir/pid"
	echo "fleet: stopped"
	;;
status)
	[ ! -x "$dir/fleet" ] || go version -m "$dir/fleet" | awk '$2 == "vcs.revision" { r = substr($3, 1, 12) }
		$2 == "vcs.modified" && $3 == "true" { m = ", with uncommitted changes" }
		END { if (r != "") print "the loop binary was built at " r m }'
	if pid=$(launchds); then echo "the loop runs, pid $pid, by launchd"
	elif launchctl print "$label" >/dev/null 2>&1; then echo "the loop is not running, though launchd has it: scripts/dev/loops.sh status, and $dir/log"
	elif running; then echo "the loop runs, pid $(cat "$dir/pid")"
	else echo "the loop is not running (scripts/dev/loops.sh on fleet where launchd keeps it, else scripts/fleet.sh start)"; fi
	go run ./tools/fleet status -dir "$dir"
	;;
mutate) shift; go run ./tools/fleet mutate -dir "$dir" -repo "$PWD" "$@" ;;
log) tail -n 30 "$dir/log" ;;
*) sed -n '2,14p' "$0" >&2; exit 2 ;;
esac
