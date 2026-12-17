#!/bin/bash
# mac-runners.sh up|down|status|beat: the Mac's two GitHub self-hosted runners (label rs-mac) that take part of
# the gate's model and seeds matrices. They run in the Mac's Lima VM rs-ci (Linux arm64) as systemd services
# actions.runner.*, up while the VM is. A runner holds nothing in the resource ledger while idle; a job books
# its cpu in the Mac's ledger through RS_WRAP in the runner's .env (mac-res, in the VM). While they're up, a
# heartbeat sets the repository variable MAC_RUNNERS to "N@epoch:F", how many there are, when, and the cpu
# the Mac's ledger has free of other work, every 2 minutes while both services are active. The gate's plan
# gives them jobs only while it is under 10 minutes old, so a Mac that sleeps or loses a runner stops getting
# jobs within 10 minutes, and counts one runner per 4 cpu free. down stops the heartbeat and clears the
# variable first, then waits until no gate job is queued or running on them before it stops them.
# beat [GB] sets the variable once, and only while every online runner labelled rs-mac is an rs-ci one (a
# macOS runner there would build no *_linux_test.go file); with GB, both runners while the ledger has GB free:
# rs-ci.sh offers a stopped VM this way, which it starts once a job is queued for it; without, as many as GitHub
# has online.
set -u
. "$(dirname "$0")/dev/env.sh"
n_runners=2
units="actions.runner.nvcnvn-rock-solid.rs-ci-1 actions.runner.nvcnvn-rock-solid.rs-ci-2"
pidf=$HOME/.cache/rock-solid/mac-runners-heartbeat.pid
# stop_heartbeat ends the heartbeat by the pid it wrote, so no pass of it sets the variable again.
stop_heartbeat() {
  local pid
  pid=$(cat "$pidf" 2>/dev/null) || return 0
  kill "$pid" 2>/dev/null || true
  rm -f "$pidf"
}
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
# beat [GB]: one pass of the heartbeat, inline so that killing the heartbeat leaves no pass running.
beat() {
  local bad online n=$n_runners
  read -r bad online < <(gh api repos/nvcnvn/rock-solid/actions/runners -q '[.runners[] | select(.status == "online")]
    | "\([.[] | select(any(.labels[]; .name == "rs-mac") and all(.labels[]; .name != "rs-ci"))] | length) \([.[] | select(any(.labels[]; .name == "rs-ci"))] | length)"')
  [ "$bad" = 0 ] || { echo "mac-runners: a runner labelled rs-mac is not rs-ci; not offered" >&2; return 1; }
  # With the VM up (no GB), only the runners GitHub has online: a service systemd calls active may not be.
  [ -n "${1:-}" ] || n=${online:-0}
  [ "$n" -gt 0 ] || { echo "mac-runners: no rs-ci runner online; not offered" >&2; return 1; }
  # The ledger's cpu less every entry but the runners' own jobs and the fleet's, whose chunk ends within a
  # minute of a runner's job waiting in the ledger (tools/fleet); and its free memory.
  read -r free mem < <("$HOME/.claude/bin/res" ls 2>/dev/null | awk 'NR == 1 { f = $2; m = $(NF - 1); next } !/ rock-solid-gh-runner-[0-9]+$/ && !/  rock-solid fleet:/ { f -= $2 }
    END { if (NR) printf "%d %d\n", (f > 0 ? f : 0), m }')
  [ -z "${1:-}" ] || [ "${mem:-0}" -ge "$1" ] || return 1
  gh variable set MAC_RUNNERS --repo nvcnvn/rock-solid --body "$n@$(date +%s)${free:+:$free}"
}
# vm COMMAND...: asks the VM something short, under a time limit (exit 124): started by launchd, limactl can block for ever opening the
# VM's folder on an external drive, though it works from a session (2026-12-17).
vm() {
  local rc=0
  dev_limit "${PROBE_SECONDS:-60}" limactl shell --workdir / rs-ci "$@" </dev/null || rc=$?
  [ $rc != 124 ] || echo "mac-runners: $(date): the VM rs-ci did not answer in ${PROBE_SECONDS:-60} s; launchd may have no right to read its folder (Privacy & Security > Files and Folders), try from a session" >&2
  return $rc
}
case "${1:-status}" in
up)
  vm sudo systemctl start $units || exit 1
  sleep 10
  stop_heartbeat
  nohup "$0" heartbeat >"$HOME/Library/Logs/mac-runners-heartbeat.log" 2>&1 &
  ;;
heartbeat)
  mkdir -p "${pidf%/*}"
  echo $$ >"$pidf"
  silent=0
  while :; do
    rc=0
    vm systemctl is-active --quiet $units || rc=$?
    # One silence may be a busy Mac: nothing is offered then, and the third in a row ends the heartbeat.
    case $rc in
    0) silent=0; beat ;;
    124) silent=$((silent + 1)); [ $silent -lt 3 ] || { echo "mac-runners: no answer three times in a row; the heartbeat ends" >&2; exit 1; } ;;
    *) exit 1 ;;
    esac
    sleep 120
  done
  ;;
beat)
  beat "${2:-}"
  ;;
down)
  stop_heartbeat
  gh variable delete MAC_RUNNERS --repo nvcnvn/rock-solid 2>/dev/null
  until n=$(rs_mac_jobs) && [ "$n" = 0 ]; do
    echo "mac-runners: ${n:-an unknown number of} gate jobs queued or running on rs-mac; waiting" >&2
    sleep 30
  done
  limactl shell --workdir / rs-ci sudo systemctl stop $units
  ;;
status)
  gh variable get MAC_RUNNERS --repo nvcnvn/rock-solid 2>/dev/null || echo "MAC_RUNNERS unset"
  gh api repos/nvcnvn/rock-solid/actions/runners -q '.runners[]|select(.labels[].name=="rs-mac")|"\(.name) \(.status) busy=\(.busy)"'
  ;;
esac
