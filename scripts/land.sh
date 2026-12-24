#!/bin/bash
# Lands gate/<name> on main: the only way a change reaches main. It waits for the branch's own runs on
# its exact commit (its push's, or its own dispatch's; another run on the commit, as a parity dispatch or a
# try/ branch's push, is not the gate's; one that GitHub never started gives way to a newer pass, see runs), and lands only when the gate workflow and each workflow of that
# commit whose push branches take gate/ branches and whose push paths the change touches (posix, maelstrom,
# getting-started) passed on it: by the jobs as well as the run's conclusion, as a skipped job passes a run.
# A push filter it can't read stops it. A required run that is missing, as when the push's new commits
# touched none of its paths, is dispatched on the branch once (posix without its parity jobs). A posix or
# getting-started run that failed on its first attempt is rerun once (retry.yml), and land.sh waits up to 10 minutes
# for that rerun and counts its result. But a commit on which a kill suite of any posix run, in any attempt, lost data
# does not land, whatever another run says (scripts/rerun.sh). Then it pushes the tip as main, a fast-forward, and
# only then fast-forwards local main to it, or fails saying how to. Main commits that touch only tidy files (pages of
# text: scripts/tidy.sh) do not need a new gate run: the gated commits after the newest ancestor whose tree differs from main's only in
# such files are rebased over main, and the rebase lands if main still holds all that the commits up to that ancestor did, each later
# commit's patch is still the gated one's, and scripts/lint.sh --full passes on it. So a gate stacked on one that landed that way lands too.
# Once main moved, it deletes on origin each gate/ branch whose tip main holds (sweep_gates).
#   scripts/land.sh [--check] <name>
#   scripts/land.sh --start <name> <base>
#   scripts/land.sh --tidy <branch>
# --check waits and reports, and lands nothing. --start, for a gate just pushed on <base> (main, or the gate below), dispatches the required runs
# the push did not start, once the push's gate run shows, runs a required one again that was cancelled with no job of it failed (once: not one
# cancelled on its second attempt), and ends. --tidy lands a branch, local or as origin/<branch>, which it fetches, with no
# gate: every commit has files, all tidy, and no [skip ci], it fast-forwards main or rebases over it, and scripts/lint.sh --full passes, run
# here, on the very commit pushed. Where a landing runs lint and changes a page, the docs site must build too, if its tools are installed.
set -euo pipefail
# scripts/dev/env.sh's sign of a cloud session's machine.
case ${RS_DEV_CLOUD-${CLAUDE_CODE_REMOTE:-}} in 1 | true)
	echo 'land.sh: this is for the coordinator, on the Mac, and nothing was done: a cloud session checks its work and pushes its cloud/ branch (scripts/dev/README.md, "On a cloud machine")' >&2
	exit 2 ;;
esac

usage="usage: $0 [--check] <name> | --start <name> <base> | --tidy <branch>"
check='' start='' tidy=''
[[ ${1:-} == --check ]] && check=1 && shift
[[ ${1:-} == --start ]] && start=${3:?$usage} && shift
[[ ${1:-} == --tidy && -z $check$start ]] && tidy=1 && shift
name=${1:?$usage}
here=$(cd "$(dirname "$0")" && pwd)
reruns=$here/rerun.sh
root=$(git rev-parse --show-toplevel)
cd "$root"

# rebased BASE: checks $sha out in a worktree of its own, $wt, with its commits after BASE rebased over $onto, main as it was fetched, when it
# does not hold that already, and sets tip to what came out; it fails on a conflict.
wt=
rebased() {
	wt=$(mktemp -d) || return
	trap 'git worktree remove -f "$wt" 2>/dev/null; rm -rf "$wt"' EXIT
	git worktree add -q --detach "$wt" "$sha" || return
	git merge-base --is-ancestor "$onto" "$sha" || git -C "$wt" -c rebase.updateRefs=false rebase -q --onto "$onto" "$1" >/dev/null 2>&1 || { git -C "$wt" rebase --abort 2>/dev/null; return 1; }
	tip=$(git -C "$wt" rev-parse HEAD)
}
# patches: what each commit named on its input changes, file by file, less what a rebase alone moves: line numbers and blob ids.
patches() {
	git diff-tree --stdin -p --binary --root --no-commit-id --no-renames --no-ext-diff --no-textconv |
		LC_ALL=C sed -e 's/^index [0-9a-f]*[.][.][0-9a-f]*/index/' -e 's/^@@ -.*/@@/'
}
# still: main is where it was when what lands was rebased over it.
still() {
	git fetch -q origin main
	[[ $(git rev-parse origin/main) == "$onto" ]] || { echo "land.sh: main moved $1 lint ran on ${tip:0:8}: run it again" >&2; exit 1; }
}
# coming prints the commits that are about to land.
coming() { echo "land.sh: about to land on main:"; git log --reverse --format='  %h %s' "$onto..$tip"; }
# lint_tip runs scripts/lint.sh --full on $tip, in $wt, and builds the docs site when a page changes; it ends land.sh when one fails or main
# moved meanwhile.
lint_tip() {
	local log res=()
	still before
	log=$(mktemp "${TMPDIR:-/tmp}/land-lint.XXXXXX")
	if ! git diff --quiet "$onto" "$tip" -- docs blogs README.md; then
		if (cd "$wt" && scripts/docs-site.sh --installed); then
			(cd "$wt" && scripts/docs-site.sh) >"$log" 2>&1 </dev/null ||
				{ tail -20 "$log" >&2; refuse ", and scripts/docs-site.sh fails on ${tip:0:8}, what would land ($log)"; }
		else
			echo "land.sh: a page changes, and the docs site was NOT built: its tools are not installed here (scripts/docs-site.sh, run once, installs them)"
		fi
	fi
	[[ ! -x ~/.claude/bin/res ]] || res=(~/.claude/bin/res run --first --cpu 4 --mem 4 --minutes 20 --name "rock-solid land $name: lint --full" --)
	echo "land.sh: scripts/lint.sh --full on ${tip:0:8}, its log $log"
	(cd "$wt" && MODEL_GATE_BASE=$onto ${res[@]+"${res[@]}"} scripts/lint.sh --full) >"$log" 2>&1 </dev/null ||
		{ tail -20 "$log" >&2; refuse ", and scripts/lint.sh --full fails on ${tip:0:8}, what would land ($log)"; }
	rm "$log"
	still while
}

# sweep_gates deletes on origin each gate/ branch whose tip main now holds, unless a run on it is under way or it lies under a
# gate that may still land (one not on main with a run under way or a lander waiting): runs are read from the newest 100, landers
# from this machine's processes. The remote-tracking ref stays, as lane.py reads a landed gate's tip from it.
sweep_gates() {
	local active tip ref b c landed=() open=()
	git fetch -q origin '+refs/heads/gate/*:refs/remotes/origin/gate/*' &&
		active=$(gh run list --limit 100 --json headBranch,status --jq '.[] | select(.status != "completed") | .headBranch') ||
		{ echo "land.sh: gate branches not swept: origin or GitHub did not answer" >&2; return 0; }
	while read -r tip ref; do
		[[ $ref == refs/heads/gate/* ]] || continue
		b=${ref#refs/heads/}
		if git merge-base --is-ancestor "$tip" "$1"; then
			landed+=("$b $tip")
		elif grep -qxF "$b" <<<"$active" || pgrep -f "(land-after|coord-landafter3|land)[.]sh (gate/)?${b#gate/}( |\$)" >/dev/null; then
			open+=("$tip")
		fi
	done < <(git ls-remote origin 'refs/heads/gate/*')
	for b in ${landed[@]+"${landed[@]}"}; do
		tip=${b#* } b=${b% *}
		! grep -qxF "$b" <<<"$active" || continue
		for c in ${open[@]+"${open[@]}"}; do git merge-base --is-ancestor "$tip" "$c" && continue 2; done
		git push -q --force-with-lease="refs/heads/$b:$tip" origin --delete "$b" && git update-ref "refs/remotes/origin/$b" "$tip" && echo "land.sh: deleted $b, which main holds"
	done
}

# local_main sets main to the worktree that has it checked out, which must be clean.
local_main() {
	main=$(git worktree list --porcelain | awk '/^worktree /{w=$2} /^branch refs\/heads\/main$/{print w}')
	[[ -n $main ]] || { echo "land.sh: no worktree has main checked out" >&2; exit 1; }
	[[ -z $(git -C "$main" status --porcelain) ]] || { echo "land.sh: $main is not clean" >&2; exit 1; }
}
# land pushes $tip as main and moves local main to it. Pushed before main moves here: a push refused because main moved since the fetch
# leaves local main as it was, so the next land.sh, rebased over the new main, still fast-forwards it.
land() {
	git push -q origin "$tip:refs/heads/main"
	git -C "$main" merge -q --ff-only "$tip" ||
		{ echo "land.sh: origin's main is ${tip:0:8}; run git -C $main merge --ff-only origin/main" >&2; exit 1; }
}

if [[ -n $tidy ]]; then
	git fetch -q origin main
	[[ $name != origin/* ]] || git fetch -q origin "+refs/heads/${name#origin/}:refs/remotes/$name" || { echo "land.sh: origin has no branch ${name#origin/}, or did not answer" >&2; exit 1; }
	onto=$(git rev-parse origin/main)
	sha=$(git rev-parse -q --verify "$name^{commit}") || { echo "land.sh: no branch $name here" >&2; exit 1; }
	refuse() { echo "land.sh: $name (${sha:0:8}) does not land as tidy$1" >&2; exit 1; }
	untidy() {
		local got
		got=$("$here/tidy.sh" --commits "$onto" "$1") || refuse ": not tidy, by scripts/tidy.sh: $(paste -s -d' ' - <<<"$got"); it needs a gate"
	}
	untidy "$sha"
	rebased "$onto" || refuse ": its rebase over main conflicts"
	[[ $tip != "$onto" ]] || refuse ": main holds all of it"
	# Again as rebased: git carries an edit of a file that main has moved to where it is now.
	untidy "$tip"
	for c in $(git rev-list "$onto..$tip"); do
		[[ -n $(git diff-tree --root --no-commit-id --name-only -r "$c") ]] || refuse ": ${c:0:8} changes no file"
		# GitHub starts no workflow for a push whose newest commit says so, and release and pages run on main's.
		! grep -qiE '\[(skip ci|ci skip|no ci|skip actions|actions skip)\]|^skip-checks: *true' <<<"$(git log -1 --format=%B "$c")" || refuse ": the message of ${c:0:8} tells GitHub to skip main's workflows"
	done
	local_main
	coming
	lint_tip
	land
	echo "land.sh: main is ${tip:0:8}"
	sweep_gates "$tip" || true
	exit 0
fi

name=${name#gate/}
git fetch -q origin main "gate/$name"
sha=$(git rev-parse "origin/gate/$name") onto=$(git rev-parse origin/main)
refuse() {
	echo "land.sh: gate/$name ($sha) does not fast-forward origin/main${1:-}: rebase it and gate it again" >&2
	exit 1
}
tip=$sha base=${start:-$onto}
if [[ -z $start ]] && ! git merge-base --is-ancestor "$onto" "$sha"; then
	# base is the newest of the last 100 ancestors whose tree differs from main's only in tidy files and whose
	# commits main holds, rebased or not (git cherry): the merge-base when main moved by tidy commits alone,
	# or a gated parent that main took rebased over them. Without the second test the gated change's own
	# tidy commits could pass for main's and be dropped.
	base=
	for a in $(git rev-list --topo-order --max-count=100 "$sha"); do
		"$here/tidy.sh" --trees "$a" "$onto" >/dev/null && [[ -z $(git cherry "$onto" "$a" | grep '^+') ]] && base=$a && break
	done
	[[ -n $base ]] || refuse ", and no recent commit of it differs from main only in tidy files"
	# The commits up to base are left out, so main must still hold what they did: merging them into it changes nothing. git cherry does not
	# see that main took one back or changed its lines since, nor a difference in white space.
	[[ $(git merge-tree --write-tree "$onto" "$base" 2>/dev/null) == "$(git rev-parse "$onto^{tree}")" ]] ||
		refuse ", and main has commits of it up to ${base:0:8} but not all that they changed: it took some back or edited the same place since"
	# A file that main added and then removed, moved or put back is in no diff of trees from before it came, and the rebase
	# below would bring it back: every commit of main that the gate has not, by its patch, touches only tidy files.
	past=$("$here/tidy.sh" --commits "$sha" "$onto") || refuse ", and main holds a commit it has not, of more than tidy files: $(head -1 <<<"$past")"
	merges=$(git rev-list --merges "$base..$sha")
	[[ -z $merges ]] || refuse ", and a rebase would drop what its merge ${merges:0:8} changed itself"
	rebased "$base" || refuse ", and its rebase over main's tidy commits conflicts"
	gated=$(git cherry "$onto" "$sha" "$base" | sed -n 's/^+ //p' | patches | git hash-object --stdin)
	[[ $(git rev-list --reverse "$onto..$tip" | patches | git hash-object --stdin) == "$gated" ]] ||
		refuse ", and its rebase over main's tidy commits changed a patch: both edit one place of a file"
	over=$(git log --format='  %h %s' "$sha..$onto")
fi

required=(gate)
for wf in $(git ls-tree --name-only "$sha" .github/workflows/ | grep '\.yml$'); do
	text=$(git show "$sha:$wf")
	paths=$(python3 - "$wf" "$text" <<-'EOF'
		import re, sys
		wf = sys.argv[1]
		lines = sys.argv[2].splitlines()
		on = push = False
		got = {}
		for i, l in enumerate(lines):
		    if re.match(r'^on:', l): on = True; continue
		    if on and re.match(r'^\S', l): break
		    if on and re.match(r'^  \S', l): push = l.strip() == 'push:'; continue
		    m = push and re.match(r'^    ([\w-]+):\s*(.*?)\s*$', l)
		    if not m: continue
		    key, rest = m.groups()
		    items = None
		    if rest.startswith('[') and rest.endswith(']'): items = rest[1:-1].split(',')
		    elif rest == '':
		        items = []
		        for n in lines[i + 1:]:
		            m = re.match(r'^      - (.+)', n)
		            if not m: break
		            items.append(m.group(1))
		    got[key] = [x.strip().strip('"').strip("'") for x in items or [] if x.strip()]
		if 'paths' not in got and 'paths-ignore' not in got: sys.exit()
		for k, v in got.items():
		    if k not in ('paths', 'branches'): sys.exit(f"land.sh: {wf}: its push has {k}, which land.sh does not read")
		    if not v or any(x.startswith('!') for x in v): sys.exit(f"land.sh: {wf}: its push's {k} is not a list land.sh reads")
		glob = lambda p: re.fullmatch(re.escape(p).replace(r'\*\*', '.*').replace(r'\*', '[^/]*'), 'gate/x')
		if any(glob(b) for b in got.get('branches', ['**'])): print('\n'.join(got['paths']))
	EOF
	)
	[[ -z $paths ]] && continue
	specs=()
	while read -r p; do specs+=(":(glob)$p"); done <<<"$paths"
	git diff --quiet "$base" "$sha" -- "${specs[@]}" || required+=("$(sed -n 's/^name: *//p' <<<"$text" | head -1)")
done
echo "land.sh: gate/$name at ${sha:0:8} needs: ${required[*]}"

# jobs_of ID prints the run's jobs, "id<TAB>name<TAB>conclusion" a line: the jobs read of a gate's 100+ jobs
# often fails once (HTTP 502), and 100 a page, as gh run view asks, can fail each time.
jobs_of() {
	local try
	for try in 1 2 3 4; do
		gh api --paginate "repos/{owner}/{repo}/actions/runs/$1/jobs?per_page=50" --jq '.jobs[] | [.id, .name, .conclusion // ""] | @tsv' && return
		sleep $((try * 5))
	done
	return 1
}
# failed ID: a job of the run failed. A failed job cancels the rest of a gate run (gh run cancel in gate.yml), which then reads as cancelled.
failed() { jobs_of "$1" | awk -F'\t' '$3 == "failure" || $3 == "timed_out" {f=1} END {exit !f}'; }
# runs prints a line for each workflow, "name<TAB>status<TAB>conclusion<TAB>id<TAB>attempt": of its push's run, else of its newest dispatch. GitHub
# leaves a run queued for ever at times, with no job. A first attempt that is so 30 minutes after its start gives way to the newest of the
# branch's other runs of that workflow on the commit, when that one is newer and every one of them passed; not while its jobs can't be read.
runs() {
	local w s c id attempt newer again jobs
	gh run list --commit "$sha" --limit 100 --json databaseId,workflowName,status,conclusion,attempt,event,headBranch,startedAt \
		--jq "map(select(.headBranch == \"gate/$name\" and (.event == \"push\" or .event == \"workflow_dispatch\")))
			| group_by(.workflowName) | .[] | max_by([.event == \"push\", .databaseId]) as \$run | (. - [\$run]) as \$others
			| (\$others | max_by(.databaseId)) as \$new
			| (\$run.status == \"queued\" and \$run.attempt == 1 and (\$run.startedAt | fromdate) < now - 1800
				and \$new != null and \$new.databaseId > \$run.databaseId and all(\$others[]; .conclusion == \"success\")) as \$passed
			| \$run | [.workflowName, .status, .conclusion, .databaseId, .attempt, if \$passed then \$new.databaseId, \$new.attempt else empty end] | map(. // \"\" | tostring) | join(\"|\")" |
		while IFS='|' read -r w s c id attempt newer again; do
			if [[ -n $newer ]] && jobs=$(jobs_of "$id") && [[ -z $jobs ]]; then
				echo "land.sh: $w run $id was never started by GitHub: run $newer, which passed, counts" >&2
				s=completed c=success id=$newer attempt=$again
			fi
			printf '%s\t%s\t%s\t%s\t%s\n' "$w" "$s" "$c" "$id" "$attempt"
		done
}
# lossy ends land.sh when a posix run on the commit, on whichever branch, has a failed attempt in which a kill suite lost data
# (rerun.sh), or when that can't be read. Of a run's attempts only the last can have passed; one found clean is not read again.
clean=" "
lossy() {
	local list id s c attempt event lost
	list=$(gh run list --commit "$sha" --workflow posix --limit 100 --json databaseId,workflowName,status,conclusion,attempt,event \
		--jq '.[] | select(.workflowName == "posix") | [.databaseId, .status, .conclusion, .attempt, .event] | map(. // "" | tostring) | join("|")') ||
		{ echo "land.sh: the posix runs on ${sha:0:8} can't be read, so not whether one lost data" >&2; exit 1; }
	while IFS='|' read -r id s c attempt event; do
		[[ $event == push || $event == workflow_dispatch ]] || continue
		[[ $s == completed && $c != success ]] || attempt=$((attempt - 1))
		((attempt > 0)) && [[ $clean != *" $id/$attempt "* ]] || continue
		lost=$("$reruns" --losses "$id" "$attempt") || { echo "land.sh: whether posix run $id lost data can't be read" >&2; exit 1; }
		[[ -z $lost ]] || { echo "land.sh: posix run $id lost data on ${sha:0:8}, which no other run takes back: $(paste -s -d' ' - <<<"$lost")" >&2; exit 1; }
		clean+="$id/$attempt "
	done <<<"$list"
}
# GitHub filters a new branch's push by the commits new to the repository, so a gate branch whose
# commits were pushed before under another name starts no path-filtered workflow.
dispatched=0 retrying=0 looks=0 seen=0
while :; do
	table=$(runs)
	if [[ -n $start ]]; then
		looks=$((looks + 1))
		((looks <= 20)) || { echo "land.sh: gate/$name has no gate run after 5 minutes: its other runs were not looked at" >&2; exit 1; }
		# The runs of one push show within seconds of each other, so the look after the first with a gate run decides.
		if ((seen == 0)); then
			! grep -q '^gate	' <<<"$table" || seen=1
			sleep 15
			continue
		fi
	fi
	if [[ -z $start ]] && awk -F'\t' 'NF && $2 != "completed" {found=1} END {exit !found}' <<<"$table"; then sleep 60; continue; fi
	[[ -n $start ]] || lossy
	if [[ -z $start ]] && ((retrying < 10)) && awk -F'\t' '($1 == "posix" || $1 == "getting-started") && $3 == "failure" && $5 == 1 {f=1} END {exit !f}' <<<"$table"; then
		retrying=$((retrying + 1))
		sleep 60
		continue
	fi
	missing=
	for w in "${required[@]}"; do
		if [[ -n $start ]] && read -r id attempt < <(awk -F'\t' -v w="$w" '$1 == w && $3 == "cancelled" {print $4, $5}' <<<"$table"); then
			if failed "$id"; then
				echo "land.sh: $w run $id was cancelled after a job of it failed: not started again, and land.sh will refuse it"
			elif ((attempt > 1)); then
				echo "land.sh: $w run $id was cancelled on attempt $attempt too: not started again; gh run rerun $id does"
			else
				echo "land.sh: $w run $id was cancelled, no job of it failed: starting it again"
				gh run rerun "$id"
			fi
		fi
		awk -F'\t' -v w="$w" '$1 == w {found=1} END {exit !found}' <<<"$table" || missing="$missing $w"
	done
	# The push's own runs start together; with no gate run there is no push to compare with yet.
	[[ -n $missing && $missing != *" gate"* && $dispatched -lt 10 ]] || break
	if ((dispatched == 0)); then
		for w in $missing; do
			echo "land.sh: $w has no run on ${sha:0:8}: dispatching it on gate/$name"
			if [[ $w == posix ]]; then gh workflow run "$w" --ref "gate/$name" -f jobs=posix; else gh workflow run "$w" --ref "gate/$name"; fi
		done
	fi
	[[ -z $start ]] || exit 0
	dispatched=$((dispatched + 1))
	sleep 60
done
[[ -z $start ]] || exit 0
awk -F'\t' '($1 == "posix" || $1 == "getting-started") && $3 == "success" && $5 > 1 {
	print "land.sh: " $1 " run " $4 " failed on attempt 1 and passed its rerun: a runner flake, or a product bug that fails sometimes; see gh run view " $4 " --attempt 1 --log-failed"
}' <<<"$table"
table=$(while IFS=$'\t' read -r w s c id _; do
	[[ -n $w ]] || continue
	[[ $c != cancelled ]] || ! failed "$id" || c=failure
	printf '%s\t%s\t%s\t%s\n' "$w" "$s" "$c" "$id"
done <<<"$table")
echo "$table"
fail=
for w in "${required[@]}"; do
	c=$(awk -F'\t' -v w="$w" '$1 == w {print $3}' <<<"$table")
	[[ $c == success ]] || { echo "land.sh: $w is ${c:-missing} on ${sha:0:8}" >&2; fail=1; }
done
while IFS=$'\t' read -r w _ c _; do
	[[ -n $w && $c != success && $c != skipped ]] && { echo "land.sh: $w is $c on ${sha:0:8}" >&2; fail=1; }
done <<<"$table"
[[ -z $fail ]] || exit 1

# A run's conclusion passes skipped jobs, so a job left out by mistake reads as a pass: each required
# run needs a job that passed and none that failed or was cancelled, and the gate run needs its
# changes, plan, lint and gate jobs passed (the gate job fails when planned model jobs did not pass), and
# posix its job posix, as a dispatch of the parity jobs alone passes without it.
for w in "${required[@]}"; do
	id=$(awk -F'\t' -v w="$w" '$1 == w {print $4}' <<<"$table")
	jobs=$(jobs_of "$id")
	awk -F'\t' '$3 == "success" {found=1} END {exit !found}' <<<"$jobs" || { echo "land.sh: $w ran no job on ${sha:0:8}" >&2; fail=1; }
	while IFS=$'\t' read -r _ job c; do
		[[ $c == success || $c == skipped ]] || { echo "land.sh: $w's job $job is $c on ${sha:0:8}" >&2; fail=1; }
	done <<<"$jobs"
	case $w in gate) needs="changes plan lint gate" ;; posix) needs=posix ;; *) continue ;; esac
	for job in $needs; do
		awk -F'\t' -v j="$job" '$2 == j && $3 == "success" {found=1} END {exit !found}' <<<"$jobs" ||
			{ echo "land.sh: $w's job $job is not success on ${sha:0:8}" >&2; fail=1; }
	done
done
[[ -z $fail ]] || exit 1
[[ -n $check ]] && { echo "land.sh: gate/$name would land${over:+, rebased over the tidy commits on main as ${tip:0:8}, once scripts/lint.sh --full passes on that}"; exit 0; }

local_main
coming
[[ $tip == "$sha" ]] || lint_tip
land
[[ $tip == "$sha" ]] || printf 'land.sh: gated %s, landed its commits after %s rebased as %s over main, whose tree differed from %s only in tidy files; main had:\n%s\n' "${sha:0:8}" "${base:0:8}" "${tip:0:8}" "${base:0:8}" "$over"
echo "land.sh: main is ${tip:0:8}"
sweep_gates "$tip" || true
