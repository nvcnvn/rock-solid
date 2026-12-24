#!/bin/bash
# Runs scripts/land.sh --check against a throwaway origin, with gh and sleep faked through PATH: a required
# run missing on the commit is dispatched once, and never while the gate's own run is missing; the
# workflows required are those of the gate commit; only the gate branch's own runs count; a run passes only
# on what its jobs did; a landing deletes the gate branches main holds.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
cat >"$tmp/bin/gh" <<'EOF'
#!/bin/bash
if [[ "$1 $2" == "api --paginate" && $3 =~ /runs/([^/]+)/jobs\?per_page=50$ ]]; then set -- run view "${BASH_REMATCH[1]}"; fi
case "$1 $2" in
"run list")
	# The list of posix runs alone is no look at how the commit stands.
	[[ "$*" != *"--workflow posix"* ]] || posix=1
	[[ -n ${posix:-} ]] || echo >>"$FAKE/lists"
	if [[ -z ${posix:-} && -f $FAKE/onlist ]]; then bash "$FAKE/onlist"; rm "$FAKE/onlist"; fi
	while [[ $1 != --jq ]]; do shift; done
	jq -R -n -r --arg b "$FAKE_BRANCH" "[inputs | split(\"\\t\") | select(length > 1)
		| {workflowName: .[0], status: .[1], conclusion: .[2], attempt: (.[3] // \"1\" | if . == \"\" then 1 else tonumber end),
		   event: (.[4] // \"push\"), headBranch: (.[5] // \$b), databaseId: (.[6] // .[0] | tonumber? // .), startedAt: (now - 60 * (.[7] // \"0\" | tonumber) | todate)}] | $2" "$FAKE/runs"
	if [[ -z ${posix:-} && -f $FAKE/runs2 ]]; then mv "$FAKE/runs2" "$FAKE/runs"; fi ;;
"run view")
	if [[ $4 == --attempt ]]; then
		echo "$3/$5" >>"$FAKE/read"
		[[ $6 == --log-failed && ! -f $FAKE/nolog ]] || exit 1
		! [[ -f $FAKE/log-$3-$5 ]] || cat "$FAKE/log-$3-$5"
		exit 0
	fi
	if [[ -f $FAKE/refuse-$3 ]]; then exit 1
	elif [[ -f $FAKE/fail-$3 ]]; then rm "$FAKE/fail-$3"; echo "HTTP 502: Bad Gateway" >&2; exit 1
	elif [[ -f $FAKE/jobs-$3 ]]; then cat "$FAKE/jobs-$3"
	else job=${3%%[0-9]*}; printf '1\t%s\tsuccess\n' "${job:-posix}"; fi ;;
"workflow run")
	echo "$*" >>"$FAKE/dispatched"
	if [[ -z ${FAKE_IGNORE:-} ]]; then printf '%s\tcompleted\tsuccess\n' "$3" >>"$FAKE/runs"; fi ;;
"run rerun") echo "$*" >>"$FAKE/dispatched" ;;
*) echo "fake gh: $*" >&2; exit 2 ;;
esac
EOF
printf '#!/bin/sh\n' >"$tmp/bin/sleep"
chmod +x "$tmp/bin/gh" "$tmp/bin/sleep"
export PATH=$tmp/bin:$PATH FAKE=$tmp RS_DEV_CLOUD=

git init -q --bare -b main "$tmp/origin.git"
git init -q -b main "$tmp/w"
cd "$tmp/w"
git config user.name test && git config user.email test@example.com
mkdir -p .github/workflows internal/node
cp "$repo"/.github/workflows/{gate,posix,maelstrom,getting-started}.yml .github/workflows/
git add . && git commit -q -m main && git remote add origin "$tmp/origin.git" && git push -q origin main
# branch NAME: commits the files written since main on a branch of main, pushed as gate/NAME.
branch() { git checkout -q -b "$1" main && git add . && git commit -q -m "$1" && git push -q origin "$1:gate/$1" && git checkout -q main; }
echo x >internal/node/x.go && branch t
mkdir -p cmd docs/operator && echo x >cmd/x.go && echo x >docs/operator/getting-started.md && branch u

# expect WANT RUNS DISPATCHES MESSAGE: with RUNS on the commit, land.sh --check of gate/$gate (default t)
# (with land=" ", land.sh itself) exits WANT, dispatches DISPATCHES workflows and prints MESSAGE.
expect() {
	local got=0 out
	printf '%b' "$2" >"$tmp/runs"
	: >"$tmp/dispatched"
	: >"$tmp/lists"
	rm -f "$tmp"/jobs-*
	export FAKE_BRANCH=gate/${gate:-t}
	printf '%b' "${gatejobs:-$goodjobs}" >"$tmp/jobs-gate"
	[[ -z ${posixjobs:-} ]] || printf '%b' "$posixjobs" >"$tmp/jobs-posix"
	if [[ ${never:-} == - ]]; then touch "$tmp/refuse-7"; else printf '%b' "${never:-}" >"$tmp/jobs-7"; fi
	out=$("$repo"/scripts/land.sh ${land:---check} "${gate:-t}" ${after:-} 2>&1) || got=$?
	if [[ $got != "$1" || $(wc -l <"$tmp/dispatched") -ne $3 ]] || ! grep -q -F -- "$4" <<<"$out"; then
		echo "land-test: exit $got, $(wc -l <"$tmp/dispatched") dispatched, want $1, $3 and \"$4\": $out" >&2
		exit 1
	fi
}

ok='gate\tcompleted\tsuccess\n'
goodjobs='1\tchanges\tsuccess\n2\twait\tskipped\n3\tplan\tsuccess\n4\tlint\tsuccess\n5\tmodels (a/ci.cfg)\tsuccess\n6\tgate\tsuccess\n'
expect 0 "${ok}posix\tcompleted\tsuccess\ngetting-started\tcompleted\tsuccess\n" 0 "would land"
expect 0 "$ok" 2 "would land"
grep -q -F "workflow run posix --ref gate/t -f jobs=posix" "$tmp/dispatched"
expect 1 '' 0 "gate is missing"
FAKE_IGNORE=1 expect 1 "$ok" 2 "posix is missing"
expect 1 "${ok}posix\tcompleted\tfailure\ngetting-started\tcompleted\tsuccess\n" 0 "posix is failure"
# --start: with the push's gate run under way, what the push did not start is dispatched and nothing waited for; a run that shows a look later than
# the gate's is not started twice; with no gate run it gives up. On a gate below that changed the same paths, only what this one changed counts.
running='gate\tin_progress\t\n'
start() { local base=$1; shift; land="--start" after=$base expect "$@"; }
start main 0 "$running" 2 "dispatching it on gate/t"
start main 0 "${running}posix\tqueued\t\n" 1 "getting-started has no run"
printf '%bposix\tqueued\t\ngetting-started\tqueued\t\n' "$running" >"$tmp/runs2"
start main 0 "$running" 0 "needs: gate"
start main 1 "" 0 "has no gate run after 5 minutes"
start "$(git rev-parse t)" 0 "$running" 0 "needs: gate"
# A required run that was cancelled is started again and told, once, and not when a job of it failed.
cancelled() { printf '%sposix\\tcompleted\\tcancelled\\t%s\\ngetting-started\\tqueued\\t\\n' "$running" "$1"; }
posixjobs='1\tposix\tcancelled\n' start main 0 "$(cancelled 1)" 1 "posix run posix was cancelled, no job of it failed: starting it again"
grep -qx "run rerun posix" "$tmp/dispatched" || { echo "land-test: --start did not start the cancelled run again: $(cat "$tmp/dispatched")" >&2; exit 1; }
posixjobs='1\tposix\tcancelled\n' start main 0 "$(cancelled 2)" 0 "posix run posix was cancelled on attempt 2 too: not started again"
posixjobs='1\tposix\tfailure\n' start main 0 "$(cancelled 1)" 0 "posix run posix was cancelled after a job of it failed: not started again"
gate=u expect 0 "${ok}getting-started\tcompleted\tsuccess\n" 0 "would land"
# Only the gate branch's own runs count, its push's before a dispatch's: a newer run on the same commit, as
# a parity dispatch or a try/ branch's push, neither replaces a failed posix push run nor fails a passed one.
# Rows: name, status, conclusion, attempt, event, branch, id.
gs='getting-started\tcompleted\tsuccess\n'
expect 1 "${ok}${gs}posix\tcompleted\tfailure\t2\tpush\tgate/t\tposix1\nposix\tcompleted\tsuccess\t1\tworkflow_dispatch\tgate/t\tposix2\n" 0 "posix is failure"
expect 0 "${ok}${gs}posix\tcompleted\tsuccess\t1\tpush\tgate/t\tposix1\nposix\tcompleted\tfailure\t2\tpush\ttry/t\tposix2\nposix\tcompleted\tfailure\t2\tschedule\tgate/t\tposix3\n" 0 "would land"
# A run GitHub never started, queued for 31 minutes with no job, gives way to a newer pass. It does not when it has a job, is younger, was rerun
# or its jobs can't be read, nor to a run that failed, is older or passed beside one that failed: land.sh waits, here one look, for its end.
# Rows as above, and the minutes since the start.
for c in "gives way:1::31:1:8:success" "a job:2:1\tposix\t\n:31:1:8:success" "young:2::29:1:8:success" "rerun:2::31:2:8:success" "newer failed:2::31:1:8:failure" \
	"older passed:2::31:1:6:success" "one of two failed:2::31:1:8:failure 9:success" "unread:2:-:31:1:8:success" "alone:2::31:1:"; do
	IFS=: read -r what looks jobs7 age attempt others <<<"$c"
	stuck="${ok}${gs}posix\tqueued\t\t$attempt\tpush\tgate/t\t7\t$age\n"
	for o in $others; do stuck+="posix\tcompleted\t${o#*:}\t1\tworkflow_dispatch\tgate/t\t${o%:*}\n"; done
	printf '%b' "${ok}${gs}posix\tcompleted\tcancelled\t1\tpush\tgate/t\t7\n" >"$tmp/runs2"
	never=$jobs7 want=1 message="posix is cancelled"
	[ "$looks" = 2 ] || want=0 message="posix run 7 was never started by GitHub: run 8, which passed, counts"
	expect $want "$stuck" 0 "$message"
	[ "$(wc -l <"$tmp/lists")" -eq "$looks" ] || { echo "land-test: a run never started, $what: $(wc -l <"$tmp/lists") looks, want $looks" >&2; exit 1; }
	rm -f "$tmp/runs2" "$tmp/refuse-7"; unset never
done
# A posix or getting-started run that failed on its first attempt is waited on 10 minutes for retry.yml's rerun,
# whose result counts, and whose first failure is printed; a failed rerun fails at once.
printf '%b' "${ok}posix\tcompleted\tsuccess\t2\ngetting-started\tcompleted\tsuccess\n" >"$tmp/runs2"
expect 0 "${ok}posix\tcompleted\tfailure\ngetting-started\tcompleted\tsuccess\n" 0 "posix run posix failed on attempt 1 and passed its rerun"
[ "$(wc -l <"$tmp/lists")" -eq 2 ] || { echo "land-test: a rerun's pass read after $(wc -l <"$tmp/lists") polls, want 2" >&2; exit 1; }
expect 1 "${ok}posix\tcompleted\tsuccess\ngetting-started\tcompleted\tfailure\n" 0 "getting-started is failure"
[ "$(wc -l <"$tmp/lists")" -eq 11 ] || { echo "land-test: no rerun: $(wc -l <"$tmp/lists") polls, want 11" >&2; exit 1; }
expect 1 "${ok}posix\tcompleted\tfailure\t2\ngetting-started\tcompleted\tsuccess\n" 0 "posix is failure"
[ "$(wc -l <"$tmp/lists")" -eq 1 ] || { echo "land-test: a failed rerun waited: $(wc -l <"$tmp/lists") polls" >&2; exit 1; }
gatejobs="${goodjobs/6\\tgate\\tsuccess/6\\tgate\\tfailure}" expect 1 "gate\tcompleted\tfailure\nposix\tcompleted\tsuccess\ngetting-started\tcompleted\tsuccess\n" 0 "gate is failure"
[ "$(wc -l <"$tmp/lists")" -eq 1 ] || { echo "land-test: a failed gate waited for a rerun: $(wc -l <"$tmp/lists") polls" >&2; exit 1; }
FAKE_IGNORE=1 gate=u expect 1 "$ok" 1 "getting-started is missing"
# A posix run whose kill suite lost data in any attempt is refused, at once and whatever a rerun or another run of the commit says, on another
# branch too; so is one whose log can't be read. A kill suite that failed otherwise is a failure like any other, its log read once.
lost='kills (pgbench-kills)\tRun scripts/posix.sh\t2026-12-24T01:00:00.0Z failed: pgbench-kills:lapse:commits\n'
says="lost data on $(git rev-parse t | cut -c1-8), which no other run takes back: pgbench-kills:lapse:commits"
printf '%b' "$lost" >"$tmp/log-posix-1"
expect 1 "${ok}${gs}posix\tcompleted\tfailure\n" 0 "posix run posix $says"
[ "$(wc -l <"$tmp/lists")" -eq 1 ] || { echo "land-test: a run that lost data was waited for: $(wc -l <"$tmp/lists") polls" >&2; exit 1; }
expect 1 "${ok}${gs}posix\tcompleted\tsuccess\t2\n" 0 "posix run posix $says"
mv "$tmp/log-posix-1" "$tmp/log-posix1-1"
expect 1 "${ok}${gs}posix\tcompleted\tcancelled\t1\tpush\ttry/t\tposix1\nposix\tcompleted\tsuccess\t1\tworkflow_dispatch\tgate/t\tposix2\n" 0 "posix run posix1 $says"
rm "$tmp/log-posix1-1"
printf '%b' "${lost/lapse:commits/lapse:kills (no kill met a call in flight)}" >"$tmp/log-posix-1"
: >"$tmp/read"
expect 1 "${ok}${gs}posix\tcompleted\tfailure\n" 0 "posix is failure"
[ "$(cat "$tmp/read")" = posix/1 ] || { echo "land-test: a failed run's log was read more than once: $(paste -s -d' ' "$tmp/read")" >&2; exit 1; }
rm "$tmp/log-posix-1"
touch "$tmp/nolog"
expect 1 "${ok}${gs}posix\tcompleted\tsuccess\t2\n" 0 "whether posix run posix lost data can't be read"
rm "$tmp/nolog"

# A gate run whose conclusion is success passes only on its jobs: lint, plan and the gate job passed.
all="${ok}posix\tcompleted\tsuccess\ngetting-started\tcompleted\tsuccess\n"
head='1\tchanges\tsuccess\n2\twait\tskipped\n3\tplan\tsuccess\n'
gatejobs="${head}4\tlint\tskipped\n5\tmodels (a/ci.cfg)\tsuccess\n6\tgate\tsuccess\n" expect 1 "$all" 0 "gate's job lint is not success"
gatejobs="${head}4\tlint\tsuccess\n5\tmodels (a/ci.cfg)\tcancelled\n6\tgate\tsuccess\n" expect 1 "$all" 0 "gate's job models (a/ci.cfg) is cancelled"
skipped="${head}4\tlint\tsuccess\n5\tmodels (\${{ matrix.name }})\tskipped\n"
gatejobs="${skipped}6\tgate\tsuccess\n" expect 0 "$all" 0 "would land"
gatejobs="${skipped}6\tgate\tfailure\n" expect 1 "$all" 0 "gate's job gate is failure"
posixjobs='1\tposix\tskipped\n' expect 1 "$all" 0 "posix ran no job"
posixjobs='1\tposix\tskipped\n2\tparity (nfs)\tsuccess\n' expect 1 "$all" 0 "posix's job posix is not success"
# A gate whose failed job cancelled the rest (gate.yml's gh run cancel) failed; it was not cancelled.
gatejobs="${head}4\tlint\tsuccess\n5\tmodels (a/ci.cfg)\tfailure\n6\tgate\tcancelled\n" \
	expect 1 "gate\tcompleted\tcancelled\nposix\tcompleted\tsuccess\ngetting-started\tcompleted\tsuccess\n" 0 "gate is failure"
# A gate cancelled by a newer push (no job failed) still reads cancelled, and refuses.
gatejobs="${head}4\tlint\tsuccess\n5\tmodels (a/ci.cfg)\tcancelled\n6\tgate\tcancelled\n" \
	expect 1 "gate\tcompleted\tcancelled\nposix\tcompleted\tsuccess\ngetting-started\tcompleted\tsuccess\n" 0 "gate is cancelled"
# A cancelled gate whose job list fails to load (HTTP 502) refuses to land.
touch "$tmp/fail-gate"
expect 1 "gate\tcompleted\tcancelled\nposix\tcompleted\tsuccess\ngetting-started\tcompleted\tsuccess\n" 0 "gate is cancelled"
# A cancelled posix (not the gate) with a 502 on its jobs still refuses.
rm -f "$tmp/fail-gate"; touch "$tmp/fail-posix"
expect 1 "${ok}posix\tcompleted\tcancelled\ngetting-started\tcompleted\tsuccess\n" 0 "posix is cancelled"
rm -f "$tmp/fail-posix"
# A passing gate whose job list fails to load once (HTTP 502, common on a gate's 100+ jobs) stops land.sh: retry the read.
touch "$tmp/fail-gate"
expect 0 "${ok}posix\tcompleted\tsuccess\ngetting-started\tcompleted\tsuccess\n" 0 "would land"
rm -f "$tmp/fail-gate"

# The workflows required are the gate commit's, read as lists on one line or several, quoted or not.
printf 'name: q\non:\n  push:\n    branches:\n      - main\n      - "gate/**"\n    paths: ["cmd/**"]\n' >.github/workflows/q.yml
mkdir -p cmd && echo x >cmd/x.go && branch q
FAKE_IGNORE=1 gate=q expect 1 "${ok}getting-started\tcompleted\tsuccess\n" 1 "q is missing"
printf 'name: m\non:\n  push:\n    branches: [main]\n    paths: [cmd/**]\n' >.github/workflows/m.yml
mkdir -p cmd && echo x >cmd/x.go && branch m
gate=m expect 0 "${ok}getting-started\tcompleted\tsuccess\n" 0 "would land"
printf 'name: b\non:\n  push:\n    branches: gate/**\n    paths: [cmd/**]\n' >.github/workflows/b.yml
branch b
gate=b expect 1 "$ok" 0 "b.yml: its push's branches is not a list land.sh reads"

# A gated change lands over main commits that touch only blogs/, rebased; main moved by anything else, or a
# rebase that conflicts, refuses.
# mainmoves FILE...: commits FILE... (each holding its own name) on main and pushes main.
mainmoves() { for f; do mkdir -p "$(dirname "$f")" && echo "$f" >"$f"; done; git add . && git commit -q -m "main: $*" && git push -q origin main; }
mkdir -p internal/node blogs && echo x >internal/node/bl.go && branch bl
mainmoves blogs/post.md
land=" " gate=bl expect 0 "$all" 0 "landed its commits"
[[ $(git -C "$tmp/origin.git" log --format=%s main~2..main) == $'bl\nmain: blogs/post.md' ]] && git show main:internal/node/bl.go >/dev/null ||
	{ echo "land-test: main is not bl rebased over the blog commit: $(git -C "$tmp/origin.git" log --oneline main~3..main)" >&2; exit 1; }
# Gate sd stacked on gate sc: sc lands rebased over a blog commit, and then sd, which its gate tested on sc,
# lands rebased on sc's landed commit.
echo x >internal/node/sc.go && branch sc
git checkout -q -b sd sc && echo x >internal/node/sd.go && git add . && git commit -q -m sd && git push -q origin sd:gate/sd && git checkout -q main
mainmoves blogs/stack.md
land=" " gate=sc expect 0 "$all" 0 "landed its commits"
land=" " gate=sd expect 0 "$all" 0 "landed its commits"
[[ $(git -C "$tmp/origin.git" log --format=%s main~3..main) == $'sd\nsc\nmain: blogs/stack.md' ]] ||
	{ echo "land-test: main is not sd on sc rebased over the blog commit: $(git -C "$tmp/origin.git" log --oneline main~4..main)" >&2; exit 1; }
# Main moving by a blog commit after land.sh's fetch refuses its push and leaves local main where it was, so
# land.sh again lands the gate rebased over it.
echo x >internal/node/mv.go && branch mv
before=$(git rev-parse main)
printf 'git clone -q "%s" "%s" && cd "%s" && mkdir -p blogs && echo m >blogs/moved.md && git add . &&\n git -c user.name=t -c user.email=t@t commit -q -m "main: blogs/moved.md" && git push -q origin main\n' \
	"$tmp/origin.git" "$tmp/mover" "$tmp/mover" >"$tmp/onlist"
land=" " gate=mv expect 1 "$all" 0 "rejected"
[[ $(git rev-parse main) == "$before" ]] || { echo "land-test: a refused push moved local main to $(git log --oneline -1 main)" >&2; exit 1; }
land=" " gate=mv expect 0 "$all" 0 "landed its commits"
# A push that lands and a local fast-forward that then fails (a held index.lock, a crash) leave origin's main at the
# gate and local main behind it: land.sh fails saying how to finish, and land.sh again moves local main to it.
echo x >internal/node/ff.go && branch ff
before=$(git rev-parse main) real=$(command -v git)
printf '#!/bin/bash\nif [[ -f %s/failff && "$*" == *"merge -q --ff-only"* ]]; then rm %s/failff; echo "fatal: Unable to create index.lock" >&2; exit 128; fi\nexec %s "$@"\n' "$tmp" "$tmp" "$real" >"$tmp/bin/git"
chmod +x "$tmp/bin/git"; touch "$tmp/failff"
land=" " gate=ff expect 1 "$all" 0 "origin's main is $(git rev-parse --short=8 ff); run git -C"
[[ $(git rev-parse main) == "$before" && $(git -C "$tmp/origin.git" rev-parse main) == $(git rev-parse ff) ]] ||
	{ echo "land-test: after a failed local fast-forward origin's main is not the gate or local main moved" >&2; exit 1; }
land=" " gate=ff expect 0 "$all" 0 "main is"
[[ $(git rev-parse main) == $(git rev-parse ff) ]] || { echo "land-test: land.sh again left local main behind origin's" >&2; exit 1; }
rm "$tmp/bin/git"
echo y >blogs/post.md && branch bc
echo z >blogs/post.md && git commit -q -am "main: blogs/post.md" && git push -q origin main
gate=bc expect 1 "$all" 0 "its rebase over main's blogs/ commits conflicts"
echo x >internal/node/bm.go && branch bm
mainmoves blogs/y.md docs/operator/x.md
gate=bm expect 1 "$all" 0 "no recent commit of it differs from main only under blogs/"
echo x >internal/node/bg.go && branch bg
mainmoves blogs/z.md internal/node/z.go
gate=bg expect 1 "$all" 0 "no recent commit of it differs from main only under blogs/"
# A file that main moved into blogs/ is gone from where it was, which is no change of blogs/ alone.
seq 50 >internal/node/moved.go && git add . && git commit -q -m "main: moved.go" && git push -q origin main
echo x >internal/node/br.go && branch br
git mv internal/node/moved.go blogs/moved-code.md && git commit -q -m "main: moved.go to blogs/" && git push -q origin main
gate=br expect 1 "$all" 0 "main holds a commit it has not, of more than blogs/: internal/node/moved.go"
# Nor does a gate on a commit that main reverted since bring that commit back.
echo x >internal/node/bad.go && git add . && git commit -q -m "main: bad.go" && git push -q origin main
echo x >internal/node/rv.go && branch rv
git revert --no-edit HEAD >/dev/null && git push -q origin main
gate=rv expect 1 "$all" 0 "main holds a commit it has not, of more than blogs/: internal/node/bad.go"

# After a gate lands, land.sh deletes on origin the gate branches main now holds, keeping their remote-tracking refs: not one
# under a gate that may still land (dm, stacked on dl, whose lander waits), until that one lands too; not one whose own run is
# under way.
gone() { ! git ls-remote --exit-code -q origin "refs/heads/gate/$1" >/dev/null && git rev-parse -q --verify "refs/remotes/origin/gate/$1" >/dev/null; }
held() { git ls-remote --exit-code -q origin "refs/heads/gate/$1" >/dev/null; }
gone ff || { echo "land-test: gate/ff is on origin after it landed, or its tracking ref went" >&2; exit 1; }
echo x >internal/node/dl.go && branch dl
git checkout -q -b dm dl && echo x >internal/node/dm.go && git add . && git commit -q -m dm && git push -q origin dm:gate/dm dm:gate/dn && git checkout -q main
(exec -a "land-after.sh dm x $(git rev-parse dl)" /bin/sleep 60) & lander=$!
land=" " gate=dl expect 0 "$all" 0 "main is"
{ kill $lander && wait $lander; } 2>/dev/null || true
held dl && held dm || { echo "land-test: a gate under one whose lander waits was deleted" >&2; exit 1; }
land=" " gate=dm expect 0 "${all}gate\tin_progress\t\t1\tpush\tgate/dn\tdn1\n" 0 "main is"
gone dl && gone dm && held dn || { echo "land-test: after dm landed, gate/dl or gate/dm is on origin, or gate/dn, whose run is under way, is not" >&2; exit 1; }
# A gate stacked on the landing one, with a run under way and no lander, keeps the one under it.
echo x >internal/node/pl.go && branch pl
git checkout -q -b pm pl && echo x >internal/node/pm.go && git add . && git commit -q -m pm && git push -q origin pm:gate/pm && git checkout -q main
land=" " gate=pl expect 0 "${all}gate\tin_progress\t\t1\tpush\tgate/pm\tpm1\n" 0 "main is"
held pl && held pm || { echo "land-test: gate/pl was deleted while gate/pm, stacked on it, gates" >&2; exit 1; }
# Origin refusing the delete fails no landing.
printf '#!/bin/sh\nwhile read o n r; do [ "$n" != 0000000000000000000000000000000000000000 ] || exit 1; done\n' >"$tmp/origin.git/hooks/pre-receive"
chmod +x "$tmp/origin.git/hooks/pre-receive"
echo x >internal/node/po.go && branch po
land=" " gate=po expect 0 "$all" 0 "main is"
held po || { echo "land-test: gate/po was deleted through a refusing origin" >&2; exit 1; }
rm "$tmp/origin.git/hooks/pre-receive"
# A gate pushed again between the sweep's read and its delete stays, and so does a branch whose name only ends in gate/<x>.
git push -q origin "main:refs/heads/x/refs/heads/gate/pq"
echo x >internal/node/ps.go && branch ps
git checkout -q -b ps2 ps && echo y >internal/node/ps2.go && git add . && git commit -q -m ps2 && git checkout -q main
printf '#!/bin/bash\nif [[ "$*" == *"--delete gate/ps" ]]; then %s -C %s push -q -f origin ps2:gate/ps; fi\nexec %s "$@"\n' "$real" "$tmp/w" "$real" >"$tmp/bin/git"
chmod +x "$tmp/bin/git"
git checkout -q -b pu ps && echo x >internal/node/pu.go && git add . && git commit -q -m pu && git push -q origin pu:gate/pu && git checkout -q main
land=" " gate=pu expect 0 "$all" 0 "main is"
rm "$tmp/bin/git"
held ps || { echo "land-test: gate/ps, pushed again off main during the sweep, was deleted" >&2; exit 1; }
git ls-remote --exit-code -q origin refs/heads/x/refs/heads/gate/pq >/dev/null || { echo "land-test: x/refs/heads/gate/pq was deleted" >&2; exit 1; }
