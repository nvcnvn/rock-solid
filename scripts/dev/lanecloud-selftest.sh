#!/bin/bash
# lanecloud-selftest.sh: lane.py's fetch, publish and restack, and a cloud lane in its table, watchdog and batches, on lane-testbed.sh: the cloud's machine
# is a second clone.
set -uo pipefail
. "$(dirname "$0")/lane-testbed.sh"
shipping
git clone -q "$T/origin.git" "$T/cloud"
c() { git -C "$T/cloud" "$@"; }
# session NAME START: a cloud session on cloud/NAME. wrote FILE TEXT: its commit. reports [TEXT]: its last one. Each is pushed.
session() { c fetch -q origin; c switch -q -c "cloud/$1" "$2"; }
wrote() { mkdir -p "$(dirname "$T/cloud/$1")"; echo "$2" >"$T/cloud/$1"; c add -A; c commit -qm "$1: $2"; c push -q origin HEAD; }
reports() { wrote CLOUD-REPORT.md "${1:-all done}"; }
log() { r log --format=%s "$1" | tr '\n' '|'; }
# stops NAME PATTERN ARGS...: the command stops with that reason, and no branch, on either side, nor the table changed.
stops() {
	local was
	was=$(r for-each-ref refs/heads/; git -C "$T/origin.git" for-each-ref; cat "$T/state/lanes.json" 2>/dev/null)
	lane "${@:3}" && bad "$1: it went through"
	has "$1" "^lane: stopped: $2"
	[ "$was" = "$(r for-each-ref refs/heads/; git -C "$T/origin.git" for-each-ref; cat "$T/state/lanes.json" 2>/dev/null)" ] || bad "$1: something changed"
}

# A session that was started and has not pushed is in the table, and quiet only after 3 hours.
aged() { python3 - "$1" "$2" <<'P'
import json, os, sys, time
p = os.environ["T"] + "/state/lanes.json"
t = json.load(open(p)); t["lanes"][sys.argv[1]]["since"] = time.time() - int(sys.argv[2]); json.dump(t, open(p, "w"))
P
}
lane set disks cloud=elsewhere; has "a cloud branch by another name" '^lane.py: the table'
lane set disks stage=building cloud=cloud/disks; lane; has "before its first push" '^disks +building +0m +no push +none '
stops "fetch before its first push" 'origin has no cloud/disks' fetch cloud/disks
aged disks 7200; lane watch --dry; hasnt "2 hours without a push" 'quiet'
aged disks 11000; lane watch --dry; has "3 hours without a push" 'quiet, disks: building, cloud/disks has not moved for 3h: read its cloud session'
# Its first commits, then the rest and the report: the lane is at the cloud's own commits, the report beside the table.
session disks origin/main; wrote internal/disks/a.go one
lane watch --dry; hasnt "a push is a sign of life" quiet; lane; has "it is named a push" '^disks +building +3h +push 0m +none '
lane fetch cloud/disks || bad "disks was not fetched"; has "no report yet" '^lane: no report yet'
[ "$(tip disks)" = "$(c rev-parse HEAD)" ] && [ "$(git -C "$T/repo/.claude/worktrees/disks" rev-parse --abbrev-ref HEAD)" = disks ] || bad "disks is not at the cloud's commit"
wrote internal/disks/a.go two; code=$(c rev-parse HEAD); reports "it works"
lane fetch cloud/disks || bad "disks was not fetched again"; [ "$(tip disks)" = "$code" ] || bad "disks holds the report: $(log main..disks)"
[ "$(cat "$T/state/cloud-disks.md")" = "it works" ] || bad "the report: $(cat "$T/state/cloud-disks.md")"
lane; hasnt "a session that ended" 'push 0m'; has "its stage" '^disks +review .* disks +disks +read cloud-disks.md, then review'
lane fetch cloud/disks; has "nothing new" 'cloud/disks has nothing new'; [ "$(tip disks)" = "$code" ] || bad "a fetch of nothing moved disks"
# A second run goes on above the report; the lane was rebased meanwhile, which adds nothing.
echo post >"$T/repo/post"; r add post; r commit -qm post; r push -q origin main
d() { git -C "$T/repo/.claude/worktrees/disks" "$@"; }
d rebase -q main; wrote internal/disks/b.go one; reports "more"
lane set disks stage=fixing; touch "$T/repo/.claude/worktrees/disks/left"; stops "a dirty worktree" '.* uncommitted or untracked files' fetch cloud/disks
rm "$T/repo/.claude/worktrees/disks/left"; lane fetch cloud/disks || bad "the second run was not fetched"
[ "$(log main..disks)" = "internal/disks/b.go: one|internal/disks/a.go: two|internal/disks/a.go: one|" ] || bad "disks after the second run: $(log main..disks)"
lane; has "its report ends the fix" '^disks +review '
# The Mac adds a commit: alone it stays; when the cloud adds one too, neither is taken, and once picked by hand the fetch only records it.
lane set disks stage=fixing cloud=cloud/disks; lane; has "a new session on it" '^disks +fixing +0m +push 0m '; lane set disks stage=review
echo mac >"$T/repo/.claude/worktrees/disks/mac.go"; d add -A; d commit -qm "mac.go"
lane fetch cloud/disks || bad "a commit of the Mac's alone stops a fetch"; wrote internal/disks/c.go one
stops "both added commits" 'both sides added commits' fetch cloud/disks; has "the cloud's" '^  [0-9a-f]+ internal/disks/c.go: one$'; has "the Mac's" '^  [0-9a-f]+ mac.go$'
hasnt "what both have" 'b.go|CLOUD-REPORT'
d cherry-pick "$(c rev-parse HEAD)" >/dev/null; lane fetch cloud/disks || bad "commits picked by hand stop a fetch"; has "they are there" 'has nothing new'
lane set disks stage=gate; wrote internal/disks/d.go one; stops "a lane at the gate" 'disks is gate, and cloud/disks has new commits' fetch cloud/disks
lane set disks stage=stopped
# What a session must not push: a rewritten branch, a merge, a report in a commit with code; and a name the Mac has.
session bad1 origin/main; wrote x1 one; lane fetch cloud/bad1; c commit -q --amend -m again; c push -qf origin HEAD
stops "a rewritten branch" 'cloud/bad1 was rewritten since' fetch cloud/bad1; lane set bad1 stage=stopped
session bad2 origin/main; wrote x2 one; c switch -q -c side origin/main; c commit -q --allow-empty -m side; c switch -q cloud/bad2; c merge -q --no-ff -m merge side; c push -q origin HEAD
stops "a merge" 'the cloud branch holds a merge' fetch cloud/bad2
session bad3 origin/main; echo x >"$T/cloud/x3"; reports; stops "a report beside code" '.* changes CLOUD-REPORT.md beside other files' fetch cloud/bad3
branch taken; session taken origin/main; wrote x4 one; stops "a branch of the Mac's" 'there is a branch taken here' fetch cloud/taken
# A pick that conflicts leaves the lane as it was.
session clash origin/main; wrote base.txt one; lane fetch cloud/clash; k() { git -C "$T/repo/.claude/worktrees/clash" "$@"; }
k commit -q --amend -m "base.txt, reworded"; k reset -q --hard HEAD^; wrote base.txt two
stops "a conflict" 'the new commits of cloud/clash do not go on clash' fetch cloud/clash; [ -z "$(k status --porcelain)" ] || bad "the pick was left half done"
lane set clash stage=stopped
# The like of a commit the lane had before is news: a revert taken back, and an indent, which a patch id does not see.
session again origin/main; wrote internal/again/a.go "a b"; c revert --no-edit HEAD >/dev/null; c push -q origin HEAD; lane fetch cloud/again
c revert --no-edit HEAD >/dev/null; wrote internal/again/a.go "a  b"; lane fetch cloud/again; wrote internal/again/a.go "a b"; lane fetch cloud/again
[ "$(r log --format=%T main..again)" = "$(c log --format=%T origin/main..HEAD)" ] || bad "a commit like an earlier one was lost: $(log main..again)"
lane fetch cloud/again; has "and none is taken twice" 'has nothing new'; lane set again stage=stopped
# An empty commit does not stop a fetch. A report with commits after it is saved, and does not end the session.
session late origin/main; wrote internal/late/a.go one; reports "a loss of data"; c commit -q --allow-empty -m empty; wrote internal/late/a.go two
lane fetch cloud/late || bad "an empty commit stops a fetch"; [ "$(log main..late)" = "internal/late/a.go: two|internal/late/a.go: one|" ] || bad "late: $(log main..late)"
has "the report is not the last commit" '^lane: its report is .*/cloud-late.md, commits after it: 2; its session is not done'; [ "$(cat "$T/state/cloud-late.md")" = "a loss of data" ] || bad "the report under later commits was not saved"
lane; has "its session goes on" '^late +building '
# A report picked by hand with the commits does not land, whichever way the lane goes.
git -C "$T/repo/.claude/worktrees/late" cherry-pick origin/cloud/late~2 >/dev/null; lane set late stage=review; never='^lane: stopped: a commit of late holds CLOUD-REPORT.md, which never lands'
lane ready late "$(tip late)" && bad "a lane with a report is ready"; has "ready" "$never"
lane ship late --reviewed "$(tip late)" --on main && bad "a report went to the gate"; has "ship" "$never"
lane batch bl "late:$(tip late)" --dry && bad "a report went in a batch"; has "batch" "$never"; lane set late stage=stopped
# A cloud branch that is gone at GitHub is not in the way of one below its name.
git -C "$T/origin.git" update-ref -d refs/heads/cloud/late; c update-ref -d refs/remotes/origin/cloud/late; c push -q origin HEAD:refs/heads/cloud/late/b
lane fetch cloud/disks; hasnt "a branch below the name of one that is gone" 'git fetch failed'; [ -n "$(r rev-parse -q --verify refs/remotes/origin/cloud/late/b)" ] || bad "cloud/late/b was not fetched"

# A session's second branch on its first, which went on since: the commits they share are the first's, wherever between its pushes the second left it.
session one origin/main; wrote internal/one/a.go one; c switch -q -c cloud/two; wrote internal/two/a.go one; c switch -q cloud/one; wrote internal/one/b.go one
lane fetch cloud/one; lane fetch cloud/two || bad "a branch on another session's was not fetched"; has "it stands on it" "^lane: it stands on one at $(c rev-parse cloud/two^ | cut -c1-9)$"
hasnt "the first's commits" 'internal/one'; lane restack two; [ "$(log "one..two")" = "internal/two/a.go: one|" ] || bad "two on one: $(log one..two)"
c switch -q cloud/one; reports; c switch -q -c cloud/three; wrote internal/three/a.go one; lane fetch cloud/one
lane fetch cloud/three; has "on the commit below the first's report" "^lane: it stands on one at $(tip one | cut -c1-9)$"; lane set three stage=stopped
lane set one stage=stopped; lane set two stage=stopped

# A Mac lane, published for a session to start on: the private check first, never the same name for another commit.
branch low; change low internal/low/a.go one; lane set low stage=building
change low internal/low/a.go shed.example; stops "a private value" 'the private check failed' publish low; hasnt "the value is not printed" 'shed\.'; w low reset -q --hard HEAD^
mv "$T/hosts" "$T/hosts.was"; stops "no private file" 'no private file' publish low; mv "$T/hosts.was" "$T/hosts"
lane publish low || bad "low was not published"; has "how a session starts there" "git fetch origin cloud/base-low && git switch -c cloud/<name> $(tip low)$"
[ "$(git -C "$T/origin.git" rev-parse cloud/base-low)" = "$(tip low)" ] || bad "cloud/base-low is not low"
lane publish low; has "published already" 'cloud/base-low holds .* already'
branch none; lane set none stage=building; stops "a lane with no commit" 'main holds all of none' publish none
# The session's lane stands on low, whose commits are not its own; a Mac lane stands on it in turn.
session up origin/cloud/base-low; wrote internal/up/a.go one; reports
lane fetch cloud/up || bad "up was not fetched"; has "what it stands on" "^lane: it stands on low at $(tip low | cut -c1-9)$"
lane set low stage=review; lane ready low "$(tip low)"; lane ready up "$(tip up)" || bad "up is not ready"
lane plan; has "both, the lower first" '^  b[0-9]+[a-z] on main: low up$'; hasnt "nothing to restack" restack
lane set low stage=review; lane ship up --reviewed "$(tip up)" --on main && bad "up went without low"; has "its lower lane" 'up holds commits of low, not shipped yet'
branch top up; change top internal/top/a.go one; lane set top stage=review; lane restack top up; has "it is recorded" '^lane: top stands on up at .*: nothing to move$'
# low is changed and rebased: the table names the command, a batch refuses, and one restack a lane takes the stack along, its review with it.
echo post >"$T/repo/post2"; r add post2; r commit -qm post2; r push -q origin main
echo changed >"$T/wt/low/internal/low/a.go"; w low commit -qa --amend -m "low, changed"; w low rebase -q main
lane; has "the table" "^STACK: up stands on low as it was at .*, rebased or changed since: lane.py restack up$"; hasnt "one that stands well" 'STACK: top'
lane set up stage=review; reviewed=$(tip up); lane batch bx "low:$(tip low)" "up:$reviewed" --dry && bad "a lane on what low was went in a batch"
has "the batch names it" 'up holds commits of low as it was at .* \(lane.py restack up\)'
lane plan; lane ready up "$reviewed"; lane restack up || bad "up was not restacked"; has "its review holds" "a review of ${reviewed:0:9} holds for $(tip up | cut -c1-9)$"
[ "$(log "main..up")" = "internal/up/a.go: one|low, changed|" ] || bad "up after its restack: $(log main..up)"
lane set low stage=review; lane ready low "$(tip low)"; lane plan; has "ready still" '^  b[0-9]+[a-z] on main: low up$'
lane; has "the lane above it" '^STACK: top stands on up as it was'; lane restack top || bad "top was not restacked"
[ "$(log "up..top")" = "internal/top/a.go: one|" ] || bad "top after its restack: $(log up..top)"
lane publish low; has "a changed lane's new name" '^lane: pushed cloud/base-low-2 at '
# A base pushed by hand is the lane's that made its commit; a lane may have another name than its cloud branch.
r push -q origin low:cloud/byhand; session renamed origin/cloud/byhand; wrote internal/ren/a.go one; reports; lane set other cloud=cloud/renamed
lane fetch cloud/renamed || bad "a session on a base pushed by hand"; has "its lane" '^lane: other is at .*, new from cloud/renamed:$'; has "the base's lane" '^lane: it stands on low at '; [ -s "$T/state/cloud-renamed.md" ] || bad "the report is not named after its branch"; lane set other stage=stopped; c switch -q cloud/up
# More commits of the session go on the restacked lane; a restack that conflicts leaves it as it was, with the command to do it by hand.
wrote internal/up/b.go one; lane set up stage=fixing; lane fetch cloud/up || bad "up's new commit was not fetched after its restack"
[ "$(log "low..up")" = "internal/up/b.go: one|internal/up/a.go: one|" ] || bad "up after the fetch: $(log low..up)"
change low internal/up/a.go other; w low commit -q --amend -m "low, with up's file"
stops "a restack that conflicts" "up does not go onto low by itself" restack up; has "by hand" "By hand: cd .*/up && git rebase --onto $(tip low | cut -c1-9) "
[ -z "$(git -C "$T/repo/.claude/worktrees/up" status --porcelain)" ] || bad "the rebase was left half done"
for n in low up top none disks; do lane set $n stage=stopped; done

# A restack can change a commit without a conflict: lines of the lower lane beside it. Its review is not of what it is now.
branch under; change under internal/under/a.go "$(seq 9)"; lane set under stage=building
branch over under; change over internal/under/a.go "$(seq 9 | sed s/5/five/)"; lane set over stage=review; lane restack over under
change under internal/under/a.go "$(seq 9 | sed s/3/three/)"; reviewed=$(tip over); lane ready over "$reviewed"; lane restack over || bad "over was not restacked"
has "the move is told" "^lane: the move changed what a review of ${reviewed:0:9} read"; lane set under stage=review; lane ready under "$(tip under)"
lane plan; has "over is not ready" "^lane: over waits: at $(tip over | cut -c1-9) it is not what was ready at ${reviewed:0:9}"
# Rebased by hand onto main, it carries the lower lane's commits along, also those that one changed since; made anew without them, it goes alone.
echo post >"$T/repo/post3"; r add post3; r commit -qm post3; r push -q origin main; w over rebase -q main
w under commit -q --amend -m "under, again"; echo x >>"$T/wt/under/internal/under/a.go"; w under commit -qa --amend --no-edit
lane set over stage=review; lane ship over --reviewed "$(tip over)" --on main && bad "over took under's commits to the gate"
has "whose they are" 'over holds commits of under as it was at .*, rebased by hand \(lane.py restack over\)'
lane ready over "$(tip over)"; lane plan; has "nor by a plan" '^lane: over waits: it holds commits of under as it was at'
w over reset -q --hard main; change over internal/over/a.go one; lane set over stage=review; lane ready over "$(tip over)"; lane plan; has "without them" '^  b[0-9]+[a-z] on main: over$'
lane set under stage=stopped; lane set over stage=stopped

# A session on a gate: the lane goes on that gate, in a dry batch too; once the gate failed the table says so, and restack takes it off.
branch g; change g internal/g/a.go one; lane set g stage=review; lane ship g --reviewed "$(tip g)" --on main || bad "g did not ship"
runs 9 "$(tip g)" in_progress '' gate/g
session ong origin/gate/g; wrote internal/ong/a.go one; reports
lane fetch cloud/ong || bad "ong was not fetched"; has "the gate" '^lane: it stands on gate/g at '; lane; hasnt "a gate that runs" STACK
lane batch bg "ong:$(tip ong)" --dry || bad "no dry batch on the gate"; has "its own commit alone" '^  ong: [0-9a-f]+ internal/ong/a.go: one$'; has "on the gate" '^lane: batch bg on gate/g '
runs 9 "$(tip g)" completed failure gate/g; lane; has "a failed gate" '^STACK: ong stands on gate/g, FAILED gate: lane.py restack ong <the gate made anew, or main>$'
lane set g stage=stopped; lane batch bg "ong:$(tip ong)" --dry && bad "the failed gate's commits went along"; has "they are named" 'ong holds commits of gate/g as it was at'
lane restack ong main || bad "ong was not moved to main"; [ "$(log main..ong)" = "internal/ong/a.go: one|" ] || bad "ong on main: $(log main..ong)"
lane; hasnt "it stands on main" STACK; lane ship ong --reviewed "$(tip ong)" || bad "ong did not ship"; has "a cloud lane's gate" '^lane: pushed gate/ong '
stops "a lane at the gate is not moved" 'ong is gate' restack ong main

[ $fail = 0 ] && echo "lanecloud-selftest: ok"
exit $fail
