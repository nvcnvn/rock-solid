#!/bin/bash
# commit-lines.sh [--selftest]: an Introduced-by line of this branch's commits (since MODEL_GATE_BASE, the merge base with origin/main by default) names
# a commit of main, as scripts/dev/flow.py can count no other. lint runs it.
set -euo pipefail
check() { # check BASE MAIN
	local c id bad=0
	while read -r c; do
		while read -r id; do
			id=${id%% *}
			git merge-base --is-ancestor "$id" "$2" 2>/dev/null && continue
			echo "commit $(git log -1 --format='%h %s' "$c"): Introduced-by names ${id:-nothing}, which is no commit of main: name the landed one (git log $2 --grep=..., as a rebase gives a commit a new id), or leave the line out" >&2
			bad=1
		done < <(git log -1 --format=%B "$c" | sed -n 's/^[Ii]ntroduced-[Bb]y: *//p')
	done < <(git rev-list "$1..HEAD")
	return $bad
}
if [ "${1:-}" = --selftest ]; then
	t=$(mktemp -d)
	trap 'rm -rf "$t"' EXIT
	git init -q -b main "$t"; cd "$t"
	c() { git -c user.name=x -c user.email=x@x commit -q --allow-empty -m "$1"; }
	c one; id=$(git rev-parse --short HEAD); git checkout -qb b
	c "fix

Introduced-by: $id"
	check main main || { echo "commit-lines: refuses a commit of main" >&2; exit 1; }
	c "fix

Introduced-by: $(git rev-parse HEAD)"
	! check main main 2>/dev/null || { echo "commit-lines: takes a commit main does not have" >&2; exit 1; }
	exit 0
fi
cd "$(dirname "$0")/.."
"$PWD/scripts/commit-lines.sh" --selftest
base=${MODEL_GATE_BASE:-}
git cat-file -e "${base:-none}^{commit}" 2>/dev/null || base=$(git merge-base origin/main HEAD 2>/dev/null) || { echo "commit-lines: no origin/main here: not checked" >&2; exit 0; }
main=origin/main
git rev-parse -q --verify "$main" >/dev/null || main=$base
check "$base" "$main"
