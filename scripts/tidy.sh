#!/bin/bash
# What is tidy: a page of text that lint --full checks as far as anything does, so that a commit of such files alone lands without a gate, once
# scripts/lint.sh --full passed on it (land.sh --tidy), and a gated change lands rebased over it. No script is tidy. land.sh, land-after.sh and
# lane.py all ask here.
#   scripts/tidy.sh PATH...        prints the paths that are not tidy
#   scripts/tidy.sh --trees A B    of the paths that differ between two commits; there and below, an entry that is or was no plain file (a link,
#                                  a submodule, an executable) is not tidy whatever its name
#   scripts/tidy.sh --commits A B  of the paths that B's commits touch which A has not, by their patches: a file added and then removed
#                                  counts, a moved one by both its paths, and a merge is printed itself, as its own edits show in no patch
#   scripts/tidy.sh --check        the Go tests that read the docs are those known here; lint runs it
# It exits 0 when it printed nothing, 1 when it did, and 2 when it can't tell.
set -euo pipefail

tidy() {
	local no=
	# Without case, as the Mac's file system has it.
	shopt -s nocasematch
	case $1 in
	# Settings and instructions to an agent, wherever they lie.
	.* | */.*) no=1 ;;
	# Read by what lint does not run: the getting-started workflow; the release's check of its own downloads; internal/loop/looptest.
	docs/operator/getting-started.md | docs/operator/how-to/install.md | docs/operator/how-to/troubleshoot.md) no=1 ;;
	esac
	case ${1##*/} in CLAUDE*.md | AGENTS*.md | GEMINI*.md | SKILL*.md) no=1 ;; esac
	shopt -u nocasematch
	[[ -z $no ]] || return 1
	case $1 in README.md | docs/*.md | blogs/*.md | scripts/dev/README.md) ;; *) return 1 ;; esac
}
# untidy prints the lines of its input that are not tidy paths. git quotes an odd name, which then is none.
untidy() { local f; while IFS= read -r f; do tidy "$f" || printf '%s\n' "$f"; done; }
# raw does the same for git's raw diff lines, ":<old mode> <new mode> <ids and status><TAB><path>".
raw() {
	local entry f
	while IFS=$'\t' read -r entry f; do
		case $entry in
		':100644 100644 '* | ':000000 100644 '* | ':100644 000000 '*) tidy "$f" || printf '%s\n' "$f" ;;
		*) printf '%s\n' "$f" ;;
		esac
	done
}
commits() {
	git cherry "$1" "$2" | sed -n 's/^+ //p' | git diff-tree --stdin --root --no-commit-id --raw --no-renames -r | raw | LC_ALL=C sort -u || return
	git rev-list --merges "$1..$2" | sed 's/^/the merge /'
}

# The Go tests that read docs/ or blogs/, all run by lint but looptest's, whose page is not tidy.
readers='cmd/rock-solid/docs_test.go
cmd/rock-solid/ui_test.go
internal/loop/looptest/meta_retry_test.go
internal/ops/rules_test.go'
check() {
	diff <(git grep -lE '"(\.\./)+(docs|blogs)/|"\.\.", "(docs|blogs)"' -- '*.go' ':!:spikes' ':!:studies' ':!:third_party') - <<<"$readers" |
		sed -n 's/^< \(.*\)/\1 reads docs\/ or blogs\/: have lint.sh run it, or its page be not tidy, and name it in scripts\/tidy.sh/p; s/^> \(.*\)/\1 reads neither docs\/ nor blogs\/: take it out of scripts\/tidy.sh/p'
}

case ${1:-} in
--check) cd "$(git rev-parse --show-toplevel)" && got=$(check || true) ;;
--trees) got=$(git diff-tree -r --raw --no-renames "${2:?}" "${3:?}" | raw) ;;
--commits) got=$(commits "${2:?}" "${3:?}") ;;
'' | -*) sed -n '2,/^[^#]/{/^#/p;}' "$0" >&2; exit 2 ;;
*) got=$(printf '%s\n' "$@" | untidy) ;;
esac || exit 2
[ -n "$got" ] || exit 0
printf '%s\n' "$got"
exit 1
