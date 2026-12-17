#!/bin/bash
# land-after.sh <branch-suffix> <x> <full base sha>: waits for main to reach base (or a tree that differs from base only
# under blogs/, as land.sh lands a gate rebased over blog commits), then lands gate/<suffix> via land.sh.
# Exits 2 when main moved past base by more than blogs/, or land.sh says the gate does not fast-forward (rebase and regate).
# Exits 1 when a completed run failed, counting a run that cancelled itself after a failed job (gate.yml's fail-fast) as failed.
# Exits 1 too when base's newest gate run ended with a failed step of a job other than gate while waiting: gate/<suffix>'s open
# runs on its tip at start, or on a head that holds base, are cancelled then (logged in runs/cancelled.log), not left to fail or pass for nothing.
# It learns of that run's end from the file ghrun.sh's waiters share. A request GitHub refuses is asked again, never taken for a failed run.
. "$(dirname "$0")/ghrun.sh"
cd "$dev_main" || exit; GIT_SSH_COMMAND=$(dev_ssh); export GIT_SSH_COMMAND
f=$(git rev-parse "$3"); b=$1; tip=$(git ls-remote origin refs/heads/gate/$b | cut -f1)
onlyblogs() { [ -z "$(git diff --name-only "$1" "$2" 2>/dev/null | grep -v '^blogs/')" ] && git cat-file -e "$2" 2>/dev/null; }
# basefailed sets fid to base's newest gate run when that failed.
basefailed() {
  local run steps
  ghrun_fresh || return 1
  run=$(jq -r --arg sha $f '[.runs[] | select(.head_sha == $sha and .path == ".github/workflows/gate.yml")] | max_by(.id) // empty | "\(.id) \(.status) \(.conclusion)"' "$ghrun_runs")
  # Older than the 100 runs of the file.
  [ -n "$run" ] || run=$(gh run list --repo $dev_repo --workflow gate.yml --commit $f --json databaseId,createdAt,status,conclusion \
    -q 'sort_by(.createdAt) | last // empty | "\(.databaseId) \(.status) \(.conclusion)"' 2>/dev/null)
  case $run in *" completed success" | "") return 1 ;; *" completed "*) ;; *) return 1 ;; esac
  fid=${run%% *}
  steps=$(gh api --paginate "repos/$dev_repo/actions/runs/$fid/jobs?per_page=100" -q '.jobs[] | select(.name != "gate") | .steps[]? | select(.conclusion == "failure") | .name' 2>/dev/null) && [ -n "$steps" ]
}
until m=$(git ls-remote origin main | cut -f1); [ "$m" = $f ]; do
  git fetch -q origin main 2>/dev/null
  onlyblogs $f $m && break
  git merge-base --is-ancestor $f $m 2>/dev/null && { echo "main $m moved past base $f: rebase gate/$b onto main and push again"; exit 2; }
  if basefailed; then
    git fetch -q origin gate/$b 2>/dev/null
    ghrun_ask run list --repo $dev_repo --branch gate/$b --json databaseId,status,headSha -q '.[] | select(.status != "completed") | "\(.databaseId) \(.headSha)"' |
    while read -r id h; do
      [ "$h" = "$tip" ] || git merge-base --is-ancestor $f $h 2>/dev/null || continue
      gh run cancel $id --repo $dev_repo >/dev/null </dev/null || { echo "run $id of gate/$b was not cancelled"; continue; }
      echo "$(date -u +%FT%TZ) land-after: cancelled run $id gate/$b (its base ${f:0:12} failed in run $fid)" >>$dev_state/runs/cancelled.log
    done
    echo "base ${f:0:12} failed its gate (run $fid): gate/$b's runs cancelled"; exit 1
  fi
  sleep 120
done
echo "base landed"
until out=$(scripts/land.sh $b 2>&1); rc=$?; echo "$out" | tail -3; [ $rc = 0 ]; do
  grep -q 'does not fast-forward' <<<"$out" && { echo "gate/$b does not fast-forward main: rebase and regate"; exit 2; }
  for id in $(gh run list --repo $dev_repo --branch gate/$b --json databaseId,status,conclusion -q '.[]|select(.status=="completed" and .conclusion!="success" and .conclusion!="skipped")|.databaseId'); do
    n=$(gh run view $id --repo $dev_repo --json conclusion,jobs -q '[.conclusion=="failure" or any(.jobs[]; .conclusion=="failure")]|.[0]')
    [ "$n" = true ] && { echo "run $id failed on $b"; exit 1; }
  done
  sleep 300
done
echo "main=$(git ls-remote origin main | cut -c1-8)"
