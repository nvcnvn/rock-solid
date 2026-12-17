#!/bin/bash
# loops.sh [status | heal | on [fleet|preempt] | off [fleet|preempt]]
# The Mac's two long-running programs, kept alive by launchd (dev.rock-solid.fleet, dev.rock-solid.preempt: started at
# login, restarted when they end):
#   fleet    runs seed sweeps on the idle cores of the Mac, the box and the laptop
#   preempt  cancels less important GitHub runs while a gate waits for a runner
# status (default): one line each, exit 1 if one is off or made no pass for 30 minutes. heal: restarts a stuck one; run
# every 10 minutes by dev.rock-solid.night-dispatch. off lasts across reboots, until on.
h=$(cd "$(dirname "$0")" && pwd)
. "$h/env.sh"
d=gui/$(id -u)
cmd=${1:-status}
rc=0
for n in ${2:-fleet preempt}; do
	label=dev.rock-solid.$n
	case $n in
	fleet) beat=$HOME/.cache/rock-solid/fleet/state.json ;;
	preempt) beat=$dev_state/runs/preempt-state.json ;;
	*) echo "no loop $n: fleet or preempt" >&2; exit 2 ;;
	esac
	case $cmd in
	on) launchctl enable "$d/$label"; launchctl print "$d/$label" >/dev/null 2>&1 || launchctl bootstrap "$d" "$HOME/Library/LaunchAgents/$label.plist" || rc=1; continue ;;
	off) launchctl disable "$d/$label"; launchctl bootout "$d/$label" || rc=1; continue ;;
	status | heal) ;;
	*) sed -n 2,9p "$0" >&2; exit 2 ;;
	esac
	if ! launchctl print "$d/$label" >/dev/null 2>&1; then
		[ "$cmd" = heal ] || { echo "$n: OFF (start it: $h/loops.sh on $n)"; rc=1; }
		continue
	fi
	age=$((($(date +%s) - $(stat -f %m "$beat" 2>/dev/null || echo 0)) / 60))
	if [ $age -lt 30 ]; then
		[ "$cmd" = heal ] || echo "$n: ok, last pass $age min ago"
	elif [ "$cmd" = heal ]; then
		launchctl kickstart -k "$d/$label"
		echo "$(date +%FT%T%z) restarted $n: no pass for $age min" >>"$HOME/Library/Logs/rs-loops.log"
	else
		echo "$n: STUCK, no pass for $age min (heal restarts it within 10)"
		rc=1
	fi
done
exit $rc
