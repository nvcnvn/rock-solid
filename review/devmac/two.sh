#!/bin/bash
# Two branches of one session, the second forked from the middle of the first: what is whose, in either order of the fetches. two.sh [CASE]
if [ $# != 1 ]; then for n in ${@:-1 2 3 4}; do "$0" $n >"/tmp/two.$$.$n" 2>&1 & done; wait; cat /tmp/two.$$.*; rm -f /tmp/two.$$.*; exit; fi
. "$(dirname "$0")/bed.sh"
all() { for n in one two; do echo "  main..$n: $(log main..$n)"; done; lane; grep -E 'STACK|OVERLAP' <<<"$out" | sed 's/^/  /'; }
ships() { lane set $1 stage=review; if lane ship $1 --reviewed "$(tip $1)" --on main; then echo "  $1 SHIPPED with $(log origin/main..origin/gate/$1)"; else echo "  $1: $(grep stopped <<<"$out")"; fi; }
session one origin/main; wrote internal/one/a.go one
case $1 in
1) echo "1. first, then second"; c switch -q -c cloud/two; wrote internal/two/a.go one; c switch -q cloud/one; wrote internal/one/b.go one; wrote CLOUD-REPORT.md r
	lane fetch cloud/one; lane fetch cloud/two; say; all; ships two; ships one ;;
2) echo "2. second, then first"; c switch -q -c cloud/two; wrote internal/two/a.go one; c switch -q cloud/one; wrote internal/one/b.go one; wrote CLOUD-REPORT.md r
	lane fetch cloud/two; say; echo "  two alone: $(lane ship two --reviewed "$(tip two)" --on main >/dev/null; lane set two gate= stage=review; git -C "$T/origin.git" log --format=%s main..gate/two 2>/dev/null | xargs -d'\n' printf '%s|')"
	git -C "$T/origin.git" update-ref -d refs/heads/gate/two; r update-ref -d refs/remotes/origin/gate/two
	lane fetch cloud/one; say; all; ships one; ships two; lane ready one "$(tip one)"; lane ready two "$(tip two)"; lane plan; say ;;
3) echo "3. the first holds a report below the fork"; wrote CLOUD-REPORT.md r1; wrote internal/one/b.go one; c switch -q -c cloud/two; wrote internal/two/a.go one; c switch -q cloud/one; wrote internal/one/c.go one
	lane fetch cloud/one; lane fetch cloud/two; say; all; ships two; lane set two stage=review; lane restack two; say; all; ships two ;;
4) echo "4. as 1, the first landed before the second was fetched"; c switch -q -c cloud/two; wrote internal/two/a.go one; c switch -q cloud/one; wrote internal/one/b.go one
	lane fetch cloud/one; echo p >"$T/repo/p"; r add p; r commit -qm p; r cherry-pick main..one >/dev/null; r push -q origin main; r fetch -q origin; lane set one stage=landed
	lane fetch cloud/two; say; all; ships two ;;
esac
