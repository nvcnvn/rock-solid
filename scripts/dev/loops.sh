#!/bin/bash
# loops.sh [status | heal | on [fleet|preempt] | off [fleet|preempt]]
# The Mac's two long-running programs, kept alive by launchd (dev.rock-solid.fleet, dev.rock-solid.preempt: started at
# login, restarted when they end):
#   fleet    runs seed sweeps on the idle cores of the Mac, the box and the laptop
#   preempt  cancels less important GitHub runs while a gate waits for a runner
# status (default): one line each, exit 1 if one is off or made no pass for 30 minutes; with no name, also the jobs launchd starts by the
# clock or on a connection: night-dispatch, whose passes are the watchdog's (lane.py watch), health, rs-ci, rs-ci-res. heal: restarts a stuck one;
# run every 10 minutes by dev.rock-solid.night-dispatch. off lasts across reboots, until on.
h=$(cd "$(dirname "$0")" && pwd)
. "$h/env.sh"
d=gui/$(id -u)
cmd=${1:-status}
rc=0
names='fleet preempt'
[ "$cmd" != status ] || names="$names night-dispatch health rs-ci rs-ci-res"
for n in ${2:-$names}; do
	label=dev.rock-solid.$n limit=30 at=''
	case $n in
	fleet) beat=$HOME/.cache/rock-solid/fleet/state.json ;;
	preempt) beat=$dev_state/runs/preempt-state.json ;;
	night-dispatch) beat='' at=$(jq -r '.watch.at // 0 | floor' "$dev_state/lanes.json" 2>/dev/null) ;;
	health) beat=$dev_state/runs/pipeline-health.tsv limit=420 ;; # four times a day
	rs-ci) beat=$HOME/.cache/rock-solid/rs-ci.tick ;;
	rs-ci-res) beat='' ;;
	*) echo "no loop $n: $names" >&2; exit 2 ;;
	esac
	case $cmd:$n in status:* | *:fleet | *:preempt) ;; *) echo "$cmd is for fleet and preempt; install.py agents $n loads that one" >&2; exit 2 ;; esac
	case $cmd in
	on) launchctl enable "$d/$label"; launchctl print "$d/$label" >/dev/null 2>&1 || launchctl bootstrap "$d" "$HOME/Library/LaunchAgents/$label.plist" || rc=1; continue ;;
	off) launchctl disable "$d/$label"; launchctl bootout "$d/$label" || rc=1
		# bootout returns before the job is gone, and an "on" that still finds it would start nothing.
		for _ in $(seq 60); do launchctl print "$d/$label" >/dev/null 2>&1 || continue 2; sleep 1; done
		echo "$n: still there a minute after it was told to end" >&2; rc=1; continue ;;
	status | heal) ;;
	*) sed -n 2,9p "$0" >&2; exit 2 ;;
	esac
	if ! launchctl print "$d/$label" >/dev/null 2>&1; then
		case $n in fleet | preempt) how="loops.sh on $n" ;; *) how="install.py agents $n" ;; esac
		[ "$cmd" = heal ] || { echo "$n: OFF (start it: $h/$how)"; rc=1; }
		continue
	fi
	[ "$n" != rs-ci-res ] || { echo "$n: ok, answers when asked"; continue; }
	[ -z "$beat" ] || at=$(stat -c %Y "$beat" 2>/dev/null || stat -f %m "$beat" 2>/dev/null)
	age=$((($(date +%s) - ${at:-0}) / 60))
	if [ $age -lt $limit ]; then
		[ "$cmd" = heal ] || echo "$n: ok, last pass $age min ago"
	elif [ "$cmd" = heal ]; then
		launchctl kickstart -k "$d/$label"
		echo "$(date +%FT%T%z) restarted $n: no pass for $age min" >>"$HOME/Library/Logs/rs-loops.log"
	else
		case $n in fleet | preempt) how="heal restarts it within 10" ;; *) how="launchctl print $d/$label" ;; esac
		[ "${at:-0}" != 0 ] && age="no pass for $age min" || age="no pass on record"
		echo "$n: STUCK, $age ($how)"
		rc=1
	fi
done
exit $rc
