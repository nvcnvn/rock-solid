#!/bin/bash
# stack.sh's cases 3 and 4 with lanes of the Mac alone, to compare lane.py before (DEV of d9dd7646d) and now.
. "$(dirname "$0")/bed.sh"
for n in 3 4; do
	branch lo$n; change lo$n internal/lo$n/a.go one; change lo$n internal/lo$n/b.go one; lane set lo$n stage=building
	branch hi$n lo$n; change hi$n internal/hi$n/a.go one; lane set hi$n stage=review
	lane restack hi$n lo$n >/dev/null 2>&1
	echo p$n >"$T/repo/p$n"; r add p$n; r commit -qm p$n; r push -q origin main; r fetch -q origin
	[ $n = 3 ] || { echo x >"$T/wt/lo$n/internal/lo$n/b.go"; w lo$n commit -qa --amend -m fixed; }
	lane ship hi$n --reviewed "$(tip hi$n)" --on main && echo "$n before a rebase by hand: SHIPPED" || echo "$n before a rebase by hand: $(grep stopped <<<"$out")"
	w hi$n rebase -q main
	lane ship hi$n --reviewed "$(tip hi$n)" --on main && echo "$n after it: SHIPPED" || echo "$n after it: $(grep stopped <<<"$out")"
	lane set hi$n stage=stopped gate=; lane set lo$n stage=stopped
done
