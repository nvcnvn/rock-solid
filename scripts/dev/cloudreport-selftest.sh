#!/bin/bash
# cloudreport-selftest.sh: a cloud session's report on its way into lane.py's table (cloudwait.sh, lane.py reports, the watchdog), and a brief on its way out
# (cloudbrief.sh), on lane-testbed.sh.
set -uo pipefail
. "$(dirname "$0")/lane-testbed.sh"
shipping
cloudside

# Reports: the watchdog names one nobody took in at once, and calls no session quiet that reported. cloudwait.sh takes it in, once.
findings() { lane watch --dry; has "$1" "^STUCK 0m reported, cloud/$2: reported, not taken in, pushed "; hasnt "$1, and it is not quiet" "quiet, $2"; }
session told origin/main; wrote internal/told/a.go one; reports "RUNNING: the tests"; lane set told stage=building cloud=cloud/told next="#7"
aged told 11000; lane watch --dry; hasnt "a first sign of life is no report" 'reported, cloud/told'
reports "READY: it works"; findings "a report" told
waited() { polled; out=$("$T/repo/scripts/dev/cloudwait.sh" 2>&1); }
waited; has "cloudwait takes it in" '^cloud/told reported: .*/cloud-told.md; lane told$'; [ "$(cat "$T/state/cloud-told.md")" = "READY: it works" ] || bad "its text was not saved"
lane; has "the lane of it" '^told +review .* read cloud-told.md, then #7 +-$'; aged told 11000; lane watch --dry; hasnt "taken in" 'reported, cloud/told|quiet, told'
lane reports; [ -z "$out" ] || bad "a report is told twice"
# A new session on that branch has not reported by the old report; its own is news. One with commits after it does not end the session.
lane set told stage=fixing cloud=cloud/told; lane; has "a new session" '^told +fixing +0m +push '; reports "READY: again"; findings "its second report" told
wrote internal/told/b.go one; lane reports; has "commits after a report" 'cloud/told reported: .*; lane told; 1 commits after it'; lane; has "its session goes on" '^told +fixing '
# A report whose commits a batch or main holds, rebased, was taken in by hand; one of a review, with no commit but it, never was.
session picked origin/main; wrote internal/picked/a.go one; reports; findings "nobody has its commits" picked
echo post >"$T/repo/post4"; r add post4; r commit -qm post4; r push -q origin main; branch sum; w sum cherry-pick "$(c rev-parse HEAD^)" >/dev/null; lane set sum stage=review
lane watch --dry; hasnt "another lane has them" 'cloud/picked'; lane reports; [ -z "$out" ] || bad "what was taken in by hand is told"
session late2 origin/main; reports "a verdict"; findings "a review's report" late2; lane reports; has "of no lane" '^cloud/late2 reported: .*; no lane has this branch$'
# A lane's own commits, fetched before the report, do not take it in.
session part origin/main; wrote internal/part/a.go one; lane fetch cloud/part; reports; findings "after a fetch of the commits" part; lane fetch cloud/part; lane watch --dry; hasnt "fetch takes it in" 'cloud/part'
rm "$T/state/runs/cloud-reports"; c switch -q cloud/part; reports "more"; lane watch --dry; has "no record" '^NOT READ .* reported: OSError: [0-9]+ reports, and no record of what was taken in'; : >"$T/state/runs/cloud-reports"
for n in told sum part; do lane set $n stage=stopped; done

# The passes a report names are written in the ledger of its lane: those that name a commit of the session, the check and, of seeds, their range.
p=$T/repo/models/m; mkdir -p "$p"; printf -- '---- MODULE m ----\n====\n' >"$p/m.tla"; echo 'INVARIANT I' | tee "$p/ci.cfg" >"$p/neg-a.cfg"; r add -A; r commit -qm models; r push -q origin main
session prove origin/main; wrote models/m/m.tla 'two'; wrote internal/prove/a.go one; at=$(c rev-parse HEAD); other=$(r rev-parse main)
reports "READY
PASS full $at
\`PASS model m/ci.cfg $at\`
PASS seed ./internal/prove TestX 900 $at
PASS seed ./internal/prove TestY $at
PASS new ./internal/prove TestX $at
PASS round $at 2147483700 2
PASS round $at 5 2
PASS kernel $other
PASS test ./internal/prove ${at:0:9}
The run said PASS lint $at"
touch "$T/unproved"; rm -rf "$T/state/runs/pregate"; lane fetch cloud/prove; ledger=$T/state/runs/pregate/prove.tsv
[ "$(cut -f1,2,4- "$ledger" | tr '\t' ' ')" = "full $at   cloud/prove
model m/ci.cfg $at   cloud/prove
seed ./internal/prove TestX 900 $at   cloud/prove
new ./internal/prove TestX $at   cloud/prove
round $at 2147483700 2 cloud/prove" ] || bad "the passes taken in: $(cat "$ledger")"
lane fetch cloud/prove; [ "$(grep -c . "$ledger")" = 5 ] || bad "a second fetch wrote them again"
# lane.py takes them for its own: the gate alone still checks what no pass is cached of.
: >"$T/passed"; lane ready prove "$(tip prove)" && bad "a configuration nobody checked"; has "that one alone" '^lane: stopped: prove changes models/, and 1 configurations'; has "which" '^  m/neg-a.cfg$'; hasnt "the pregate and the round of the session" 'pregate.sh --full|round.sh'
has "the gate runs the other again" '^lane: 1 configurations passed in a cloud session alone'
printf 'model m/neg-a.cfg\t%s\t1\n' "$at" >>"$ledger"; lane ready prove "$(tip prove)" && bad "a pass on the Mac alone, which leaves none at GitHub"
printf 'model m/neg-a.cfg\t%s\t1\t\t\tcloud/prove\n' "$at" >>"$ledger"; lane ready prove "$(tip prove)" || bad "the session's passes are not taken"
echo three >"$T/repo/.claude/worktrees/prove/models/m/m.tla"; git -C "$T/repo/.claude/worktrees/prove" commit -qam three; printf 'full\t%s\t1\nround\t%s\t1\t2147483701\t2\n' "$(tip prove)" "$(tip prove)" >>"$ledger"; lane ready prove "$(tip prove)"; has "another spec since" 'and 2 configurations'
rm "$T/unproved" "$T/passed"; lane set prove stage=stopped

# A brief goes on cloud/briefs with those before it, and no private value does.
brief() { echo "$2" >"$T/brief"; out=$("$T/repo/scripts/dev/cloudbrief.sh" "$1" "$T/brief" ${3:-} 2>&1); }
there() { git -C "$T/origin.git" show "cloud/briefs:$1" 2>&1; }
brief b1 "do this" || bad "a brief was not pushed"; has "where it is" '^origin/cloud/briefs:briefs/b1.md$'; brief b1 "read this" notes || bad "a note was not pushed"
[ "$(there briefs/b1.md) $(there notes/b1.md)" = "do this read this" ] || bad "the briefs: $(there briefs/b1.md) $(there notes/b1.md)"
brief b1 "and this" notes; [ "$(there notes/b1.md)" = "read this

and this" ] || bad "a second note does not stand behind the first: $(there notes/b1.md)"
brief b1 "do that"; [ "$(there briefs/b1.md)" = "do that" ] || bad "a new brief does not take the place of the old one: $(there briefs/b1.md)"
brief b2 "ask shed.example" && bad "a private value went out"; [[ $(there briefs/b2.md) == fatal* ]] || bad "it is on the branch"
brief ../b3 x && bad "a name with a path is taken"

[ $fail = 0 ] && echo "cloudreport-selftest: ok"
exit $fail
