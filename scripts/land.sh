#!/bin/bash
# Lands gate/<name> on main: the only way a change reaches main. It waits for the branch's own runs on
# its exact commit (its push's, or its own dispatch's; another run on the commit, as a parity dispatch or a
# try/ branch's push, is not the gate's), and lands only when the gate workflow and each workflow of that
# commit whose push branches take gate/ branches and whose push paths the change touches (posix, maelstrom,
# getting-started) passed on it: by the jobs as well as the run's conclusion, as a skipped job passes a run.
# A push filter it can't read stops it. A required run that is missing, as when the push's new commits
# touched none of its paths, is dispatched on the branch once (posix's posix job alone, not its parity
# jobs). A posix or getting-started run that failed on its first attempt is rerun once (retry.yml), and
# land.sh waits up to 10 minutes for that rerun and counts its result. Then it fast-forwards main, which
# must be an ancestor, and pushes it.
#   scripts/land.sh [--check] <name>
# --check waits and reports, and lands nothing.
set -euo pipefail

usage="usage: $0 [--check] <name>"
check=
[[ ${1:-} == --check ]] && check=1 && shift
name=${1:?$usage}
name=${name#gate/}
root=$(git rev-parse --show-toplevel)
cd "$root"

git fetch -q origin main "gate/$name"
sha=$(git rev-parse "origin/gate/$name")
git merge-base --is-ancestor origin/main "$sha" || {
	echo "land.sh: gate/$name ($sha) does not fast-forward origin/main: rebase it and gate it again" >&2
	exit 1
}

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
	git diff --quiet "origin/main...$sha" -- "${specs[@]}" || required+=("$(sed -n 's/^name: *//p' <<<"$text" | head -1)")
done
echo "land.sh: gate/$name at ${sha:0:8} needs: ${required[*]}"

# jobs_of ID prints the run's jobs, "id<TAB>name<TAB>conclusion" a line: the jobs read of a gate's 100+ jobs
# often fails once (HTTP 502).
jobs_of() {
	local try
	for try in 1 2 3 4; do
		gh run view "$1" --json jobs --jq '.jobs[] | [.databaseId, .name, .conclusion] | @tsv' && return
		sleep $((try * 5))
	done
	return 1
}
runs() {
	gh run list --commit "$sha" --limit 100 --json databaseId,workflowName,status,conclusion,attempt,event,headBranch \
		--jq "map(select(.headBranch == \"gate/$name\" and (.event == \"push\" or .event == \"workflow_dispatch\")))
			| group_by(.workflowName) | map(max_by([.event == \"push\", .databaseId])) | .[]
			| [.workflowName, .status, .conclusion, .databaseId, .attempt] | @tsv"
}
# GitHub filters a new branch's push by the commits new to the repository, so a gate branch whose
# commits were pushed before under another name starts no path-filtered workflow.
dispatched=0 retrying=0
while :; do
	table=$(runs)
	if awk -F'\t' 'NF && $2 != "completed" {found=1} END {exit !found}' <<<"$table"; then sleep 60; continue; fi
	if ((retrying < 10)) && awk -F'\t' '($1 == "posix" || $1 == "getting-started") && $3 == "failure" && $5 == 1 {f=1} END {exit !f}' <<<"$table"; then
		retrying=$((retrying + 1))
		sleep 60
		continue
	fi
	missing=
	for w in "${required[@]}"; do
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
	dispatched=$((dispatched + 1))
	sleep 60
done
awk -F'\t' '($1 == "posix" || $1 == "getting-started") && $3 == "success" && $5 > 1 {
	print "land.sh: " $1 " run " $4 " failed on attempt 1 and passed its rerun: a runner flake, or a product bug that fails sometimes; see gh run view " $4 " --attempt 1 --log-failed"
}' <<<"$table"
# A failed job cancels the rest of a gate run (gh run cancel in gate.yml), which then reads as cancelled.
table=$(while IFS=$'\t' read -r w s c id _; do
	[[ -n $w ]] || continue
	[[ $c != cancelled ]] || ! jobs_of "$id" |
		awk -F'\t' '$3 == "failure" || $3 == "timed_out" {f=1} END {exit !f}' || c=failure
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
# changes, plan, lint and gate jobs passed (the gate job fails when planned model jobs did not pass).
for w in "${required[@]}"; do
	id=$(awk -F'\t' -v w="$w" '$1 == w {print $4}' <<<"$table")
	jobs=$(jobs_of "$id")
	awk -F'\t' '$3 == "success" {found=1} END {exit !found}' <<<"$jobs" || { echo "land.sh: $w ran no job on ${sha:0:8}" >&2; fail=1; }
	while IFS=$'\t' read -r _ job c; do
		[[ $c == success || $c == skipped ]] || { echo "land.sh: $w's job $job is $c on ${sha:0:8}" >&2; fail=1; }
	done <<<"$jobs"
	[[ $w == gate ]] || continue
	for job in changes plan lint gate; do
		awk -F'\t' -v j="$job" '$2 == j && $3 == "success" {found=1} END {exit !found}' <<<"$jobs" ||
			{ echo "land.sh: gate's job $job is not success on ${sha:0:8}" >&2; fail=1; }
	done
done
[[ -z $fail ]] || exit 1
[[ -n $check ]] && { echo "land.sh: gate/$name would land"; exit 0; }

main=$(git worktree list --porcelain | awk '/^worktree /{w=$2} /^branch refs\/heads\/main$/{print w}')
[[ -n $main ]] || { echo "land.sh: no worktree has main checked out" >&2; exit 1; }
[[ -z $(git -C "$main" status --porcelain) ]] || { echo "land.sh: $main is not clean" >&2; exit 1; }
git -C "$main" merge -q --ff-only "$sha"
git -C "$main" push -q origin main
echo "land.sh: main is ${sha:0:8}"
