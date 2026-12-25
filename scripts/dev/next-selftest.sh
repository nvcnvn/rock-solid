#!/bin/bash
# next-selftest.sh: next.py on a state of its own (lane-testbed.sh): what a run has left by the last ones, room at GitHub, what is owed and in which order, what was
# put off, and the watchdog's two cases, which tell the same thing once an hour.
set -uo pipefail
. "$(cd "$(dirname "$0")" && pwd)/lane-testbed.sh"
dev=$T/repo/scripts/dev runs=$T/state/runs
n() { out=$("$dev/next.py" "$@" 2>&1); }
py() { out=$(cd "$dev" && python3 -c "from next import *
$1" 2>&1) || bad "$2"; }
printf '#!/bin/bash\n' >"$HOME/.claude/bin/res"; chmod +x "$HOME/.claude/bin/res"
ago() { python3 -c 'import sys, time; print(time.strftime(sys.argv[2], time.localtime(time.time() - 60 * float(sys.argv[1]))))' "$1" "${2:-%Y-%m-%dT%H:%M:%S}"; }

py 'runs = [(i, m, 9) for i, m in enumerate([500, *range(10, 160, 10)])]
assert left(runs) == 80, left(runs)            # the last 15 alone
assert left(runs, 100) == 30, left(runs, 100)  # by those that took longer
assert left(runs, 130) is None and left(runs[:2]) is None # two are no measure' "what is left"
py 'o = lambda *jm: [(str(i), "", j, m, "") for i, (j, m) in enumerate(jm)]
fits = lambda *a: [not w for w in place(*a)]
assert fits(o((0, None), (20, 40), (20, 40), (0, None)), 5, 0, None) == [True, True, False, True]  # of two big sets the second waits
assert fits(o((0, None), (3, 9)), 5, 1, None) == [True, False]                                    # a queue
assert fits(o((3, 9)), 20, 0, None) == [False]                                                    # half in use
assert fits(o((20, 40), (20, 9), (3, 40)), 5, 0, 30) == [False, True, False]                       # a gate in 30 minutes
assert fits(o((None, None)), 19, 0, None) == [True]' "what fits"
py 'said, H = {}, 3600
assert speak(said, 0, True, ["a", "b"]) == "a, b" and speak(said, 600, True, ["a", "b"]) == "a, b"
assert speak(said, 1200, False, ["a"]) == "" and speak(said, 1800, True, ["a"]) == ""      # busy a while: not again within the hour
assert speak(said, 2400, True, ["a", "c"]) == "c" and speak(said, 3000, True, ["a"]) == "c" # unless something else fits
assert speak(said, H + 2400, True, ["a"]) == "a"
u = [(0, 30, 0), (600, 9, 0), (1200, 9, 0), (1800, 19, 0)]
assert idle_since(u, 1801) == 1201 and idle_since(u + [(1810, 20, 0)], 1811) == 0 and idle_since(u + [(1810, 9, 1)], 1811) == 0
assert idle_since(u, 9999) == 0 and idle_since([], 5) == 0' "when it speaks"

# A stack whose round runs, a lane under it, one with nobody to review it, one whose session ended, and a cloud report nobody acted on.
export GIT_COMMITTER_DATE="@$(($(date +%s) - 3000)) +0000"
branch batch1; change batch1 internal/a.go 'package a'
branch batch2 batch1; change batch2 internal/b.go 'package b'
branch alone; change alone internal/c.go 'package c'
branch done1; change done1 internal/d.go 'package d'
unset GIT_COMMITTER_DATE
touch "$T/unproved"
lane set batch1 stage=review; lane set batch2 stage=review; lane set alone stage=review; lane set done1 stage=building; lane set read1 stage=building
lane set read1 stage=review next="read cloud-read1.md, then review"
sed -i.bak '$s/$/ reported=True/' "$runs/lanes.log"
mkdir -p "$runs/sessions" "$runs/pregate/x-logs"
printf 'lane=done1\nstarted=%s\nended=%s exit=0\n' "$(ago 60)" "$(ago -1)" >"$runs/sessions/done1.env"
printf 'ended\tbranch\tcommit\tmode\tminutes\testimated cpu-min\texit\n' >"$runs/pregate/wall.tsv"
for i in 1 2 3; do # three rounds of 40 minutes and 6 jobs, three full pregates of 50 and 1
	d=$runs/round/old$i/$(ago $((i * 100)) %m%d-%H%M%S)-abcdef; mkdir -p "$d"
	for g in 1 2; do echo "tryrun: run 7 on try/x at c in 3 jobs on hosted: x" >"$d/group-$g.out"; echo 0 >"$d/group-$g.rc"; touch -t "$(ago $((i * 100 - 40)) %Y%m%d%H%M.%S)" "$d/group-$g.rc"; done
	printf '%s\told%s\tc%s\tfull\t50\t900\t0\n' "$(ago $((i * 100)))" $i $i >>"$runs/pregate/wall.tsv"
	printf '1\tc%s\thosted\told\ttrue\tpass\t9\n' $i >>"$runs/boxrun-results.tsv"
done
live=$runs/round/batch2/$(ago 10 %m%d-%H%M%S)-abcdef; mkdir -p "$live"
echo "tryrun: run 8 on try/y at c in 3 jobs on hosted: x" >"$live/group-1.out"; echo "tryrun: 10:00: waits" >"$live/group-2.out"
polled; n
has "a killed round is none" '^HOSTED  0 in use, 0 queued, 40 free$'
printf 'p77\nn%s\nn%s\n' "$live/group-1.out" "$live/group-2.out" >"$T/cwd"
n
has "the round" '^  batch2 round, 10 min in: about 30 min left, 3 jobs to come$'
has "a report" '^  now   read1 \(0m ago\): report came, nothing done since: read cloud-NAME\.md'
has "an ended session" '^  now   done1 \(.* ago\): session ended or was killed, the table not told: read runs/sessions/NAME\.out'
has "no review" '^  now   alone \(0m\): in review, no review of it at work and no LAND in the table: start review-NAME'
has "the top's pregate" '^  now   batch2: pregate --full, of which it runs what no pass covers; 1 jobs x 50 min: cd .*/batch2 && scripts/dev/pregate\.sh --full$'
hasnt "the stack's checks are its top's" 'batch1: |batch2: a round'
lane set review-alone stage=building; n; hasnt "a review by name" 'alone '
lane set review-alone stage=stopped; n; has "a review without a verdict" ' alone \(0m\): in review, no review'
lane set review-alone note="alone DO NOT LAND, batch1 LAND"; n; has "a review against it" ' alone \(0m\): in review, no review'
lane set review-alone note="batch1 DO NOT LAND, alone LAND"; n; has "reviewed" '^  now   alone: a round \(no round.sh is recorded\); 6 jobs x 40 min'
printf 'full\t%s\t1\n' "$(tip batch2)" >"$runs/pregate/batch2.tsv"
n; has "the next gate" "free for about 30 min, then batch2's gate, once its round passed$"
hasnt "nothing more of batch2" 'batch2: '
: >"$T/cwd"; printf 'round-owes\t%s\t1\t9\t2\tinternal:TestX\t5\t7\n' "$(tip batch2)" >>"$runs/pregate/batch2.tsv"
n; has "a round that failed" 'batch2: its round at .* found failures of its own: fix them'
printf 'round\t%s\t1\t9\t2\n' "$(tip batch2)" >>"$runs/pregate/batch2.tsv"
n; has "a gate is owed first" '^OWED$'; [[ $(grep -A1 '^OWED' <<<"$out" | tail -1) == *"batch2: its checks are done, its gate is owed; cost unknown: lane.py ship batch2 --reviewed "* ]] || bad "the gate first"
hasnt "one under it is not gated" 'batch1: '

# What the lane's own note says goes before its reviews' notes, and its last word counts.
lane set review-alone note="verdict taken in"
for no in "DO NOT LAND by review of 12:00" "not reviewed yet" "reviewed" "LAND, then rebased: do not LAND" "it can't LAND"; do
	lane set alone note="$no"; n; has "no LAND: $no" ' alone \(0m: .*\): in review, no review'; hasnt "no LAND: $no" 'alone: a round'
done
lane set alone note="DO NOT LAND at first; repaired, LAND"; n; has "the last word" 'alone: a round'; hasnt "the last word" 'alone \('
lane set alone stage=fixing; lane set batch2 stage=fixing; n; hasnt "who fixes it is at work" 'alone|batch2: '
lane set alone stage=review note="LAND"; lane set batch2 stage=review

# A reviewed cloud lane, which has no worktree here, until a stack has its commits, though a conflict changed them.
branch far; change far internal/f.go 'package f'; change far CLOUD-REPORT.md 'done'; r push -q origin far:cloud/far; r fetch -q origin
r worktree remove --force "$T/wt/far"; r branch -qD far
echo cloud/far "$(r rev-parse origin/cloud/far:CLOUD-REPORT.md)" | sed 's|cloud/||' >>"$runs/cloud-reports"
lane set far stage=review branch=cloud/far cloud=cloud/far note="LAND"
n; has "reviewed, in no stack" '^  now   far: reviewed, in no stack: into the next one'
change batch2 internal/f.go 'package f, and more'; w batch2 commit -q --amend -m "internal/f.go: package f"
n; hasnt "a stack has it" 'far'
w batch2 reset -q --hard HEAD~; lane set far stage=stopped

# A round is owed for what a seeded test reads too, and none for text.
export GIT_COMMITTER_DATE="@$(($(date +%s) - 3000)) +0000"
branch data; change data internal/read/testdata/x.txt 'data'; branch text; change text docs/x.md 'text'
unset GIT_COMMITTER_DATE
lane set data stage=review note=LAND; lane set text stage=review note=LAND
n; has "test data" ' data: a round'; hasnt "test data" 'data: (its checks|pregate)'; has "text" 'text: its checks are done, its gate is owed'
# What is being pushed is not owed, and its jobs are to come.
echo '   78     1    01:00 python3 scripts/dev/lane.py ship text --reviewed abcdef1' >"$T/ps"
echo '   79     1    01:00 /bin/zsh -c echo "python3 scripts/dev/lane.py ship nobody"' >>"$T/ps"
n; has "a gate in lint" '^  text gate, 0 min in: what is left is unknown, 21 jobs to come$'; hasnt "a gate in lint" "text: its checks|then text's gate|nobody"
d=$runs/pregate/data-logs/$(ago 1 %m%d-%H%M%S)-abcdef; mkdir -p "$d"; echo x >"$d/lint.log"; printf 'p77\nn%s\n' "$d/lint.log" >"$T/cwd"
echo '   77     1    01:00 /bin/bash scripts/dev/pregate.sh --full' >"$T/ps"
n; has "a pregate that just began" '^  data pregate --full, 1 min in: about 49 min left, 1 jobs to come$'
rm "$T/ps"; : >"$T/cwd"
# A session at work, one that was killed, and one whose file is being written.
printf 'lane=data\nsession=5e55\ntranscript=%s\n' "$T/talk" >"$runs/sessions/data.env"; : >"$runs/sessions/half.env"; echo "lane=half2" >"$runs/sessions/half2.env"
: >"$T/talk"; touch -t "$(ago -1 %Y%m%d%H%M.%S)" "$T/talk"
echo '   79     1    01:00 claude -p x --session-id 5e55' >"$T/ps"; n; hasnt "a session at work" 'data'
rm "$T/ps"; n; has "a killed session" '^  now   .*data \(.* ago\).*: session ended or was killed'
rm "$runs/sessions/data.env"; lane set data stage=stopped; lane set text stage=stopped

# The queued jobs of a workflow that holds them back itself wait for no runner.
cp "$T/runs.json" "$T/runs.was"
for wf in models try; do
	echo '{"workflow_runs": [{"id": 5, "path": ".github/workflows/'$wf'.yml", "head_sha": "x", "status": "in_progress", "conclusion": null, "head_branch": "main"}]}' >"$T/runs.json"
	jq -n '{jobs: [range(12) | {name: "deep \(.)", status: (if . < 5 then "in_progress" else "queued" end), labels: ["ubuntu-latest"]}]}' >"$T/jobs.json"
	polled; n
	if [ $wf = models ]; then has "held back" '^HOSTED  5 in use, 0 queued, 35 free'; hasnt "held back" 'WAIT'; else has "queued" '^HOSTED  5 in use, 7 queued, 28 free'; has "why it waits" '^  WAIT  .*\(7 jobs are queued\)$'; fi
done
mv "$T/runs.was" "$T/runs.json"; rm "$T/jobs.json"; polled

# Put off.
n later idle 9x45 "deep models"; has "later" '^next: number 1, idle: deep models$'
n later 2020-01-02 "give it back"; n later 2999-01-02T10:00 "far"
n; has "due and idle" '^  now   give it back \(put off, number 2\); cost unknown: next.py done 2 once it is$'; has "and idle" 'deep models \(put off, number 1\)'; has "not yet" '^PUT OFF  2999-01-02T10:00 far \(number 3\)$'
for no in someday 2026-02-30 2999-01-01T25:00; do n later $no x; has "no such date" "^next: no date: $no"; hasnt "no such date" Traceback; done
n "done" 1; has "done" 'closed: deep models'; n "done" 1; has "closed once" 'no open number 1'
n later idle again; has "a number is given once" 'number 5'; n "done" 5
for i in 1 2 3 4 5 6 7 8; do "$dev/next.py" later idle "at once $i" & done >"$T/numbers"; wait
[ "$(sort "$T/numbers")" = "$(awk -F'\t' '/at once/ { print "next: number " NR ", idle: " $4 }' "$T/state/putoff.tsv" | sort)" ] || bad "writers at once: $(cat "$T/numbers" "$T/state/putoff.tsv")"
for i in 7 8 9 10 11 12 13 14; do "$dev/next.py" "done" $i & done >/dev/null; wait; n; hasnt "closed at once" 'at once'
printf 'torn\n' >>"$T/state/putoff.tsv"; n; has "a line nobody can read" '^  now   torn \(put off, number 23\): next.py done 23'; n "done" 23
py 'real = os.pread
def pread(*a): # another writes before this one has counted
	with open(PUTOFF, "a") as f: f.write("closed\t1\n")
	return real(*a)
os.pread = pread
assert put("closed", "1") == 25' "its own line's number"

# The watchdog.
f=$T/state/findings.tsv
lane watch; [ "$(grep -c '	putoff	number 2	its time came, 2020-01-02: give it back' "$f")" = 1 ] || bad "a date that came"
! grep -q '	room	' "$f" || bad "one look is not 10 minutes"
printf '%s\t9\t0\t\n%s\t9\t0\t\n' "$(ago 20 %Y-%m-%dT%H:%M+0700)" "$(ago 10 %Y-%m-%dT%H:%M+0700)" >"$runs/ci-util.tsv"
: >"$T/calls"
lane watch; lane watch
[ "$(grep -c '	room	.*0 of 40 hosted jobs in use, none queued, and owed: batch2: its checks are done' "$f")" = 1 ] || bad "idle runners, told once: $(cat "$f")"
[ "$(grep -c '	putoff	' "$f")" = 1 ] || bad "a date is told once a day"
python3 - "$T/state/lanes.json" <<'P'
import json, sys, time
t = json.load(open(sys.argv[1]))
for f in t["watch"]["open"].values(): f["told"] -= 4000
json.dump(t, open(sys.argv[1], "w"))
P
lane watch; [ "$(grep -c '	room	' "$f") $(grep -c '	putoff	' "$f")" = "2 1" ] || bad "room again after an hour, a date not"
change alone internal/e.go 'package e'
n; hasnt "a tip just made is still being worked on" 'alone: '
n "done" 2; lane watch; grep -q '	putoff	number 2	cleared' "$f" || bad "closed clears it"
[ -z "$(grep -vE "^cache list " "$T/calls")" ] || bad "it asked GitHub: $(cat "$T/calls")"
[ $fail = 0 ] && echo "next-selftest: ok"
exit $fail
