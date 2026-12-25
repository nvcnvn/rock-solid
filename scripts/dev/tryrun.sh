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
#   JOBS=3 scripts/dev/tryrun.sh scripts/models.sh ci epoch     each job runs its share of the configurations, evened by
#                                                       scripts/model-times.tsv; one job unless JOBS asks for more. A job
#                                                       ends at 60 minutes, and all of epoch's take about 17 hours
# Any other command runs in one job. It pushes HEAD to try/<worktree name> (force), dispatches main's try
# workflow to check it out, waits in line, older ones first (README.md, "Who gets a hosted runner"), while a gate run has a job waiting for a runner or the account's try jobs would
# pass their cap (ci-supply.py --hosted: 15 while a gate needs the account's other runners, else 30), cancels the seed sweep when it
# holds the slots it needs, watches the run, prints each job's result and the tail of each failed job's log,
# and deletes the branch. Stopped here (TERM, INT, HUP), it cancels its run, which nobody waits for then. JOBS=n asks for fewer jobs. A newer run on the same branch cancels the older; TRY_SUFFIX=x
# pushes try/<worktree name>-x instead, so runs from one worktree can go side by side.
# RUNNER=hosted|rs-mac|sys2|auto (default auto) picks where the jobs run. auto takes a self-hosted runner
# with a free slot for every job, at each look while it waits, by the gate plan's rules (main's gate-plan.sh --self-hosted, never an older branch's, which may ask GitHub itself; fewer would run every
# seed in one job past try.yml's 60 min): for scripts/models.sh,
# seeds.sh and go test an idle Mac runner (Linux, in the Lima VM rs-ci) first, then sys2; else hosted, behind any gate.
# seeds.sh and go test skip rs-mac while an online runner labelled rs-mac is not an rs-ci one: a macOS runner
# builds no *_linux_test.go file and runs internal/node's seeds ten times slower.
# The line, the gates and the cap hold back only a run that may go to hosted.
# On a cloud machine the branch is try/<its branch, / as ->, the jobs run on hosted alone, and the cap is 3 jobs for the whole machine.
# The body is one block, read whole before it runs, so an edit to this file never reaches a run
# (ghrun.sh, which it sources, is read at its start).
{
set -euo pipefail
case ${1:-} in -h | --help) sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit ;; esac
. "$(dirname "$0")/ghrun.sh"
MAX_JOBS=3
asked=$(date +%s)
[ $# -gt 0 ] || { echo "usage: $0 <command...>" >&2; exit 2; }
# "env A=1 cmd" is sent as "A=1 cmd", the form the try workflow reads past to find seeds.sh or go.
[[ $1 != env || ${2:-} != *=* ]] || shift
ghrun_no_deep "$@"
dev_keep_log tryrun

ghrun_branch "try/$(dev_who)${TRY_SUFFIX:+-$TRY_SUFFIX}"
ghrun_workflow try.yml
[ -n "$wf_yaml" ] || { echo "tryrun: $wf_ref has no .github/workflows/try.yml (rebase on main)" >&2; exit 2; }
cmd=$(printf '%q ' "$@")

word=$1
while [[ $word == *=* ]]; do shift; word=${1:-}; done
case $word in
scripts/seeds.sh | scripts/gate-test.sh | go) jobs=${JOBS:-$MAX_JOBS} ;;
scripts/models.sh) jobs=${JOBS:-1} ;;
*) jobs=1 ;;
esac
((jobs >= 1 && jobs <= MAX_JOBS)) || { echo "tryrun: JOBS must be 1 to $MAX_JOBS" >&2; exit 2; }

RUNNER=${RUNNER:-auto}
case $RUNNER in hosted | rs-mac | sys2 | auto) ;; *) echo "tryrun: RUNNER must be hosted, rs-mac, sys2 or auto" >&2; exit 2 ;; esac
if [ -n "$dev_cloud" ]; then
	case $RUNNER in rs-mac | sys2) echo "tryrun: a cloud session's runs go to GitHub's hosted runners, not to $RUNNER" >&2; exit 2 ;; esac
	RUNNER=hosted
fi
if ! grep -q '^      runner:' <<<"$wf_yaml"; then
	[ "$RUNNER" = auto ] || [ "$RUNNER" = hosted ] || { echo "tryrun: $wf_ref's try workflow has no runner input (rebase on main)" >&2; exit 2; }
	RUNNER=hosted
fi
suits=
if [ "$RUNNER" = auto ]; then
	case $word in scripts/models.sh | scripts/seeds.sh | scripts/gate-test.sh | go) suits="rs-mac sys2" ;; esac
	# No class has more than two runners.
	((jobs <= 2)) || suits=
	if [ "$word" != scripts/models.sh ] && dev_github -e 'any(.runners[]; .status == "online" and any(.labels[]; .name == "rs-mac")
		and all(.labels[]; .name != "rs-ci"))' >/dev/null; then
		suits=${suits/rs-mac /}
	fi
fi

# choose sets RUNNER to a self-hosted class with room for every job that no older tryrun waits for and none took since the file was
# written (runs/took-<class>), else fails.
choose() {
	local online free r n
	[ -n "$suits" ] || return 1
	online=$(dev_github -r 'if any(.runners[]; .status == "online" and any(.labels[]; .name == "sys2")) then "yes" else "" end') || return 1
	free=$(MAC_RUNNERS=$(dev_github -r .mac_runners) GH_SNAPSHOT=$ghrun_runs SYS2_ONLINE=$online \
		GH_REPO=$dev_repo "$(dirname "$0")/../gate-plan.sh" --self-hosted 2>/dev/null || true)
	[[ $free =~ ^rs-mac\ ([0-9]+)\ sys2\ ([0-9]+)$ ]] || return 1
	for r in $suits; do
		n=${BASH_REMATCH[1]}
		[ $r = rs-mac ] || n=${BASH_REMATCH[2]}
		((n >= jobs)) && [ -z "$(ghrun_ahead $r "$asked" "$n")" ] || continue
		# A job shows at GitHub some seconds after its run was sent.
		dev_github -e --argjson t "$(cat "$dev_state/runs/took-$r" 2>/dev/null || echo 0)" '.at - 45 > $t' >/dev/null || continue
		date +%s >"$dev_state/runs/took-$r"
		RUNNER=$r
		return 0
	done
	return 1
}
parts=$(seq 0 $((jobs - 1)) | paste -s -d, -)

ghrun_push
refused='' said=''
[ "$RUNNER" != auto ] && [ "$RUNNER" != hosted ] || while :; do
	ghrun_line "$jobs" "$suits hosted" "$asked"
	! choose || break
	if ghrun_hosted $jobs "$asked" queue; then RUNNER=hosted; break; fi
	[ "$refused" = "$said" ] || echo "tryrun: $(date +%H:%M): $refused; looking again every 30 s" >&2
	said=$refused
	sleep 30
done

runner=()
[ "$RUNNER" = hosted ] || runner=(-f runner="$RUNNER")
stop() {
	ghrun_cancel "$id" try "$branch" "tryrun.sh was stopped" || true
	rm -f "$dev_state/runs/preempt-held/$id"
	exit 130
}
# Between the dispatch and the run's id a signal waits, or the run would go on with nobody who knows it.
stopped=''
trap 'stopped=1' INT TERM HUP
ghrun_dispatch try.yml -f command="$cmd" -f parts="[$parts]" ${runner[@]+"${runner[@]}"}
trap stop INT TERM HUP
[ -z "$stopped" ] || stop
echo "tryrun: run $id on $branch at ${sha:0:12} in $jobs jobs on $RUNNER: $cmd" >&2
rm -f "${ghrun_ticket:-}"
echo "tryrun: https://github.com/$dev_repo/actions/runs/$id" >&2

ghrun_wait "$id"
case $conclusion in
success) exit 0 ;;
failure) ghrun_tails "$id"; exit 1 ;;
esac
! ghrun_preempted "$id" || echo "tryrun: run $id was cancelled by another hand: the Mac's preempt.py does that for a gate, and may run it again; run this command again once no gate waits" >&2
echo "tryrun: ${conclusion:-gone from GitHub}, by a newer try run on $branch by hand or by a time limit: the command's result is unknown" >&2
exit 255
}
