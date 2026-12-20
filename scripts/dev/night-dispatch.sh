#!/bin/bash
# night-dispatch.sh: heals the long-running loops (loops.sh), runs a pass of the watchdog (lane.py watch), then
# starts the night sweep (sweep-night.yml) from main's tip when the runner labelled `night` is online and idle, no sweep-night run is queued or
# running and no boxrun waits for room in the Mac's ledger (an agent's run comes before the sweep); otherwise does nothing.
# Run every 10 minutes by the LaunchAgent dev.rock-solid.night-dispatch: GITHUB_TOKEN cannot list self-hosted
# runners, the user's gh can (from launchd, not cron: gh's token is in the login keychain, which cron cannot read).
# One line per dispatch in ~/Library/Logs/rs-night-dispatch.log.
set -euo pipefail
export PATH=/opt/homebrew/bin:/usr/bin:/bin
"$(dirname "$0")/loops.sh" heal || true # the fleet and the preempt loop, if stuck
. "$(dirname "$0")/env.sh"
dev_limit 480 "$(dirname "$0")/lane.py" watch >/dev/null || echo "$(date '+%Y-%m-%dT%H:%M%z') the watchdog's pass failed (124: it was cut short)" >&2
R=$dev_repo
idle=$(gh api "repos/$R/actions/runners" -q \
	'[.runners[] | select(any(.labels[]; .name == "night")) | select(.status == "online" and (.busy | not))] | length')
[ "$idle" -gt 0 ] || exit 0
active=$(gh run list -R "$R" -w sweep-night.yml -L 20 --json status -q '[.[] | select(.status != "completed")] | length')
[ "$active" = 0 ] || exit 0
! grep -q '^ *waiting .* boxrun ' <<<"$(~/.claude/bin/res ls 2>/dev/null)" || exit 0
gh workflow run sweep-night.yml -R "$R" --ref main
echo "$(date '+%Y-%m-%dT%H:%M%z') dispatched sweep-night at main $(gh api "repos/$R/commits/main" -q .sha | cut -c1-9)" \
	>>"$HOME/Library/Logs/rs-night-dispatch.log"
