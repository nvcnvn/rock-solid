#!/bin/bash
# batch-selftest.sh: lane.py's batch, batch-drop, ready and plan, on lane-testbed.sh.
set -uo pipefail
. "$(dirname "$0")/lane-testbed.sh"
shipping
hook=$T/origin.git/hooks/pre-receive
for b in sleep launchctl ssh; do printf '#!/bin/bash\nexit 0\n' >"$T/bin/$b"; done; chmod +x "$T/bin/"*

# Batches: lanes cherry-picked onto one gate, refused as ship refuses and for a protocol lane or a shared package, landed with it, and a
# failed one rebuilt without the lane whose package failed.
: >"$T/landers"; branch gamma
lanes() { local n; for n in "$@"; do lane set "$n" stage=review; done; }
branch ba; change ba internal/ba/a.go one; change ba internal/ba/a.go two
branch bb; change bb internal/bb/b.go one
branch bc; change bc internal/ba/c.go one
branch bp; change bp models/p/p.tla one
branch bm; change bm internal/meta/m.go one
lanes ba bb bc bp bm
# notbatched NAME PATTERN BATCH ARGS...: the batch stops with that reason, and no branch, gate or lander was made.
notbatched() {
	local was
	was=$(gates; cat "$T/landers")
	lane batch "${@:3}" && bad "$1: batched"
	has "$1" "^lane: stopped: $2"
	[ "$was" = "$(gates; cat "$T/landers")" ] && ! r rev-parse -q --verify "refs/heads/$3" >/dev/null || bad "$1: something was made"
}
notbatched "a tip that was not reviewed" 'ba at .* is not what was reviewed' bx "ba:$(tip ba^)" "bb:$(tip bb)"
notbatched "a protocol lane, by its model" 'bp changes models/p/p.tla: a protocol lane gates alone' bx "bb:$(tip bb)" "bp:$(tip bp)"
lane batch bx "bb:$(tip bb)" "bm:$(tip bm)" --dry || bad "a lane in protocol code that changes no spec (its Model: none line) batches"
notbatched "two lanes in one package" 'a failure in a package' bx "ba:$(tip ba)" "bc:$(tip bc)"; has "they are named" 'OVERLAP: ba and bc both touch internal/ba$'
lane batch bx "ba:$(tip ba)" "bc:$(tip bc)" --force --dry || bad "--force and --dry"; has "the plan" '^  bc: [0-9a-f]+ internal/ba/c.go: one$'
! r rev-parse -q --verify refs/heads/bx >/dev/null || bad "--dry made a branch"
lane set gamma stage=gate gate=gamma; notbatched "a lane at the gate" 'gamma is gate on gate/gamma' bx "bb:$(tip bb)" "gamma:$(tip gamma)"
lane set gamma gate=; notbatched "a lane at the gate that names none" 'gamma is gate:' bx "bb:$(tip bb)" "gamma:$(tip gamma)"
lane set gamma stage=stopped
lane batch bx --force; has "no lane, no batch" '^lane.py: the table'
branch by; change by internal/by/y.go one; branch bz by; change bz internal/bz/z.go one; lane set by stage=building; lanes bz
notbatched "a lane on another that has not shipped" 'bz holds commits of by' bx "bz:$(tip bz)"
branch bk; change bk internal/bk/k.go one; branch bl; change bl internal/bk/k.go two; lanes bk bl; cp "$T/state/lanes.json" "$T/lanes.was"
notbatched "a conflict" 'bl does not cherry-pick' bx "bk:$(tip bk)" "bl:$(tip bl)" --force
[ ! -e "$T/repo/.claude/worktrees/bx" ] && cmp -s "$T/lanes.was" "$T/state/lanes.json" || bad "the conflict left its worktree or a line"
lane set by stage=stopped; lane set bz stage=stopped; lane set bk stage=stopped; lane set bl stage=stopped
main=$(tip main)
lane batch b1 "ba:$(tip ba)" "bb:$(tip bb)" || bad "b1 did not ship"
[ "$(gates | grep '^gate/b1 ')" = "gate/b1 $(tip b1)" ] && [ "$(tail -1 "$T/landers")" = "b1 x $main True" ] || bad "gate/b1 and its lander: $(gates)"
[ "$(r log --format=%s "$main..b1" | tr '\n' '|')" = "internal/bb/b.go: one|internal/ba/a.go: two|internal/ba/a.go: one|" ] || bad "b1's commits: $(r log --oneline "$main..b1")"
lane; has "a member at the gate" '^ba +gate .* b1: unknown +ba +ba +lands with b1 +in batch b1$'; has "the batch" '^b1 +gate .* lands by itself +lanes: ba bb$'
hasnt "a batch and its members are no overlap" 'OVERLAP: (ba|bb) and b1'
was=$(tip b1); lane batch b1 "bc:$(tip bc)" && bad "a name that is taken"; has "it is said" '^lane: stopped: b1 is taken'; [ "$was" = "$(tip b1)" ] || bad "b1 moved"
r merge -q --ff-only b1; r push -q origin main; lane watch >/dev/null
lane; has "a member landed with its batch" '^ba +landed '; has "the other" '^bb +landed '; has "and the batch" '^b1 +landed '
# A lane stacked on another, both in the batch: each commit is picked once, the lower lane's first, though named last. With the dates
# pinned, the batch's first pick is the lower lane's own commit, which ship must not take for a lane beneath the batch.
export GIT_AUTHOR_DATE=@1700000000 GIT_COMMITTER_DATE=@1700000000
branch bg; change bg internal/bg/g.go one; branch bh bg; change bh internal/bh/h.go one; lanes bg bh
lane batch b3 "bh:$(tip bh)" "bg:$(tip bg)" || bad "b3 did not ship"
unset GIT_AUTHOR_DATE GIT_COMMITTER_DATE
[ "$(r log --format=%s "$(tip main)..b3" | tr '\n' '|')" = "internal/bh/h.go: one|internal/bg/g.go: one|" ] || bad "b3's commits: $(r log --oneline "$(tip main)..b3")"
r merge -q --ff-only b3; r push -q origin main
# A gate pushed while the batch cherry-picks (a post-commit hook stands in for another ship): the batch's ship picks its base under its
# lock, and goes on that gate. --on names another.
branch g3; change g3 internal/g3/a.go one; lanes g3
branch q1; change q1 internal/q1/a.go one; branch q2; change q2 internal/q2/a.go one; lanes q1 q2
G3=$(tip g3); export G3 LANEPY=$T/repo/scripts/dev/lane.py
cat >"$T/repo/.git/hooks/post-commit" <<'H'
#!/bin/bash
[ -e "$T/race" ] || exit 0
rm "$T/race"
git -C "$T/repo" push -q origin "$G3:refs/heads/gate/g3"; git -C "$T/repo" fetch -q origin
"$LANEPY" set g3 stage=gate gate=g3 >/dev/null
echo "{\"workflow_runs\":[{\"id\":7,\"path\":\".github/workflows/gate.yml\",\"head_sha\":\"$G3\",\"status\":\"in_progress\",\"conclusion\":\"\",\"head_branch\":\"gate/g3\"}]}" >"$T/runs.json"
H
chmod +x "$T/repo/.git/hooks/post-commit"; touch "$T/race"
lane batch x6 "q1:$(tip q1)" "q2:$(tip q2)" || bad "x6 did not ship"
rm "$T/repo/.git/hooks/post-commit"
[ "$(tail -1 "$T/landers" | cut -d' ' -f1,3)" = "x6 $G3" ] || bad "the batch did not go on the gate pushed meanwhile: $(tail -1 "$T/landers")"
branch q3; change q3 internal/q3/a.go one; lanes q3
lane batch x7 "q3:$(tip q3)" --dry; has "the gate in flight" '^lane: batch x7 on gate/x6 '
lane batch x7 "q3:$(tip q3)" --on main --dry; has "--on" '^lane: batch x7 on main '
r merge -q --ff-only x6; r push -q origin main; runs 1 0 completed success main
# A push that is refused leaves the members as they were.
branch bu; change bu internal/bu/u.go one; branch bv; change bv internal/bv/v.go one; lanes bu bv
printf '#!/bin/bash\nexit 1\n' >"$hook"; chmod +x "$hook"
lane batch b4 "bu:$(tip bu)" "bv:$(tip bv)" && bad "a refused push shipped"; has "it is said" 'the push of gate/b4 failed'; rm "$hook"
lane; has "a member as it was" '^bu +review +[0-9]+m .* - +bu '; has "the batch as it was" '^b4 +review '
# A commit that landed with a change of its own folded in: its patch differs, so it is picked, and the pick, which changes nothing, is dropped.
branch cx; change cx internal/cx/x.txt one; change cx internal/cx/b.go one; lanes cx
mkdir -p "$T/repo/internal/cx"; echo one >"$T/repo/internal/cx/x.txt"; echo fix >"$T/repo/internal/cx/y.txt"
r add internal/cx; r commit -qm "cx x, landed with a fix"; r push -q origin main
lane batch b5 "cx:$(tip cx)" || bad "a pick that changes nothing stopped the batch"
[ "$(r log --format=%s "$(tip main)..b5" | tr '\n' '|')" = "internal/cx/b.go: one|" ] || bad "b5's commits: $(r log --oneline "$(tip main)..b5")"
r merge -q --ff-only b5; r push -q origin main
# A failed batch: the failed job's package names the lane to drop; a package no lane touches drops none. gate.yml's fail-fast cancels the
# job that failed: it is told by its failed step. jobs LOG: run 80's jobs, a cancelled seeds job with LOG, the gate's verdict, and a job
# that passed, whose FAIL line counts for nothing.
jobs() {
	echo '{"jobs":[{"id":901,"name":"seeds (3)","conclusion":"cancelled","steps":[{"conclusion":"success"},{"conclusion":"failure"}]},
	{"id":902,"name":"gate","conclusion":"failure","steps":[{"conclusion":"failure"}]},{"id":903,"name":"lint","conclusion":"success","steps":[{"conclusion":"success"}]}]}' >"$T/jobs.json"
	printf "%b" "$1" >"$T/job.901.log"; printf 'gate\tRun scripts/gate-verdict.sh\t2026Z seeds (3) cancelled\n' >"$T/job.902.log"
	printf 'lint\tRun\t2026Z FAIL\tgithub.com/o/r/cmd/bf\t1s\n' >"$T/job.903.log"
}
# The dates stay pinned to the end: each pick is then the lane's own commit, or an earlier rebuild's, and none of those batches is a
# lane beneath its members or the next rebuild.
export GIT_AUTHOR_DATE=@1700000000 GIT_COMMITTER_DATE=@1700000000
branch bd; change bd internal/bd/d.go one; branch be; change be internal/be/e.go one; branch bf; change bf cmd/bf/f.go one; lanes bd be bf
lane batch b2 "bd:$(tip bd)" "be:$(tip be)" "bf:$(tip bf)" || bad "b2 did not ship"
runs 80 "$(tip b2)" in_progress '' gate/b2
lane batch-drop b2 be && bad "a gate that runs was dropped from"; has "it is said" 'gate/b2 is running gate, not failed'
runs 80 "$(tip b2)" completed cancelled gate/b2
jobs 'seeds (3)\tRun\t2026Z --- FAIL: TestX (0.6s)\nseeds (3)\tRun\t2026Z FAIL\tgithub.com/o/r/internal/zz\t10.8s\n'
was=$(gates); lane batch-drop b2 be && bad "a failure no lane touches dropped one"; has "it says so" 'no lane of b2 touches what failed in run 80'
[ "$was" = "$(gates)" ] || bad "a gate was pushed"
: >"$T/state/findings.tsv"; lane watch >/dev/null; grep -q '^b2|gate/b2 FAILED gate: .*: lane.py batch-drop b2 ' <<<"$(cut -f3- "$T/state/findings.tsv" | tr '\t' '|')" ||
	bad "the watchdog does not point at batch-drop: $(cat "$T/state/findings.tsv")"
jobs 'seeds (3)\tRun\t2026Z FAIL internal/bf TestF over part 1/4 of 9 fresh seeds from 5: go test ./cmd/bf, fails at main'"'"'s tip too\nseeds (3)\tRun\t2026Z FAIL\tgithub.com/o/r/internal/zz\t1s\nseeds (3)\tRun\t2026Z FAIL internal/be TestE over part 1/4 of 4 seeds\n'
lane batch-drop b2 bd && bad "a lane that touches nothing that failed was dropped"; has "the lane that does" 'internal/be failed, which be touches'
hasnt "a seed that fails at main's tip too is no lane's" 'internal/bf failed'
lane batch-drop b2 be || bad "be was not dropped"
[ "$(r log --format=%s "$(tip main)..b2-2" | tr '\n' '|')" = "cmd/bf/f.go: one|internal/bd/d.go: one|" ] || bad "b2-2's commits: $(r log --oneline "$(tip main)..b2-2")"
[ "$(gates | grep '^gate/b2-2 ')" = "gate/b2-2 $(tip b2-2)" ] || bad "gate/b2-2: $(gates)"
lane; has "the dropped lane" '^be +fixing .* dropped from b2: run 80 failed internal/be internal/zz$'; has "a member of the second" '^bd +gate .* b2-2: unknown .* in batch b2-2$'
has "the first batch" '^b2 +stopped .* b2-2 goes without be$'
r merge -q --ff-only b2-2; r push -q origin main; runs 1 0 completed success main
# The lower of two stacked lanes fails: the upper goes with it. A rebuild that stops changes nothing; then, run again, one that ships.
branch sg; change sg internal/sg/g.go one; branch sh sg; change sh internal/sh/h.go one; branch si; change si internal/si/i.go one; lanes sg sh si
lane batch s1 "sg:$(tip sg)" "sh:$(tip sh)" "si:$(tip si)" || bad "s1 did not ship"
runs 81 "$(tip s1)" completed failure gate/s1; jobs 'seeds (3)\tRun\t2026Z FAIL\tgithub.com/o/r/internal/sg\t1s\n'
w si commit -q --allow-empty -m moved; cp "$T/state/lanes.json" "$T/lanes.was"
lane batch-drop s1 sg && bad "a rebuild with a lane that moved"; has "it stops" 'si at .* is not what was reviewed'
cmp -s "$T/lanes.was" "$T/state/lanes.json" || bad "a rebuild that stopped in its checks changed the table"
w si reset -q --hard HEAD^; touch "$T/lint-fails"
lane batch-drop s1 sg && bad "a rebuild whose lint fails"; has "it says to run it again" 'run lane.py batch-drop s1 sg again'; rm "$T/lint-fails"
lane batch-drop s1 sg || bad "the second run did not ship"
[ "$(r log --format=%s "$(tip main)..s1-3" | tr '\n' '|')" = "internal/si/i.go: one|" ] || bad "s1-3's commits: $(r log --oneline "$(tip main)..s1-3")"
lane; has "the lower lane" '^sg +fixing '; has "the upper goes with it" '^sh +review .* on sg, dropped from s1 with it$'; has "the rest" '^si +gate .* s1-3: '
# Plan, on lanes replayed from 2026-12-20/21: each lane's commit as main holds it (git show --name-only), its paths written on a branch of
# its own. tail305 and roll301 on it -> tail305 alone, roll301 after it, as they gated; lin304 voter302 -> b1221k; slot189 mem303 -> b1221l.
# Two differ, by today's rules: conform291 changes models/epoch/trace_epoch.tla, so it gates alone (b1221j took it with idle244 by hand,
# before batch refused a lane under models/), and flake306 and lintfast both change lane.py and its selftest, which b1221i took together
# by hand: plan keeps batch's rule and sends lintfast in a batch after.
rm -f "$T/state/lanes.json"; runs 1 0 completed success main; r checkout -q main; r merge -q --ff-only origin/main
replay() {
	local p
	branch "$1" "$2"
	for p in "${@:3}"; do mkdir -p "$(dirname "$T/wt/$1/$p")"; echo "$1" >"$T/wt/$1/$p"; done
	w "$1" add -A; w "$1" commit -qm "$1 replayed"; lane set "$1" stage=review
}
replay tail305 main models/epoch/ci-rot-two-chunks.cfg models/epoch/epoch.tla scripts/model-times.tsv
replay roll301 tail305 cmd/rock-solid/adopt_linux.go cmd/rock-solid/adopt_linux_test.go cmd/rock-solid/csi.go cmd/rock-solid/csi_test.go \
	cmd/rock-solid/main.go cmd/rock-solid/mount_linux.go cmd/rock-solid/review301_linux_test.go cmd/rock-solid/review301_test.go \
	cmd/rock-solid/review301b_linux_test.go docs/design/file-frontend-ops.md docs/operator/how-to/upgrade.md docs/operator/reference/cli.md \
	internal/frontend/fuse/review301_linux_test.go internal/frontend/fuse/review301_test.go internal/frontend/fuse/state.go internal/frontend/fuse/statenewer_test.go
replay lin304 main internal/chunkstore/chunkhist_cases_test.go internal/chunkstore/chunkhist_test.go internal/chunkstore/rot_faults_test.go
replay voter302 main cmd/rock-solid/ctl_linux.go cmd/rock-solid/ctl_linux_test.go docs/design/operating.md internal/meta/ctlask.go internal/meta/ctlask_node_test.go
replay slot189 main docs/design/log-cleaning.md internal/chunkstore/live.go internal/chunkstore/repair.go internal/chunkstore/repair_test.go \
	internal/chunkstore/slot_floor_wait_test.go internal/chunkstore/slots_regress_test.go internal/chunkstore/store.go
replay mem303 main internal/fsclient/fsclient_test.go internal/fsclient/lockrun_test.go
replay conform291 main docs/design/protocol-models.md internal/chunkstore/conform_test.go internal/chunkstore/repair_test.go \
	internal/chunkstore/rot_faults_test.go internal/trace/record.go internal/trace/record_test.go models/epoch/trace_epoch.tla scripts/conform.sh \
	tools/tracedata/lines.go tools/tracedata/main.go tools/tracedata/main_test.go
replay idle244 main internal/loop/looptest/idle_test.go internal/loop/looptest/store_loop_test.go internal/node/nodes_faultcost_test.go
replay flake306 main scripts/dev/lane-selftest.sh scripts/dev/lane.py
replay lintfast main .github/workflows/gate.yml .github/workflows/lint-full.yml docs/design/testing-clusters.md scripts/dev/lane-selftest.sh \
	scripts/dev/lane.py scripts/dev/pregate.sh scripts/dev/selftest.sh scripts/gate-branch-test.sh scripts/gate-branch.sh scripts/gate-plan.sh \
	scripts/lint.sh scripts/test-health.tsv tools/sweep/health.go
replay audit240 main cmd/rock-solid/admin.go cmd/rock-solid/admin_test.go docs/design/ctl-lost-log.md internal/meta/ctlask.go \
	internal/meta/ctlask_node_test.go internal/node/node.go internal/node/node_move_test.go internal/node/nodes_audit_test.go \
	internal/node/nodes_fenced_test.go internal/node/nodes_run_test.go internal/node/nodes_sweep_test.go
B='b[0-9]{4}[a-z]'
lane plan; has "nothing ready" '^lane: no lane is ready'
lane ready roll301 "$(tip roll301^)"; has "a commit that was not reviewed" "^lane: stopped: roll301 at .* is not what was reviewed"
lane set tail305 stage=gate; lane ready tail305 "$(tip tail305)"; has "a lane at the gate" '^lane: stopped: tail305 is gate'; lane set tail305 stage=review
# readied NAME...: the lanes ready in that order. unready NAME...: back to review.
readied() { local n; for n in "$@"; do lane ready "$n" "$(tip "$n")" || bad "$n not ready"; done; }
unready() { local n; for n in "$@"; do lane set "$n" stage=building; lane set "$n" stage=review; done; }
readied tail305 roll301; lane plan
has "an empty queue" "^lane: the queue ends at main \($(tip main | cut -c1-9)\): the queue is empty$"
has "tail305" '^lane: tail305 gates alone: it changes models/epoch/ci-rot-two-chunks.cfg models/epoch/epoch.tla$'
has "roll301" "^lane: roll301 goes in new batch $B: the queue is empty; it goes after tail305, under it$"
has "their order" "^  tail305 on main: tail305$"; has "roll301 after it" "^  $B on tail305: roll301$"
unready tail305 roll301; lane plan; has "a stage change ends ready" '^lane: no lane is ready'
readied lin304 voter302; lane plan; has "b1221k" "^  $B on main: lin304 voter302$"; has "voter302's reason" "^lane: voter302 goes in batch $B: the queue is empty$"
unready lin304 voter302; readied slot189 mem303; lane plan; has "b1221l" "^  $B on main: slot189 mem303$"
unready slot189 mem303; readied conform291 idle244; lane plan
has "conform291 by its trace spec" '^lane: conform291 gates alone: it changes models/epoch/trace_epoch.tla$'; has "idle244" "^  $B on conform291: idle244$"
# up, stacked on lintfast, shares nothing with flake306's batch, but goes after lintfast, in its batch.
branch up lintfast; change up internal/up/u.go one; lane set up stage=review
unready conform291 idle244; readied flake306 lintfast audit240 up; lane plan
has "flake306 and audit240" "^  $B on main: flake306 audit240$"; has "lintfast after, and up with it" "^  $B on $B: lintfast up$"
has "lintfast's reason" "^lane: lintfast goes in new batch $B: the queue is empty; it shares scripts/dev/lane-selftest.sh scripts/dev/lane.py with $B$"
unready flake306 lintfast audit240 up
readied lintfast mem303 slot189 roll301; lane plan; has "roll301 waits for tail305" '^lane: roll301 waits: it holds commits of tail305, not ready$'
has "three that share nothing" "^  $B on main: lintfast mem303 slot189$"
unready lintfast mem303 slot189 roll301
r checkout -q main; for n in $(r for-each-ref --format='%(refname:lstrip=2)' refs/heads/ | grep -vx main); do lane set "$n" stage=stopped; done
# The queue: a lane joins the last gate in the queue while it is a batch that has started no job, has room and shares no package; a
# started one, a full one, one it shares a package with or a lone lane's makes a new batch after it; a protocol lane gates alone, last.
# jobs STATE: the jobs of every run, a seeds job in that state beside the jobs that only plan and book, which start at once.
printf '#!/bin/bash\necho "$*" >>"$T/cancels"\n' >"$T/repo/scripts/dev/cancel.sh"; chmod +x "$T/repo/scripts/dev/cancel.sh"
r add -A; r commit -qm "cancel stub"; r push -q origin main; : >"$T/cancels"
jobs() { echo "{\"jobs\":[{\"name\":\"changes\",\"status\":\"completed\",\"conclusion\":\"success\"},{\"name\":\"plan\",\"status\":\"in_progress\"},
	{\"name\":\"conform\",\"status\":\"completed\",\"conclusion\":\"skipped\"},{\"name\":\"seeds (1)\",\"status\":\"$1\"}]}" >"$T/jobs.json"; }
for n in qa qb qc qd qf z1 z2 z3 z4 z5; do branch $n; change $n "internal/$n/a.go" one; lane set $n stage=review; done
branch qe; change qe internal/qd/e.go one; lane set qe stage=review; branch qg; change qg models/q/q.tla one; lane set qg stage=review
readied qa qb; lane plan --go || bad "the first batch was not sent"
QA=$(r for-each-ref --format='%(refname:lstrip=4)' refs/remotes/origin/gate/ | grep -E "^$B$")
[ -n "$QA" ] && [ "$(r log --format=%s "$(tip main)..origin/gate/$QA" | tr '\n' '|')" = "internal/qb/a.go: one|internal/qa/a.go: one|" ] || bad "the first batch: $(gates)"
jobs queued; runs 90 "$(tip "$QA")" in_progress '' "gate/$QA"
readied qc; lane plan
has "an unstarted batch at the tail" "^lane: the queue ends at gate/$QA \(.*\), batch $QA of qa qb, which has started no job$"
has "qc joins it" "^lane: qc joins $QA, the queue's last gate, as $QA-2: no job started, room, no package shared$"
has "rebuilt" "^  $QA-2 on main: qa qb qc \(rebuilds $QA, whose runs are cancelled\)$"
# A rebuild whose lint fails changes nothing: the tail keeps its gate, its run and its members, and the new batch is gone.
touch "$T/lint-fails"; lane plan --go && bad "a rebuild whose lint fails was sent"; rm "$T/lint-fails"
has "it says so" "^lane: the rebuild stopped before its push: $QA goes on as it was, and $QA-2 is gone$"
[ ! -s "$T/cancels" ] || bad "a rebuild that stopped cancelled the tail's run: $(cat "$T/cancels")"
lane; has "the tail as it was" "^$QA +gate .* $QA: running gate"; has "its member as it was" "^qa +gate .* $QA: running gate .* lands with $QA +in batch $QA$"
hasnt "the new batch" "^$QA-2 "; ! r rev-parse -q --verify "refs/heads/$QA-2" >/dev/null || bad "the new batch's branch is left"
# Once the new gate is pushed, the tail's runs are cancelled and its lander stopped.
/bin/sleep 300 & pid=$!; echo "$pid 1 00:10 /bin/bash scripts/dev/land-after.sh $QA x $(tip main)" >"$T/ps"
lane plan --go || bad "the rebuild was not sent"
kill -0 $pid 2>/dev/null && { bad "the old lander still runs"; kill $pid; }; rm "$T/ps"
[ "$(cat "$T/cancels")" = "90 lane.py plan rebuilds $QA as $QA-2 with qc" ] || bad "the queued run was not cancelled: $(cat "$T/cancels")"
[ "$(r log --format=%s "$(tip main)..$QA-2" | tr '\n' '|')" = "internal/qc/a.go: one|internal/qb/a.go: one|internal/qa/a.go: one|" ] || bad "$QA-2: $(gates)"
lane; has "the old batch" "^$QA +stopped .* rebuilt as $QA-2 with qc$"; has "a member" "^qa +gate .* $QA-2: .* lands with $QA-2"; has "the new one" "^qc +gate .* $QA-2: "
# posix starts at the push: a gate whose posix run is under way has started, though every job of its gate run waits.
jobs queued; printf '{"workflow_runs":[{"id":91,"path":".github/workflows/gate.yml","head_sha":"%s","status":"in_progress","conclusion":"","head_branch":"gate/%s"},
	{"id":93,"path":".github/workflows/posix.yml","head_sha":"%s","status":"in_progress","conclusion":"","head_branch":"gate/%s"}]}' \
	"$(tip "$QA-2")" "$QA-2" "$(tip "$QA-2")" "$QA-2" >"$T/runs.json"
readied qd; lane plan; has "a posix run" "^lane: the queue ends at gate/$QA-2 \(.*\): $QA-2, the queue's last gate, has a posix run under way$"; unready qd
jobs in_progress; runs 91 "$(tip "$QA-2")" in_progress '' "gate/$QA-2"; : >"$T/cancels"
readied qd; lane plan; has "a started gate" "^lane: the queue ends at gate/$QA-2 \(.*\): $QA-2, the queue's last gate, has started a job$"
has "qd makes a batch" "^lane: qd goes in new batch $B: $QA-2, the queue's last gate, has started a job$"
lane plan --go || bad "qd's batch was not sent"; [ ! -s "$T/cancels" ] || bad "a started gate was cancelled: $(cat "$T/cancels")"
QD=$(lane; sed -n 's/^qd  *gate .*  \([^ :]*\): .*/\1/p' <<<"$out"); [ -n "$QD" ] || bad "qd's gate: $out"
[ "$(r log --format=%s "$(tip "$QA-2")..$QD" | tr '\n' '|')" = "internal/qd/a.go: one|" ] || bad "$QD is not on $QA-2: $(gates)"
readied qf; lane plan
has "a gate just pushed" "^lane: the queue ends at gate/$QD \(.*\): $QD, the queue's last gate, was pushed under 2 minutes ago, before GitHub shows its runs$"; unready qf
# Two gates wait, neither started: the head stays as it is. qe shares qd's package, qf joins, qg gates alone at the tail.
jobs queued; runs 91 "$(tip "$QA-2")" in_progress '' "gate/$QA-2" 92 "$(tip "$QD")" in_progress '' "gate/$QD"
readied qe qf qg; lane plan
has "qe" "^lane: qe goes in new batch $B: it shares internal/qd with $QD$"; has "qf" "^lane: qf joins $QD, the queue's last gate, as $QD-2: "
has "qg" '^lane: qg gates alone: it changes models/q/q.tla$'
has "the order" "^  $QD-2 on gate/$QA-2: qd qf \(rebuilds $QD, whose runs are cancelled\)$"; has "qe next" "^  $B on $QD-2: qe$"; has "qg last" "^  qg on $B: qg$"
hasnt "the head" "$QA-2 \(rebuilds"
lane plan --go || bad "the three gates were not sent"
[ "$(cat "$T/cancels")" = "92 lane.py plan rebuilds $QD as $QD-2 with qf" ] || bad "only the tail's run is cancelled: $(cat "$T/cancels")"
[ "$(r log --format=%s "$(tip "$QA-2")..origin/gate/qg" | tr '\n' '|')" = "models/q/q.tla: one|internal/qd/e.go: one|internal/qf/a.go: one|internal/qd/a.go: one|" ] ||
	bad "the gates' stack: $(r log --oneline "$(tip "$QA-2")..origin/gate/qg")"
lane; has "qg at the gate" '^qg +gate .* qg: '
# The tail is a lone lane's gate: a new batch after it. Four lanes fill a batch: the fifth goes in the next, and later in a new one.
readied z1 z2 z3 z4 z5; lane plan; has "a lone gate at the tail" "^lane: the queue ends at gate/qg \(.*\): gate/qg, the queue's last gate, is no batch$"
has "a full batch" "^lane: z5 goes in new batch $B: gate/qg, the queue's last gate, is no batch; $B is full$"
unready z5; lane plan --go || bad "z1-z4 were not sent"; readied z5; lane plan; has "the full tail" "^lane: the queue ends at .*, the queue's last gate, is full$"
[ -z "$(grep -vE '^(api|run list|cache list|run view --job 90[12] --log)' "$T/calls")" ] || bad "gh was asked to do something: $(grep -vE '^(api|run list|cache list)' "$T/calls")"

[ $fail = 0 ] && echo "batch-selftest: ok"
exit $fail
