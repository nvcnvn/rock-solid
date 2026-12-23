#!/bin/bash
# lane-selftest.sh: lane.py in a scratch checkout with an origin of its own and gh, ps, lsof, ssh, launchctl and the ledger stubbed: no request,
# push or message leaves the machine.
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/state/runs" "$T/state/lanes" "$T/home/.claude/bin" "$T/home/.cache/wt-guard" "$T/repo/scripts"
export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/hosts GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
: >"$T/hosts"
export RS_DEV_MACHINES=$T/machines WT_GUARD_OWNER=x # a lane's session, which is not told that nobody listens
printf 'rs-ci vm 10 18 rs-mac=1 -\nrs-test vm 6 14 - -\nbox server 8 20 - -\n' >"$T/machines"
fail=0 out=''
bad() { echo "FAIL $1"; printf '%s\n' "$out" | sed 's/^/     /'; fail=1; }
has() { grep -qE -- "$2" <<<"$out" || bad "$1: no /$2/ in"; }
hasnt() { ! grep -qE -- "$2" <<<"$out" || bad "$1: /$2/ in"; }

# gh: $T/runs.json holds the runs; $T/refused makes it refuse; $T/left is what its headers say is left. ps: $T/ps. lsof: $T/cwd.
cat >"$T/bin/gh" <<'S'
#!/bin/bash
echo "$*" >>"$T/calls"
[ ! -e "$T/refused" ] || { echo 'gh: API rate limit exceeded (HTTP 403)' >&2; exit 1; }
case "$*" in "cache list "*) ;; "api --paginate -q "*"/jobs?"*) [ -e "$T/jobs.json" ] && jq -r "$4" "$T/jobs.json" ;; *"/jobs?"*) cat "$T/jobs.json" ;; "api --allow-escape-sequences "*/logs) id=${3%/logs}; cat "$T/job.${id##*/}.log" ;; "run view --job "*) cat "$T/job.$4.log" ;; *) exit 1 ;; esac
S
printf '#!/bin/bash\ncat "$T/ps" 2>/dev/null\n' >"$T/bin/ps"
printf '#!/bin/bash\ncat "$T/cwd" 2>/dev/null\n' >"$T/bin/lsof"
printf '#!/bin/bash\n' >"$T/bin/osascript"
chmod +x "$T/bin/"*
export PATH=$T/bin:$PATH

git init -q -b main "$T/repo"
cp -R "$here" "$T/repo/scripts/dev"
# opscheck-selftest.sh has the cases of opscheck.py; here they find nothing.
printf '#!/bin/bash\n' >"$T/repo/scripts/dev/ci-supply.py"
printf 'time\tsetup\n%s\t\n' "$(date +%Y-%m-%dT%H:%M)" >"$T/state/workflow-check.tsv"
cp "$here/../private-check.sh" "$here/../model-gate.sh" "$here/../models.sh" "$T/repo/scripts/"
# The gate's model plan: the ci and negative configurations with no pass in $T/passed for what their model holds in this tree; none without the file.
cat >"$T/repo/scripts/gate-plan.sh" <<'S'
#!/bin/bash
cd "$(dirname "$0")/.."
[ ! -e "$T/passed" ] || for c in $(cd models && ls */ci*.cfg */neg-*.cfg); do grep -qxF "$(key "$c")" "$T/passed" || echo "$c"; done | jq -Rnc '[inputs | {configs: .}]'
[ -e "$T/passed" ] || echo '[]'
S
key() { echo "$1 $(cat "models/${1%%/*}"/*.tla "models/$1" | cksum)"; }
export -f key; chmod +x "$T/repo/scripts/gate-plan.sh" "$T/repo/scripts/models.sh"
git init -q --bare "$T/origin.git"
r() { git -C "$T/repo" "$@"; }
w() { git -C "$T/wt/$1" "${@:2}"; }
# change WORKTREE FILE TEXT: a commit there.
change() { mkdir -p "$(dirname "$T/wt/$1/$2")"; echo "$3" >"$T/wt/$1/$2"; w "$1" add -A; w "$1" commit -qm "$2: $3"; }
branch() { r worktree add -q -b "$1" "$T/wt/$1" "${2:-main}"; }
mkdir -p "$T/repo/docs/checklist" "$T/repo/internal"
printf 'a\nb\nc\nd\ne\n' >"$T/repo/internal/base.go"
printf -- '- [ ] **Meta work.** (`internal/meta`)\n- [ ] **Core work.** (`internal/core`)\n' >"$T/repo/docs/checklist/phase-1.md"
r add -A; r commit -qm base
r remote add origin "$T/origin.git"; r push -q origin main; r fetch -q origin
# polled: poll.py's file as its pass writes it from what GitHub says now, every run under way with the jobs of $T/jobs.json; a refused pass leaves none.
polled() {
	rm -f "$T/state/runs/github.json"; [ ! -e "$T/refused" ] || return 0
	jq --argjson now "$(date +%s)" --argjson left "$(cat "$T/left" 2>/dev/null || echo 4000)" --slurpfile j <(cat "$T/jobs.json" 2>/dev/null || echo '{"jobs": []}') \
		--arg on "$(cat "$T/online" 2>/dev/null)" '{at: $now, left: $left, reset: 0, runs: [.workflow_runs[] | {event: "push", display_title: "x", run_started_at: "2026-12-22T00:00:00Z"} + .], jobs: ([.workflow_runs[] | select(.status != "completed") | {key: "\(.id)", value: [$j[0].jobs[] | {labels: [], created_at: "2026-12-22T00:00:00Z"} + .]}] | from_entries),
		runners: [{status: (if $on == "" then "offline" else "online" end), labels: [{name: "rs-mac"}]}]}' \
		"$T/runs.json" >"$T/state/runs/github.json"
}
lane() { polled; out=$("$T/repo/scripts/dev/lane.py" "$@" 2>&1); }
# runs ID SHA STATUS CONCLUSION [BRANCH]...: what GitHub says, all of gate.yml.
runs() {
	local one=''
	while [ $# -gt 0 ]; do
		one+=",{\"id\":$1,\"path\":\".github/workflows/gate.yml\",\"head_sha\":\"$2\",\"status\":\"$3\",\"conclusion\":\"$4\",\"head_branch\":\"$5\"}"
		shift 5
	done
	echo "{\"workflow_runs\":[${one#,}]}" >"$T/runs.json"
}
runs 1 0 completed success main
now=$(date +%s)

# The table.
branch alpha; change alpha internal/meta/a.go one
branch beta; change beta internal/core/b.go one
lane set alpha stage=review next="the gate" note="a=b"; has "a new lane says so" '^lane: alpha is new$'
lane set beta
hasnt "nothing to set is the help" 'beta is new'
lane set beta stage=done; hasnt "an unknown stage is refused" 'beta is new'
lane set beta stage=building
lane
has "a lane's line" "^alpha +review +0m +0m +$(r rev-parse --short=9 alpha) +- +alpha +alpha +the gate +a=b$"
hasnt "no overlap" OVERLAP
lane free; has "a busy item" '^BUSY internal/meta .*Meta work'
change beta internal/meta/b.go one
echo internal/ops >"$T/state/lanes/alpha.txt"; echo internal/ops/facts.go >"$T/state/lanes/beta.txt"
lane; has "lanes that overlap, as planned and as changed" '^OVERLAP: alpha and beta both touch internal/meta internal/ops/facts.go$'
echo 'note: alpha internal/meta internal/ops/facts.go one line' >>"$T/state/lanes/beta.txt"
lane; hasnt "a noted overlap" OVERLAP
branch upper alpha; change upper upper/u.go one; lane set upper stage=building
lane; hasnt "a lane on another's commits" 'OVERLAP: alpha and upper'
printf 'cmd/%s\n' a b c d e | tee "$T/state/lanes/upper.txt" >>"$T/state/lanes/alpha.txt"
lane; has "many paths, cut" 'OVERLAP: alpha and upper both touch cmd/a cmd/b cmd/c cmd/d and 1 more'
lane --all; has "all of them" 'OVERLAP: alpha and upper both touch cmd/a cmd/b cmd/c cmd/d cmd/e$'
lane set upper stage=landed; has "landed, but main does not hold it" '^lane: origin/main holds neither upper nor its gate'
lane; has "its stage is as it was" '^upper +building '
lane set upper stage=landed --by-hand; lane; has "landed by hand" '^upper +landed by hand +0m '
lane set upper stage=stopped; lane; has "no longer by hand" '^upper +stopped +0m '; hasnt "a stopped lane" 'OVERLAP|^upper .*building'
# The gate's state: pushed by hand, running, failed, landed as it is, and landed rebased over main's blog commits.
r push -q origin alpha:gate/alpha; r fetch -q origin
lane set alpha stage=gate gate=alpha
runs 5 "$(r rev-parse alpha)" in_progress '' gate/alpha; lane; has "a running gate" 'alpha: running gate '
echo cmd/a >>"$T/state/lanes/beta.txt"
runs 5 "$(r rev-parse alpha)" completed failure gate/alpha; lane; has "its paths count until it lands" 'OVERLAP: alpha and beta both touch cmd/a$'; has "a failed gate" 'alpha: FAILED gate '
runs 1 0 completed success main; lane; has "a gate older than the file's runs" 'alpha: unknown '
touch "$T/refused"; lane; has "no answer" '^GATE: no answer from GitHub'; rm "$T/refused"
mkdir "$T/repo/blogs"; echo post >"$T/repo/blogs/1.md"; r add -A; r commit -qm post
r cherry-pick alpha >/dev/null; r push -q origin main
lane; has "landed, rebased" 'alpha: landed '; hasnt "a landed lane's paths" OVERLAP
lane set alpha stage=landed next=; hasnt "main holds it" 'holds neither'; lane; has "an empty value clears" '^alpha +landed .* alpha +- +a=b$'
sed -i.bak 's/"since": [0-9.]*/"since": 1/' "$T/state/lanes.json"; lane; hasnt "a lane that ended long ago" '^alpha'
lane --all; has "it is kept" '^alpha +landed'
# Signs of life: the owner's claim, its transcript, a process in a worktree named after the lane's; a process of 5 hours is none.
w beta commit -q --amend --no-edit --date=@1000000000 2>/dev/null
old=$(GIT_COMMITTER_DATE=@1000000000 w beta commit-tree -p beta^ -m old 'beta^{tree}'); w beta reset -q --hard "$old"
lane; has "the last commit" '^beta +building +[0-9]+d +[0-9]+d '
echo "{\"$T/wt/beta\": {\"owner\": \"abc\", \"at\": $((now - 7200))}}" >"$HOME/.cache/wt-guard/claims.json"
lane; has "the claim" '^beta +building +[0-9]+d +2h '
mkdir -p "$T/session/subagents"; touch "$T/session/subagents/agent-abc.jsonl"
lane; has "the transcript" '^beta +building +[0-9]+d +0m '
rm -r "$T/session"
printf 'p77\nn%s\n' "$T/wt/beta-review/internal" >"$T/cwd"
echo "   77     1 01:10:00 go test" >"$T/ps"; lane; has "a process" '^beta +building +[0-9]+d +0m '
echo "   77     1 05:10:00 go test" >"$T/ps"; lane; has "an old process" '^beta +building +[0-9]+d +2h '
# A run waits for its turn longer than that beside the lane's session, which writes in a folder named after its worktree.
printf 'p77\nn%s\np78\nn%s\n' "$T/wt/beta" "$T/wt/beta" >"$T/cwd"
echo "   77     1 05:10:00 /bin/bash scripts/dev/boxrun.sh scripts/seeds.sh" >"$T/ps"; lane; has "a run whose session is gone" '^beta +building +[0-9]+d +2h '
echo "   78     1 09:10:00 claude -p You own lane beta" >>"$T/ps"; lane; has "a run its session waits for" '^beta +building +[0-9]+d +0m '
echo "   78     1 09:10:00 claude -p You own lane beta" >"$T/ps"; lane; has "a session that waits for nothing" '^beta +building +[0-9]+d +2h '
own=$(dirname "$T")/$(tr -c 'A-Za-z0-9\n' - <<<"$T/wt/beta"); mkdir "$own"; touch "$own/1.jsonl"; lane; has "its transcript" '^beta +building +[0-9]+d +0m '
rm -r "$own" "$T/cwd" "$T/ps"
# Another lane's worktree whose name starts with this lane's is not its sign of life.
cp "$T/state/lanes.json" "$T/lanes.was"; rm "$T/state/lanes.json"
r worktree add -q -b csi "$T/wt/csi" "$old"; r worktree add -q -b csi-resize "$T/wt/csi-resize" "$old"
lane set csi stage=building; lane set csi-resize stage=building
echo "{\"$T/wt/csi-resize\": {\"owner\": \"abc\", \"at\": $(date +%s)}}" >"$HOME/.cache/wt-guard/claims.json"
lane; has "its own sign of life" '^csi-resize +building +0m +0m '; has "not another lane's" '^csi +building +0m +[0-9]+d '
rm "$HOME/.cache/wt-guard/claims.json"; mv "$T/lanes.was" "$T/state/lanes.json"

# Ship. lint is a script of the branch, run through the ledger's stub; the lander notes what it was asked to land, and its session.
cat >"$HOME/.claude/bin/res" <<'S'
#!/bin/bash
[ "$1" != ls ] || exec cat "$T/ls"
echo "$*" >>"$T/res"
while [ "$1" != -- ]; do shift; done
shift
exec "$@"
S
cat >"$T/repo/scripts/dev/land-after.sh" <<'S'
#!/bin/bash
echo "$* $(python3 -c 'import os; print(os.getsid(0) == os.getpid() or os.getsid(0) == os.getppid())')" >>"$T/landers"
[ ! -e "$T/lander-dies" ] || exit 1
exec /bin/sleep 4
S
echo '[ ! -e "$T/lint-fails" ]' >"$T/repo/scripts/lint.sh"
printf '#!/bin/bash\necho "$*" >>"$T/starts"\n' >"$T/repo/scripts/land.sh"
chmod +x "$T/repo/scripts/land.sh"
chmod +x "$HOME/.claude/bin/res" "$T/repo/scripts/dev/land-after.sh" "$T/repo/scripts/lint.sh"
r add -A; r commit -qm "lint and lander"; r push -q origin main; r fetch -q origin
echo 'box dev@shed.example' >"$T/hosts"
gates() { git -C "$T/origin.git" for-each-ref --format='%(refname:lstrip=2) %(objectname)' refs/heads/gate/; }
tip() { r rev-parse "$1"; }
# refused NAME PATTERN LANE ARGS...: the ship stops with that reason, and nothing was pushed, moved or landed.
refused() {
	local was tips
	was=$(gates; cat "$T/landers" 2>/dev/null); tips=$(tip "$3")
	lane ship "${@:3}" && bad "$1: shipped"
	has "$1" "^lane: stopped: $2"
	[ "$was" = "$(gates; cat "$T/landers" 2>/dev/null)" ] || bad "$1: something was pushed or a lander started"
	[ "$tips" = "$(tip "$3")" ] || bad "$1: the branch moved"
}
runs 1 0 completed success main
branch gamma; change gamma internal/g.go one; change gamma internal/g.go two
lane set gamma stage=review
lane ship gamma; has "no review named, no ship" '^lane.py: the table'
refused "a tip that was not reviewed" '.* is not what was reviewed' gamma --reviewed "$(tip gamma^)"
has "what differs is named" '> .* internal/g.go: two$'
refused "an unknown commit" 'there is no commit deadbeef' gamma --reviewed deadbeef
touch "$T/wt/gamma/left"; refused "a dirty tree" '.* uncommitted or untracked files' gamma --reviewed "$(tip gamma)"; rm "$T/wt/gamma/left"
touch "$T/lint-fails"; refused "lint" 'lint failed' gamma --reviewed "$(tip gamma)"; rm "$T/lint-fails"
change gamma internal/g.go shed.example; refused "a private value" 'the private check failed' gamma --reviewed "$(tip gamma)"
hasnt "the private value is not printed" 'shed'
w gamma reset -q --hard HEAD^
touch "$T/refused"; refused "no answer from GitHub" 'GitHub does not say' gamma --reviewed "$(tip gamma)"; rm "$T/refused"
main=$(tip main)
lane ship gamma --reviewed "$(tip gamma)" || bad "gamma did not ship"
[ "$(gates | grep '^gate/gamma ')" = "gate/gamma $(tip gamma)" ] || bad "gate/gamma is not the tip"
[ "$(cat "$T/landers")" = "gamma x $main True" ] || bad "the lander: $(cat "$T/landers")"
[ "$(cat "$T/starts")" = "--start gamma $main" ] || bad "its other runs were not started: $(cat "$T/starts")"
grep -q -- '--cpu 4 --mem 4 .*-- scripts/lint.sh' "$T/res" || bad "lint was not booked"
lane; has "the table after a ship" '^gamma +gate +0m +- +[0-9a-f]+ +gamma: unknown +gamma +gamma +lands by itself'
grep -q "gamma: shipped .* as gate/gamma on main" "$T/state/runs/lanes.log" || bad "the ship is not in the log"
echo "   88     1 10:00 /bin/bash /x/land-after.sh gamma x $main" >"$T/ps"
refused "a gate that may still land" 'gate/gamma of this lane may still land' gamma --reviewed "$(tip gamma)"
lane lander gamma; has "a second lander" 'gate/gamma has a lander already'
echo "   88     1 10:00 /bin/bash scripts/land.sh --check gamma" >"$T/ps" # lands nothing
lane lander gamma; [ "$(wc -l <"$T/landers")" -eq 2 ] || bad "a lander that died was not started again"
rm "$T/ps"
# delta goes on gamma's gate, rebased, as its range-diff is empty; a gate another hand pushed counts too, and two side by side are a question.
branch delta; change delta internal/d.go one; reviewed=$(tip delta)
lane set delta stage=review
runs 9 "$(tip gamma)" in_progress '' gate/gamma
lane ship delta --reviewed "$reviewed" || bad "delta did not ship"
has "stacked" 'rebasing delta onto gate/gamma'
[ "$(r rev-parse delta^)" = "$(tip gamma)" ] && [ "$(tail -1 "$T/landers")" = "delta x $(tip gamma) True" ] || bad "delta is not on gate/gamma: $(tail -1 "$T/landers")"
branch hand; change hand internal/h.go one; r push -q origin hand:gate/hand
runs 9 "$(tip gamma)" in_progress '' gate/gamma 10 "$(tip hand)" queued '' gate/hand
branch eps; change eps internal/e.go one
lane set eps stage=review
refused "two gates side by side" 'gate/delta and gate/hand are in flight' eps --reviewed "$(tip eps)"
# A second try after a failed gate: a new name, the first branch as it was, and no base from the failed gate. gamma landed meanwhile.
r merge -q --ff-only gamma; r push -q origin main
first=$(tip delta); change delta internal/d.go two
runs 11 "$first" completed failure gate/delta
lane ship delta --reviewed "$(tip delta)" || bad "no second try"
[ "$(gates | grep '^gate/delta')" = "$(printf 'gate/delta %s\ngate/delta-2 %s' "$first" "$(tip delta)")" ] || bad "the second try: $(gates)"
[ "$(tail -1 "$T/landers")" = "delta-2 x $(tip main) True" ] || bad "the second try's base: $(tail -1 "$T/landers")"
# A reviewed commit made on a lower branch that landed since ships without it; one whose rebase conflicts, or changes what was reviewed, stops.
branch low; change low internal/low.go one
branch high low; change high internal/high.go one; reviewed=$(tip high)
lane set high stage=review
echo post >"$T/repo/blogs/2.md"; r add -A; r commit -qm post; r cherry-pick low >/dev/null; r push -q origin main
lane ship high --reviewed "$reviewed" --on main || bad "high did not ship"
[ "$(r rev-parse high^)" = "$(tip main)" ] || bad "high is not one commit on main"
branch clash low; change clash internal/base.go x; lane set clash stage=review
sed -i.bak 's/c/C/' "$T/repo/internal/base.go"; rm "$T/repo/internal/base.go.bak"; r commit -qam clash; r push -q origin main
refused "a conflict" 'clash does not rebase onto main' clash --reviewed "$(tip clash)" --on main
[ -z "$(w clash status --porcelain)" ] || bad "the rebase was left half done"
branch less; change less l one; change less l2 two; reviewed=$(tip less); w less reset -q --hard HEAD^
lane set less stage=review; refused "a reviewed commit that is gone" 'less at .*' less --reviewed "$reviewed" --on main
# A binary file's change, which a range-diff shows as none.
branch bin; printf 'a\0b' >"$T/wt/bin/b"; change bin t one; reviewed=$(tip bin)
printf 'a\0c' >"$T/wt/bin/b"; w bin commit -qa --amend --no-edit
lane set bin stage=review; refused "a changed binary" 'bin at .*' bin --reviewed "$reviewed" --on main; has "it is named" '^file b$'
branch side; change side s one; branch merged; change merged m one; reviewed=$(tip merged); w merged merge -q --no-ff -m merge side
lane set merged stage=review; refused "a merge since the review" 'merged at .*' merged --reviewed "$reviewed" --on main; has "it is named a merge" '^a merge'
touch "$T/lander-dies"; lane ship eps --reviewed "$(tip eps)" --on main && bad "a lander that ended at once went unseen"
has "it is said" 'the lander of gate/eps ended at once'; rm "$T/lander-dies"
# --reviewed names a commit: a branch's name is whatever its tip is now.
branch later; change later later.go one; lane set later stage=review; change later later.go two
refused "a branch's name for the reviewed commit" '.*' later --reviewed later --on main
branch feedface; change feedface hex.go one; lane set feedface stage=review
refused "a name of hex digits" '--reviewed takes the id' feedface --reviewed feedface --on main
# A range-diff shows a new file's text, not that it became a link or a program.
branch mode; change mode run.sh one; reviewed=$(tip mode); chmod +x "$T/wt/mode/run.sh"; w mode commit -qa --amend --no-edit
lane set mode stage=review; refused "a new file made executable after the review" '.* is not what was reviewed' mode --reviewed "$reviewed" --on main
branch link; printf base >"$T/wt/link/l"; w link add -A; w link commit -qm l; reviewed=$(tip link)
rm "$T/wt/link/l"; ln -s base "$T/wt/link/l"; w link add -A; w link commit -q --amend --no-edit
lane set link stage=review; refused "a new file made a link after the review" '.* is not what was reviewed' link --reviewed "$reviewed" --on main
# A lane stacked on another that is still being worked on: its review read its own commits, not those under them.
branch under; change under under.go one; lane set under stage=building
branch over under; change over over.go one; lane set over stage=review
refused "the commits of a lane under it" '.*under' over --reviewed "$(tip over)" --on main
# Ship dies between the push and the table. Run again, it ends with one gate and its lander.
rm "$T/state/lanes.json"; runs 1 0 completed success main
branch crash; change crash crash.go one; lane set crash stage=review
printf '#!/bin/bash\nkill -9 "$(cat "$T/pid")"\n' >"$T/origin.git/hooks/post-receive"; chmod +x "$T/origin.git/hooks/post-receive"
"$T/repo/scripts/dev/lane.py" ship crash --reviewed "$(tip crash)" >/dev/null 2>&1 & echo $! >"$T/pid"; wait $! 2>/dev/null
rm "$T/origin.git/hooks/post-receive"
[ "$(gates | grep -c '^gate/crash')" = 1 ] || bad "the planted death came before the push"
lane ship crash --reviewed "$(tip crash)"; said=$out; lane lander crash; out="$said
$out"
[ "$(gates | grep -c '^gate/crash')" = 1 ] || bad "a second gate for the commit that has one: $(gates | grep crash)"
grep -q '^crash x ' "$T/landers" || bad "gate/crash has no lander after a second run"
# One commit under two gates, as a second try after a runner's fault is: each gate's state is its own runs'.
rm "$T/state/lanes.json"; runs 1 0 completed success main
branch again; change again again.go one; lane set again stage=review
r push -q origin again:gate/again; lane ship again --reviewed "$(tip again)" --on main || bad "again did not ship"
runs 21 "$(tip again)" completed failure gate/again 22 "$(tip again)" in_progress '' gate/again-2
jq -c '.workflow_runs[0].path = ".github/workflows/posix.yml"' "$T/runs.json" >"$T/runs.new"; mv "$T/runs.new" "$T/runs.json"
lane; has "a second gate's own state" 'again-2: running gate '
branch next; change next next.go one; lane set next stage=review
lane ship next --reviewed "$(tip next)"; has "it goes on the gate that runs" 'on gate/again-2:$'
runs 21 "$(tip again)" completed failure gate/again 22 "$(tip again)" in_progress '' gate/again-2
branch next2; change next2 next2.go one; lane set next2 stage=review
lane ship next2 --reviewed "$(tip next2)"; has "the first try's failed gate does not count against the second" 'on gate/next:$'
# A rebase that loses a merge's own change is refused, and the branch stays where it was.
rm "$T/state/lanes.json"; branch twig; change twig twig.go one; branch knot; change knot knot.go one; w knot merge -q --no-ff -m merge twig
echo post >"$T/repo/blogs/3.md"; r add -A; r commit -qm post3; r push -q origin main
lane set knot stage=review; refused "a reviewed merge that a rebase flattens" 'knot at .*' knot --reviewed "$(tip knot)" --on main
# A gate on a gate that failed can't land: nothing goes on it.
rm "$T/state/lanes.json"; branch first; change first first.go one; branch second first; change second second.go one
r push -q origin first:gate/first second:gate/second; runs 61 "$(tip first)" completed failure gate/first 62 "$(tip second)" in_progress '' gate/second
branch third; change third third.go one; lane set third stage=review
lane ship third --reviewed "$(tip third)"; hasnt "a gate on a failed one as the base" 'on gate/second:$'
rm "$T/state/lanes.json"; r merge -q --ff-only first; r push -q origin main; branch fourth; change fourth fourth.go one; r push -q origin fourth:gate/fourth
runs 61 "$(tip first)" completed failure gate/first 63 "$(tip fourth)" in_progress '' gate/fourth
branch fifth; change fifth fifth.go one; lane set fifth stage=review
lane ship fifth --reviewed "$(tip fifth)"; has "a failed gate whose commit landed by another" 'on gate/fourth:$'
# A gate that main moved past by more than blogs/ can't land, though its run goes on: nothing goes on it, and its own lane ships again, rebased.
rm "$T/state/lanes.json"; runs 1 0 completed success main
branch past; change past past.go one; lane set past stage=review; lane ship past --reviewed "$(tip past)" --on main || bad "past did not ship"
branch other; change other other.go one; r merge -q other; r push -q origin main; runs 64 "$(tip past)" in_progress '' gate/past
branch newer; change newer newer.go one; lane set newer stage=review
branch beside; change beside beside.go one; lane set beside stage=building
lane ship newer --reviewed "$(tip newer)"; has "a gate main moved past as the base, or main's commits as another lane's" 'gate/newer at .* on main:$'
r push -q origin :gate/newer; r update-ref -d refs/remotes/origin/gate/newer; lane set newer stage=stopped gate=
lane ship past --reviewed "$(tip past)"; has "its lane ships again" '^lane: main moved past gate/past, which cannot land any more$'; has "rebased" 'gate/past-2 at .* on main:$'
# main ahead of a gate by a blog commit alone: that commit is no other lane's.
rm "$T/state/lanes.json"; branch blogged; change blogged blogged.go one; r push -q origin blogged:gate/blogged; runs 65 "$(tip blogged)" in_progress '' gate/blogged
echo post >"$T/repo/blogs/4.md"; r add -A; r commit -qm post4; r push -q origin main
branch newest; change newest newest.go one; lane set newest stage=review; branch beside2; change beside2 beside2.go one; lane set beside2 stage=building
lane ship newest --reviewed "$(tip newest)"; has "a blog commit on main" 'on gate/blogged:$'
# Two ships at once, a branch that moves while lint runs, a cancelled gate.
rm "$T/state/lanes.json"; runs 1 0 completed success main
branch busy1; change busy1 busy1.go one; lane set busy1 stage=review
python3 -c 'import fcntl, sys, time; f = open(sys.argv[1], "a"); fcntl.flock(f, fcntl.LOCK_EX); open(sys.argv[2], "w"); time.sleep(20)' "$T/state/runs/ship.lock" "$T/held" &
holder=$!; until [ -e "$T/held" ]; do /bin/sleep .1; done
refused "a second ship" 'another ship is under way' busy1 --reviewed "$(tip busy1)" --on main; kill $holder; wait $holder 2>/dev/null
reviewed=$(tip busy1); mv "$HOME/.claude/bin/res" "$T/res.was"
printf '#!/bin/bash\ngit commit -q --allow-empty -m moved\n' >"$HOME/.claude/bin/res"; chmod +x "$HOME/.claude/bin/res"
lane ship busy1 --reviewed "$reviewed" --on main && bad "a branch that moved shipped"; has "it moved" 'busy1 moved meanwhile'
mv "$T/res.was" "$HOME/.claude/bin/res"
r push -q origin busy1:gate/busy1; r fetch -q origin; lane set busy1 stage=gate gate=busy1
runs 71 "$(tip busy1)" completed cancelled gate/busy1; lane; has "a cancelled gate" 'busy1: FAILED gate '
# A lane that others are stacked on ships, though it got a commit since: what they share it made. One at the gate is refused beside it.
rm "$T/state/lanes.json"; runs 1 0 completed success main
branch low2; change low2 low2.go one; lane set low2 stage=review; branch up2 low2; change up2 up2.go one; lane set up2 stage=review; change low2 low2.go two
lane ship low2 --reviewed "$(tip low2)" --on main || bad "the lane under another did not ship"
refused "a lane at the gate under it, shipped to main" 'up2 holds commits of low2' up2 --reviewed "$(tip up2)" --on main
# Commits reworded in a detached worktree, the branch reset to them: they are its own, though a lane is stacked on it. At another lane's tip they are not.
branch low3; change low3 low3.go one; w low3 checkout -q --detach; w low3 commit -q --amend -m reworded; reworded=$(w low3 rev-parse HEAD)
w low3 checkout -q low3; w low3 reset -q --hard "$reworded"; lane set low3 stage=review
branch up3 low3; change up3 up3.go one; lane set up3 stage=building; branch twin up3; lane set twin stage=review
refused "a branch at another lane's own commit" 'twin holds commits of .*up3' twin --reviewed "$(tip twin)" --on main
lane set twin stage=stopped; lane ship low3 --reviewed "$reworded" --on main || bad "a lane reset to its reworded commits did not ship"
# A stack rebased, then its last commit amended, with a lane on what it was: the commits under it are in no branch's reflog, and still the stack's.
# Of the other lane, which rebased the stack's commits along with its own, they are not.
branch low4; change low4 low4.go one; change low4 low4b.go one; change low4 low4c.go one; echo post >"$T/repo/blogs/5.md"; r add -A; r commit -qm post5; r push -q origin main
w low4 rebase -q main; branch up4 low4; change up4 up4.go one; w low4 commit -q --amend -m "low4c again"
lane set low4 stage=review; lane set up4 stage=review
lane ship low4 --reviewed "$(tip low4)" --on main || bad "a rebased lane whose last commit was amended did not ship"
branch low5; change low5 low5.go one; change low5 low5b.go one; branch up5 low5; change up5 up5.go one
echo post >"$T/repo/blogs/6.md"; r add -A; r commit -qm post6; r push -q origin main; w up5 rebase -q main; w low5 reset -q --hard up5~1
w low5 commit -q --amend -m "low5b again"; lane set low5 stage=building; lane set up5 stage=review
refused "a lane's commits in the rebased stack above it" 'up5 holds commits of low5' up5 --reviewed "$(tip up5)" --on main
# The same when low6's own commits were made detached and its branch reset to them, so that neither reflog shows who made them.
branch low6; w low6 checkout -q --detach; change low6 low6.go one; change low6 low6b.go one; made=$(w low6 rev-parse HEAD); w low6 checkout -q low6; w low6 reset -q --hard "$made"
branch up6 low6; change up6 up6.go one; echo post >"$T/repo/blogs/7.md"; r add -A; r commit -qm post7; r push -q origin main; w up6 rebase -q main; w low6 reset -q --hard up6~1
lane set low6 stage=building; lane set up6 stage=review
refused "a lane's commits that no reflog shows as made" 'up6 holds commits of low6' up6 --reviewed "$(tip up6)" --on main
w low6 commit -q --amend -m "low6b again"
refused "the same, its last one amended" 'up6 holds commits of low6' up6 --reviewed "$(tip up6)" --on main
# A lane that changes models/ goes nowhere while a configuration it affects has no pass on what the tree holds; one that reads another module, or
# is of another model, is not asked for. A pass at another content is none, and the rebase that ship makes counts.
rm "$T/state/lanes.json"; runs 1 0 completed success main; mkdir -p "$T/repo/models/m" "$T/repo/models/n"
for m in m/m m/alone n/n; do printf -- '---- MODULE %s ----\n====\n' "${m#*/}" >"$T/repo/models/$m.tla"; done
printf 'INVARIANT I\n' | tee "$T/repo/models/m/ci.cfg" "$T/repo/models/m/deep.cfg" "$T/repo/models/n/ci.cfg" >"$T/repo/models/m/neg-a.cfg"; printf '\\* expect: I\n\\* module: alone\n' >"$T/repo/models/m/neg-alone.cfg"
r add -A; r commit -qm models; r push -q origin main; : >"$T/passed"
pass() { (cd "$T/wt/$1" && for c in "${@:2}"; do key "$c"; done) >>"$T/passed"; }
branch pm; change pm models/m/m.tla '---- MODULE m ---- two'; lane set pm stage=review note=seen
lane ready pm "$(tip pm)" && bad "a lane whose models nothing checked is ready"
has "what was not checked" '^lane: stopped: pm changes models/, and 2 configurations'; has "each" '^  m/ci.cfg$'; hasnt "one that reads another module" 'neg-alone|n/ci|deep'
has "how to check them" "^Run them first: cd $T/wt/pm && $T/repo/scripts/dev/pregate.sh --models m/ci.cfg m/neg-a.cfg$"
refused "a ship of it" 'pm changes models/, and 2 configurations' pm --reviewed "$(tip pm)" --on main
pass pm m/ci.cfg; lane ready pm "$(tip pm)"; has "one pass of two" 'and 1 configurations'; has "the one without" '^  m/neg-a.cfg$'
touch "$T/refused"; lane ready pm "$(tip pm)"; has "GitHub refuses the passes" 'cannot be told: gh: .*rate limit'; rm "$T/refused"
pass pm m/neg-a.cfg; lane ready pm "$(tip pm)" || bad "a lane whose models all passed is not ready"
branch pm2; change pm2 models/m/m2.tla 'beside m'; r merge -q pm2; r push -q origin main
lane ship pm --reviewed "$(tip pm)" --on main && bad "models rebased onto others shipped unchecked"; has "a rebase onto a change of the same model" 'pm changes models/, and 2 configurations'
lane ready pm "$(tip pm)" --unchecked "they run in the gate" || bad "--unchecked did not go past it"
lane; has "the reason" 'seen; models unchecked: they run in the gate$'
lane ship pm --reviewed "$(tip pm)" --on main || bad "the reason ready took did not hold for ship"
lane; has "one reason, once" 'seen; models unchecked: they run in the gate$'
# A lane stacked on it answers for its own change alone.
branch pn pm; change pn models/n/n.tla '---- MODULE n ---- two'; lane set pn stage=review; lane ready pn "$(tip pn)"; has "a lane on it" 'and 1 configurations'; has "its own" '^  n/ci.cfg$'
lane ship pn --reviewed "$(tip pn)" --on pm --unchecked "a reason" || bad "ship --unchecked did not go past it"
lane; has "ship's reason" 'models unchecked: a reason$'; rm "$T/passed"
# A push that is refused leaves the table as it was; a ship killed before its push took is done over; without the private file none starts.
hook=$T/origin.git/hooks/pre-receive
branch nope; change nope nope.go one; lane set nope stage=review
printf '#!/bin/bash\nexit 1\n' >"$hook"; chmod +x "$hook"
refused "a refused push" 'the push of gate/nope failed' nope --reviewed "$(tip nope)" --on main; lane; has "the table after it" '^nope +review +0m .* - +nope '
printf '#!/bin/bash\nkill -9 "$(cat "$T/pid")"; exit 1\n' >"$hook"
"$T/repo/scripts/dev/lane.py" ship nope --reviewed "$(tip nope)" --on main >/dev/null 2>&1 & echo $! >"$T/pid"; wait $! 2>/dev/null
rm "$hook"; lane; has "the table's line came first" '^nope +gate .* nope: not pushed '
mv "$T/hosts" "$T/hosts.was"; refused "no private file" 'no private file' nope --reviewed "$(tip nope)" --on main; mv "$T/hosts.was" "$T/hosts"
lane ship nope --reviewed "$(tip nope)" --on main || bad "a ship killed before its push is not done over"
[ "$(gates | grep '^gate/nope')" = "gate/nope $(tip nope)" ] && grep -q '^nope x ' "$T/landers" || bad "gate/nope and its lander: $(gates)"
[ -z "$(grep -vE '^(api|run list|cache list)' "$T/calls")" ] || bad "gh was asked to do something: $(cat "$T/calls")"

# The watchdog. A quiet day: every job loaded and passing, no request waits, nothing hangs, no lane is idle or at the gate.
printf '#!/bin/bash\nexit 0\n' >"$T/bin/sleep"
printf '#!/bin/bash\n[ "$1" = print ] || { echo "$*" >>"$T/launchctl"; exit; }\n! grep -qx "${2##*solid.}" "$T/unloaded" 2>/dev/null\n' >"$T/bin/launchctl"
printf '#!/bin/bash\n[ ! -e "$T/boxdown" ] || exit 255\ncat "$T/box"\n' >"$T/bin/ssh"
chmod +x "$T/bin/"*; unset RES_DIR
mkdir -p "$HOME/.cache/rock-solid/fleet" "$HOME/.cache/claude-res" "$T/state/runs/failed"
passes() { touch "$HOME/.cache/rock-solid/fleet/state.json" "$T/state/runs/preempt-state.json" "$T/state/runs/pipeline-health.tsv" "$HOME/.cache/rock-solid/rs-ci.tick"; }
passes
busy='capacity 12 cpu 52 GB; running 4 cpu 22 GB; free 8 cpu 30 GB'
request() { printf '{"pid": %s, "cpu": %s, "mem": %s, "state": "%s", "since": %s, "name": "%s", "first": %s}' "$1" "$2" "$3" "$4" $(($(date +%s) - $5 * 60)) "$6" "${7:-false}"; }
mac() { echo "$busy" >"$T/ls"; echo "[${1:-}]" >"$HOME/.cache/claude-res/ledger.json"; }
box() { printf '%s\n[%s]\n' "$busy" "${1:-}" >"$T/box"; }
mac; box
rm "$T/state/lanes.json"
lane; has "never run" '^WATCHDOG: has never run'
findings() { cut -f2- "$T/state/findings.tsv" | tr '\t' '|'; }
watch() { : >"$T/state/findings.tsv"; lane watch; out=$(findings); }
cat >"$T/ps" <<'S'
   10     1 5-01:00:00 /bin/bash /x/scripts/dev/preempt-loop.sh --act
   11    10       00:02 gh api repos/o/r
   12     1    05:00:00 limactl hostagent --pidfile /x rs-ci
   13     1    05:00:00 /bin/bash scripts/csi-k3s.sh
   14    13    04:00:00 limactl shell csi-k3s go test
S
lane set busy branch=eps
watch; [ -z "$out" ] || bad "a quiet day"
lane; has "the last pass" '^WATCHDOG: last pass 0m ago, 0 open$'; hasnt "nothing is open" 'STUCK|NOT READ'
# Each case once, told once, and once more when it clears. case NAME PATTERN [CLEARS]: what the watchdog writes now, and after CLEARS.
case_() {
	watch; has "$1" "^$2"; [ "$(wc -l <<<"$out")" -eq 1 ] || bad "$1: more than one finding"
	lane; has "$1 in the table" '^STUCK 0m '
	watch; [ -z "$out" ] || bad "$1, told twice"
	eval "$3"; watch; has "$1, cleared" '\|cleared after 0m$'
	watch; [ -z "$out" ] || bad "$1, cleared twice"
}
cp "$T/ps" "$T/ps.quiet"
quiet='cp "$T/ps.quiet" "$T/ps"'
cat >>"$T/ps" <<'S'
   20     1    05:00:10 /bin/bash /x/scripts/dev/rs-ci.sh tick
   21    20    05:00:09 /bin/bash /x/scripts/mac-runners.sh up
   22    21    05:00:08 /x/bin/limactl shell --workdir / rs-ci sudo systemctl start x
S
case_ "a hung child" 'hung\|limactl shell 22\|started by mac-runners.sh, has run for 300 min' "$quiet"
echo '   23     1       11:00 limactl shell --workdir / rs-ci true' >>"$T/ps"
case_ "a hung orphan" 'hung\|limactl shell 23\|started by a script that is gone' "$quiet"
echo '   24    10       11:00 git -C /x fetch -q origin' >>"$T/ps"
case_ "a hung git" 'hung\|git -C /x fetch 24\|started by preempt-loop.sh' "$quiet"
# An ssh to our machines, unless boxrun.sh, the fleet or a git started it; one to another machine is not ours.
cat >>"$T/ps" <<'S'
   40     1    03:00:00 /bin/bash /x/scripts/dev/boxrun.sh go test ./x
   41    40    03:00:00 ssh -o BatchMode=yes dev@shed.example run
   42     1    03:00:00 /h/.cache/rock-solid/fleet/fleet run -dir /x
   43    42    03:00:00 ssh dev@shed.example fleet
   44    10       09:00 git fetch -q origin
   45    44       11:00 ssh git@github.com git-upload-pack
   46     1    03:00:00 ssh me@elsewhere.example
   47     1       09:00 ssh dev@shed.example true
S
watch; [ -z "$out" ] || bad "an ssh that may last"
echo '   48    13       11:00 /usr/bin/ssh -i /k dev@shed.example ~/runs/res ls' >>"$T/ps"
case_ "a hung ssh" 'hung\|ssh 48\|started by no script of ours, has run for 11 min' "$quiet"
mac "$(request 1 4 22 running 60 r), $(request 2 4 9 waiting 11 "go test"), $(request 3 4 9 waiting 20 late)"
case_ "the Mac's ledger" "ledger\\|the Mac's ledger\\|'late' has waited 20m for 4 cpu 9 GB" mac
mac "$(request 2 9 9 waiting 30 big), $(request 3 4 9 waiting 20 behind)"; watch; [ -z "$out" ] || bad "a request behind one that does not fit"
mac "$(request 2 9 9 waiting 1 runner true), $(request 3 4 9 waiting 20 behind)"; watch; [ -z "$out" ] || bad "a request behind a runner's"
mac "$(request 2 4 9 waiting 9 young)"; watch; [ -z "$out" ] || bad "a request of 9 minutes"; mac
box "$(request 2 4 9 waiting 11 "go test")"
case_ "the box's ledger" "ledger\\|the box's ledger\\|'go test' has waited 11m" box
no() { echo "boxrun: box has no room for 4 cpu 6 GB: capacity 8 cpu 20 GB; running 1 cpu 1 GB; free $1 cpu 19 GB (after 0 cpu 0 GB for jobs outside its ledger)${2:-}"; }
log=$T/state/runs/failed/.run.abc
{ echo "boxrun: go test ./x"; no 2; no 7; no 7; } >"$log"
for r in local rs-ci; do { echo "boxrun: go test ./x"; no 2; no 7; no 7; } | sed "s/ box / $r /" >"$log"; watch; [ -z "$out" ] || bad "a run behind others in the Mac's line, $r"; done
{ echo "boxrun: go test ./x"; no 2; no 7; no 7; } >"$log"
case_ "boxrun refused with room" "ledger\\|boxrun on box\\|'go test ./x' is refused" 'rm "$log"'
# A runner that waiting runs name and that is gone: rs-test stopped, one that no longer answers, a class of GitHub's with none online.
printf '#!/bin/bash\ncat "$T/vm"\n' >"$T/bin/limactl"; chmod +x "$T/bin/limactl"; echo Running >"$T/vm"
{ echo "boxrun: go test ./x"; no 2 | sed 's/ box / rs-test /'; } >"$log"
watch; [ -z "$out" ] || bad "rs-test runs"
echo Stopped >"$T/vm"; case_ "rs-test stopped" 'away\|rs-test\|1 waiting boxruns name it and it is gone: rs-test.sh up' 'rm "$log"'
{ echo "boxrun: go test ./x"; echo "boxrun: lap unreachable"; } >"$log"; watch; [ -z "$out" ] || bad "a runner that never was there"
{ no 2 | sed 's/ box / lap /'; echo "boxrun: lap could not be reached; the run never started there"; } >>"$log"
case_ "a runner that left" 'away\|lap\|1 waiting boxruns' 'rm "$log"'
echo '{"jobs": [{"name": "models (a)", "status": "queued", "labels": ["self-hosted", "rs-mac"]}]}' >"$T/jobs.json"; cp "$T/runs.json" "$T/runs.was"; runs 9 x in_progress "" main
case_ "a class with no runner online" 'away\|rs-mac\|1 GitHub jobs wait' 'echo rs-mac >"$T/online"'
rm "$T/jobs.json" "$T/online"; mv "$T/runs.was" "$T/runs.json"
{ echo "boxrun: go test ./x"; no 7; no 7; no 2; } >"$log"; watch; [ -z "$out" ] || bad "a refusal for want of room"
{ echo "boxrun: go test ./x"; no 7; no 7; no 7 ", the heavy lock is held alone"; } >"$log"; watch; [ -z "$out" ] || bad "a refusal for the heavy lock"
{ echo "boxrun: go test ./x"; no 7; no 7; no 7; echo "boxrun: box (b) at 1, waited 700 s, 4 cpu"; } >"$log"; watch; [ -z "$out" ] || bad "a run that started"
rm "$log"
branch idle "$old"; lane set idle; lane set idle stage=building; sed -i.bak 's/"since": [0-9.]*/"since": 1000/' "$T/state/lanes.json"; touch "$T/wt/eps/.git"
w eps commit -q --amend --no-edit
case_ "a lane with no sign of life" 'quiet\|idle\|building, no sign of life' 'lane set idle stage=stopped'
# The gate: a lander that died, a failed gate, and a landed one, which is no finding.
branch fin; change fin internal/fin.go one; r push -q origin fin:gate/fin; r fetch -q origin
lane set fin stage=gate gate=fin
echo "run 5 was refused" >"$T/state/runs/land-fin.log"
runs 12 "$(tip fin)" in_progress '' gate/fin
case_ "a dead lander" 'gates\|fin\|gate/fin is running gate and has no lander, whose last word was: run 5 was refused: lane.py lander fin' \
	'echo "   30     1 10:00 /bin/bash /x/coord-landafter3.sh fin x 1" >>"$T/ps"'
runs 12 "$(tip fin)" completed failure gate/fin
# The job that failed reads cancelled, as those it ended do, one of which failed a step after it; its log names the test twice, once in colour.
cat >"$T/jobs.json" <<'J'
{"jobs": [{"id": 31, "name": "seeds (1)", "conclusion": "cancelled", "steps": [{"conclusion": "failure", "completed_at": "2026-12-23T16:50:11Z"}]},
	{"id": 32, "name": "seeds (3)", "conclusion": "cancelled", "steps": [{"conclusion": "failure", "completed_at": "2026-12-23T16:49:57Z"}]},
	{"id": 33, "name": "lint", "conclusion": "cancelled", "steps": [{"conclusion": "cancelled", "completed_at": "2026-12-23T16:49:00Z"}]},
	{"id": 34, "name": "gate", "conclusion": "failure", "steps": [{"conclusion": "failure", "completed_at": "2026-12-23T16:40:00Z"}]}]}
J
seedfail="FAIL internal/a TestB over part 0/5 of 9 fresh seeds from 5, a seed main's tip passes: go test ./internal/a -run '^TestB\$' -seed 7"
printf '%s\n' "2026-12-23T16:49:37.1Z --- FAIL: TestB (47.01s)" $'2026-12-23T16:49:57.1Z \e[31m'"$seedfail" "2026-12-23T16:49:57.2Z ##[error]Process completed with exit code 1." >"$T/job.32.log"
mv "$T/job.32.log" "$T/held"; lane watch --dry; has "a failed gate GitHub gives no log of" 'FAILED gate: the cause could not be read \(.*\): scripts/dev/gatecause.py 12: fix it'; mv "$T/held" "$T/job.32.log"
: >"$T/calls"; lane watch --dry; has "why a gate failed, dry" 'fin: gate/fin FAILED gate: seeds \(3\) failed: '; [ ! -e "$T/state/runs/gate-causes.json" ] || bad "--dry kept a cause"
case_ "a failed gate" "gates\\|fin\\|gate/fin FAILED gate: seeds \\(3\\) failed: FAIL internal/a TestB over .* -seed 7: fix it and ship again\$" \
	'r checkout -q main; r merge -q --no-edit fin 2>/dev/null; r push -q origin main'
[ "$(grep -c '/logs$' "$T/calls")" -eq 2 ] || bad "a failed gate's log was read $(grep -c '/logs$' "$T/calls") times, want once by --dry and once by the watchdog's passes"
rm "$T/jobs.json" "$T/state/runs/gate-causes.json"
lane; has "a landed lane" '^fin +landed +0m '; hasnt "its next step is done" 'fin .*by itself'
eval "$quiet"
# GitHub: few requests left; no pass of the poller for 3 minutes. A case that cannot look, here at the box, is told after 15 minutes, and clears nothing.
echo 12 >"$T/left"; case_ "few requests left" 'requests\|GitHub\|12 requests left' 'rm "$T/left"'
touch "$T/refused"; case_ "no pass of the poller" 'requests\|poller\|runs/github.json is missing: ' 'rm "$T/refused"'
touch "$T/boxdown"; watch; [ -z "$out" ] || bad "one failed look is told at once"
lane; has "a case that cannot look" '^NOT READ 0m ledger: '
sed -i.bak -E '/"unread": \{/,/\}/ s/^( *)[0-9]{10}[0-9.]*,/\1 '$(($(date +%s) - 1000))',/' "$T/state/lanes.json"
watch; has "it could not look for over 15 minutes" '^unread\|ledger\|could not look since'
rm "$T/boxdown"; watch; has "it looks again" '^unread\|ledger\|cleared'
echo rs-ci-res >"$T/unloaded"; case_ "a job that is not loaded" 'jobs\|rs-ci-res\|OFF .*install.py agents rs-ci-res' 'rm "$T/unloaded"'
touch -t 202001010000 "$HOME/.cache/rock-solid/rs-ci.tick"; case_ "a job with no pass" 'jobs\|rs-ci\|STUCK, no pass for' passes
# The same thing again after a day; --dry writes nothing; the watchdog's own silence, in the table and in loops.sh.
echo rs-ci-res >"$T/unloaded"; watch
sed -i.bak -E 's/"told": [0-9.]+/"told": 1000/' "$T/state/lanes.json"; watch; has "again after a day" '^jobs\|rs-ci-res\|still, since '
rm "$T/unloaded"; cp "$T/state/lanes.json" "$T/before"; lane watch --dry; has "dry" '^WATCHDOG: last pass 0m ago, 0 open'
cmp -s "$T/before" "$T/state/lanes.json" || bad "--dry wrote the table"
out=$("$T/repo/scripts/dev/loops.sh"); has "loops.sh says when it ran" '^night-dispatch: ok, last pass 0 min ago'; has "and the others" '^rs-ci-res: ok'
sed -i.bak -E 's/"at": [0-9.]+/"at": 1000/' "$T/state/lanes.json"
out=$("$T/repo/scripts/dev/loops.sh") && bad "a silent watchdog passes"; has "loops.sh, its silence" '^night-dispatch: STUCK, no pass for [0-9]+ min'
lane; has "the table, its silence" '^WATCHDOG: SILENT, last pass [0-9]+d ago'
# A gate that does not land though its lander lives, and a lane at the gate that names none.
rm "$T/state/lanes.json"; eval "$quiet"; passes; rm -f "$T/unloaded"
branch stay; change stay stay.go one; r push -q origin stay:gate/stay; r fetch -q origin
lane set stay stage=gate gate=stay; sed -i.bak 's/"since": [0-9.]*/"since": 1000/' "$T/state/lanes.json"
echo "   31     1 10:00:00 /bin/bash /x/land-after.sh stay x 1" >>"$T/ps"
runs 1 0 completed success main; watch; has "a gate whose run is gone" '^gates\|stay\|'
rm "$T/state/lanes.json"; lane set stay stage=gate gate=stay; sed -i.bak 's/"since": [0-9.]*/"since": 1000/' "$T/state/lanes.json"
runs 50 "$(tip stay)" completed success gate/stay; watch; has "a gate that passed long ago" '^gates\|stay\|'
rm "$T/state/lanes.json"; lane set stay stage=gate; watch; has "a lane at the gate without a gate" '^gates\|stay\|'
eval "$quiet"
# Short of those limits nothing is said: a run of 2 hours, a gate that passed an hour ago, one of 4 hours on a base that has not landed.
aged() { sed -i.bak -E "s/\"since\": [0-9.]+/\"since\": $(($(date +%s) - $1))/" "$T/state/lanes.json"; }
echo "   31     1 10:00:00 /bin/bash /x/land-after.sh stay x 1" >>"$T/ps"
rm "$T/state/lanes.json"; lane set stay stage=gate gate=stay
runs 50 "$(tip stay)" in_progress '' gate/stay; aged 7200; watch; [ -z "$out" ] || bad "a gate of 2 hours"
aged 14400; watch; has "a gate of 4 hours" '^gates\|stay\|gate/stay is running gate, not landed 4h after it was sent'
sed -i.bak "s/\"gate\": \"stay\"/&, \"base\": \"$(tip stay)\"/" "$T/state/lanes.json"; watch; has "its base has not landed" '^gates\|stay\|cleared'
lane set stay gate=stay # without the base
runs 50 "$(tip stay)" completed success gate/stay; aged 3600; watch; [ -z "$out" ] || bad "a gate that passed an hour after it was sent"
eval "$quiet"; rm "$T/state/lanes.json"
[ ! -e "$T/launchctl" ] || bad "a job was started or stopped: $(cat "$T/launchctl")"
# launchd ends a job some looks after bootout has returned; "off" returns once it is gone, and says so when it stays.
printf '#!/bin/bash\n[ "$1" = print ] || exit 0\nn=$(cat "$T/stays"); echo $((n - 1)) >"$T/stays"; ((n > 0))\n' >"$T/bin/launchctl"
echo 3 >"$T/stays"; "$T/repo/scripts/dev/loops.sh" off fleet >/dev/null 2>&1 && [ "$(cat "$T/stays")" -lt 0 ] || bad "loops.sh off returned before the job was gone"
echo 999 >"$T/stays"; out=$("$T/repo/scripts/dev/loops.sh" off fleet 2>&1) && bad "a job that stays passes as off"; has "a job that stays" '^fleet: still there'

# Batches: lanes cherry-picked onto one gate, refused as ship refuses and for a protocol lane or a shared package, landed with it, and a
# failed one rebuilt without the lane whose package failed.
rm -f "$T/state/lanes.json"; runs 1 0 completed success main; : >"$T/landers"
r checkout -q main; r merge -q --ff-only origin/main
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
branch cx; change cx internal/cx/x.go one; change cx internal/cx/b.go one; lanes cx
mkdir -p "$T/repo/internal/cx"; echo one >"$T/repo/internal/cx/x.go"; echo fix >"$T/repo/internal/cx/y.go"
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

[ $fail = 0 ] && echo "lane-selftest: ok"
exit $fail
