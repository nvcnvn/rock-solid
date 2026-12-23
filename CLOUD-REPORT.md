# The fixes of the tools that run on the Mac and on cloud machines

Branch `cloud/devmac-4`, from 36e53683c. Findings 1 to 13 of `cloud/review-devmac` are fixed but for one part of 5; the five undone lines have a case each; `triage-test.sh` had two faults, both fixed, both on main too. Each fix is in the commit it belongs to; three new commits are of older code.

## The findings

"Undone" says that the case fails once the fix is taken out again (17 such runs, none passed).

| # | Fixed how | Case, all seen to fail undone but where said |
| --- | --- | --- |
| 1 | `fetch` counts patches: a new commit is there already only if the lane has more copies of its patch than the commits fetched before account for. As in `proposed.patch`, written out as a loop | lanecloud: a revert taken back, an indent taken back; a further fetch takes nothing twice |
| 2 | `beneath` looks for the recorded commits by patch once a rebase by hand left them, and `ship`, `batch`, `ready`'s plan refuse. As in `proposed.patch`, but it asks `git cherry` once less and names `lane.py restack` | lanecloud: rebased by hand while the lower lane was amended; a lane made anew without those commits goes |
| 3 | `ready`, `ship` and `batch` refuse a lane with a commit that holds `CLOUD-REPORT.md` | lanecloud: all three |
| 4 | The ledger's link falls back to the script's own folder when the main checkout has no `cloud-res.py`; on a cloud machine `pregate.sh` plans with its own `boxrun.sh` | cloud: the ledger beside an old main checkout. `pregate.sh`: seen by hand with `--dry` in a worktree of a clone of main, no case |
| 5 | `cloud-push.sh` refuses `cloud/base-*` and `cloud/briefs`. **Left:** another session's branch, as nothing on the machine tells it from a branch this session goes on with; the push is a fast-forward, so no commit is lost | cloud: both names |
| 6 | With no branch checked out, the `try/` name ends in a random name of the machine, kept in its state folder | cloud: two machines, two names; one machine, one name |
| 7 | On a cloud machine the private check refuses gmail addresses, and the home paths of the repository's owner, as the machine's own user is the same for everyone. GitHub's runners check as before | private-check-test, and cloud through `cloud-push.sh` |
| 8 | A commit that changes nothing is left out | lanecloud |
| 9 | The newest report is saved wherever it stands, and the output says how many commits come after it; the lane's stage stays `building` | lanecloud |
| 10 | A fetch that stops at "cannot lock ref" prunes `cloud/` and asks again. Not on every fetch: a lane may stand on a base that is gone at GitHub | lanecloud |
| 11 | Both texts in `docs/tech-debts.md` | none |
| 12 | `lane-testbed.sh` sets `RS_DEV_CLOUD=`; `lane.py` no longer asks for a listener on a cloud machine | the three selftests alone here, no case for the listener |
| 13 | A line in the README's table. Allowing `vuln.go.dev` is a setting of the environment | none |

One thing seen and left: after a rebase by hand while the lower lane was amended (`stack.sh` case 5), `lane.py restack` can stop at a conflict, as it then counts from main and not from the record. The lane stays as it was and the command by hand is printed.

## The five undone lines

| Line undone | Case that fails now |
| --- | --- |
| ready only if the move changed nothing | lanecloud: a lower lane's change two lines away alters a reviewed commit without a conflict, and `plan` says it is not what was ready |
| the lane left what it stood on | lanecloud: the lane made anew without the lower one's commits goes by itself |
| `fetch`, `publish`, `restack` refused in the cloud | cloud: three lines more in the list of refusals |
| each hosted run its own branch name | cloud: a second hosted boxrun takes `-box-2` (where `flock` exists) |
| a base that ends in a report | lanecloud: a session's branch on the tip of another's that ends in its report |

## triage-test.sh

It is not the machine. Two faults, each in a commit of its own:

- `scripts/near.sh`: it copies the trace spec's definitions into the module it searches. Since 5ef4e293c one of them, `TLostRecords`, reads the trace, which that module does not have, so TLC failed to parse it. TLC ends such a run with "Finished in 00s" too, and near.sh read that word as a search that was done: "0 distinct counterexamples". **So since 5ef4e293c the near search of every protocol suspect of the epoch model found nothing, whatever the trace**; a triage comment that says so since then is worth running again. Seen on origin/main at 5f15d742b, and fixed there by the same change.
- `scripts/triage-test.sh`: `git commit-tree` needs an author, and a GitHub runner has none. This is what made lint-full red on 12-23 (run 51384239068, job `triage`: "Please tell me who you are"). It stopped before the near search, so with this fix alone the nightly would have failed at the other.

The nightly's `triage` job takes longer now: each of its two searches may run to its 300 s, where the first ended in a second.

## Checks

On this machine (4 CPUs), often two or three at once, so the times are upper bounds.

| Check | Result |
| --- | --- |
| `scripts/lint.sh` | passed, 473 s, without the vulnerability check (finding 13). It ran `private-check-test` 6 s, `dev/selftest` 241 s, `land-test` 62 s, `plants-test` 33 s, `gate-branch-test` 323 s, `sweep-test` 24 s, `seeds-full-due-test` 20 s |
| `scripts/dev/batch-selftest.sh` | passed, 77 s, with git 2.48.1 from plucky's archive in a scratch folder; `selftest.sh` leaves it out here |
| `scripts/triage-test.sh` | passed to its end, 475 s |
| `conform-test`, `dep-paths-test`, `fault-cost-test` | passed, 16 s each |
| `home-cluster-test`, `model-gate-test`, `sizes-test`, `sqlite-test`, `workflow-scripts-test` | passed, 22, 32, 61, 2 and 4 s |
| `scripts/posix-selftest.sh` | **failed** here as in the review, 255 s: every suite starts through `systemd-run`, which is installed though systemd does not run. With a pass-through in its place it passed to its end, 335 s, so it is the machine. The branch changes nothing it reads |
| `cloud-selftest.sh` at the commits of the tools, ghrun and lane.py; `lanecloud-selftest.sh` at the last | passed at each |
| The repros of `review/devmac/` | `patchid` all 7 ok; `report`: no report lands, none is lost; `names`: the lane ships; `stack` 2 to 4 and `old-stack` refused, 1, 6, 7 and 8 as before; `both`: every commit once, in order; `two`, `secret` as before; `cloudmail` refused; `writes`: `cloud/base-low` refused, two `try/` names, `cloud/other` still pushed (5) |

Not checked: the real Mac (its bash, git, `res` and launchd); GitHub, where no run was started; `k8s-pods-test.sh` and `k8s-restart-test.sh`, which need the k3s cluster.

## Range-diff

`git range-diff d9dd7646d..36e53683c d9dd7646d..<this branch>`; the last three commits are new.

~~~~diff
 1:  61bd9a4f !  1:  03ab311b cloud-setup.sh: a new cloud machine has what the checks need in a minute
    @@ docs/tech-debts.md
      - **Remove when:** never removed, only bumped. Bump the toolchain and the tools together, fix new findings and rerun the hot-path benchmarks in the same change.

     +## Version pin: shellcheck 0.11.0 on a cloud machine, whose git is too old for one test
    -+- **Where:** `shellcheck_new` in `scripts/dev/cloud-setup.sh`; the skip of `lane-selftest.sh` in `scripts/dev/selftest.sh`
    -+- **Why:** a cloud session's machine is Ubuntu 24.04. Its shellcheck 0.9.0 reports as an error a function defined below its first use, which is right in `lane-selftest.sh` and passes on the Mac's version; the release's file is checked by its SHA-256. Its git 2.43 has no `cherry-pick --empty=drop`, which `lane.py batch` needs and no package mirror in reach offers, so that test is left out there, and said so.
    ++- **Where:** `shellcheck_new` in `scripts/dev/cloud-setup.sh`; the skip of `batch-selftest.sh` in `scripts/dev/selftest.sh`
    ++- **Why:** a cloud session's machine is Ubuntu 24.04. Its shellcheck 0.9.0 reports as an error a function defined below its first use, which is right in `lane-selftest.sh` and passes on the Mac's version; the release's file is checked by its SHA-256. Its git 2.43 has no `cherry-pick --empty=drop`, which `lane.py batch` needs and 24.04's own archive does not offer, so that test is left out there, and said so.
     +- **Remove when:** the image is an Ubuntu whose own shellcheck is 0.10 or newer and whose git is 2.45 or newer.
     +
      ## Version pin: `github.com/zeebo/xxh3` v1.1.0
 2:  81053b2e !  2:  85cffd7e cloud-push.sh: a milestone's push from a machine that can be lost
    @@ Commit message
         all that is on it, so only what is pushed counts as done. One command
         checks what the branch adds for private values, by the commit it then
         sends, pushes it, and tries a dropped connection again. It takes only a
    -    cloud/ branch and never forces.
    +    cloud/ branch and never forces. It refuses cloud/base-* and cloud/briefs, the
    +    coordinator's: git switch cloud/base-low makes a local branch of that name, and
    +    a push from there would move a base that other sessions start from.

         Model: none, tools only

    @@ scripts/dev/cloud-push.sh (new)
     +cd "$(git rev-parse --show-toplevel)"
     +branch=$(git symbolic-ref --short -q HEAD || true)
     +[[ $branch == cloud/?* ]] || { echo "cloud-push: pushes only a cloud/ branch, not '${branch:-a detached HEAD}'" >&2; exit 2; }
    ++case $branch in cloud/base-* | cloud/briefs) echo "cloud-push: $branch is the coordinator's and only to start from: git switch -c cloud/<name>" >&2; exit 2 ;; esac
     +tip=$(git rev-parse HEAD)
     +[ -z "$(git status --porcelain)" ] || echo "cloud-push: warning: uncommitted changes stay here only" >&2
     +# By sha, so that a commit made meanwhile is not sent unread.
 3:  a5893577 !  3:  44e45cb0 scripts/dev: the daily tools work on a cloud session's machine
    @@ Commit message
           again, as it cannot see its hold.
         - try/ branches were named after the worktree's folder, which is the same
           in every cloud session: two of them would have cancelled each other's
    -      runs. Here they are named after the branch.
    +      runs. Here they are named after the branch, or, with none checked out, after
    +      the commit and a random name of the machine: two reviewers of one tip would
    +      have shared a branch too.
    +    - A worktree may stand beside a main checkout from before these tools. The
    +      ledger's link and pregate's boxrun then come from the worktree's own folder.
         - cancel.sh takes only the runs the machine started.
         - Landing, shipping, the loops, the VMs and install.py refuse in one
           sentence. The shell scripts do it in env.sh and the Python ones in
    @@ scripts/dev/README.md: what it does and how to run it; run them from your own wo
     +| --- | --- | --- |
     +| `pregate.sh` | lint on the Mac, the rest where there is room | the same checks here and on hosted |
     +| `boxrun.sh` | the first machine with room, hosted, the Mac last | `local` (Linux, so its pass counts in full), then `hosted`; other names are refused |
    -+| `tryrun.sh` | hosted, `rs-mac` or `sys2`; branch `try/<worktree>` | hosted alone; branch `try/<this branch>`, as every session's worktree has one name |
    ++| `tryrun.sh` | hosted, `rs-mac` or `sys2`; branch `try/<worktree>` | hosted alone; branch `try/<this branch>`, as every session's worktree has one name, or `try/cloud-<commit>-<this machine>` with no branch checked out |
     +| `deeprun.sh` | dispatches at once | waits for its place among this machine's hosted jobs |
     +| `testsum.sh`, `report.py` | whole | whole, but `report.py` has no numbers of `health.py` |
     +| `cancel.sh` | any run | the runs this machine started (`runs/own-runs.tsv`) |
     +| `ci-supply.py` | runners, queue, ledgers, advice | the hosted queue, this machine's hosted jobs and ledger; `--advice` refuses |
     +| `lane.py` | whole | the table, `free` and `plan`, which know only this machine's state; what changes a lane or sends one refuses |
     +| `selftest.sh` | whole | leaves out `lane-selftest.sh` where git is older than 2.45, and says so |
    -+| `cloud-setup.sh`, `cloud-push.sh` | setup refuses; the push takes a `cloud/` branch anywhere | whole |
    ++| `cloud-setup.sh`, `cloud-push.sh` | setup refuses; the push takes a `cloud/` branch anywhere, but `cloud/base-*` and `cloud/briefs` | whole |
    ++| `../lint.sh` | whole | says `skipping the vulnerability check` in the middle of its log and passes where the environment's network does not allow `vuln.go.dev`; the gate runs it |
     +| `../land.sh`, `land-after.sh`, `loops.sh`, `preempt-loop.sh`, `preempt.py`, `night-dispatch.sh`, `install.py`, `health.py`, `waits.py`, `opscheck.py`, `rs-ci.sh`, `rs-test.sh`, `../mac-runners.sh` | the coordinator's | refuse, and do nothing |
     +
     +**Hosted runners.** One cloud machine has at most 3 hosted jobs queued or running, however many of its scripts ask, and starts none while a gate has a
    @@ scripts/dev/cloud-selftest.sh (new)
     +BOXRUN_RUNNER=box "$dev/boxrun.sh" true >"$T/out" 2>&1 </dev/null; check "no other machine is in reach" "$? $(grep -c 'not in a cloud session' "$T/out")" "2 1"
     +rm -f "$T/dispatched"; "$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "tryrun's branch is named after this one" "$? $(cut -d' ' -f2 "$T/dispatched")" "0 try/cloud-lane"
     +check "and is deleted" "$(git ls-remote origin 'refs/heads/try/*')" ""
    ++git checkout -q --detach
    ++who() { (export RS_DEV_STATE=$T/$1; . "$dev/env.sh"; dev_who); }
    ++check "with no branch, two machines on one commit have two names" "$(for m in state state2 state; do who $m; done | sort -u | wc -l | tr -d ' ') $(who state | grep -c "^cloud-$(git rev-parse --short HEAD)-[0-9a-f]*$")" "2 1"
    ++git checkout -q cloud/lane
     +RUNNER=sys2 "$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "no self-hosted runner" $? 2
     +
     +# A milestone's push.
    @@ scripts/dev/cloud-selftest.sh (new)
     +git checkout -qb cloud/secret; printf -- '-----BEGIN %s KEY-----\n' PRIVATE >k; git add k; git commit -qm k
     +"$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor sends a private value" "$? $(git ls-remote origin refs/heads/cloud/secret)" "1 "
     +git checkout -q main; "$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor another branch" $? 2
    ++for b in base-low briefs; do
    ++	git checkout -qb cloud/$b main; "$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor the coordinator's cloud/$b" "$? $(git ls-remote origin refs/heads/cloud/$b)" "2 "
    ++done
    ++git checkout -q main
    ++
    ++# A worktree of this branch beside a main checkout from before these tools.
    ++git init -q -b main "$T/old"; git -C "$T/old" commit -q --allow-empty -m old; git -C "$T/old" fetch -q "$T/repo" cloud/lane; git -C "$T/old" worktree add -q --detach "$T/new" FETCH_HEAD
    ++(export HOME=$T/home2 RS_DEV_STATE=$T/state3; "$T/new/scripts/dev/env.sh" >"$T/out"; "$HOME/.claude/bin/res" run --now --cpu 1 --mem 1 -- true); check "the ledger works where the main checkout has none" "$? $(grep -c '^machine.cloud=self 4 8' "$T/out")" "0 1"
     +
     +# The coordinator's.
     +: >"$T/calls"
    @@ scripts/dev/env.sh
     +dev_who() {
     +	local b
     +	if [ -z "$dev_cloud" ]; then basename "$(git rev-parse --show-toplevel)"; return; fi
    -+	b=$(git symbolic-ref --short -q HEAD || echo "cloud-$(git rev-parse --short HEAD)")
    ++	# Two machines may stand on one commit with no branch: this one's name is random, of no use to anyone else.
    ++	[ -s "$dev_state/machine-name" ] || od -An -N4 -tx4 /dev/urandom | tr -d ' ' >"$dev_state/machine-name"
    ++	b=$(git symbolic-ref --short -q HEAD || echo "cloud-$(git rev-parse --short HEAD)-$(cat "$dev_state/machine-name")")
     +	tr -c 'A-Za-z0-9._\n-' - <<<"$b"
     +}
     +dev_keep_log() {
    @@ scripts/dev/env.sh: dev_ssh() {
      dev_list=${RS_DEV_MACHINES:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/machines}
     +if [ -n "$dev_cloud" ]; then
     +	# The ledger has this name on the Mac too, for the scripts outside this folder.
    -+	[ -x ~/.claude/bin/res ] || { mkdir -p ~/.claude/bin && ln -sfn "$dev_main/scripts/dev/cloud-res.py" ~/.claude/bin/res; }
    ++	# The main checkout stays when a worktree goes, but may be of a commit that has no cloud-res.py.
    ++	[ -x ~/.claude/bin/res ] || {
    ++		dev_res=$dev_main/scripts/dev/cloud-res.py
    ++		[ -x "$dev_res" ] || dev_res=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/cloud-res.py
    ++		mkdir -p ~/.claude/bin && ln -sfn "$dev_res" ~/.claude/bin/res
    ++	}
     +	if [ -z "${RS_DEV_MACHINES:-}" ]; then
     +		dev_list=$dev_state/machines
     +		dev_new=$(mktemp "$dev_list.XXXXXX")
    @@ scripts/dev/pregate.sh: t=$(mktemp -d)
      trap 'rm -rf "$t"' EXIT

      off_mac="$(dev_machines vm lent server | paste -s -d' ' -) hosted"
    -+[ -z "$dev_cloud" ] || off_mac="local hosted"
    ++boxrun=$dev_main/scripts/dev/boxrun.sh
    ++# The main checkout of a cloud machine may be older than what it has to run there.
    ++[ -z "$dev_cloud" ] || off_mac="local hosted" boxrun=$H/boxrun.sh
      # Runs: one per group; seeds packed, longest first, into boxruns of at most 2,400 s of their table, models dealt to even ones.
      : >"$t/runs"
      add() { printf '%s\t%s\t%s\t%s\n' "$@" >>"$t/runs"; } # add NAME EST-CPU-SECONDS COMMAND IDS(|-separated)
    -@@ scripts/dev/pregate.sh: walls=$dev_state/runs/pregate/wall.tsv
    +@@ scripts/dev/pregate.sh: model_runs() {
    + 	local i=0 s b
    + 	deal | while IFS=$'\t' read -r s b; do
    + 		i=$((i + 1))
    +-		add "models-$i" "$((s * 4))" "${1:+$1 }$dev_main/scripts/dev/boxrun.sh scripts/models.sh ci $(tr '|' '\n' <<<"$b" | cut -d' ' -f2 | paste -s -d' ' -)" "$b"
    ++		add "models-$i" "$((s * 4))" "${1:+$1 }$boxrun scripts/models.sh ci $(tr '|' '\n' <<<"$b" | cut -d' ' -f2 | paste -s -d' ' -)" "$b"
    + 	done
    + }
    + walls=$dev_state/runs/pregate/wall.tsv
      # go_on runs the checks in $t/runs and ends with their result.
      go_on() {
      	[ -s "$t/runs" ] || { echo "pregate: nothing to run"; exit 0; }
    @@ scripts/dev/pregate.sh: walls=$dev_state/runs/pregate/wall.tsv
      	[ -s "$walls" ] || printf 'ended\tbranch\tcommit\tmode\tminutes\testimated cpu-min\texit\n' >"$walls"
      	est=$(awk -F'\t' '{ s += $2 } END { printf "%.0f", s / 60 }' "$t/runs")
      	# shellcheck source=/dev/null
    +@@ scripts/dev/pregate.sh: while read -r g; do
    + 	est=$(awk -F'\t' -v g="$g" '$2 == g { if ($3 == "?") u = 1; else s += $3 } END { print s (u ? "+" : "") }' "$t/run")
    + 	case $g in
    + 	lint) add lint "$est" "$HOME/.claude/bin/res run --cpu 4 --mem 4 --minutes 5 --name 'rock-solid pregate $branch: lint' -- scripts/lint.sh" "$ids" ;;
    +-	test\ *) add "${g/ /-}" "$est" "BOXRUN_RUNNER='$off_mac' $dev_main/scripts/dev/boxrun.sh KEEP_GOING=1 scripts/gate-test.sh $(tr '|' '\n' <<<"$ids" | cut -d' ' -f2 | paste -s -d' ' -)" "$ids" ;;
    ++	test\ *) add "${g/ /-}" "$est" "BOXRUN_RUNNER='$off_mac' $boxrun KEEP_GOING=1 scripts/gate-test.sh $(tr '|' '\n' <<<"$ids" | cut -d' ' -f2 | paste -s -d' ' -)" "$ids" ;;
    + 	seeds)
    + 		i=0
    + 		awk -F'\t' '$2 == "seeds" { print $3 "\t" $1 }' "$t/run" | pack 2400 | while IFS=$'\t' read -r s b; do
    + 			i=$((i + 1))
    +-			add "seeds-$i" "$s" "BOXRUN_RUNNER='$off_mac' $dev_main/scripts/dev/boxrun.sh KEEP_GOING=1 scripts/seeds.sh $(tr '|' '\n' <<<"$b" | cut -d' ' -f3 | sort -u | paste -s -d' ' -)" "$b"
    ++			add "seeds-$i" "$s" "BOXRUN_RUNNER='$off_mac' $boxrun KEEP_GOING=1 scripts/seeds.sh $(tr '|' '\n' <<<"$b" | cut -d' ' -f3 | sort -u | paste -s -d' ' -)" "$b"
    + 		done ;;
    +-	conform\ *) add "${g/ /-}" "$est" "$dev_main/scripts/dev/boxrun.sh TLC_SECONDS=1200 scripts/conform-part.sh gate sweep ${g#* }" "$ids" ;;
    ++	conform\ *) add "${g/ /-}" "$est" "$boxrun TLC_SECONDS=1200 scripts/conform-part.sh gate sweep ${g#* }" "$ids" ;;
    + 	models) awk -F'\t' '$2 == "models" { print $3 / 4 "\t" $1 }' "$t/run" | model_runs ;;
    + 	esac
    + done < <(cut -f2 "$t/run" | awk '!seen[$0]++')

      ## scripts/dev/report.py ##
     @@ scripts/dev/report.py: def checklist(days, listing):
 4:  d1216aad !  4:  3fda144a pregate-run.sh: pregate ends on a cloud machine
    @@ Commit message
         Claude-Session: https://claude.ai/code/session_01K4Y79NaVqpXiFbgKCHZUFh

      ## scripts/dev/cloud-selftest.sh ##
    -@@ scripts/dev/cloud-selftest.sh: git checkout -qb cloud/secret; printf -- '-----BEGIN %s KEY-----\n' PRIVATE >k;
    - "$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor sends a private value" "$? $(git ls-remote origin refs/heads/cloud/secret)" "1 "
    - git checkout -q main; "$dev/cloud-push.sh" >"$T/out" 2>&1; check "nor another branch" $? 2
    +@@ scripts/dev/cloud-selftest.sh: git checkout -q main
    + git init -q -b main "$T/old"; git -C "$T/old" commit -q --allow-empty -m old; git -C "$T/old" fetch -q "$T/repo" cloud/lane; git -C "$T/old" worktree add -q --detach "$T/new" FETCH_HEAD
    + (export HOME=$T/home2 RS_DEV_STATE=$T/state3; "$T/new/scripts/dev/env.sh" >"$T/out"; "$HOME/.claude/bin/res" run --now --cpu 1 --mem 1 -- true); check "the ledger works where the main checkout has none" "$? $(grep -c '^machine.cloud=self 4 8' "$T/out")" "0 1"

     +# pregate.sh's end, its log kept.
     +mkdir "$T/pre"; printf 'lint\t1\ttrue\tlint\ntest-a\t1\techo "boxrun: local (x) at 1"\ttest ./a\n' >"$T/pre/runs"
 5:  1d792df9 =  5:  02df36ae scripts/dev: why a cloud machine's run waits, and why it works this way
 6:  f1ea836a =  6:  6fd737f5 ci-supply.py: --advice refuses on a cloud machine as the other tools do
 7:  82cb63a0 =  7:  3224b840 ci-supply.py: a cloud machine's hosted run may queue at GitHub
 8:  36a97d1e !  8:  f61ed7bb ghrun.sh: a try/ branch that a cloud session cannot delete is used again
    @@ scripts/dev/cloud-selftest.sh: rm "$T/conclusion"
     +git -C "$T/origin" config receive.denyDeletes true
     +"$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "or, as GitHub has it here, said to stay" "$? $(grep -c 'try/cloud-lane stays at GitHub' "$T/out")" "0 1"
     +"$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "and is used again" "$? $(git ls-remote origin 'refs/heads/try/*' | wc -l | tr -d ' ')" "0 1"
    - RUNNER=sys2 "$dev/tryrun.sh" true >"$T/out" 2>&1 </dev/null; check "no self-hosted runner" $? 2
    -
    - # A milestone's push.
    ++if command -v flock >/dev/null; then
    ++	rm -f "$T/state/runs/hosted-claims.json" "$T/dispatched"
    ++	BOXRUN_RUNNER=hosted flock "$T/state/runs/box-name-1" "$dev/boxrun.sh" true >"$T/out" 2>&1 </dev/null
    ++	check "a second hosted boxrun has a branch of its own" "$? $(cut -d' ' -f2 "$T/dispatched")" "0 try/cloud-lane-box-2"
    ++fi
    + git checkout -q --detach
    + who() { (export RS_DEV_STATE=$T/$1; . "$dev/env.sh"; dev_who); }
    + check "with no branch, two machines on one commit have two names" "$(for m in state state2 state; do who $m; done | sort -u | wc -l | tr -d ' ') $(who state | grep -c "^cloud-$(git rev-parse --short HEAD)-[0-9a-f]*$")" "2 1"

      ## scripts/dev/ghrun.sh ##
     @@
 9:  96745e20 !  9:  0cfaaa66 lane.py: cloud sessions' branches as lanes, and stacks that go both ways
    @@ Commit message
         fetch takes a session's cloud/<name> in as a lane at the session's own
         commits, without its report, which goes to the state folder. A second
         fetch adds what is new, also after the lane was rebased: commits are
    -    compared by patch, not by id. When both sides added commits it takes none.
    +    compared by patch, not by id, and counted, as a revert taken back is the like of
    +    a commit the lane had before. When both sides added commits it takes none. A
    +    report with commits after it is saved too, a commit that changes nothing is
    +    left out, and ready, ship and batch refuse a lane that holds a report.

         publish pushes a Mac lane as cloud/base-<lane> for a session to start on.
         A lane that changed gets a new name instead of a forced push, so a base
    @@ Commit message
         restack moves a lane after the one under it was changed. The table keeps
         what a lane stands on and at which commit, as its history alone cannot say
         so once the lower lane was amended; ship and batch refuse such old commits
    -    by that record. A review holds over the move if a range-diff is empty.
    +    by that record, also after a rebase by hand gave them new ids. A review holds over the move if a range-diff is empty.

         The commands are in lanecloud.py, as they are used apart from the rest. The
         set-up of the lane selftest moved to a file that both selftests source.
    @@ scripts/dev/README.md: goes to a hosted runner once there was no room for 30 s.
      | `lane.py` | whole | the table, `free` and `plan`, which know only this machine's state; what changes a lane or sends one refuses |
     -| `selftest.sh` | whole | leaves out `lane-selftest.sh` where git is older than 2.45, and says so |
     +| `selftest.sh` | whole | leaves out `batch-selftest.sh` where git is older than 2.45, and says so |
    - | `cloud-setup.sh`, `cloud-push.sh` | setup refuses; the push takes a `cloud/` branch anywhere | whole |
    + | `cloud-setup.sh`, `cloud-push.sh` | setup refuses; the push takes a `cloud/` branch anywhere, but `cloud/base-*` and `cloud/briefs` | whole |
    + | `../lint.sh` | whole | says `skipping the vulnerability check` in the middle of its log and passes where the environment's network does not allow `vuln.go.dev`; the gate runs it |
      | `../land.sh`, `land-after.sh`, `loops.sh`, `preempt-loop.sh`, `preempt.py`, `night-dispatch.sh`, `install.py`, `health.py`, `waits.py`, `opscheck.py`, `rs-ci.sh`, `rs-test.sh`, `../mac-runners.sh` | the coordinator's | refuse, and do nothing |
    -
     @@ scripts/dev/README.md: scripts/dev/lane.py plan                                       # which ready lan
      scripts/dev/lane.py ship bug12 --reviewed 4f2a91c              # one lane to the gate by hand
      scripts/dev/lane.py batch b1221a bug12:4f2a91c ui30:9c01d2e   # several reviewed lanes through one gate by hand; --dry shows the plan
    @@ scripts/dev/README.md: while nobody listened, and is then run again. While no li
     +
     +`fetch` makes the lane and its worktree at the session's commits. The session's last commit is `CLOUD-REPORT.md` alone: it never enters the
     +lane, its text goes to `cloud-disks.md` in the state folder, and its presence turns the stage to `review`. From there it is a lane like any other, for
    -+`ready`, `plan`, `ship` and `batch`. Another fetch adds the commits that are new, also on a lane that was rebased since. When the Mac added
    ++`ready`, `plan`, `ship` and `batch`, which refuse one that took the report in by hand. A report with commits after it is saved too, but the stage stays. Another fetch adds the commits that are new, also on a lane that was rebased since. When the Mac added
     +commits too, it takes none and lists both sides: pick the cloud's by hand and fetch again, or let the next session start from
     +`publish`. It refuses a branch that was rewritten, or holds a merge.
     +
    @@ scripts/dev/README.md: while nobody listened, and is then run again. While no li
     +`cloud/base-bug12-2`. A session starts there, on `gate/<name>` or on main, not on another session's branch, which moves and holds a report. Where
     +a session stacked two branches of its own, fetch the lower one first.
     +`fetch` records what its lane stands on; for a Mac lane built on another lane, `restack ui30 disks` does. After the lower lane was
    -+changed, the table says `STACK: ui30 stands on disks as it was at ...`, and `ship` and `batch` refuse the old commits. `restack
    ++changed, the table says `STACK: ui30 stands on disks as it was at ...`, and `ship` and `batch` refuse the old commits, also in a lane rebased by hand. `restack
     +ui30` then moves its own commits over, one lane at a time from the bottom up; a review holds when the move left them unchanged, which it checks. After a gate under
     +it failed: `restack ui30 main`, or the gate made anew. A session at work keeps the base it started from: restack after its fetch.
     +
    @@ scripts/dev/README.md: while nobody listened, and is then run again. While no li

      `scripts/dev/machines` is the one list of the machines and their GitHub runners: how each is reached, the cpu and memory our runs share there,

    + ## scripts/dev/cloud-selftest.sh ##
    +@@ scripts/dev/cloud-selftest.sh: dev/lane.py ship x --reviewed 1234567
    + dev/lane.py batch x y:1234567
    + dev/lane.py plan --go
    + dev/lane.py set x stage=review
    ++dev/lane.py fetch cloud/x
    ++dev/lane.py publish x
    ++dev/lane.py restack x
    + E2
    + check "and asks GitHub nothing" "$(cat "$T/calls")" ""
    + [ $fail = 0 ] && echo "cloud-selftest: ok"
    +
      ## scripts/dev/lane-selftest.sh ##
     @@
      # lane-selftest.sh: lane.py in a scratch checkout with an origin of its own and gh, ps, lsof, ssh, launchctl and the ledger stubbed: no request,
    @@ scripts/dev/lane.py: def copied(branch, sha):
          says nothing, as a rebase carries the commits of the lanes below too. A batch is never beneath: its commits are its members' picks, and a
     -    pick made in the second of its lane's own commit is that commit."""
     +    pick made in the second of its lane's own commit is that commit.
    -+    What the table says the lane stands on needs no such guess, and is told also after it was rebuilt without those commits."""
    ++    What the table says the lane stands on needs no such guess, and is told also after it was rebuilt without those commits. After
    ++    a rebase by hand the record still says which commits to look for, by their patch."""
          mine = lanes[name]["branch"]
    -+    on = stands(lanes[name])
    -+    if on and any(c[0] == "+" for c in must("cherry", base, on["at"]).splitlines()):
    ++    left, on = lanes[name].get("on"), stands(lanes[name])
    ++    unshipped = {c[2:] for c in must("cherry", base, left["at"]).splitlines() if c[0] == "+"} if left else set()
    ++    if on and unshipped:
     +        low = lanes.get(on["name"])
     +        yield on["name"] if low and ancestor(on["at"], f"refs/heads/{low['branch']}") else \
     +            f"{on['name']} as it was at {on['at'][:9]} (lane.py restack {name})"
    ++    elif unshipped and unshipped & {c[2:] for c in must("cherry", tip, left["at"]).splitlines() if c[0] == "-"}:
    ++        yield f"{left['name']} as it was at {left['at'][:9]}, rebased by hand (lane.py restack {name})"
          for n, l in lanes.items():
     +        if on and n == on["name"]:
     +            continue
    @@ scripts/dev/lane.py: def commit_id(reviewed):
          return full or stop(f"there is no commit {reviewed}")


    ++REPORT = "CLOUD-REPORT.md"  # a cloud session's, which never lands
     +CLOUD = "+refs/heads/cloud/*:refs/remotes/origin/cloud/*"
     +
     +
    @@ scripts/dev/lane.py: def commit_id(reviewed):
     +
      def fetch():
     -    must("fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main", "+refs/heads/gate/*:refs/remotes/origin/gate/*", timeout=180)
    -+    must("fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main", "+refs/heads/gate/*:refs/remotes/origin/gate/*", CLOUD, timeout=180)
    ++    all_ = "fetch", "-q", "origin", "+refs/heads/main:refs/remotes/origin/main", "+refs/heads/gate/*:refs/remotes/origin/gate/*", CLOUD
    ++    rc, out = run("git", *all_, timeout=180)
    ++    if "cannot lock ref" in out:
    ++        # A cloud/a deleted at GitHub is in the way of a new cloud/a/b. Pruned only then: a lane may stand on a base that is gone there.
    ++        must("fetch", "-q", "--prune", "origin", CLOUD, timeout=180)
    ++        rc, out = run("git", *all_, timeout=180)
    ++    if rc:
    ++        stop(f"git fetch failed: {out}")
    ++
    ++
    ++def no_report(name, files):
    ++    if REPORT in files:
    ++        stop(f"a commit of {name} holds {REPORT}, which never lands: take it out (git rebase -i), and lane.py fetch reads it from the cloud branch")


      def checked(name, tip, commits, unchecked):
    +     """checked stops for a lane whose commits change models/ while a configuration they affect has no pass, at tip, that the gate would skip
    +     on; not with a reason to go on unchecked, which the lane's note keeps."""
    +     files = files_of(commits)
    ++    no_report(name, files)
    +     if not gated_alone(files):
    +         return
    +     if unchecked:
     @@ scripts/dev/lane.py: def checked(name, tip, commits, unchecked):
      def ship(name, reviewed, on, pushed=None, unchecked=None):
          l = read()["lanes"].get(name) or stop(f"no lane {name}: lane.py set {name} stage=review")
    @@ scripts/dev/lane.py: def checked(name, tip, commits, unchecked):
          path = worktrees().get(l["branch"]) or stop(f"branch {l['branch']} is not checked out in any worktree")
          lock = open(f"{STATE}/runs/ship.lock", "a")
          try:
    +@@ scripts/dev/lane.py: def plan(name, reviewed, force, on, old_gate=None):
    +         if not cs:
    +             stop(f"{under} holds all of {n} already")
    +         files = files_of(cs)
    ++        no_report(n, files)
    +         if alone := gated_alone(files):
    +             stop(f"{n} changes {' '.join(alone[:4])}: a protocol lane gates alone, lane.py ship {n}")
    +         pkgs[n] = {p for p in map(package, files) if p}
     @@ scripts/dev/lane.py: def ready(name, reviewed, unchecked=None):
          fetch()
          if odd := same(full, tip, must("rev-parse", "origin/main")):
    @@ scripts/dev/lane.py: def main(a):
          elif a in (["watch"], ["watch", "--dry"]):
              watch(len(a) == 2)
          elif a == ["listen"]:
    +@@ scripts/dev/lane.py: if __name__ == "__main__":
    +         main(sys.argv[1:])
    +     finally:
    +         # session.sh names a lane's own session in WT_GUARD_OWNER; the coordinator has none.
    +-        if sys.argv[1:2] not in (["watch"], ["listen"]) and not os.environ.get("WT_GUARD_OWNER") and not opscheck.listening(STATE):
    ++        if sys.argv[1:2] not in (["watch"], ["listen"]) and not ENV.get("cloud") and not os.environ.get("WT_GUARD_OWNER") and not opscheck.listening(STATE):
    +             sys.stdout.flush()
    +             print("nobody listens to the watchdog: run lane.py listen in the background")

      ## scripts/dev/lanecloud-selftest.sh (new) ##
     @@
    @@ scripts/dev/lanecloud-selftest.sh (new)
     +k commit -q --amend -m "base.txt, reworded"; k reset -q --hard HEAD^; wrote base.txt two
     +stops "a conflict" 'the new commits of cloud/clash do not go on clash' fetch cloud/clash; [ -z "$(k status --porcelain)" ] || bad "the pick was left half done"
     +lane set clash stage=stopped
    ++# The like of a commit the lane had before is news: a revert taken back, and an indent, which a patch id does not see.
    ++session again origin/main; wrote internal/again/a.go "a b"; c revert --no-edit HEAD >/dev/null; c push -q origin HEAD; lane fetch cloud/again
    ++c revert --no-edit HEAD >/dev/null; wrote internal/again/a.go "a  b"; lane fetch cloud/again; wrote internal/again/a.go "a b"; lane fetch cloud/again
    ++[ "$(r log --format=%T main..again)" = "$(c log --format=%T origin/main..HEAD)" ] || bad "a commit like an earlier one was lost: $(log main..again)"
    ++lane fetch cloud/again; has "and none is taken twice" 'has nothing new'; lane set again stage=stopped
    ++# An empty commit does not stop a fetch. A report with commits after it is saved, and does not end the session.
    ++session late origin/main; wrote internal/late/a.go one; reports "a loss of data"; c commit -q --allow-empty -m empty; wrote internal/late/a.go two
    ++lane fetch cloud/late || bad "an empty commit stops a fetch"; [ "$(log main..late)" = "internal/late/a.go: two|internal/late/a.go: one|" ] || bad "late: $(log main..late)"
    ++has "the report is not the last commit" '^lane: its report is .*/cloud-late.md, commits after it: 2; its session is not done'; [ "$(cat "$T/state/cloud-late.md")" = "a loss of data" ] || bad "the report under later commits was not saved"
    ++lane; has "its session goes on" '^late +building '
    ++# A report picked by hand with the commits does not land, whichever way the lane goes.
    ++git -C "$T/repo/.claude/worktrees/late" cherry-pick origin/cloud/late~2 >/dev/null; lane set late stage=review; never='^lane: stopped: a commit of late holds CLOUD-REPORT.md, which never lands'
    ++lane ready late "$(tip late)" && bad "a lane with a report is ready"; has "ready" "$never"
    ++lane ship late --reviewed "$(tip late)" --on main && bad "a report went to the gate"; has "ship" "$never"
    ++lane batch bl "late:$(tip late)" --dry && bad "a report went in a batch"; has "batch" "$never"; lane set late stage=stopped
    ++# A cloud branch that is gone at GitHub is not in the way of one below its name.
    ++git -C "$T/origin.git" update-ref -d refs/heads/cloud/late; c update-ref -d refs/remotes/origin/cloud/late; c push -q origin HEAD:refs/heads/cloud/late/b
    ++lane fetch cloud/disks; hasnt "a branch below the name of one that is gone" 'git fetch failed'; [ -n "$(r rev-parse -q --verify refs/remotes/origin/cloud/late/b)" ] || bad "cloud/late/b was not fetched"
     +
     +# A session's second branch on its first, which went on since: the commits they share are the first's, wherever between its pushes the second left it.
     +session one origin/main; wrote internal/one/a.go one; c switch -q -c cloud/two; wrote internal/two/a.go one; c switch -q cloud/one; wrote internal/one/b.go one
     +lane fetch cloud/one; lane fetch cloud/two || bad "a branch on another session's was not fetched"; has "it stands on it" "^lane: it stands on one at $(c rev-parse cloud/two^ | cut -c1-9)$"
     +hasnt "the first's commits" 'internal/one'; lane restack two; [ "$(log "one..two")" = "internal/two/a.go: one|" ] || bad "two on one: $(log one..two)"
    ++c switch -q cloud/one; reports; c switch -q -c cloud/three; wrote internal/three/a.go one; lane fetch cloud/one
    ++lane fetch cloud/three; has "on the commit below the first's report" "^lane: it stands on one at $(tip one | cut -c1-9)$"; lane set three stage=stopped
     +lane set one stage=stopped; lane set two stage=stopped
     +
     +# A Mac lane, published for a session to start on: the private check first, never the same name for another commit.
    @@ scripts/dev/lanecloud-selftest.sh (new)
     +[ -z "$(git -C "$T/repo/.claude/worktrees/up" status --porcelain)" ] || bad "the rebase was left half done"
     +for n in low up top none disks; do lane set $n stage=stopped; done
     +
    ++# A restack can change a commit without a conflict: lines of the lower lane beside it. Its review is not of what it is now.
    ++branch under; change under internal/under/a.go "$(seq 9)"; lane set under stage=building
    ++branch over under; change over internal/under/a.go "$(seq 9 | sed s/5/five/)"; lane set over stage=review; lane restack over under
    ++change under internal/under/a.go "$(seq 9 | sed s/3/three/)"; reviewed=$(tip over); lane ready over "$reviewed"; lane restack over || bad "over was not restacked"
    ++has "the move is told" "^lane: the move changed what a review of ${reviewed:0:9} read"; lane set under stage=review; lane ready under "$(tip under)"
    ++lane plan; has "over is not ready" "^lane: over waits: at $(tip over | cut -c1-9) it is not what was ready at ${reviewed:0:9}"
    ++# Rebased by hand onto main, it carries the lower lane's commits along, also those that one changed since; made anew without them, it goes alone.
    ++echo post >"$T/repo/post3"; r add post3; r commit -qm post3; r push -q origin main; w over rebase -q main
    ++w under commit -q --amend -m "under, again"; echo x >>"$T/wt/under/internal/under/a.go"; w under commit -qa --amend --no-edit
    ++lane set over stage=review; lane ship over --reviewed "$(tip over)" --on main && bad "over took under's commits to the gate"
    ++has "whose they are" 'over holds commits of under as it was at .*, rebased by hand \(lane.py restack over\)'
    ++lane ready over "$(tip over)"; lane plan; has "nor by a plan" '^lane: over waits: it holds commits of under as it was at'
    ++w over reset -q --hard main; change over internal/over/a.go one; lane set over stage=review; lane ready over "$(tip over)"; lane plan; has "without them" '^  b[0-9]+[a-z] on main: over$'
    ++lane set under stage=stopped; lane set over stage=stopped
    ++
     +# A session on a gate: the lane goes on that gate, in a dry batch too; once the gate failed the table says so, and restack takes it off.
     +branch g; change g internal/g/a.go one; lane set g stage=review; lane ship g --reviewed "$(tip g)" --on main || bad "g did not ship"
     +runs 9 "$(tip g)" in_progress '' gate/g
    @@ scripts/dev/lanecloud.py (new)
     +fetch takes a session's cloud/<name> in as a lane, publish gives a session a lane to start on, restack moves a lane after the one under it changed.
     +A branch on origin is never forced or deleted: each publish that differs from the last has a name of its own."""
     +import re, subprocess
    ++from collections import Counter
     +
     +import lane
    -+from lane import ancestor, git, must, run, stop
    -+
    -+REPORT = "CLOUD-REPORT.md"
    ++from lane import REPORT, ancestor, git, must, run, stop
     +
     +
     +def subjects(commits):
    @@ scripts/dev/lanecloud.py (new)
     +
     +
     +def theirs(start, tip):
    -+    """theirs returns the commits after start up to tip, oldest first, without the reports, which never land."""
    ++    """theirs returns the commits after start up to tip, oldest first, without the reports, which never land, and those that change nothing, which no pick takes."""
     +    if merges := must("rev-list", "--merges", f"{start}..{tip}"):
     +        stop(f"the cloud branch holds a merge, which ship and batch refuse: {merges[:9]}")
     +    reports = must("log", "--format=%H", f"{start}..{tip}", "--", REPORT).split()
     +    if mixed := [c for c in reports if lane.files_of([c]) != {REPORT}]:
     +        stop(f"{mixed[0][:9]} changes {REPORT} beside other files, and the report never lands: have the session split it, on a branch of a new name")
    -+    return [c for c in must("rev-list", "--reverse", f"{start}..{tip}").split() if c not in reports]
    ++    return [c for c in must("rev-list", "--reverse", f"{start}..{tip}").split() if c not in reports and lane.files_of([c])]
     +
     +
     +def under(branch, tip, lanes):
    @@ scripts/dev/lanecloud.py (new)
     +        if not here:
     +            stop(f"branch {local} is gone: lane.py set {name} stage=stopped, or git branch {local} <its last commit>")
     +        cloud, own = lane.patch_ids(all_), lane.patch_ids(must("rev-list", "--reverse", f"origin/main..{here}").split())
    -+        new = [c for c in new if c in cloud and cloud[c] not in own.values()]
    ++        # One picked by hand is here already. The like of one fetched before is not, as when a revert is taken back: so count them.
    ++        spare = Counter(own.values()) - Counter(cloud.get(c) for c in all_ if c not in new)
    ++        picked = set()
    ++        for c in new:
    ++            if spare[cloud.get(c)]:
    ++                spare[cloud[c]] -= 1
    ++                picked.add(c)
    ++        new = [c for c in new if c not in picked]
     +        # What a rebase put under the lane is not its own: that starts at the first commit of the cloud's.
     +        mine = list(own)
     +        first = next((i for i, c in enumerate(mine) if own[c] in cloud.values()), 0)
    @@ scripts/dev/lanecloud.py (new)
     +                run("git", "worktree", "remove", path)
     +                run("git", "branch", "-D", local)
     +            stop(f"the new commits of {branch} do not go on {local}, which is as it was:\n{subjects(new)}\n{out}")
    -+    done = lane.files_of([tip]) == {REPORT}
    ++    said = must("log", "-1", "--diff-filter=AM", "--format=%H", f"{start}..{tip}", "--", REPORT)
    ++    done = said == tip
     +    report = branch.replace("/", "-") + ".md"
     +    pairs = {"branch": local, "cloud": branch, "fetched": {"at": tip, "from": start}, "reported": done}
     +    if on and on != "main":
     +        pairs["on"] = {"name": on, "at": start}
    -+    if done:
    ++    if said:
     +        with open(f"{lane.STATE}/{report}", "w") as f:
    -+            f.write(must("show", f"{tip}:{REPORT}") + "\n")
    ++            f.write(must("show", f"{said}:{REPORT}") + "\n")
     +    if new or not had:
     +        pairs |= {"stage": "review" if done else l["stage"] if l.get("stage") in ("building", "fixing") else "building",
     +                  "next": f"read {report}, then review" if done else "its cloud session works"}
    @@ scripts/dev/lanecloud.py (new)
     +    lane.change(name, pairs)
     +    print(f"lane: {name} is at {git('rev-parse', '--short=9', local, '--')}" + (f", new from {branch}:\n{subjects(new)}" if new else
     +          f": {branch} has nothing new") + (f"\nlane: it stands on {on} at {start[:9]}" if on else ""))
    -+    print(f"lane: its report is {lane.STATE}/{report}" if done else "lane: no report yet: its session is not done, so fetch again later")
    ++    after = f", commits after it: {must('rev-list', '--count', f'{said}..{tip}')}" if said and not done else ""
    ++    print((f"lane: its report is {lane.STATE}/{report}{after}" if said else "lane: no report yet") + ("" if done else "; its session is not done, so fetch again later"))
     +
     +
     +def publish(name):
10:  36e53683 ! 10:  d399446a lane selftest: the batches and the plan in a file of their own
    @@ scripts/dev/lane-selftest.sh: printf '#!/bin/bash\n[ "$1" = print ] || exit 0\nn
      [ $fail = 0 ] && echo "lane-selftest: ok"
      exit $fail

    + ## scripts/dev/lane-testbed.sh ##
    +@@ scripts/dev/lane-testbed.sh: mkdir -p "$T/bin" "$T/state/runs" "$T/state/lanes" "$T/home/.claude/bin" "$T/hom
    + export T HOME=$T/home RS_DEV_STATE=$T/state RS_DEV_HOSTS=$T/hosts GITHUB_REPOSITORY=o/r GIT_CONFIG_GLOBAL=/dev/null
    + export GIT_AUTHOR_NAME=x GIT_AUTHOR_EMAIL=x@x GIT_COMMITTER_NAME=x GIT_COMMITTER_EMAIL=x@x
    + : >"$T/hosts"
    ++export RS_DEV_CLOUD= # the Mac's tools, on any machine
    + export RS_DEV_MACHINES=$T/machines WT_GUARD_OWNER=x # a lane's session, which is not told that nobody listens
    + printf 'rs-ci vm 10 18 rs-mac=1 -\nrs-test vm 6 14 - -\nbox server 8 20 - -\n' >"$T/machines"
    + # shellcheck disable=SC2034 # the tests end by it
    +
      ## scripts/dev/selftest.sh ##
     @@ scripts/dev/selftest.sh: t=$(mktemp -d)
      trap 'rm -rf "$t"' EXIT
 -:  -------- > 11:  5123fc48 private-check.sh: a cloud machine refuses gmail addresses and the owner's home paths
 -:  -------- > 12:  037fac79 near.sh: the search leaves out what reads the trace, and a failed parse is no result
 -:  -------- > 13:  3618ec3a triage-test.sh: its commit on no branch has an author where git knows none
~~~~
