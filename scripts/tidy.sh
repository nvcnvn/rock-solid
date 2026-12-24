#!/bin/bash
# What is tidy: a file no build, workflow or landing decision reads, so that a commit of such files alone lands without a gate, once
# scripts/lint.sh --full passed on it (land.sh --tidy), and a gated change lands rebased over it. land.sh, land-after.sh and lane.py all ask here.
#   scripts/tidy.sh PATH...        prints the paths that are not tidy
#   scripts/tidy.sh --trees A B    of the paths that differ between two commits
#   scripts/tidy.sh --commits A B  of the paths that B's commits touch which A has not, by their patches: a file added and then removed
#                                  counts, a moved one by both its paths, and a merge is printed itself, as its own edits show in no patch
#   scripts/tidy.sh --files A B    every path of those commits, tidy or not
#   scripts/tidy.sh --check        no tidy script is run by one that is not, and the docs are read by no Go test unknown here; lint runs it
# It exits 0 when it printed nothing, 1 when it did, and another code when it can't tell.
set -euo pipefail

# Every other file of scripts/dev/ decides what may land, is used by one that does, or tests one, and so is a new one until it stands here.
helpers='
scripts/dev/README.md
scripts/dev/cloud-push.sh
scripts/dev/cloud-setup.sh
scripts/dev/deeprun.sh
scripts/dev/health.py
scripts/dev/report.py
scripts/dev/rs-test.sh
scripts/dev/rs-test.yaml
scripts/dev/testsum.sh
scripts/dev/workflow-check.md
'
tidy() {
	case $1 in
	# Instructions to an agent, wherever they lie.
	*CLAUDE*.md | *AGENTS*.md) return 1 ;;
	# Read by what lint does not run: the getting-started workflow; the release's check of its own downloads; internal/loop/looptest.
	docs/operator/getting-started.md | docs/operator/how-to/install.md | docs/operator/how-to/troubleshoot.md) return 1 ;;
	README.md | docs/*.md | blogs/*.md) ;;
	*) [[ $helpers == *$'\n'"$1"$'\n'* ]] ;;
	esac
}
# untidy prints the lines of its input that are not tidy paths. git quotes an odd name, which then is none.
untidy() { local f; while IFS= read -r f; do tidy "$f" || printf '%s\n' "$f"; done; }
# files A B: the paths of the commits of B that A has not.
files() {
	git cherry "$1" "$2" | sed -n 's/^+ //p' | git diff-tree --stdin --root --no-commit-id --name-only --no-renames -r | LC_ALL=C sort -u || return
	git rev-list --merges "$1..$2" | sed 's/^/the merge /'
}

# The Go tests that read docs/ or blogs/, all run by lint but looptest's, whose page is not tidy.
readers='cmd/rock-solid/docs_test.go
cmd/rock-solid/ui_test.go
internal/loop/looptest/meta_retry_test.go
internal/ops/rules_test.go'
# Where a script names a tidy one and does not run it: file, and a part of the line.
named='scripts/dev/env.sh|) dev_refuse "$(basename
scripts/dev/ghrun.sh|echo "$prog: no deep or heavy TLC here
scripts/dev/install.py|"rs-ci.sh rs-test.sh ci-supply.py report.py waits.py"
scripts/dev/install.py|"boxrun.sh tryrun.sh deeprun.sh
scripts/dev/install.py|WRAPPERS |= {f"pipeline/{f}"
scripts/dev/install.py|"health": {"ProgramArguments"
scripts/dev/lane.py|waiting boxruns name it and it is gone
scripts/dev/machines.py|**dict.fromkeys(
scripts/dev/waits.py|say(f"gates (health.py, '
check() {
	local f n uses file line at part comment='^[[:space:]]*(#|//)'
	diff <(git grep -lE '"(\.\./)+(docs|blogs)/|"\.\.", "(docs|blogs)"' -- '*.go' ':!:spikes' ':!:studies' ':!:third_party') - <<<"$readers" |
		sed -n 's/^< \(.*\)/\1 reads docs\/ or blogs\/: have lint.sh run it, or its page be not tidy, and name it in scripts\/tidy.sh/p; s/^> \(.*\)/\1 reads neither docs\/ nor blogs\/: take it out of scripts\/tidy.sh/p'
	for f in $helpers; do
		[ -f "$f" ] || { echo "$f is gone: take it out of scripts/tidy.sh"; continue; }
		n=${f##*/}
		[[ $n != *.md ]] || continue
		uses=$(git grep -InE "(^|[^A-Za-z0-9_-])${n//./[.]}|(import|from) (.*[ ,])?${n%.*}([ ,]|\$)" -- scripts .github tools \
			':!:*.md' ':!:*_test.go' ':!:scripts/*-test.sh' ':!:scripts/dev/*-selftest.sh' ':!:scripts/tidy.sh' ":!:$f") || true
		while IFS=: read -r file at line; do
			[[ -n $file && ! $line =~ $comment && $helpers != *$'\n'"$file"$'\n'* ]] || continue
			while IFS='|' read -r at part; do [[ $file != "$at" || $line != *"$part"* ]] || continue 2; done <<<"$named"
			echo "$file runs $f, which is not tidy then: take it out of scripts/tidy.sh, or name the line there: $line"
		done <<<"$uses"
	done
}

case ${1:-} in
--check) cd "$(git rev-parse --show-toplevel)" && got=$(check) ;;
--trees) got=$(git diff-tree -r --name-only --no-renames "${2:?}" "${3:?}" | untidy) ;;
--commits) got=$(files "${2:?}" "${3:?}" | untidy) ;;
--files) got=$(files "${2:?}" "${3:?}") ;;
'' | -*) sed -n '2,/^[^#]/{/^#/p;}' "$0" >&2; exit 2 ;;
*) got=$(printf '%s\n' "$@" | untidy) ;;
esac || exit 2
[ -n "$got" ] || exit 0
printf '%s\n' "$got"
exit 1
