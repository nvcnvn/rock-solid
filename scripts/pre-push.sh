#!/bin/bash
# pre-push.sh --install: from now on every git push from this clone, any worktree of it, first runs private-check.sh over the
#   commits it would publish, and pushes nothing when one holds a private value. A cloud machine installs it as it starts.
# As git's pre-push hook it reads "<local ref> <local commit> <remote ref> <remote commit>" lines. It has to stop the push: GitHub
# shows a commit to whoever has its ID after its branch is gone. The hook runs the main checkout's copy, so a
# worktree on an old commit has today's check, and with no copy there it refuses every push. Never push with --no-verify.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
if [ "${1:-}" = --install ]; then
	common=$(cd "$(git rev-parse --git-common-dir)" && pwd -P)
	main=$(git worktree list --porcelain | sed -n '1s/^worktree //p')
	mkdir -p "$common/hooks"
	# shellcheck disable=SC2016
	printf '#!/bin/sh\nexec %q "$@"\n' "${PRE_PUSH:-$main/scripts/pre-push.sh}" >"$common/hooks/pre-push.new"
	chmod +x "$common/hooks/pre-push.new" && mv "$common/hooks/pre-push.new" "$common/hooks/pre-push"
	hooks=$(git config --get core.hooksPath || true)
	[ -z "$hooks" ] || { echo "pre-push.sh: core.hooksPath is $hooks, so git runs no hook of $common/hooks" >&2; exit 1; }
	exit 0
fi
while read -r _ new ref old <&3; do
	[ -n "${new//0/}" ] || continue # a deletion
	# What the remote has of this branch is out already; of a new or rewritten branch, what main lacks is read.
	if [ -z "${old//0/}" ] || ! git merge-base --is-ancestor "$old" "$new" 2>/dev/null; then
		old=$(git merge-base refs/remotes/origin/main "$new" 2>/dev/null) || old=$(git hash-object -t tree /dev/null)
	fi
	"$here/private-check.sh" "$old" "$new" || { echo "pre-push: nothing pushed: $ref" >&2; exit 1; }
done 3<&0
