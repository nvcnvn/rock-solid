#!/bin/bash
# A lane that stands on another: does ship still refuse the lower lane's commits after a rebase by hand, an amend or a rebuild?
if [ $# != 1 ]; then for n in ${@:-1 2 3 4 5 6 7 8 9}; do "$0" $n >"/tmp/stack.$$.$n" 2>&1 & done; wait; cat /tmp/stack.$$.*; rm -f /tmp/stack.$$.*; exit; fi
. "$(dirname "$0")/bed.sh"
k() { git -C "$T/repo/.claude/worktrees/$1" "${@:2}"; }
advance() { echo "$1" >"$T/repo/$1"; r add "$1"; r commit -qm "$1"; r push -q origin main; r fetch -q origin; }
# stack N: lowN with one commit, upN fetched from a session on it.
stack() {
	branch low$1; change low$1 internal/low$1/a.go one; change low$1 internal/low$1/b.go one; lane set low$1 stage=building; lane publish low$1
	session up$1 origin/cloud/base-low$1; wrote internal/up$1/a.go one; wrote CLOUD-REPORT.md done; lane fetch cloud/up$1
}
# goes N: whether up N ships alone, and with what.
goes() {
	local v=$(tip up$1)
	lane ready up$1 "$v"; lane plan; echo "  plan: $(grep -E "^  b|up$1" <<<"$out" | head -2 | xargs)"
	lane set up$1 stage=review
	if lane ship up$1 --reviewed "$v" --on main; then echo "  SHIPPED alone with: $(r log --format=%s origin/main..origin/gate/up$1 | xargs -d'\n' printf '%s | ')"; git -C "$T/origin.git" update-ref -d refs/heads/gate/up$1; r update-ref -d refs/remotes/origin/gate/up$1
	else echo "  refused: $(grep stopped <<<"$out")"; fi
	lane set up$1 stage=stopped gate=; lane set low$1 stage=stopped
}
# stack.sh [CASE...]: all of them by default, each in a bed of its own, side by side.
case $1 in
1)
echo "1. nothing moved"; stack 1; goes 1 ;;
2)
echo "2. main moved, both rebased by hand onto main"; stack 2; advance p2; GIT_COMMITTER_DATE="2026-01-01T00:00:00Z" w low2 rebase -q main; k up2 rebase -q main; goes 2 ;;
3)
echo "3. up rebased by hand onto main, low as it was"; stack 3; advance p3; k up3 rebase -q main; goes 3 ;;
4)
echo "4. low amended, up rebased by hand onto main"; stack 4; advance p4; echo x >"$T/wt/low4/internal/low4/b.go"; w low4 commit -qa --amend -m "low4 fixed"; k up4 rebase -q main; goes 4 ;;
5)
echo "5. as 4, then lane.py restack up5"; stack 5; advance p5; echo x >"$T/wt/low5/internal/low5/b.go"; w low5 commit -qa --amend -m "low5 fixed"; k up5 rebase -q main; lane; grep STACK <<<"$out"; lane restack up5; say; echo "  low5..up5: $(log low5..up5)"; lane set low5 stage=stopped; lane set up5 stage=stopped ;;
6)
echo "6. up rebased by hand onto the amended low, no restack"; stack 6; o=$(tip low6); echo x >"$T/wt/low6/internal/low6/b.go"; w low6 commit -qa --amend -m "low6 fixed"; k up6 rebase -q --onto low6 "$o"; lane; grep STACK <<<"$out"; goes 6 ;;
7)
echo "7. low amended, up amended"; stack 7; echo x >"$T/wt/low7/internal/low7/b.go"; w low7 commit -qa --amend -m "low7 fixed"; k up7 commit -q --amend -m "up7 again"; goes 7 ;;
8)
echo "8. low rebuilt without its last commit"; stack 8; w low8 reset -q --hard HEAD^; lane; grep STACK <<<"$out"; lane restack up8; say; echo "  low8..up8: $(log low8..up8)"; goes 8 ;;
9)
echo "9. a stack of three rebased by git rebase --update-refs"; stack 9; branch top9 up9; change top9 internal/top9/a.go one; lane set top9 stage=review; lane restack top9 up9; advance p9
r worktree remove "$T/repo/.claude/worktrees/up9"; r worktree remove "$T/wt/low9"; w top9 rebase -q --update-refs main; r worktree add -q "$T/repo/.claude/worktrees/up9" up9; r worktree add -q "$T/wt/low9" low9
lane; grep STACK <<<"$out"; lane ship top9 --reviewed "$(tip top9)" --on main && echo "  top9 SHIPPED" || echo "  top9 refused: $(grep stopped <<<"$out")"; goes 9 ;;
esac
