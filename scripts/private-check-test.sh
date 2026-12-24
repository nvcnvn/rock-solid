#!/bin/bash
# private-check-test.sh: private-check.sh over a scratch repository, with a made-up private file, user and machine.
set -euo pipefail
check=$(cd "$(dirname "$0")" && pwd)/private-check.sh
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT
mkdir "$t/bin" "$t/r"
printf '#!/bin/sh\necho jdoe\n' >"$t/bin/id"
printf '#!/bin/sh\necho Jdoes-Mini\n' >"$t/bin/hostname"
chmod +x "$t"/bin/*
export PATH=$t/bin:$PATH RS_DEV_HOSTS=$t/hosts GITHUB_REPOSITORY=jdoe/widget GIT_CONFIG_GLOBAL=/dev/null RS_DEV_CLOUD=
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=1+jdoe@users.noreply.github.com GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=1+jdoe@users.noreply.github.com
cat >"$t/hosts" <<'H'
# a comment naming nothing
key      ~/.ssh/widget_key
box      dev@203.0.113.7
private  farmhand acme.example
H
cd "$t/r"
git init -q -b main .
echo 'old jdoe farmhand' >old
git add old && git commit -qm 'old farmhand'
base=$(git rev-parse HEAD)
commit() { printf '%s\n' "$1" >>"${3:-f}"; git add -A && git commit -qm "${2:-a change}"; }
# expect NAME WANT: WANT "" for a pass, else a regexp one finding matches; every run starts again from base.
expect() {
	local rc=0
	"$check" "$base" >"$t/out" 2>&1 || rc=$?
	if [ -z "$2" ]; then [ $rc = 0 ]; else [ $rc = 1 ] && grep -qE "$2" "$t/out"; fi ||
		{ echo "private-check-test: $1: exit $rc, want ${2:-a pass}:" >&2; cat "$t/out" >&2; exit 1; }
	# No finding repeats a value.
	! grep -qiE 'farmhand|203\.0|widget_key|jdoe|acme' "$t/out" || { echo "private-check-test: $1: the output holds the value" >&2; cat "$t/out" >&2; exit 1; }
	git reset -q --hard "$base"; git clean -qfd
}
expect "no change" ""
for ok in 'import "github.com/jdoe/widget/internal/x"' 'https://jdoe.github.io/widget' 'oci://ghcr.io/jdoe/charts/widget' actions.runner.jdoe-widget.one \
	'https://lore.kernel.org/all/1-someone@acme.example/T/' 'Reported-by: A <someone@''gmail.com>' 'ssh dev@<box>'; do
	commit "$ok"; expect "$ok" ""
done
commit 'ssh 203.0.113.7'; expect "a host" ' f: the host of box$'
commit x 'a change' dev@203.0.113new.tar; expect "part of a host, in a file name" ' a file name: part of the host of box$'
commit 'key=~/.ssh/WIDGET_key'; expect "a key name, in other case" "the key's name"
commit 'by Farmhand'; expect "a private word" 'a private word'
commit '/Users/jdoe/widget'; expect "a home path" 'a home path'
commit '-Users-jdoe-widget'; expect "a home path as a folder name" 'a home path'
commit 'ask jdoe'; expect "the user" "this machine's user"
commit 'on jdoes-mini'; expect "the machine" "this machine's name"
commit 'me: someone@''gmail.com'; expect "an address" 'a gmail address'
commit x 'a change for farmhand'; expect "a message" ' message: a private word'
commit x 'a change' farmhand.txt; expect "a file name" ' a file name: a private word'
GIT_AUTHOR_EMAIL=me@acme.example commit x; expect "an author" ' e-mail: a private word'
commit 'ssh 203.0.113.7'; git rm -q f && git commit -qm 'remove it'; expect "a value a later commit removed" 'the host of box'
echo farmhand >new; expect "an untracked file" '^  untracked new: a private word'
echo farmhand >>old; expect "an uncommitted line" '^  worktree old: a private word'
key='-----BEGIN OPENSSH'
commit "$key PRIVATE KEY-----"; RS_DEV_HOSTS=/nonexistent expect "a key with no private file" 'a private key'
commit "ghp_$(printf 'a%.0s' $(seq 36))"; RS_DEV_HOSTS=/nonexistent expect "a token with no private file" 'an access token'
commit 'by farmhand at 203.0.113.7'; RS_DEV_HOSTS=/nonexistent expect "a value with no private file" ""
# A cloud machine has no private file, ever.
export RS_DEV_CLOUD=1 RS_DEV_HOSTS=/nonexistent
commit 'me: someone@''gmail.com'; expect "an address, on a cloud machine" 'a gmail address'
GIT_AUTHOR_EMAIL=someone@''gmail.com commit x; expect "an author's address, on a cloud machine" ' e-mail: a gmail address'
commit '/Users/jdoe/widget'; expect "the owner's home path, on a cloud machine" 'a home path'
commit 'jdoe in /home/user/widget'; expect "a cloud machine's own path" ""
export RS_DEV_CLOUD= RS_DEV_HOSTS=$t/hosts
# What the check does not read it must not pass.
printf 'a\0b farmhand\n' >bin.dat; git add -A; git commit -qm 'a binary'; expect "a value in a binary" 'bin.dat: a private word'
printf 'a\0b\n%s PRIVATE KEY-----\n' "$key" >bin.dat; git add -A; git commit -qm 'a binary'
RS_DEV_HOSTS=/nonexistent expect "a key in a binary, no private file" 'bin.dat: a private key'
GIT_AUTHOR_NAME='Farmhand Smith' commit x; expect "an author's name" 'a private word'
GIT_COMMITTER_NAME='Farmhand Smith' commit x; expect "a committer's name" 'a private word'
commit 'by farmhand'; lost=$(git rev-parse HEAD~0); git rm -q f; git commit -qm 'remove it'
mv ".git/objects/${lost:0:2}/${lost:2}" "$t/lost"
! "$check" "$base" >"$t/out" 2>&1 || { echo "private-check-test: a branch whose commits cannot be read passed:" >&2; cat "$t/out" >&2; exit 1; }
mv "$t/lost" ".git/objects/${lost:0:2}/${lost:2}"; git reset -q --hard "$base"
commit 'by farmhand' 'a change' farmhand.txt; expect "a value in a file whose name holds it" ' a file name: a private word'
commit x; RS_DEV_HOSTS=/nonexistent "$check" "$base" >"$t/out" 2>&1
grep -q . "$t/out" || { echo "private-check-test: no private file, and it does not say it looked for keys and tokens alone" >&2; exit 1; }
"$check" >"$t/out" 2>&1
grep -q . "$t/out" || { echo "private-check-test: no origin/main, and it does not say it read no commit" >&2; exit 1; }
git reset -q --hard "$base"
GIT_AUTHOR_NAME=JDoe GIT_COMMITTER_NAME=jdoe commit x; expect "the owner's name" ""
: >farmhand.txt; git add -A; git commit -qm 'an empty file'; expect "an empty file's name" ' a file name: a private word'
printf 'f\0a\0r\0m\0h\0a\0n\0d\0\n\0' >wide.txt; git add -A; git commit -qm 'two-byte text'; expect "a value in two-byte characters" 'wide.txt: a private word'
commit '++ b/farmhand'; expect "a line that reads as a file header" ' f: a private word'
printf 'a\0b farmhand\n' >"new bin"; expect "an untracked binary" 'untracked new bin: a private word'
git checkout -qb side; commit side 'a side' g; git checkout -q main; commit x; git merge -q --no-commit side; echo farmhand >>g; git add -A; git commit -qm 'a merge'
git rm -q g; git commit -qm 'remove it'; git branch -qD side; expect "a value only a merge adds" ' g: a private word'
# Of a commit named, what it holds is read, and neither HEAD's commits nor the worktree.
git reset -q --hard "$base"; git clean -qfd; commit 'by farmhand'; held=$(git rev-parse HEAD); git reset -q --hard "$base"
! "$check" "$base" "$held" >"$t/out" 2>&1 && grep -q ' f: a private word' "$t/out" || { echo "private-check-test: a value in a commit HEAD does not hold passed" >&2; exit 1; }
commit x; clean=$(git rev-parse HEAD); commit 'by farmhand'; echo farmhand >new
"$check" "$base" "$clean" >"$t/out" 2>&1 || { echo "private-check-test: a clean commit is refused for what is beside it:" >&2; cat "$t/out" >&2; exit 1; }
# pre-push.sh, as the hook of a worktree beside the main checkout, which holds the scripts.
git reset -q --hard "$base"; git clean -qfd; mkdir scripts; cp "$check" "${check%/*}/pre-push.sh" scripts; scripts/pre-push.sh --install
git init -q --bare "$t/origin"; git remote add origin "$t/origin"; git push -q origin "$base:refs/heads/main" 2>"$t/out" && {
	echo "private-check-test: a first push of commits with a value passed the hook" >&2; exit 1; }
git --git-dir="$t/origin" fetch -q "$t/r" "$base:refs/heads/main"; git fetch -q origin; git worktree add -q "$t/w" "$base"; cd "$t/w"
# push WANT NAME REFSPEC...: whether a plain git push goes through, and the remote's branches as it leaves them.
push() {
	local want=$1 name=$2 rc=0 had; shift 2
	had=$(git ls-remote origin)
	git push -q origin "$@" >"$t/out" 2>&1 || rc=$?
	if [ "$want" = goes ]; then [ $rc = 0 ]; else [ $rc != 0 ] && grep -q 'nothing pushed' "$t/out" && [ "$had" = "$(git ls-remote origin)" ]; fi ||
		{ echo "private-check-test: a push of $name: exit $rc, want it $want:" >&2; cat "$t/out" >&2; exit 1; }
}
commit x; push goes "a clean branch" HEAD:refs/heads/a
commit 'by farmhand'; git rm -q f; git commit -qm 'remove it'; push refused "a value a later commit removed" HEAD:refs/heads/a
push refused "it as a new branch" HEAD:refs/heads/b
push refused "a clean branch beside one with a value" HEAD~2:refs/heads/c HEAD:refs/heads/d
git tag -am x v1; push refused "a tag of it" v1
git reset -q --hard HEAD~2; commit y; push goes "one more commit" HEAD:refs/heads/a
push goes "a deletion" :refs/heads/a
rm "$t/r/scripts/pre-push.sh"; ! git push -q origin HEAD:refs/heads/e 2>/dev/null || { echo "private-check-test: with the check gone a push goes through" >&2; exit 1; }
echo "private-check-test: ok"
