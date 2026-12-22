#!/bin/bash
# Starts, stops or shows the fleet (tools/fleet), which keeps the idle cores of every host in its
# list of machines (scripts/dev/machines, read as the loop starts) sweeping seeds (docs/design/testing-fleet.md).
#   fleet.sh start [run flags]   builds tools/fleet from this checkout and runs its loop in the background
#   fleet.sh stop                ends the loop, which first ends every chunk it runs and records none
#   fleet.sh status              the loop binary's commit; per host: cores, idle now, what runs since when,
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
case ${1:-status} in
start)
	shift
	running && { echo "fleet: already running, pid $(cat "$dir/pid")" >&2; exit 1; }
	go build -buildvcs=true -o "$dir/fleet" ./tools/fleet
	nohup "$dir/fleet" run -dir "$dir" -repo "$PWD" "$@" >>"$dir/log" 2>&1 </dev/null &
	echo $! >"$dir/pid"
	echo "fleet: started, pid $!, log $dir/log"
	;;
stop)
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
	go run ./tools/fleet status -dir "$dir"
	;;
mutate) shift; go run ./tools/fleet mutate -dir "$dir" -repo "$PWD" "$@" ;;
log) tail -n 30 "$dir/log" ;;
*) sed -n '2,14p' "$0" >&2; exit 2 ;;
esac
