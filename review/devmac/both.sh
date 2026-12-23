#!/bin/bash
# Fetch after fetch, with every commit of the cloud's checked in the lane by its patch and place. both.sh [CASE]
if [ $# != 1 ]; then for n in ${@:-1 2 3 4 5}; do "$0" $n >"/tmp/both.$$.$n" 2>&1 & done; wait; cat /tmp/both.$$.*; rm -f /tmp/both.$$.*; exit; fi
. "$(dirname "$0")/bed.sh"
k() { git -C "$T/repo/.claude/worktrees/l" "$@"; }
ids() { git -C "$1" log -p --reverse --full-index --binary "$2" -- . ':!CLOUD-REPORT.md' | git patch-id --verbatim | cut -d' ' -f1; }
same() { [ "$(ids "$T/cloud" origin/main..HEAD)" = "$(ids "$T/repo" "origin/main..l")" ] && echo "  every commit is there once, in order" || { echo "  DIFFERS: cloud $(c log --format=%s origin/main..HEAD | tr '\n' '|') lane $(log origin/main..l)"; say; }; }
advance() { echo "$1" >"$T/repo/$1"; r add "$1"; r commit -qm "$1"; r push -q origin main; r fetch -q origin; c fetch -q origin; }
session l origin/main; wrote a.go one; wrote a.go two; lane fetch cloud/l
case $1 in
1) echo "1. fetched twice"; same; lane fetch cloud/l; same ;;
2) echo "2. more commits, a report between"; wrote CLOUD-REPORT.md r; wrote b.go one; wrote a.go three; lane fetch cloud/l; same ;;
3) echo "3. rebased on the Mac, then more commits, twice"; advance p; k rebase -q main; wrote b.go one; lane fetch cloud/l; same; advance q; k rebase -q main; wrote b.go two; lane fetch cloud/l; same; lane fetch cloud/l; same ;;
4) echo "4. the last commit amended on the Mac, then more"; echo mac >>"$T/repo/.claude/worktrees/l/a.go"; k commit -qa --amend -m "a.go: two, by the Mac"; wrote b.go one; lane fetch cloud/l; say; echo "  $(log main..l)" ;;
5) echo "5. a Mac commit below the cloud's (rebase -i), then more"; echo m >"$T/repo/.claude/worktrees/l/m.go"; k add -A; k commit -qm m.go; m=$(k rev-parse HEAD); k reset -q --hard "$(r merge-base main l)"; k cherry-pick "$m" >/dev/null; k cherry-pick main..origin/cloud/l >/dev/null; wrote b.go one; lane fetch cloud/l; say; echo "  $(log main..l)" ;;
esac
