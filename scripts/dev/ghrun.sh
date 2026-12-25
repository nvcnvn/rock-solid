#!/bin/bash
# ghrun.sh, sourced by tryrun.sh, deeprun.sh, boxrun.sh and land-after.sh: runs a workflow on GitHub at the worktree's committed
# HEAD, pushed to a try/ branch. ghrun_branch <branch> names it and sets sha; ghrun_push pushes it, deleted
# again on exit where GitHub lets it (not from a cloud session, which says so), unless private-check.sh finds a private value in it; ghrun_workflow <workflow> sets wf_ref and wf_yaml; ghrun_dispatch <workflow> [gh workflow
# run flags] sets id; ghrun_started <id> and ghrun_wait <id> wait, the second setting conclusion; ghrun_tails <id> prints each
# failed job's log tail; ghrun_hosted <jobs> <asked> [queue] takes hosted slots; ghrun_line and ghrun_ahead keep tryrun.sh's line; ghrun_cancel_sweep; ghrun_cancel <id> <workflow name> <branch> <reason>.
# Every waiter reads its run's status from poll.py's file, so a wait costs no request; on a cloud machine it asks, one a minute for all (dev_github).
# There each run dispatched is a line of runs/own-runs.tsv (id, workflow, branch, jobs, time): cancel.sh takes only those, and
# ci-supply.py counts their jobs.
# A request GitHub refuses is never an answer: ghrun_ask asks again.
# Messages start with the sourcing script's name.
prog=$(basename "$0" .sh)
. "$(dirname "${BASH_SOURCE[0]}")/env.sh"

# ghrun_ask <gh arguments...>: gh's answer, asked again every 2 minutes while it gets none: GitHub's request limit (403, 429), a
# server's error, no network. Any other 4xx, or a thing gh says is not there, is an answer, and fails.
ghrun_ask() {
	local d rc said=
	d=$(mktemp -d)
	while :; do
		rc=0
		gh "$@" >"$d/out" 2>"$d/err" || rc=$?
		[ $rc != 0 ] || { cat "$d/out"; rm -rf "$d"; return 0; }
		# A cloud session's proxy answers 403 to what it never permits, and that stays so.
		if ((rc == 126 || rc == 127)) || grep -qE 'not (permitted through this proxy|available from Claude Code)' "$d/err" || { grep -qiE 'HTTP 4|not found|could not find' "$d/err" && ! grep -qiE 'HTTP 4(03|08|29)|rate limit' "$d/err"; }; then
			cat "$d/err" >&2; rm -rf "$d"; return 1
		fi
		[ -n "$said" ] || { said=1; echo "$prog: $(date +%H:%M): no answer from GitHub yet, asking again every 2 minutes: $(head -1 "$d/err")" >&2; }
		sleep 120
	done
}

# The runs as poll.py's one pass a minute writes them (preempt-loop.sh); no waiter asks GitHub how a run stands.
ghrun_runs=$dev_state/runs/github.json

# ghrun_fresh fails while the file is over 3 minutes old, saying so once an outage. Call it and what uses it outside $( ),
# which would lose that it was said.
ghrun_fresh() {
	if dev_github .at >/dev/null; then ghrun_said=; return 0; fi
	[ -n "${ghrun_said:-}" ] ||
		{ ghrun_said=1; echo "$prog: $(date +%H:%M): no answer from GitHub in 3 minutes, waiting: $(head -1 "$ghrun_runs.err" 2>/dev/null || echo "is preempt-loop.sh running? scripts/dev/loops.sh status")" >&2; }
	return 1
}

# ghrun_status <id> sets run_status, from the file, or fails: no answer yet. A run older than its newest that it does not hold is
# not under way: it has ended, or GitHub no longer has it.
ghrun_status() {
	local got
	run_status=''
	ghrun_fresh || return 1
	got=$(jq -r --argjson id "$1" '[.runs[] | select(.id == $id)][0] as $r | if $r then $r.status
		elif $id > ([.runs[].id] | max) then "new" else "completed" end' "$ghrun_runs") || return 1
	[ "$got" != new ] || return 1
	run_status=$got
}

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
	git push -q --force-with-lease="$ref:$sha" origin ":$ref" 2>/dev/null || [ -z "$dev_cloud" ] ||
		echo "$prog: $branch stays at GitHub, as a cloud session may not delete a branch: the coordinator does, with git push origin --delete $branch" >&2
	rm -f "${ghrun_ticket:-}"
}

# The line of waiting tryruns, first come, first served: a file each, <when it asked>-<pid>, holding "<jobs> <the runners it would
# take>". ghrun_line <jobs> <runners> <asked> joins it, and again at each look, as a file 10 minutes old is taken for a dead one's;
# ghrun_ahead <runner> <asked> [free] prints the files' names, oldest first, of the older ones that wait for that runner, of those whose jobs fit free.
ghrun_line() {
	mkdir -p "$dev_state/runs/try-line"
	ghrun_ticket=$dev_state/runs/try-line/$3-$$
	echo "$1 $2" >"$ghrun_ticket"
}
ghrun_ahead() {
	local f jobs on
	for f in "$dev_state/runs/try-line"/*; do
		[ "$f" != "${ghrun_ticket:-}" ] && [ -n "$(find "$f" -mmin -10 2>/dev/null)" ] && kill -0 "${f##*-}" 2>/dev/null && read -r jobs on <"$f" 2>/dev/null || continue
		[[ " $on " == *" $1 "* && $(basename "$f") < "$2-$$" ]] && ((jobs <= ${3:-jobs})) || continue
		basename "$f"
	done
}

# ghrun_hosted <jobs> <asked> [queue] takes that many of the hosted slots try jobs may have now (ci-supply.py --hosted), cancelling
# the seed sweep for them if need be; else it fails and sets refused to why. Older tryruns in line come first, as ci-supply.py says.
# shellcheck disable=SC2034 # refused is the caller's
ghrun_hosted() {
	local older got free queued tries cap gates
	older=$(ghrun_ahead hosted "$2")
	# shellcheck disable=SC2086 # a word each
	read -r got free queued _ tries cap gates <<<"$(python3 "$(dirname "${BASH_SOURCE[0]}")/ci-supply.py" --hosted "$1" ${3:+"$3"} ${ghrun_ticket:+"mine=${ghrun_ticket##*/}"} $older 2>/dev/null)" || true
	case $got in
	yes) ghrun_jobs=$1; return 0 ;;
	sweep) echo "$prog: cancelling the seed sweep for $1 hosted slots" >&2; ghrun_cancel_sweep; return 0 ;;
	behind) refused="hosted has $(wc -w <<<"$older" | tr -d ' ') older tryruns waiting" ;;
	'') refused="hosted: no answer from GitHub in 3 minutes" ;;
	*)
		if ((gates > 0)); then refused="hosted has $gates gate runs waiting for runners"
		elif [ -n "$dev_cloud" ] && ((cap == 3)); then refused="hosted has $tries jobs of this machine queued or running, $1 more would pass its 3"
		elif ((tries + $1 > cap)); then refused="hosted has $tries try jobs queued or running, $1 more would pass the cap of $cap"
		else refused="hosted has $free free slots for $1 jobs: $queued jobs queued for its 20"; fi ;;
	esac
	return 1
}

# The branch is public from the push on, so what it adds to main is checked first, by sha: HEAD may have moved, and no other file is sent.
ghrun_push() {
	local base
	base=$(git merge-base origin/main "$sha") && "$(dirname "${BASH_SOURCE[0]}")/../private-check.sh" "$base" "$sha" >&2 ||
		{ echo "$prog: not pushing ${sha:0:12} to $branch, which is public: the private check did not pass it, see above" >&2; exit 2; }
	git push -q --force origin "$sha:$ref" 2>&1 | { grep -v "^remote:" || true; } >&2
	trap ghrun_delete EXIT
}

# ghrun_workflow <workflow> sets wf_ref, the ref whose copy of the workflow a dispatch runs, and wf_yaml, that
# copy: main's (GHRUN_REF's), which checks out the sha input, so a CI change reaches every branch the moment
# it lands; the branch's own while main's has no sha input.
ghrun_workflow() {
	wf_ref=${GHRUN_REF:-main}
	wf_yaml=$(ghrun_ask api "repos/$dev_repo/contents/.github/workflows/$1?ref=$wf_ref" -H "Accept: application/vnd.github.raw") || wf_yaml=
	grep -q '^      sha:' <<<"$wf_yaml" && return
	wf_ref=$branch
	wf_yaml=$(git show "HEAD:.github/workflows/$1" 2>/dev/null) || wf_yaml=
}

# A run dispatched from main is found by its run-name, "<workflow name> <branch> <sha>".
ghrun_dispatch() {
	local wf=$1 since
	shift
	since=$(dev_ago 30)
	[ -n "${wf_ref:-}" ] || ghrun_workflow "$wf"
	[ "$wf_ref" = "$branch" ] || set -- "$@" -f branch="$branch" -f sha="$sha"
	# Asked again after a lost answer, it may start two runs: the newer, taken below, cancels the older (the workflows' concurrency).
	ghrun_ask workflow run "$wf" --ref "$wf_ref" "$@" || { echo "$prog: GitHub did not take the run" >&2; exit 255; }
	id=
	for _ in $(seq 30); do
		id=$(ghrun_ask run list --workflow "$wf" --event workflow_dispatch --limit 20 --json databaseId,createdAt,headBranch,displayTitle \
			-q "[.[] | select(.createdAt >= \"$since\" and (.headBranch == \"$branch\" or (.displayTitle | endswith(\" $branch $sha\"))))][0].databaseId // empty")
		[ -z "$id" ] || break
		sleep 2
	done
	[ -n "$id" ] || { echo "$prog: the dispatched run did not appear" >&2; exit 255; }
	[ -z "$dev_cloud" ] || printf '%s\t%s\t%s\t%s\t%s\n' "$id" "${wf%.yml}" "$branch" "${ghrun_jobs:-1}" "$(date +%s)" >>"$dev_state/runs/own-runs.tsv"
}

# ghrun_started <id> returns once a job of the run has a runner: GitHub calls a run in progress from its first job's start, up to
# 90 s before the caller reads it here. Of a run of several jobs the others may still be queued.
ghrun_started() {
	while :; do
		ghrun_status "$1" || true
		case $run_status in in_progress | completed) return 0 ;; esac
		sleep 30
	done
}

# ghrun_wait <id> returns once the run has ended, prints its jobs and sets conclusion: failure when a job failed, as a failed job
# can cancel the rest of its run (gate.yml's gh run cancel, or a preempt), which then reads as cancelled; empty when GitHub no
# longer has the run. The file only says when to look: the run may have been rerun since, so its own page and jobs decide.
# A run preempt.py cancelled for a gate is held (runs/preempt-held/<id>, <id>.rerun once preempt.py has taken it to rerun) until it
# reruns it; a hold past 4 h is taken as abandoned. ghrun_wait <id> give-up returns 3 on a run held and not yet taken, for a
# caller that runs it elsewhere.
ghrun_wait() {
	local held="$dev_state/runs/preempt-held/$1" run jobs
	conclusion=
	while :; do
		ghrun_status "$1" || true
		[ "$run_status" != completed ] || [ -z "${2:-}" ] || [ ! -e "$held" ] || return 3
		# The hold is read before the run: preempt.py asks for the rerun and then lifts it.
		if [ "$run_status" = completed ] && [ -z "$(find "$held" "$held.rerun" -mmin -240 2>/dev/null)" ]; then
			run=$(ghrun_ask api "repos/$dev_repo/actions/runs/$1") || return 0
			[ "$(jq -r .status <<<"$run")" != completed ] || break
		fi
		# In the background, as a caller's trap runs only once a foreground command ended.
		sleep 30 >/dev/null 2>&1 &
		wait $! || true
	done
	jobs=$(ghrun_ask api "repos/$dev_repo/actions/runs/$1/jobs?per_page=100") || return 0
	# shellcheck disable=SC2034 # the caller's
	conclusion=$(jq -r --argjson run "$run" 'if any(.jobs[]; .conclusion == "failure" or .conclusion == "timed_out") then "failure" else $run.conclusion end' <<<"$jobs")
	jq -r '.jobs[] | "\(.name) \(.conclusion) \(((.completed_at // .started_at | fromdate) - (.started_at | fromdate)) / 60 | floor) min"' <<<"$jobs" || true
}

# ghrun_preempted <id>: on a cloud machine, whether a run that ended cancelled was so by another hand, most likely the Mac's preempt.py for a
# gate: its holds are on the Mac, so a waiter here cannot see one.
# shellcheck disable=SC2154 # ghrun_wait's
ghrun_preempted() {
	[ -n "$dev_cloud" ] && [ "$conclusion" = cancelled ] && ! grep -qs ": cancelled run $1 " "${GHRUN_CANCEL_LOG:-$dev_state/runs/cancelled.log}"
}

# Each failed job's own tail: one combined tail shows only the job that failed last.
ghrun_tails() {
	ghrun_ask run view "$1" --log-failed | awk -F'\t' -v n=100 '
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
	for id in $(dev_github -r '.jobs as $j | .runs[] | select((.path | endswith("/sweep.yml")) and .status != "completed") | .id
		| select(($j["\(.)"] // []) | . == [] or any(.[]; .status != "completed" and .name != "record"))'); do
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
