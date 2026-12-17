#!/bin/bash
# land-after.sh <branch-suffix> <x> <full base sha>: waits for main to reach base (or a tree that differs from base only
# under blogs/, as land.sh lands a gate rebased over blog commits), then lands gate/<suffix> via land.sh.
# Exits 2 when main moved past base by more than blogs/, or land.sh says the gate does not fast-forward (rebase and regate).
# Exits 1 when a completed run failed, counting a run that cancelled itself after a failed job (gate.yml's fail-fast) as failed.
# Exits 1 too when base's newest gate run failed (a step of a job other than gate failed) while waiting: gate/<suffix>'s open
# runs on its tip at start, or on a head that holds base, are cancelled then (logged in runs/cancelled.log), not left to fail or pass for nothing.
. "$(dirname "$0")/env.sh"
cd "$dev_main" || exit; GIT_SSH_COMMAND=$(dev_ssh); export GIT_SSH_COMMAND
f=$(git rev-parse "$3"); b=$1; tip=$(git ls-remote origin refs/heads/gate/$b | cut -f1)
onlyblogs() { [ -z "$(git diff --name-only "$1" "$2" 2>/dev/null | grep -v '^blogs/')" ] && git cat-file -e "$2" 2>/dev/null; }
basefailed() {
  local id
  id=$(gh run list --repo $dev_repo --workflow gate.yml --commit $f --json databaseId,createdAt -q 'sort_by(.createdAt) | last | .databaseId // empty' 2>/dev/null)
  [ -n "$id" ] && [ "$(gh run view $id --repo $dev_repo --json jobs -q '[.jobs[] | select(.name != "gate") | .steps[]? | select(.conclusion == "failure")] | length' 2>/dev/null)" -gt 0 ] 2>/dev/null &&
    echo $id
}
until m=$(git ls-remote origin main | cut -f1); [ "$m" = $f ]; do
  git fetch -q origin main 2>/dev/null
  onlyblogs $f $m && break
  git merge-base --is-ancestor $f $m 2>/dev/null && { echo "main $m moved past base $f: rebase gate/$b onto main and push again"; exit 2; }
  if fid=$(basefailed); then
    git fetch -q origin gate/$b 2>/dev/null
    gh run list --repo $dev_repo --branch gate/$b --json databaseId,status,headSha -q '.[] | select(.status != "completed") | "\(.databaseId) \(.headSha)"' |
    while read -r id h; do
      [ "$h" = "$tip" ] || git merge-base --is-ancestor $f $h 2>/dev/null || continue
      gh run cancel $id --repo $dev_repo >/dev/null &&
        echo "$(date -u +%FT%TZ) land-after: cancelled run $id gate/$b (its base ${f:0:12} failed in run $fid)" >>$dev_state/runs/cancelled.log
    done
    echo "base ${f:0:12} failed its gate (run $fid): gate/$b's runs cancelled"; exit 1
  fi
  sleep 120
done
echo "base landed"
until out=$(scripts/land.sh $b 2>&1); rc=$?; echo "$out" | tail -3; [ $rc = 0 ]; do
  echo "$out" | grep -q 'does not fast-forward' && { echo "gate/$b does not fast-forward main: rebase and regate"; exit 2; }
  for id in $(gh run list --repo $dev_repo --branch gate/$b --json databaseId,status,conclusion -q '.[]|select(.status=="completed" and .conclusion!="success" and .conclusion!="skipped")|.databaseId'); do
    n=$(gh run view $id --repo $dev_repo --json conclusion,jobs -q '[.conclusion=="failure" or any(.jobs[]; .conclusion=="failure")]|.[0]')
    [ "$n" = true ] && { echo "run $id failed on $b"; exit 1; }
  done
  sleep 300
done
echo "main=$(git ls-remote origin main | cut -c1-8)"
