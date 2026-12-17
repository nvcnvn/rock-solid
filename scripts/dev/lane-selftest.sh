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
fail=0 out=''
bad() { echo "FAIL $1"; printf '%s\n' "$out" | sed 's/^/     /'; fail=1; }
has() { grep -qE -- "$2" <<<"$out" || bad "$1: no /$2/ in"; }
hasnt() { ! grep -qE -- "$2" <<<"$out" || bad "$1: /$2/ in"; }

# gh: $T/runs.json holds the runs; $T/refused makes it refuse; LEFT is what its headers say is left. ps: $T/ps. lsof: $T/cwd.
cat >"$T/bin/gh" <<'S'
#!/bin/bash
echo "$*" >>"$T/calls"
head() { printf 'HTTP/2.0 200 OK\r\nX-Ratelimit-Remaining: %s\r\n\r\n' "$(cat "$T/left" 2>/dev/null || echo 4000)"; }
case "$*" in "api -i "*) [ -e "$T/offline" ] || head ;; esac
[ ! -e "$T/refused" ] || { echo 'gh: API rate limit exceeded (HTTP 403)' >&2; exit 1; }
case "$*" in *"actions/runs?"*) cat "$T/runs.json" ;; "api -i "*) echo '{}' ;; *) exit 1 ;; esac
S
printf '#!/bin/bash\ncat "$T/ps" 2>/dev/null\n' >"$T/bin/ps"
printf '#!/bin/bash\ncat "$T/cwd" 2>/dev/null\n' >"$T/bin/lsof"
chmod +x "$T/bin/"*
export PATH=$T/bin:$PATH

git init -q -b main "$T/repo"
cp -R "$here" "$T/repo/scripts/dev"
cp "$here/../private-check.sh" "$T/repo/scripts/"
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
lane() { out=$("$T/repo/scripts/dev/lane.py" "$@" 2>&1); }
# runs ID SHA STATUS CONCLUSION [BRANCH]...: what GitHub says, all of gate.yml, asked for again by the next command.
runs() {
	local one=''
	while [ $# -gt 0 ]; do
		one+=",{\"id\":$1,\"path\":\".github/workflows/gate.yml\",\"head_sha\":\"$2\",\"status\":\"$3\",\"conclusion\":\"$4\",\"head_branch\":\"$5\"}"
		shift 5
	done
	echo "{\"workflow_runs\":[${one#,}]}" >"$T/runs.json"
	rm -f "$T/state/runs/gh-runs.json"*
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
touch "$T/refused"; rm -f "$T/state/runs/gh-runs.json"*; lane; has "no answer" '^GATE: no answer from GitHub'; rm "$T/refused"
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
rm "$T/cwd" "$T/ps"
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
echo "$*" >>"$T/res"
while [ "$1" != -- ]; do shift; done
shift
exec "$@"
S
cat >"$T/repo/scripts/dev/land-after.sh" <<'S'
#!/bin/bash
echo "$* $(python3 -c 'import os; print(os.getsid(0) == os.getpid() or os.getsid(0) == os.getppid())')" >>"$T/landers"
[ ! -e "$T/lander-dies" ] || exit 1
exec sleep 4
S
echo '[ ! -e "$T/lint-fails" ]' >"$T/repo/scripts/lint.sh"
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
touch "$T/refused"; rm -f "$T/state/runs/gh-runs.json"*; refused "no answer from GitHub" 'GitHub does not say' gamma --reviewed "$(tip gamma)"; rm "$T/refused"
rm -f "$T/state/runs/gh-runs.json"*
main=$(tip main)
lane ship gamma --reviewed "$(tip gamma)" || bad "gamma did not ship"
[ "$(gates | grep '^gate/gamma ')" = "gate/gamma $(tip gamma)" ] || bad "gate/gamma is not the tip"
[ "$(cat "$T/landers")" = "gamma x $main True" ] || bad "the lander: $(cat "$T/landers")"
grep -q -- '--cpu 2 --mem 4 .*-- scripts/lint.sh' "$T/res" || bad "lint was not booked"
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
[ -z "$(grep -vE '^(api|run list)' "$T/calls")" ] || bad "gh was asked to do something: $(cat "$T/calls")"

[ $fail = 0 ] && echo "lane-selftest: ok"
exit $fail
