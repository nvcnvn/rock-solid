#!/bin/bash
# night-dispatch.sh: heals the long-running loops (loops.sh) and runs a pass of the watchdog (lane.py watch).
# Run every 10 minutes by the LaunchAgent dev.rock-solid.night-dispatch. Both keep the name of the night sweep, which the watchdog's agent was first
# made for: under a new one the watchdog would stand still from the landing until someone loads the new agent.
set -euo pipefail
export PATH=/opt/homebrew/bin:/usr/bin:/bin
. "$(dirname "$0")/env.sh"
"$(dirname "$0")/loops.sh" heal || true # the fleet and the preempt loop, if stuck
dev_limit 480 "$(dirname "$0")/lane.py" watch >/dev/null || echo "$(date '+%Y-%m-%dT%H:%M%z') the watchdog's pass failed (124: it was cut short)" >&2
