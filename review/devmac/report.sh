#!/bin/bash
# Can a report, or a commit no review read, land with a lane? Each case ends with the lane's commits.
. "$(dirname "$0")/bed.sh"
k() { git -C "$T/repo/.claude/worktrees/$1" "${@:2}"; }
echo "== a report in the middle, then an empty commit, then one more"
session mid origin/main; wrote a.go one; wrote CLOUD-REPORT.md first; c commit -q --allow-empty -m "an empty commit"; wrote a.go two; wrote CLOUD-REPORT.md second
lane fetch cloud/mid; say; r rev-parse -q --verify mid >/dev/null && log main..mid && echo
echo "== the same without the empty commit"
session mid2 origin/main; wrote b.go one; wrote CLOUD-REPORT.md first; wrote b.go two; wrote CLOUD-REPORT.md second
lane fetch cloud/mid2; say; log main..mid2; echo; [ -e "$T/state/cloud-mid2.md" ] && cat "$T/state/cloud-mid2.md"
echo "== a report, and a fix after it with no new one"
session late origin/main; wrote l.go one; wrote CLOUD-REPORT.md "a loss of data"; wrote l.go two
lane fetch cloud/late; say; ls "$T/state/"*.md
echo "== the cloud's commits picked by hand, report too, as fetch asks when both sides have some"
session hand origin/main; wrote h.go one; lane fetch cloud/hand; echo m >"$T/repo/.claude/worktrees/hand/m.go"; k hand add -A; k hand commit -qm m.go
at=$(c rev-parse HEAD); wrote h.go two; wrote CLOUD-REPORT.md done; lane fetch cloud/hand; say
k hand cherry-pick "$at..origin/cloud/hand" >/dev/null; lane fetch cloud/hand; say
lane ready hand "$(tip hand)"; say; lane ship hand --reviewed "$(tip hand)"; say
echo "gate/hand holds: $(git -C "$T/origin.git" ls-tree --name-only gate/hand | xargs)"
