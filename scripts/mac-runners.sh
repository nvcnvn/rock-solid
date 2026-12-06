#!/bin/bash
# mac-runners.sh up|down|status: the Mac's two GitHub self-hosted runners (label rs-mac) that take part of
# the gate's model matrix. A runner holds nothing in the resource ledger while idle; a job reserves its
# cpu and memory through RS_WRAP in the runner's .env. While they're up, the repository variable
# MAC_RUNNERS names how many there are, and the gate's plan gives them their share of the model jobs at
# twice a hosted runner's speed; down clears it first, so no job waits on a runner that's gone.
set -u
n_runners=2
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
  for n in $(seq 1 $n_runners); do
    pid=$(pgrep -f "$HOME/actions-runner-rs-$n/bin/Runner.Listener") && kill "$pid"
  done
  ;;
status)
  gh variable get MAC_RUNNERS --repo nvcnvn/rock-solid 2>/dev/null || echo "MAC_RUNNERS unset"
  gh api repos/nvcnvn/rock-solid/actions/runners -q '.runners[]|select(.labels[].name=="rs-mac")|"\(.name) \(.status) busy=\(.busy)"'
  ;;
esac
