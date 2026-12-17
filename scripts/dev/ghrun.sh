#!/bin/bash
# ghrun.sh, sourced by tryrun.sh, deeprun.sh and boxrun.sh: runs a workflow on GitHub at the worktree's committed
# HEAD, pushed to a try/ branch. ghrun_branch <branch> names it and sets sha; ghrun_push pushes it, deleted
# again on exit; ghrun_workflow <workflow> sets wf_ref and wf_yaml; ghrun_dispatch <workflow> [gh workflow
# run flags] sets id; ghrun_wait <id>; ghrun_conclusion <id>; ghrun_tails <id> prints each failed job's log tail;
# ghrun_cancel_sweep; ghrun_cancel <id> <workflow name> <branch> <reason>.
# Messages start with the sourcing script's name.
prog=$(basename "$0" .sh)
. "$(dirname "${BASH_SOURCE[0]}")/env.sh"

# ghrun_no_deep <command...> exits if the command runs a deep or heavy TLC check, wrapped (bash, env,
# timeout) or not: a deep one held the box's lock for 4 hours while agents' runs queued (2026-12-07).
ghrun_no_deep() {
	local a prev=
	for a in "$@"; do
		case $prev:$a in *models.sh:deep | *models.sh:heavy)
			echo "$prog: no deep or heavy TLC here: scripts/dev/deeprun.sh <cfg...> runs deep configurations on GitHub's hosted runners; heavy ones run only at milestones" >&2
			exit 2 ;;
		esac
		prev=$a
	done
}

ghrun_branch() {
	branch=$1
	ref=refs/heads/$branch
	[[ $ref =~ ^refs/heads/try/[A-Za-z0-9._-]+$ ]] || { echo "$prog: refusing ref $ref" >&2; exit 2; }
	git diff --quiet HEAD -- || echo "$prog: warning: uncommitted changes are not sent; running $(git rev-parse --short HEAD)" >&2
	sha=$(git rev-parse HEAD)
	GIT_SSH_COMMAND=$(dev_ssh)
	export GIT_SSH_COMMAND
}

ghrun_delete() {
	git push -q --force-with-lease="$ref:$sha" origin ":$ref" 2>/dev/null || true
}

ghrun_push() {
	git push -q --force origin "$sha:$ref" 2>&1 | { grep -v "^remote:" || true; } >&2
	trap ghrun_delete EXIT
}

# ghrun_workflow <workflow> sets wf_ref, the ref whose copy of the workflow a dispatch runs, and wf_yaml, that
# copy: main's (GHRUN_REF's), which checks out the sha input, so a CI change reaches every branch the moment
# it lands; the branch's own while main's has no sha input.
ghrun_workflow() {
	wf_ref=${GHRUN_REF:-main}
	wf_yaml=$(gh api "repos/{owner}/{repo}/contents/.github/workflows/$1?ref=$wf_ref" -H "Accept: application/vnd.github.raw" 2>/dev/null) || wf_yaml=
	grep -q '^      sha:' <<<"$wf_yaml" && return
	wf_ref=$branch
	wf_yaml=$(git show "HEAD:.github/workflows/$1" 2>/dev/null) || wf_yaml=
}

# A run dispatched from main is found by its run-name, "<workflow name> <branch> <sha>".
ghrun_dispatch() {
	local wf=$1 since
	shift
	since=$(date -u -v-30S +%Y-%m-%dT%H:%M:%SZ)
	[ -n "${wf_ref:-}" ] || ghrun_workflow "$wf"
	[ "$wf_ref" = "$branch" ] || set -- "$@" -f branch="$branch" -f sha="$sha"
	gh workflow run "$wf" --ref "$wf_ref" "$@"
	id=
	for _ in $(seq 30); do
		id=$(gh run list --workflow "$wf" --event workflow_dispatch --limit 20 --json databaseId,createdAt,headBranch,displayTitle \
			-q "[.[] | select(.createdAt >= \"$since\" and (.headBranch == \"$branch\" or (.displayTitle | endswith(\" $branch $sha\"))))][0].databaseId // empty")
		[ -z "$id" ] || break
		sleep 2
	done
	[ -n "$id" ] || { echo "$prog: the dispatched run did not appear" >&2; exit 1; }
}

# Checked every 2 minutes: gh run watch fetched every job each interval, and several runs at once spent
# the account's API budget, stalling land.sh.
# A run preempt.py cancelled for a gate is held (runs/preempt-held/<id>) until it reruns it; a hold past 4 h is
# taken as abandoned.
ghrun_wait() {
	local held="$dev_state/runs/preempt-held/$1"
	until [ "$(gh run view "$1" --json status -q .status 2>/dev/null)" = completed ] && [ -z "$(find "$held" -mmin -240 2>/dev/null)" ]; do
		sleep 120
	done
	gh run view "$1" --json jobs -q '.jobs[] | "\(.name) \(.conclusion) \(((.completedAt | fromdate) - (.startedAt | fromdate)) / 60 | floor) min"'
}

# ghrun_conclusion <id> prints the run's conclusion, failure when a job failed: a failed job can cancel the rest
# of its run (gate.yml's gh run cancel, or a preempt), which then reads as cancelled.
ghrun_conclusion() {
	local q='if any(.jobs[]; .conclusion == "failure" or .conclusion == "timed_out") then "failure" else .conclusion end'
	gh run view "$1" --json conclusion,jobs -q "$q" 2>/dev/null || { sleep 10; gh run view "$1" --json conclusion,jobs -q "$q" 2>/dev/null; } ||
		gh run view "$1" --json conclusion -q .conclusion
}

# Each failed job's own tail: one combined tail shows only the job that failed last.
ghrun_tails() {
	gh run view "$1" --log-failed | awk -F'\t' -v n=100 '
		{
			j = $1
			if (!(j in total)) order[++jobs] = j
			line = substr($0, length(j) + 2)
			last[j, total[j]++ % n] = line
		}
		END {
			for (k = 1; k <= jobs; k++) {
				j = order[k]
				from = total[j] > n ? total[j] - n : 0
				printf "== failed job %s: last %d of %d lines\n", j, total[j] - from, total[j]
				for (i = from; i < total[j]; i++) print last[j, i % n]
			}
		}'
}

# ghrun_cancel_sweep cancels each sweep run not yet down to its record job: the sweep yields hosted runners
# to agents' runs, and records a cancelled range as incomplete.
ghrun_cancel_sweep() {
	local id
	for id in $(gh run list --workflow sweep.yml --limit 50 --json databaseId,status \
		-q '.[] | select(.status != "completed") | .databaseId'); do
		[ "$(gh run view "$id" --json jobs -q '.jobs == [] or any(.jobs[]; .status != "completed" and .name != "record")')" = false ] ||
			ghrun_cancel "$id" sweep main "the sweep yields hosted runners to an agent's run" || true
	done
}

# ghrun_cancel <id> <workflow name> <branch> <reason> cancels the run only while it is that workflow's run on that
# branch (a run dispatched from main names its branch in its title, "<workflow> <branch> <sha>"), and logs the
# cancel to runs/cancelled.log; returns 1 when it cancels nothing.
ghrun_cancel() {
	local got
	got=$(gh run view "$1" --json workflowName,headBranch,displayTitle -q '.workflowName as $w | .displayTitle as $t |
		"\($w) \(if .headBranch == "main" and ($t | startswith($w + " ")) then ($t | split(" ")[1]) else .headBranch end)"' 2>/dev/null) || got=
	if [ "$got" != "$2 $3" ]; then
		echo "$prog: not cancelling run $1: it is '${got:-unreadable}', not '$2 $3'" >&2
		return 1
	fi
	gh run cancel "$1" >&2 || return 1
	printf '%s %s: cancelled run %s %s %s: %s\n' "$(date -u +%FT%TZ)" "$prog" "$1" "$2" "$3" "$4" \
		>>"${GHRUN_CANCEL_LOG:-$dev_state/runs/cancelled.log}"
}
