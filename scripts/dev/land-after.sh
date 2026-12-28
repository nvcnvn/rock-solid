#!/bin/bash
# land-after.sh <branch-suffix> <x> <full base sha>: waits for main to reach base (or to hold its commits in a tree that
# differs from base only in tidy files, ../tidy.sh, as land.sh lands a gate rebased over tidy commits), then lands gate/<suffix> via land.sh.
# Exits 2 when main moved past base by more than tidy files, with base or without it (replaced, or landed as another commit),
# or land.sh says the gate does not fast-forward, or lint fails on it rebased (rebase and regate).
# Exits 1 when a completed run failed, counting a run that cancelled itself after a failed job (gate.yml's fail-fast) as failed.
# Exits 1 too when base's newest gate run ended with a failed step of a job other than the verdicts, first and gate, while waiting: gate/<suffix>'s open
# runs on its tip at start, or on a head that holds base, are cancelled then (logged in runs/cancelled.log), not left to fail or pass for nothing.
# A base whose newest gate run ended without a pass and with no failed step (cancelled, a lost runner) will not land either: the same then, at
# once when land-after.sh cancelled it, for its own base, else once it stood so for BASE_GONE seconds (600), as a run cancelled to be planned
# anew is soon rerun. Not while a newer gate run of the base's branch is under way or passed: the base was pushed again. A base gated on several
# gate/ branches fails only once the newest run of each did.
# It learns of that run's end from poll.py's file. A request GitHub refuses is asked again, never taken for a failed run.
here=$(cd "$(dirname "$0")" && pwd)
. "$here/ghrun.sh"
cd "$dev_main" || exit; GIT_SSH_COMMAND=$(dev_ssh); export GIT_SSH_COMMAND
f=$(git rev-parse "$3"); b=$1; tip=$(git ls-remote origin refs/heads/gate/$b | cut -f1)
landed() { "$here/../tidy.sh" --trees $f $m >/dev/null 2>&1 && ! git cherry $m $f | grep -q '^+'; }
# passedby: main holds a commit that base has not, by its patch, of more than tidy files (lane.py's passed_by), so land.sh would refuse base.
passedby() { "$here/../tidy.sh" --commits $f $m >/dev/null 2>&1; [ $? = 1 ]; }
why() { python3 "$here/gatecause.py" "$1" 2>&1; }
gone_at=
# basefailed sets fid to base's newest gate run, and how to what became of it, when that will not land.
basefailed() {
  local steps conclusion again
  ghrun_fresh || return 1
  read -r fid conclusion again < <(jq -r --arg sha $f 'def lives: .status != "completed" or .conclusion == "success";
    [.runs[] | select(.path == ".github/workflows/gate.yml" and (.head_branch // "" | startswith("gate/")))] as $gates
    | [$gates[] | select(.head_sha == $sha)] | group_by(.head_branch) | map(max_by(.id)) | select(any(lives) | not) | max_by(.id) // empty | . as $r
    | "\(.id) \(.conclusion) \(any($gates[]; .head_branch == $r.head_branch and .id > $r.id and lives))"' "$ghrun_runs")
  [ -n "$fid" ] || { gone_at=; return 1; }
  steps=$(gh api --paginate "repos/$dev_repo/actions/runs/$fid/jobs?per_page=100" -q '.jobs[] | select(.name != "gate" and .name != "first") | .steps[]? | select(.conclusion == "failure") | .name' 2>/dev/null) || return 1
  how="failed its gate"
  [ -z "$steps" ] || return 0
  [ "$again" = false ] || { gone_at=; return 1; }
  how="will not land, its gate ended $conclusion"
  ! grep -qs " land-after: cancelled run $fid " "$dev_state/runs/cancelled.log" || return 0
  gone_at=${gone_at:-$(date +%s)}
  (($(date +%s) - gone_at >= ${BASE_GONE:-600}))
}
until m=$(git ls-remote origin main | cut -f1); [ "$m" = $f ]; do
  git fetch -q origin main 2>/dev/null
  landed && break
  git merge-base --is-ancestor $f $m 2>/dev/null && { echo "main $m moved past base $f: rebase gate/$b onto main and push again"; exit 2; }
  if basefailed; then
    git fetch -q origin gate/$b 2>/dev/null
    dev_github -r --arg b gate/$b '.runs[] | select(.head_branch == $b and .status != "completed") | "\(.id) \(.head_sha)"' |
    while read -r id h; do
      [ "$h" = "$tip" ] || git merge-base --is-ancestor $f $h 2>/dev/null || continue
      gh run cancel $id --repo $dev_repo >/dev/null </dev/null || { echo "run $id of gate/$b was not cancelled"; continue; }
      echo "$(date -u +%FT%TZ) land-after: cancelled run $id gate/$b (its base ${f:0:12} $how, run $fid)" >>$dev_state/runs/cancelled.log
    done
    echo "base ${f:0:12} $how (run $fid): gate/$b's runs cancelled; $(why $fid)"; exit 1
  elif [ -z "$gone_at" ] && passedby; then
    echo "base ${f:0:12} will not land: main $m went on without it, or holds it as another commit: rebase gate/$b and push again"; exit 2
  fi
  sleep 120
done
echo "base landed"
told=
# retried says once of each job that failed on an earlier attempt of one of the gate's runs, that its rerun is under way.
retried() {
  local l
  while IFS= read -r l; do [[ $told == *"|$l|"* ]] || { echo "$l"; told+="|$l|"; }; done < <(dev_github -r --arg b gate/$b --arg t "$tip" '.failed_before as $f | .runs[]
    | select(.head_branch == $b and .head_sha == $t and .status != "completed") | . as $r | ($f["\(.id)"] // [])[]
    | "run \($r.id): \(.[0]) failed on attempt \(.[1]); waiting for attempt \($r.run_attempt)"' 2>/dev/null)
}
# land.sh asks GitHub itself about the very commit, so it is run only once none of the gate's runs is under way, one that land.sh's runs() lets give
# way to a newer pass aside.
until ghrun_fresh && [ "$(dev_github --arg b gate/$b --arg t "$tip" '.jobs as $jobs | [.runs[] | select(.head_branch == $b and .head_sha == $t)] as $mine
  | [$mine[] | select(.status != "completed") | . as $r | [$mine[] | select(.path == $r.path and .id != $r.id)] as $others
    | select((.status == "queued" and $jobs["\(.id)"] == [] and (.run_started_at | fromdate) < now - 1800 and ($others | max_by(.id).id) > .id
      and all($others[]; .conclusion == "success")) | not)] | length')" = 0 ]; do retried; sleep 60; done
until out=$(scripts/land.sh $b 2>&1); rc=$?; echo "$out" | tail -3; [ $rc = 0 ]; do
  git fetch -q origin main && git merge-base --is-ancestor "$tip" origin/main && { echo "main holds gate/$b already: landed by another"; break; }
  grep -q 'does not fast-forward' <<<"$out" && { echo "gate/$b does not fast-forward main: rebase and regate"; exit 2; }
  for id in $(dev_github -r --arg b gate/$b --arg t "$tip" '.runs[]|select(.head_branch==$b and .head_sha==$t and .status=="completed" and .conclusion!="success" and .conclusion!="skipped")|.id'); do
    n=$(gh run view $id --repo $dev_repo --json conclusion,jobs -q '[.conclusion=="failure" or any(.jobs[]; .conclusion=="failure")]|.[0]')
    [ "$n" = true ] && { echo "run $id failed on $b: $(why $id)"; exit 1; }
  done
  sleep 300
done
echo "main=$(git ls-remote origin main | cut -c1-8)"
