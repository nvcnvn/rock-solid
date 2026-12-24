#!/bin/bash
# Refuses a private value in what the branch adds: the repository is public, and a pushed commit stays readable after a later
# one removes the value. lint runs it, and scripts/dev/ghrun.sh before it pushes a try/ branch.
#   scripts/private-check.sh [base [commit]]   reads every commit since base (default: the merge base with origin/main), its message,
#                                     its names and e-mails and each line, binaries' too, and file name it adds, then the
#                                     uncommitted and untracked files; with a commit, those up to it in place of HEAD, and no file
# It refuses private keys and access tokens by their shape everywhere, and, where the private file of scripts/dev exists
# (~/.config/rock-solid/dev-hosts, or RS_DEV_HOSTS; scripts/dev/README.md has its format), gmail addresses and home paths, that
# file's hosts, an address's first three numbers too, key names and `private` words, this machine's name and its user's. A cloud session's machine never has that file: there it
# refuses gmail addresses and the home paths of the repository's owner beside the keys. A link to a message on
# lore.kernel.org passes, as does a gmail address a Reported-by: or such credits, and the user's name as the owner in the
# repository's public names (owner/repo, owner.github.io, owner/charts) or as a commit's author. A finding names the place and
# the kind, never the value, as the gate's logs are public too. A git failure fails it, and it says what it had no way to read.
set -euo pipefail
export LC_ALL=C
cd "$(git rev-parse --show-toplevel)"
hosts=${RS_DEV_HOSTS:-$HOME/.config/rock-solid/dev-hosts}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
trap 'echo "private-check: could not read the change" >&2' ERR

base=${1:-} tip=${2:-HEAD}
if [ -z "$base" ] && git rev-parse -q --verify 'origin/main^{commit}' >/dev/null; then
	base=$(git merge-base origin/main "$tip")
elif [ -z "$base" ]; then
	echo "private-check: no origin/main: read only the uncommitted and untracked files, no commit" >&2
fi
cloud=${RS_DEV_CLOUD-$([ "${CLAUDE_CODE_REMOTE:-}" != true ] || echo 1)} # as scripts/dev/env.sh has it
[ -r "$hosts" ] ||
	echo "private-check: no private file (scripts/dev/README.md): looked only for keys and tokens${cloud:+, gmail addresses and home paths}, not for hosts or names" >&2

# One "place<TAB>line" a line. awk may end a line at a NUL, and text in two-byte characters holds one beside each.
# A line of a commit's ID alone, as diff-tree gives one before each diff, says where the lines after it are.
added() { tr -d '\0' | at=${1:-} awk 'BEGIN { at = ENVIRON["at"] }
	/^[0-9a-f]+$/ { at = substr($0, 1, 9); next }
	/^diff --/ { head = 1; name = $0; next }
	head && /^new file mode/ { print at " a file name\t" name; next }
	head && /^\+\+\+ / { f = substr($0, 5); sub(/^b\//, "", f); if (f != "/dev/null") print at " a file name\t" f; next }
	/^@@/ { head = 0; next }
	!head && /^\+/ { print at " " f "\t" substr($0, 2) }'; }
# --cc: of a merge, what neither side had.
diffs="--text --no-ext-diff --no-textconv --no-color --no-renames -U0"
{
	if [ -n "$base" ]; then
		# One process for all commits, not some for each: a push waits for this.
		git rev-list "$base..$tip" >"$tmp/commits"
		# With no commit on its input git log reads HEAD.
		[ ! -s "$tmp/commits" ] || git log --no-walk=unsorted --stdin --format='%x01%h%n%an%n%cn%n%ae%n%ce%n%B' <"$tmp/commits" | tr -d '\0' |
			awk '/^\001/ { at = substr($0, 2, 9); n = 0; next } { n++; print at (n < 3 ? " a name" : n < 5 ? " e-mail" : " message") "\t" $0 }'
		# shellcheck disable=SC2086
		git diff-tree --stdin --cc --root $diffs <"$tmp/commits" | added
	fi
	if [ $# -lt 2 ]; then
		# shellcheck disable=SC2086
		git diff $diffs HEAD | added worktree
		git ls-files -z --others --exclude-standard | while IFS= read -r -d '' f; do
			n=${f//[$'\t\n']/ }
			printf 'untracked a file name\t%s\n' "$n"
			if [ -L "$f" ]; then readlink "$f"; elif [ -f "$f" ]; then cat "$f"; else echo "private-check: an untracked repository is not read" >&2; fi |
				tr -d '\0' | at="untracked $n" awk '{ print ENVIRON["at"] "\t" $0 }'
		done
	fi
} >"$tmp/added"

# "kind<TAB>text" a line, matched whatever its case.
: >"$tmp/values"
if [ -r "$hosts" ]; then
	awk '/^[ \t]*(#|$)/ { next }
		$1 == "private" { for (i = 2; i <= NF; i++) print "a private word\t" $i; next }
		$1 == "key" { n = split($2, p, "/"); print "the key'\''s name\t" p[n]; next }
		{ sub(/^.*@/, "", $2); print "the host of " $1 "\t" $2 }
		$2 ~ /^[0-9]+(\.[0-9]+){3}$/ { sub(/\.[0-9]+$/, "", $2); print "part of the host of " $1 "\t" $2 }' "$hosts" >"$tmp/values"
	printf "this machine's name\t%s\n" "$(hostname -s)" >>"$tmp/values"
	printf "this machine's user\t%s\n" "$(id -un)" >>"$tmp/values"
fi
repo=${GITHUB_REPOSITORY:-$(git remote get-url origin 2>/dev/null | sed -E 's#\.git$##; s#^.*[:/]([^/]+/[^/]+)$#\1#' || true)}
user=
if [ -r "$hosts" ]; then user=$(id -un); elif [ -n "$cloud" ]; then user=${repo%%/*}; fi
awk -F'\t' -v repo="$repo" -v user="$(tr A-Z a-z <<<"$user")" '
	function drop(s, w, i) { while ((i = index(s, w))) s = substr(s, 1, i - 1) " " substr(s, i + length(w)); return s }
	# scan sets kinds to what s holds, and returns how many.
	function scan(s, l, w, n) {
		split("", kinds)
		if (s ~ /-----BEGIN [A-Z ]*PRIVATE KEY-----/) kinds["a private key"]
		if (s ~ /gh[opsur]_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{22}|AKIA[0-9A-Z]{16}|xox[abpr]-[0-9A-Za-z-]{10}|sk-ant-[A-Za-z0-9-]{10}/) kinds["an access token"]
		if (user) {
			l = tolower(s)
			gsub(/lore\.kernel\.org\/[^ )>]*/, "", l)
			if (l !~ /^[ >+]*(reported|suggested|reviewed|tested|acked)-by: / && l ~ /[a-z0-9._%+-]@gmail/) kinds["a gmail address"]
			if (index(l, "/users/" user) || index(l, "/home/" user) || index(l, "-users-" user)) kinds["a home path"]
			if (owner) {
				l = drop(l, owner "@users.noreply.github.com")
				l = drop(drop(drop(l, "actions.runner." unit), repo), owner "/charts")
				l = drop(l, owner ".github.io")
			}
			for (w in v) if (index(l, w)) kinds[v[w]]
		}
		n = 0
		for (w in kinds) n++
		return n
	}
	BEGIN { repo = tolower(repo); owner = repo; sub(/\/.*/, "", owner); unit = repo; sub(/\//, "-", unit) }
	FILENAME != ARGV[2] { if ($2 != "") v[tolower($2)] = $1; next }
	{
		s = substr($0, length($1) + 2)
		if ($1 ~ / a name$/ && owner && tolower(s) == owner) next
		if (!scan(s)) next
		for (w in kinds) found[w]
		at = $1
		if (scan(at)) { sub(/ .*/, "", at); at = at " in a file whose name holds a value" }
		for (w in found) if (!seen[at, w]++) print "  " at ": " w
		split("", found)
		bad = 1
	}
	END { exit bad }' "$tmp/values" "$tmp/added" >"$tmp/found" || {
	[ -s "$tmp/found" ] || { echo "private-check: could not read the change" >&2; exit 1; }
	echo "private-check: values that must not reach the public repository (rewrite the commit that adds one; a later commit leaves it readable):" >&2
	cat "$tmp/found" >&2
	exit 1
}
