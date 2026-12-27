#!/bin/bash
# lane-testbed.sh: what lane-, batch-, lanecloud- and cloudreport-selftest.sh source: a scratch checkout with an origin of its own, lane.py in it, and gh, ps, lsof,
# osascript stubbed; shipping adds the stubs a ship runs. No request, push or message leaves the machine.
here=$(cd "$(dirname "$0")" && pwd)
T=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/state/runs" "$T/state/lanes" "$T/home/.claude/bin" "$T/home/.cache/wt-guard" "$T/repo/scripts"
export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/hosts GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
: >"$T/hosts"
: >"$T/state/runs/cloud-reports" # there is a record of reports taken in, and it is empty
export RS_DEV_CLOUD= # the Mac's tools, on any machine
export RS_DEV_MACHINES=$T/machines WT_GUARD_OWNER=x # a lane's session, which is not told that nobody listens
printf 'rs-ci vm 10 18 rs-mac=1 -\nrs-test vm 6 14 - -\nbox server 8 20 - -\n' >"$T/machines"
# shellcheck disable=SC2034 # the tests end by it
fail=0 out=''
# shellcheck disable=SC2034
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
cp "$here/../gate-keep.sh" "$T/repo/scripts/"
# opscheck-selftest.sh has the cases of opscheck.py; here they find nothing.
printf '#!/bin/bash\n' >"$T/repo/scripts/dev/ci-supply.py"
printf 'time\tsetup\n%s\t\n' "$(date +%Y-%m-%dT%H:%M)" >"$T/state/workflow-check.tsv"
cp "$here/../private-check.sh" "$here/../model-gate.sh" "$here/../models.sh" "$here/../tidy.sh" "$T/repo/scripts/"
# The gate's seeds plan: a test for scripts/seeds.sh and for a path with "read" in it. Its model plan: the ci and negative configurations with no pass in $T/passed for what their model holds in this tree; none without the file.
cat >"$T/repo/scripts/gate-plan.sh" <<'S'
#!/bin/bash
cd "$(dirname "$0")/.."
[ "$1" != --tests ] || { echo "packages with tests the change reaches: $(sed 's|/[^/]*$||' "$CHANGED_FILE" | sort -u | paste -s -d' ' -)" >>"$GITHUB_STEP_SUMMARY"; echo '[]'; exit; }
[ "$1" != --seeds ] || { grep -qE 'read|seeds[.]sh' "$CHANGED_FILE" && echo '[{"units": "internal TestX 0/1"}]' || echo '[]'; exit; }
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
# Every commit has a pregate.sh --full pass and a round.sh, but where $T/unproved is.
lane() { mkdir -p "$T/state/runs/pregate"; [ -e "$T/unproved" ] || r rev-list --branches | sed $'s/.*/full\t&\t1\\\nround\t&\t1\t9\t2/' >"$T/state/runs/pregate/x.tsv"; polled; out=$("$T/repo/scripts/dev/lane.py" "$@" 2>&1); }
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
gates() { git -C "$T/origin.git" for-each-ref --format='%(refname:lstrip=2) %(objectname)' refs/heads/gate/; }
tip() { r rev-parse "$1"; }
# shipping: lint is a script of the branch, run through the ledger's stub; the lander notes what it was asked to land, and its session.
shipping() {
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
}
# cloudside: the cloud's machine, a second clone, c its git.
cloudside() { git clone -q "$T/origin.git" "$T/cloud"; }
c() { git -C "$T/cloud" "$@"; }
# session NAME START: a cloud session on cloud/NAME. wrote FILE TEXT: its commit. reports [TEXT]: its last one. Each is pushed.
session() { c fetch -q origin; c switch -q -c "cloud/$1" "$2"; }
wrote() { mkdir -p "$(dirname "$T/cloud/$1")"; echo "$2" >"$T/cloud/$1"; c add -A; c commit -qm "$1: $2"; c push -q origin HEAD; }
reports() { wrote CLOUD-REPORT.md "${1:-all done}"; }
# aged LANE SECONDS: its stage was set that long ago.
aged() { python3 - "$1" "$2" <<'P'
import json, os, sys, time
p = os.environ["T"] + "/state/lanes.json"
t = json.load(open(p)); t["lanes"][sys.argv[1]]["since"] = time.time() - int(sys.argv[2]); json.dump(t, open(p, "w"))
P
}
