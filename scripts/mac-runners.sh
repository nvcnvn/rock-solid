#!/bin/bash
# mac-runners.sh up|down|status: the Mac's two GitHub self-hosted runners (label rs-mac) that take part of
# the gate's model matrix. A runner holds nothing in the resource ledger while idle; a job reserves its
# cpu and memory through RS_WRAP in the runner's .env. While they're up, the repository variable
# MAC_RUNNERS names how many there are, and the gate's plan gives them their share of the model jobs at
# twice a hosted runner's speed. down clears it first, so later plans give them nothing, then waits until
# no gate job is queued or running on them before it stops them. While the variable is set and the
# runners are gone (the Mac asleep, a listener dead), their jobs wait until GitHub drops them at 24 h.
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
  gh variable set MAC_RUNNERS --repo nvcnvn/rock-solid --body $n_runners
  ;;
down)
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
