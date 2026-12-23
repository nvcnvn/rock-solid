#!/bin/bash
# deeprun.sh [--dry] <cfg...>: checks deep TLC configurations on GitHub's hosted runners at the current worktree's
# committed HEAD, one job each under DEEP_LIMIT 19,800 s; a deep run never takes the box or the Mac.
#   scripts/dev/deeprun.sh epoch/deep-full.cfg              a configuration, with or without models/
#   scripts/dev/deeprun.sh 'recall/deep-*.cfg'              a glob, matched under models/
# At most MAX_CFGS configurations a call, as each job holds a hosted runner for up to 5.5 hours. It pushes
# HEAD to try/<worktree>-deep (force), dispatches main's models workflow with config to check it out, waits, prints
# each job's result, each configuration's result line (its depth, distinct states and seconds) and the
# failed jobs' log tails, and deletes the branch. A configuration that passed at the same spec,
# configuration and TLC pin prints its cached result without running. A newer run on the same branch
# cancels the older. --dry says which configurations and how many jobs, and sends nothing. On a cloud machine it waits for its
# jobs' places among the 3 hosted ones the machine may have, behind the gates.
# The body is one block, read whole before it runs (ghrun.sh, which it sources, at its start).
{
set -euo pipefail
MAX_CFGS=3 dry=
[ "${1:-}" != --dry ] || { dry=1; shift; }
[ $# -gt 0 ] || { echo "usage: $0 [--dry] <models/<model>/deep*.cfg, path or glob...>" >&2; exit 2; }
. "$(dirname "$0")/ghrun.sh"

set -- "${@#models/}"
# Unquoted: each argument may be a glob, and each must match.
# shellcheck disable=SC2048
cfgs=$(cd "$(git rev-parse --show-toplevel)/models" && ls -d -- $* | sort -u)
if bad=$(grep -Evx '[A-Za-z0-9_-]+/deep[A-Za-z0-9._-]*\.cfg' <<<"$cfgs"); then
	echo "deeprun: not deep configurations: $(echo $bad); a heavy one is past a hosted job's 6 hours and runs only at milestones" >&2
	exit 2
fi
n=$(grep -c . <<<"$cfgs")
((n <= MAX_CFGS)) || { echo "deeprun: $n configurations; at most $MAX_CFGS a call" >&2; exit 2; }
cfgs=$(echo $cfgs)

[ -z "$dry" ] || { echo "deeprun: would check in $n hosted jobs at $(git rev-parse --short HEAD), on try/$(dev_who)-deep: $cfgs"; exit 0; }
dev_keep_log deeprun
ghrun_branch "try/$(dev_who)-deep"
ghrun_workflow models.yml
grep -q '^      config:' <<<"$wf_yaml" ||
	{ echo "deeprun: $wf_ref's models workflow has no config input (rebase on main)" >&2; exit 2; }
ghrun_push
asked=$(date +%s) said=
[ -z "$dev_cloud" ] || until ghrun_hosted "$n" "$asked" queue; do
	[ "$refused" = "$said" ] || echo "deeprun: $(date +%H:%M): $refused; looking again every 30 s" >&2
	said=$refused
	sleep 30
done
ghrun_dispatch models.yml -f config="$cfgs"
echo "deeprun: run $id on $branch at ${sha:0:12}: $cfgs" >&2
echo "deeprun: https://github.com/$dev_repo/actions/runs/$id" >&2

ghrun_wait "$id"
ghrun_ask run view "$id" --log | awk -F'\t' '{ sub(/^[^ ]* /, "", $3) } $3 ~ /^(ok   |FAIL )/ { print $3 }' | sort -u || true
case $conclusion in
success) exit 0 ;;
failure) ghrun_tails "$id"; exit 1 ;;
esac
echo "deeprun: ${conclusion:-gone from GitHub}, by a newer deep run on $branch by hand or by a time limit: its result is unknown" >&2
exit 255
}
