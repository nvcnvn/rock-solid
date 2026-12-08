#!/bin/bash
# mac-runners.sh up|down|status: the Mac's two GitHub self-hosted runners (label rs-mac) that take part of
# the gate's model and seeds matrices. A runner holds nothing in the resource ledger while idle; a job
# reserves its cpu and memory through RS_WRAP in the runner's .env. While they're up, a heartbeat sets the
# repository variable MAC_RUNNERS to "N@epoch:F", how many there are, when, and the cpu the Mac's ledger
# has free of other work, every 2 minutes while every listener lives. The gate's plan gives them jobs only
# while it is under 10 minutes old, so a Mac that sleeps or loses a listener stops getting jobs within 10
# minutes, and counts one runner per 4 cpu free. down stops the heartbeat and clears the
# variable first, then waits until no gate job is queued or running on them before it stops them.
set -u
n_runners=2
# rs_mac_jobs prints how many gate jobs are queued or running on the rs-mac label.
rs_mac_jobs() {
  local ids id jobs=
  ids=$(gh run list --repo nvcnvn/rock-solid --workflow gate.yml --status queued --limit 100 --json databaseId -q '.[].databaseId' &&
    gh run list --repo nvcnvn/rock-solid --workflow gate.yml --status in_progress --limit 100 --json databaseId -q '.[].databaseId') || return 1
  for id in $ids; do
    jobs+=$(gh api --paginate "repos/nvcnvn/rock-solid/actions/runs/$id/jobs?per_page=100" \
      -q '.jobs[] | select(.status != "completed" and any(.labels[]; . == "rs-mac")) | .id') || return 1
    jobs+=$'\n'
  done
  grep -c . <<<"$jobs" || true
}
case "${1:-status}" in
up)
  for n in $(seq 1 $n_runners); do
    d=$HOME/actions-runner-rs-$n
    pgrep -f "$d/bin/Runner.Listener" >/dev/null && continue
    (cd "$d" && nohup ./run.sh >run.log 2>&1 &)
  done
  sleep 10
  pkill -f "mac-runners.sh heartbeat" 2>/dev/null
  nohup "$0" heartbeat >"$HOME/actions-runner-rs-1/heartbeat.log" 2>&1 &
  ;;
heartbeat)
  while :; do
    for n in $(seq 1 $n_runners); do
      pgrep -f "$HOME/actions-runner-rs-$n/bin/Runner.Listener" >/dev/null || exit 1
    done
    # The ledger's cpu less every entry but the runners' own jobs and the fleet's, whose chunk ends within a
    # minute of a runner's job waiting in the ledger (tools/fleet).
    free=$("$HOME/.claude/bin/res" ls 2>/dev/null | awk 'NR == 1 { f = $2; next } !/ rock-solid-gh-runner-[0-9]+$/ && !/  rock-solid fleet:/ { f -= $2 }
      END { if (NR) printf "%d", (f > 0 ? f : 0) }')
    gh variable set MAC_RUNNERS --repo nvcnvn/rock-solid --body "$n_runners@$(date +%s)${free:+:$free}"
    sleep 120
  done
  ;;
down)
  pkill -f "mac-runners.sh heartbeat"
  gh variable delete MAC_RUNNERS --repo nvcnvn/rock-solid 2>/dev/null
  until n=$(rs_mac_jobs) && [ "$n" = 0 ]; do
    echo "mac-runners: ${n:-an unknown number of} gate jobs queued or running on rs-mac; waiting" >&2
    sleep 30
  done
  for n in $(seq 1 $n_runners); do
    pid=$(pgrep -f "$HOME/actions-runner-rs-$n/bin/Runner.Listener") && kill "$pid"
  done
  ;;
status)
  gh variable get MAC_RUNNERS --repo nvcnvn/rock-solid 2>/dev/null || echo "MAC_RUNNERS unset"
  gh api repos/nvcnvn/rock-solid/actions/runners -q '.runners[]|select(.labels[].name=="rs-mac")|"\(.name) \(.status) busy=\(.busy)"'
  ;;
esac
