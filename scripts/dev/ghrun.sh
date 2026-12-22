#!/bin/bash
# ghrun.sh, sourced by tryrun.sh, deeprun.sh, boxrun.sh and land-after.sh: runs a workflow on GitHub at the worktree's committed
# HEAD, pushed to a try/ branch. ghrun_branch <branch> names it and sets sha; ghrun_push pushes it, deleted
# again on exit; ghrun_workflow <workflow> sets wf_ref and wf_yaml; ghrun_dispatch <workflow> [gh workflow
# run flags] sets id; ghrun_started <id> and ghrun_wait <id> wait, the second setting conclusion; ghrun_tails <id> prints each
# failed job's log tail; ghrun_hosted <jobs> <asked> [queue] takes hosted slots; ghrun_line and ghrun_ahead keep tryrun.sh's line; ghrun_cancel_sweep; ghrun_cancel <id> <workflow name> <branch> <reason>.
# Every waiter reads its run's status from one file they share, $ghrun_runs (ghrun_refresh), so a wait costs no request of its own.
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
		if ((rc == 126 || rc == 127)) || { grep -qiE 'HTTP 4|not found|could not find' "$d/err" && ! grep -qiE 'HTTP 4(03|08|29)|rate limit' "$d/err"; }; then
			cat "$d/err" >&2; rm -rf "$d"; return 1
		fi
		[ -n "$said" ] || { said=1; echo "$prog: $(date +%H:%M): no answer from GitHub yet, asking again every 2 minutes: $(head -1 "$d/err")" >&2; }
		sleep 120
	done
}

# The newest 100 runs, {at: the time asked, runs: [{id, path, head_branch, head_sha, status, conclusion}]}.
ghrun_runs=$dev_state/runs/gh-runs.json

# ghrun_refresh asks GitHub for $ghrun_runs, one request, when nobody has for 60 s, refused or not; whoever takes the lock asks,
# and the others go on with the file there is. An answer that is refused, cut short or empty leaves the file, and its age, as they
# were. The lock is the kernel's, so it ends with its holder however that ends.
ghrun_refresh() {
	(
		set +e -o pipefail
		exec 9>"$ghrun_runs.lock"
		perl -MFcntl=:flock -e 'open(my $l, ">&=", 9) or exit 1; exit(flock($l, LOCK_EX | LOCK_NB) ? 0 : 1)' || exit 0
		now=$(date +%s) last=0
		[ ! -s "$ghrun_runs.asked" ] || last=$(cat "$ghrun_runs.asked")
		((now - last >= 60 || now < last)) || exit 0
		echo "$now" >"$ghrun_runs.asked"
		dev_limit 60 gh api "repos/$dev_repo/actions/runs?per_page=100" 2>"$ghrun_runs.err" 9>&- |
			jq -ce --argjson at "$now" 'if (.workflow_runs | length) > 0 then {at: $at, runs: [.workflow_runs[] | {id, path, head_branch, head_sha, status, conclusion}]}
				else error("no runs in the answer") end' >"$ghrun_runs.new" 2>>"$ghrun_runs.err" 9>&- &&
			mv "$ghrun_runs.new" "$ghrun_runs"
	)
	return 0
}

# ghrun_fresh refreshes the file and fails while it is over 150 s old, saying so once an outage. Call it and what uses it outside $( ),
# which would lose that it was said.
ghrun_fresh() {
	local at
	ghrun_refresh
	at=$(jq -r .at "$ghrun_runs" 2>/dev/null) || at=
	if (($(date +%s) - ${at:-0} <= 150)); then ghrun_said=; return 0; fi
	[ -n "${ghrun_said:-}" ] || [ ! -s "$ghrun_runs.err" ] ||
		{ ghrun_said=1; echo "$prog: $(date +%H:%M): no answer from GitHub yet, waiting: $(head -1 "$ghrun_runs.err")" >&2; }
	return 1
}

# ghrun_status <id> sets run_status, from the file, else, for a run older than the 100 in it, from GitHub, at
# most every 2 minutes. 1: no answer yet; 2: there is no such run.
ghrun_status() {
	local got
	run_status=''
	ghrun_fresh || return 1
	got=$(jq -r --argjson id "$1" '[.runs[] | select(.id == $id)][0] as $r | if $r then $r.status
		elif $id > ([.runs[].id] | max) then "new" else "off" end' "$ghrun_runs") || return 1
	if [ "$got" = off ]; then
		(($(date +%s) - ${ghrun_asked:-0} >= 120)) || return 1
		ghrun_asked=$(date +%s)
		got=$(gh api "repos/$dev_repo/actions/runs/$1" -q .status 2>&1) ||
			{ [[ $got != *"HTTP 404"* ]] || return 2; return 1; }
	fi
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
	git push -q --force-with-lease="$ref:$sha" origin ":$ref" 2>/dev/null || true
	rm -f "${ghrun_ticket:-}"
}

# The line of waiting tryruns, first come, first served: a file each, <when it asked>-<pid>, holding "<jobs> <the runners it would
# take>". ghrun_line <jobs> <runners> <asked> joins it, and again at each look, as a file 10 minutes old is taken for a dead one's;
# ghrun_ahead <runner> <asked> [free] prints how many older ones wait for that runner, of those whose jobs fit free.
ghrun_line() {
	mkdir -p "$dev_state/runs/try-line"
	ghrun_ticket=$dev_state/runs/try-line/$3-$$
	echo "$1 $2" >"$ghrun_ticket"
}
ghrun_ahead() {
	local f n=0 jobs on
	for f in "$dev_state/runs/try-line"/*; do
		[ "$f" != "${ghrun_ticket:-}" ] && [ -n "$(find "$f" -mmin -10 2>/dev/null)" ] && kill -0 "${f##*-}" 2>/dev/null && read -r jobs on <"$f" 2>/dev/null || continue
		[[ " $on " == *" $1 "* && $(basename "$f") < "$2-$$" ]] && ((jobs <= ${3:-jobs})) || continue
		n=$((n + 1))
	done
	echo $n
}

# ghrun_hosted <jobs> <asked> [queue] takes that many of the hosted slots try jobs may have now (ci-supply.py --hosted), cancelling
# the seed sweep for them if need be; else it fails and sets refused to why.
# shellcheck disable=SC2034 # refused is the caller's
ghrun_hosted() {
	local n got free queued tries cap gates
	n=$(ghrun_ahead hosted "$2")
	((n == 0)) || { refused="hosted has $n older tryruns waiting"; return 1; }
	read -r got free queued _ tries cap gates <<<"$(python3 "$(dirname "${BASH_SOURCE[0]}")/ci-supply.py" --hosted "$1" ${3:+"$3"} 2>/dev/null)" || true
	case $got in
	yes) return 0 ;;
	sweep) echo "$prog: cancelling the seed sweep for $1 hosted slots" >&2; ghrun_cancel_sweep; return 0 ;;
	'') refused="hosted: no answer from GitHub yet" ;;
	*)
		if ((gates > 0)); then refused="hosted has $gates gate runs waiting for runners"
		elif ((tries + $1 > cap)); then refused="hosted has $tries try jobs queued or running, $1 more would pass the cap of $cap"
		else refused="hosted has $free free slots for $1 jobs: $queued jobs queued for its 20"; fi ;;
	esac
	return 1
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
}

# ghrun_started <id> returns once a job of the run has a runner: GitHub calls a run in progress from its first job's start, up to
# 90 s before the caller reads it here. Of a run of several jobs the others may still be queued.
ghrun_started() {
	local rc
	while :; do
		rc=0
		ghrun_status "$1" || rc=$?
		[ $rc != 2 ] || return 0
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
	local held="$dev_state/runs/preempt-held/$1" rc run jobs
	conclusion=
	while :; do
		rc=0
		ghrun_status "$1" || rc=$?
		[ $rc != 2 ] || return 0
		[ "$run_status" != completed ] || [ -z "${2:-}" ] || [ ! -e "$held" ] || return 3
		# The hold is read before the run: preempt.py asks for the rerun and then lifts it.
		if [ "$run_status" = completed ] && [ -z "$(find "$held" "$held.rerun" -mmin -240 2>/dev/null)" ]; then
			run=$(ghrun_ask api "repos/$dev_repo/actions/runs/$1") || return 0
			[ "$(jq -r .status <<<"$run")" != completed ] || break
		fi
		sleep 30
	done
	jobs=$(ghrun_ask api "repos/$dev_repo/actions/runs/$1/jobs?per_page=100") || return 0
	# shellcheck disable=SC2034 # the caller's
	conclusion=$(jq -r --argjson run "$run" 'if any(.jobs[]; .conclusion == "failure" or .conclusion == "timed_out") then "failure" else $run.conclusion end' <<<"$jobs")
	jq -r '.jobs[] | "\(.name) \(.conclusion) \(((.completed_at // .started_at | fromdate) - (.started_at | fromdate)) / 60 | floor) min"' <<<"$jobs" || true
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
