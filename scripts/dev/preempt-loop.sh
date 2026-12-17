#!/bin/bash
# preempt-loop.sh [--act]: runs preempt.py once a minute, appending to runs/preempt.log; dry-run unless --act.
#   nohup scripts/dev/preempt-loop.sh >/dev/null 2>&1 &   its PID is in runs/preempt-loop.pid
here=$(cd "$(dirname "$0")" && pwd)
. "$here/env.sh"
log=$dev_state/runs/preempt.log
echo $$ >"$dev_state/runs/preempt-loop.pid"
while :; do
	python3 "$here/preempt.py" "$@" >>"$log" 2>&1 || echo "$(date +%FT%T%z) pass failed: exit $?" >>"$log"
	sleep 60
done
