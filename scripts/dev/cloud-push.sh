#!/bin/bash
# cloud-push.sh: a milestone's push: sends the committed HEAD of the worktree's cloud/ branch to GitHub, once scripts/private-check.sh found nothing
# private in what it adds to main. A cloud machine can be lost, and is paused while its session is idle, so only what is pushed is safe, and the
# coordinator reads nothing else. It never forces: a refused push means that the branch at GitHub has commits this one lacks. A dropped connection
# is tried again after 5, 10, 20 and 40 s. The last line names the branch and its tip.
set -euo pipefail
. "$(dirname "$0")/env.sh"
[ $# = 0 ] || { sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit 2; }
cd "$(git rev-parse --show-toplevel)"
branch=$(git symbolic-ref --short -q HEAD || true)
[[ $branch == cloud/?* ]] || { echo "cloud-push: pushes only a cloud/ branch, not '${branch:-a detached HEAD}'" >&2; exit 2; }
case $branch in cloud/base-* | cloud/briefs) echo "cloud-push: $branch is the coordinator's and only to start from: git switch -c cloud/<name>" >&2; exit 2 ;; esac
tip=$(git rev-parse HEAD)
[ -z "$(git status --porcelain)" ] || echo "cloud-push: warning: uncommitted changes stay here only" >&2
# By sha, so that a commit made meanwhile is not sent unread.
scripts/private-check.sh "$(git merge-base origin/main "$tip")" "$tip" || { echo "cloud-push: nothing pushed" >&2; exit 1; }
GIT_SSH_COMMAND=$(dev_ssh)
export GIT_SSH_COMMAND
for wait in 5 10 20 40 ''; do
	! said=$(git push origin "$tip:refs/heads/$branch" 2>&1) || break
	echo "$said" >&2
	! grep -qE '\[(remote )?rejected\]|HTTP 40[13]|error: 40[13]|Permission' <<<"$said" || { echo "cloud-push: GitHub refused the push" >&2; exit 1; }
	[ -n "$wait" ] || { echo "cloud-push: no answer from GitHub, 5 tries" >&2; exit 1; }
	sleep "$wait"
done
git update-ref "refs/remotes/origin/$branch" "$tip"
echo "cloud-push: $branch is at ${tip:0:12} on GitHub, $(git rev-list --count "origin/main..$tip") commits over main"
