#!/bin/bash
# cloud-push.sh on a machine with no dev-hosts, as every cloud machine is: a gmail author passes the private check.
set -uo pipefail
DEV=${DEV:-$(cd "$(dirname "$0")/../../scripts/dev" && pwd)}
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
export HOME=$T RS_DEV_STATE=$T/state RS_DEV_CLOUD=1 GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=someone@gmail.com GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
git init -q --bare -b main "$T/o"; git init -q -b main "$T/r"; cd "$T/r"; mkdir scripts; cp -R "$DEV" scripts/dev; cp "$DEV/../private-check.sh" scripts/
git add -A; git commit -qm m; git remote add origin "$T/o"; git push -q origin main; git fetch -q; git switch -q -c cloud/x; git commit -q --allow-empty -m "a commit"
scripts/dev/cloud-push.sh; echo "exit $?"; git -C "$T/o" log -1 --format='on origin: %ae' cloud/x
