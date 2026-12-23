#!/bin/bash
# On a cloud machine, against a scratch origin and a stub gh: what each tool that writes sends to GitHub.
# writes.sh [runs|refused|names]: all three by default, side by side.
set -uo pipefail
if [ $# = 0 ]; then for n in runs refused names; do "$0" $n >"/tmp/writes.$$.$n" 2>&1 & done; wait; cat /tmp/writes.$$.*; rm -f /tmp/writes.$$.*; exit; fi
DEV=${DEV:-$(cd "$(dirname "$0")/../../scripts/dev" && pwd)}
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_CLOUD=1 GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x RES_CPU=4 RES_MEM_GB=8
unset RS_DEV_MACHINES
mkdir -p "$T/bin" "$T/home" "$T/a/scripts" "$T/a/.github/workflows"
cat >"$T/bin/gh" <<'S'
#!/bin/bash
echo "gh $*" >>"$T/calls"
case "$*" in
"api -i "*) printf 'HTTP/2.0 200 OK\r\nX-Ratelimit-Remaining: 4000\r\n\r\n'; case "$*" in *pulls*) echo '[]' ;; *jobs*) echo '{"total_count":0,"jobs":[]}' ;; *) echo '{"workflow_runs":[{"id":900,"path":".github/workflows/try.yml","head_branch":"main","display_title":"try x","status":"completed","conclusion":"success","created_at":"9999","run_started_at":"9999"}]}' ;; esac ;;
"run list "*) echo 900 ;; "run view "*json*) echo "gate gate/x" ;; *contents/*) printf '      sha:\n      runner:\n      config:\n' ;; */jobs*) echo '{"jobs":[]}' ;; *runs/900*) echo '{"id":900,"status":"completed","conclusion":"success"}' ;; esac
S
printf '#!/bin/bash\nexec /bin/sleep 0.05\n' >"$T/bin/sleep"; chmod +x "$T/bin/"*; export PATH=$T/bin:$PATH
git init -q --bare -b main "$T/origin"; printf '#!/bin/bash\nwhile read -r o n ref; do echo "$ref ${o:0:7} ${n:0:7}" >>"$T/pushes"; done\n' >"$T/origin/hooks/pre-receive"; chmod +x "$T/origin/hooks/pre-receive"
cd "$T/a"; git init -q -b main .; cp -R "$DEV" scripts/dev; cp "$DEV/../private-check.sh" "$DEV/../land.sh" "$DEV/../gate-branch.sh" "$DEV/../mac-runners.sh" scripts/; echo 'on: x' >.github/workflows/try.yml; cp .github/workflows/try.yml .github/workflows/models.yml; mkdir -p models/m; echo x >models/m/deep.cfg
git add -A; git commit -qm main; git remote add origin "$T/origin"; git push -q origin main; git push -q origin main:cloud/base-low main:cloud/other main:gate/g; git fetch -q; git switch -q -c cloud/me; echo a >a; git add a; git commit -qm a
sent() { echo "== $1: exit $2"; sed 's/^/   push /' "$T/pushes" 2>/dev/null; grep -E 'workflow run|cancel|-X|delete|rerun|issue' "$T/calls" 2>/dev/null | sed 's/^/   /'; : >"$T/pushes"; : >"$T/calls"; }
: >"$T/pushes"
t() { local n=$1; shift; "$@" >"$T/out" 2>&1 </dev/null; sent "$n" $?; }
if [ $1 = runs ]; then
t tryrun scripts/dev/tryrun.sh true
t "tryrun, TRY_SUFFIX=../../gate/g" env TRY_SUFFIX=/../../gate/g scripts/dev/tryrun.sh true; tail -1 "$T/out"
t "tryrun, GHRUN_REF=gate/g" env GHRUN_REF=gate/g scripts/dev/tryrun.sh true
t deeprun scripts/dev/deeprun.sh m/deep.cfg
t "boxrun on hosted" env BOXRUN_RUNNER=hosted BOXRUN_HOSTED_RETRY=0 scripts/dev/boxrun.sh true
t cloud-push scripts/dev/cloud-push.sh
fi
if [ $1 = refused ]; then
for n in "scripts/land.sh g" "scripts/land.sh --start g x" "scripts/dev/land-after.sh g x y" "scripts/dev/cancel.sh 5 why" "scripts/dev/lane.py plan --go" "scripts/dev/lane.py lander g" "scripts/dev/lane.py fetch cloud/me" "scripts/dev/lane.py publish x" "scripts/dev/lane.py restack x" "scripts/dev/preempt.py --act" "scripts/dev/night-dispatch.sh" "scripts/dev/rs-ci.sh up"; do t "$n" $n; done
bash -c 'ln -s "$PWD/scripts/dev/lane.py" "$T/other-name.py"'; t "lane.py by another name: set" python3 "$T/other-name.py" set x stage=review; head -2 "$T/out"
fi
[ $1 = names ] || exit 0
scripts/dev/cloud-push.sh >/dev/null 2>&1; sent "cloud-push" $?
git switch -q -c mine origin/main 2>/dev/null; echo b >b; git add b; git commit -qm b; t "cloud-push from a branch that is not cloud/" scripts/dev/cloud-push.sh
git switch -q cloud/base-low; echo b >b; git add b; git commit -qm b; t "cloud-push on cloud/base-low, checked out by its name" scripts/dev/cloud-push.sh
git switch -q cloud/other; echo b >b; git add b; git commit -qm b; t "cloud-push on another session's cloud/other" scripts/dev/cloud-push.sh
git switch -q --detach gate/g 2>/dev/null || git switch -q --detach origin/gate/g; t "tryrun from a detached worktree" scripts/dev/tryrun.sh true
git clone -q "$T/origin" "$T/b"; cd "$T/b"; git switch -q --detach origin/gate/g; t "the same on a second machine" env RS_DEV_STATE=$T/state2 HOME=$T/home2 scripts/dev/tryrun.sh true
git config push.default matching; git config remote.origin.push '+refs/heads/*:refs/heads/*'; git switch -q -c cloud/me origin/cloud/me; echo c >c; git add c; git commit -qm c; git branch -f main HEAD 2>/dev/null; t "cloud-push with a push refspec for all" scripts/dev/cloud-push.sh
