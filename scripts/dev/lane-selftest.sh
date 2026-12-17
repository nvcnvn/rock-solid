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

[ $fail = 0 ] && echo "lane-selftest: ok"
exit $fail
