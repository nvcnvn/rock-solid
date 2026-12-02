#!/bin/bash
# Lands gate/<name> on main: the only way a change reaches main. It waits for every workflow run on
# the branch's exact commit, and lands only when the gate workflow and each workflow whose push
# paths the change touches (posix, maelstrom) passed on that commit. A run that is missing because a
# re-push touched none of its paths still counts as missing: re-run or dispatch it. Then it
# fast-forwards main, which must be an ancestor, and pushes it.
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
for wf in .github/workflows/*.yml; do
	paths=$(python3 - "$wf" <<-'EOF'
		import re, sys
		lines = open(sys.argv[1]).read().splitlines()
		on = push = False
		out = []
		for i, l in enumerate(lines):
		    if re.match(r'^on:', l): on = True; continue
		    if on and re.match(r'^\S', l): break
		    if on and re.match(r'^  \S', l): push = l.strip() == 'push:'; continue
		    if not push: continue
		    m = re.match(r'^    paths:\s*\[(.*)\]', l)
		    if m: out += [p.strip() for p in m.group(1).split(',')]
		    elif re.match(r'^    paths:\s*$', l):
		        for n in lines[i + 1:]:
		            m = re.match(r'^      - (.+)', n)
		            if not m: break
		            out.append(m.group(1).strip().strip('"'))
		print('\n'.join(out))
	EOF
	)
	[[ -z $paths ]] && continue
	grep -q 'branches: \[gate/\*\*\]' "$wf" || continue
	specs=()
	while read -r p; do specs+=(":(glob)$p"); done <<<"$paths"
	git diff --quiet "origin/main...$sha" -- "${specs[@]}" || required+=("$(sed -n 's/^name: *//p' "$wf" | head -1)")
done
echo "land.sh: gate/$name at ${sha:0:8} needs: ${required[*]}"

runs() {
	gh run list --commit "$sha" --limit 100 --json databaseId,workflowName,status,conclusion \
		--jq 'group_by(.workflowName) | map(max_by(.databaseId)) | .[] | [.workflowName, .status, .conclusion] | @tsv'
}
while runs | awk -F'\t' '$2 != "completed" {found=1} END {exit !found}'; do sleep 60; done
table=$(runs)
echo "$table"
fail=
for w in "${required[@]}"; do
	c=$(awk -F'\t' -v w="$w" '$1 == w {print $3}' <<<"$table")
	[[ $c == success ]] || { echo "land.sh: $w is ${c:-missing} on ${sha:0:8}" >&2; fail=1; }
done
while IFS=$'\t' read -r w _ c; do
	[[ -n $w && $c != success && $c != skipped ]] && { echo "land.sh: $w is $c on ${sha:0:8}" >&2; fail=1; }
done <<<"$table"
[[ -z $fail ]] || exit 1
[[ -n $check ]] && { echo "land.sh: gate/$name would land"; exit 0; }

main=$(git worktree list --porcelain | awk '/^worktree /{w=$2} /^branch refs\/heads\/main$/{print w}')
[[ -n $main ]] || { echo "land.sh: no worktree has main checked out" >&2; exit 1; }
[[ -z $(git -C "$main" status --porcelain) ]] || { echo "land.sh: $main is not clean" >&2; exit 1; }
git -C "$main" merge -q --ff-only "$sha"
git -C "$main" push -q origin main
echo "land.sh: main is ${sha:0:8}"
