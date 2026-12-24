#!/bin/bash
# cloudbrief.sh NAME FILE [notes]: puts FILE on the public branch cloud/briefs, for a cloud session to read: as briefs/NAME.md, its brief, or with
# notes as notes/NAME.md, the mailbox its brief tells it to read after each long step. Nothing with a private value goes out.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
. "$here/env.sh"
[[ $# -ge 2 && $1 =~ ^[A-Za-z0-9._-]+$ && -s $2 && ${3:-notes} == notes ]] || { sed -n 2,3p "$0" >&2; exit 2; }
[ -r "$dev_hosts" ] || { echo "cloudbrief: no private file $dev_hosts, without which the private check knows no host or name" >&2; exit 1; }
to=${3:-briefs}/$1.md
GIT_SSH_COMMAND=$(dev_ssh)
export GIT_SSH_COMMAND
blob=$(git -C "$dev_main" hash-object -w --stdin <"$2")
cd "$dev_main"
git fetch -q origin '+refs/heads/cloud/*:refs/remotes/origin/cloud/*'
base=$(git rev-parse -q --verify refs/remotes/origin/cloud/briefs || git rev-parse origin/main)
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
export GIT_INDEX_FILE=$t/index
git read-tree "$base"
git update-index --add --cacheinfo "100644,$blob,$to"
commit=$(git commit-tree "$(git write-tree)" -p "$base" -m "${to%%/*} for a cloud session: $1")
unset GIT_INDEX_FILE
"$here/../private-check.sh" "$base" "$commit"
git push -q origin "$commit:refs/heads/cloud/briefs"
echo "origin/cloud/briefs:$to"
