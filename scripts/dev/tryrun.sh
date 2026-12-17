#!/bin/bash
# tryrun.sh <command...>: runs a wide check (thousands of seeds, several packages) on GitHub's hosted
# runners at the current worktree's committed HEAD, split across up to MAX_JOBS jobs. Run it from your
# worktree; uncommitted changes are NOT sent.
#   scripts/dev/tryrun.sh scripts/seeds.sh TestFoo TestBar        each job runs its part of every test's seeds
#   scripts/dev/tryrun.sh go test -count=1 ./internal/meta ./internal/lease   each job runs its share of the
#                                                       packages, given as ./paths; with -run, each
#                                                       package must hold a test it names (try.yml fails
#                                                       one that reports "no tests to run")
#   scripts/dev/tryrun.sh scripts/gate-test.sh ./internal/meta ./internal/lease   the same of the gate's own tests of them
#   scripts/dev/tryrun.sh SEEDS=500 scripts/seeds.sh TestFoo      variables before the command pass through,
#   scripts/dev/tryrun.sh env SEEDS=500 scripts/seeds.sh TestFoo  with or without env
# Any other command runs in one job. It pushes HEAD to try/<worktree name> (force), dispatches main's try
# workflow to check it out, waits while a gate run has a job waiting for a runner or the account's try jobs would
# pass TOTAL_CAP (the gate needs the other runners of the account's 20), cancels the seed sweep when its
# jobs and the try jobs would pass it, watches the run, prints each job's result and the tail of each failed job's log,
# and deletes the branch. JOBS=n asks for fewer jobs. A newer run on the same branch cancels the older; TRY_SUFFIX=x
# pushes try/<worktree name>-x instead, so runs from one worktree can go side by side.
# RUNNER=hosted|rs-mac|sys2|auto (default auto) picks where the jobs run. auto takes a self-hosted runner
# with a free slot for every job now by the gate plan's rules (scripts/gate-plan.sh --self-hosted; fewer would run every
# seed in one job past try.yml's 60 min): for scripts/models.sh,
# seeds.sh and go test an idle Mac runner (Linux, in the Lima VM rs-ci) first, then sys2; else hosted, behind any gate.
# seeds.sh and go test skip rs-mac while an online runner labelled rs-mac is not an rs-ci one: a macOS runner
# builds no *_linux_test.go file and runs internal/node's seeds ten times slower.
# The gate and TOTAL_CAP waits apply only to hosted runners.
# The body is one block, read whole before it runs, so an edit to this file never reaches a run
# (ghrun.sh, which it sources, is read at its start).
{
set -euo pipefail
. "$(dirname "$0")/ghrun.sh"
MAX_JOBS=3
TOTAL_CAP=9
[ $# -gt 0 ] || { echo "usage: $0 <command...>" >&2; exit 2; }
# "env A=1 cmd" is sent as "A=1 cmd", the form the try workflow reads past to find seeds.sh or go.
[[ $1 != env || ${2:-} != *=* ]] || shift
ghrun_no_deep "$@"

ghrun_branch "try/$(basename "$(git rev-parse --show-toplevel)")${TRY_SUFFIX:+-$TRY_SUFFIX}"
ghrun_workflow try.yml
[ -n "$wf_yaml" ] || { echo "tryrun: $wf_ref has no .github/workflows/try.yml (rebase on main)" >&2; exit 2; }
cmd=$(printf '%q ' "$@")

word=$1
while [[ $word == *=* ]]; do shift; word=${1:-}; done
case $word in
scripts/seeds.sh | scripts/gate-test.sh | go) jobs=${JOBS:-$MAX_JOBS} ;;
*) jobs=1 ;;
esac
((jobs >= 1 && jobs <= MAX_JOBS)) || { echo "tryrun: JOBS must be 1 to $MAX_JOBS" >&2; exit 2; }

RUNNER=${RUNNER:-auto}
case $RUNNER in hosted | rs-mac | sys2 | auto) ;; *) echo "tryrun: RUNNER must be hosted, rs-mac, sys2 or auto" >&2; exit 2 ;; esac
if ! grep -q '^      runner:' <<<"$wf_yaml"; then
	[ "$RUNNER" = auto ] || [ "$RUNNER" = hosted ] || { echo "tryrun: $wf_ref's try workflow has no runner input (rebase on main)" >&2; exit 2; }
	RUNNER=hosted
fi
if [ "$RUNNER" = auto ]; then
	RUNNER=hosted
	case $word in
	scripts/models.sh | scripts/seeds.sh | scripts/gate-test.sh | go) suits="rs-mac sys2" ;;
	*) suits= ;;
	esac
	runners=$(gh api "repos/$dev_repo/actions/runners" 2>/dev/null || true)
	online=$(jq -r '.runners[] | select(any(.labels[]; .name == "sys2")) | .status' <<<"$runners" 2>/dev/null || true)
	if [ "$word" != scripts/models.sh ] && [ "$(jq '[.runners[] | select(.status == "online" and any(.labels[]; .name == "rs-mac")
		and all(.labels[]; .name != "rs-ci"))] | length' <<<"$runners" 2>/dev/null)" != 0 ]; then
		suits=${suits/rs-mac /}
	fi
	free=$(MAC_RUNNERS=$(gh variable get MAC_RUNNERS 2>/dev/null || true) SYS2_ONLINE=$([ "$online" = online ] && echo yes) \
		GH_REPO=$dev_repo "$(git rev-parse --show-toplevel)/scripts/gate-plan.sh" --self-hosted 2>/dev/null || true)
	if [[ -n $suits && $free =~ ^rs-mac\ ([0-9]+)\ sys2\ ([0-9]+)$ ]]; then
		for r in $suits; do
			n=${BASH_REMATCH[1]}
			[ $r = rs-mac ] || n=${BASH_REMATCH[2]}
			if ((n >= jobs)); then
				RUNNER=$r jobs=$((jobs < n ? jobs : n))
				break
			fi
		done
	fi
fi
parts=$(seq 0 $((jobs - 1)) | paste -s -d, -)

# busy prints the try jobs, then the sweep jobs, queued or running; a try run whose jobs are not listed
# yet counts as MAX_JOBS, and a sweep run not yet down to its record job as the 6 its plan starts.
busy() {
	local wf n id ids c q
	for wf in try.yml sweep.yml; do
		n=0
		q="if .jobs == [] then $MAX_JOBS else [.jobs[] | select(.status != \"completed\")] | length end"
		[ $wf = try.yml ] || q='if .jobs == [] or any(.jobs[]; .status != "completed" and .name != "record") then 6 else 1 end'
		ids=$(ghrun_ask run list --workflow $wf --limit 50 --json databaseId,status \
			-q '.[] | select(.status != "completed") | .databaseId') || return 1
		for id in $ids; do
			c=$(ghrun_ask api "repos/$dev_repo/actions/runs/$id/jobs?per_page=100" -q "$q") || return 1
			n=$((n + c))
		done
		printf '%s ' $n
	done
}

# gates prints the gate runs started (latest attempt) in the last 2 hours that are queued or have a job queued for a hosted
# runner; one waiting only on a self-hosted runner gains nothing from a try run stepping aside, and an older one is stuck
# (sys2-gate down, a Mac runner gone) and must not hold try runs off.
gates() {
	local n=0 id ids since
	since=$(dev_ago 7200)
	ids=$(ghrun_ask run list --workflow gate.yml --limit 50 --json databaseId,status,startedAt \
		-q ".[] | select(.status != \"completed\" and .startedAt >= \"$since\") | .databaseId") || return 1
	for id in $ids; do
		[ "$(ghrun_ask api "repos/$dev_repo/actions/runs/$id/jobs?per_page=100" -q '.jobs == [] or any(.jobs[]; (.status == "queued" or .status == "waiting") and (.labels == [] or any(.labels[]; startswith("ubuntu"))))')" = false ] || n=$((n + 1))
	done
	echo $n
}

ghrun_push
while [ "$RUNNER" = hosted ]; do
	g=$(gates)
	if ((g > 0)); then
		echo "tryrun: $g gate runs wait for runners; checking again in 120 s" >&2
	else
		b=$(busy)
		read -r t sw <<<"$b"
		if ((t + jobs <= TOTAL_CAP)); then
			((t + sw + jobs <= TOTAL_CAP)) || { echo "tryrun: cancelling the sweep's $sw jobs" >&2; ghrun_cancel_sweep; }
			break
		fi
		echo "tryrun: $t try jobs queued or running, $jobs more would pass the cap of $TOTAL_CAP; checking again in 120 s" >&2
	fi
	sleep 120
done

runner=()
[ "$RUNNER" = hosted ] || runner=(-f runner="$RUNNER")
ghrun_dispatch try.yml -f command="$cmd" -f parts="[$parts]" ${runner[@]+"${runner[@]}"}
echo "tryrun: run $id on $branch at ${sha:0:12} in $jobs jobs on $RUNNER: $cmd" >&2
echo "tryrun: https://github.com/$dev_repo/actions/runs/$id" >&2

ghrun_wait "$id"
case $conclusion in
success) exit 0 ;;
failure) ghrun_tails "$id"; exit 1 ;;
esac
echo "tryrun: ${conclusion:-gone from GitHub}, by a newer try run on $branch by hand or by a time limit: the command's result is unknown" >&2
exit 255
}
