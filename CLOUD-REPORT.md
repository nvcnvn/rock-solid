# Review of the tools that run on the Mac and on cloud machines

Tip reviewed: 36e53683c, its part above d9dd7646d. **Verdict: FIX** (two blocking findings, each a few lines; `review/devmac/proposed.patch` has both, tried, not applied).
The repros are in `review/devmac/`. Each builds a scratch checkout with stubs, takes no argument and sends nothing out: `review/devmac/patchid.sh`.

## Blocking

1. **A later `lane.py fetch` drops a cloud commit without a word** when its patch equals one the lane has. `scripts/dev/lanecloud.py:74`. Run.
   A session commits A, reverts it (fetched), then takes the revert back: the third commit has A's patch id, so fetch says "has nothing new" and records the cloud's tip as fetched. No later fetch brings it.
   The same for an indent fetched and then taken back, as `git patch-id` ignores white space. The review then reads another tree than the session tested.
   Repro: `patchid.sh`, cases `again` and `indent` (LOST). Mode changes, renames, empty files and binaries come through.
   Fix: count the patches: a new commit is "there already" only if the lane has more copies of its patch than the commits fetched before account for. With the patch all 7 cases pass, and so do `both.sh` and `lanecloud-selftest.sh`.

2. **An upper lane rebased by hand ships the lower lane's commits, which its review did not read.** `scripts/dev/lane.py:395` (`stands`) and `:410` (`beneath`). Run.
   After `git rebase main` in the upper lane, the recorded commit is no ancestor any more, so the table's record is ignored; the guess that is left goes by commit ids and finds nothing. `ready`, `plan` and `ship` then take the lane, also when the lower one was amended since: its old version lands.
   Repro: `stack.sh` cases 2, 3 and 4 (SHIPPED alone). This is no regression: d9dd7646d does the same (`old-stack.sh`), but it had no record to go by, and the new comment says the record needs no guess. Yours to call MINOR if nobody rebases a stacked lane by hand.
   Fix: when the lane left the recorded commit, ask `git cherry` whether it holds that commit's patches, and refuse if so. With the patch cases 2 to 4 are refused, and 1, 6, 7 and 8 behave as before.

## Minor

3. **A report can land.** `ship`, `batch` and `ready` never look for `CLOUD-REPORT.md`. When both sides added commits, `fetch` says to pick the cloud's by hand; `git cherry-pick <old>..origin/cloud/x` takes the report too, the next fetch says "nothing new", and `ship` pushes it. `lanecloud.py:82`, `lane.py:515`. Run: `report.sh`, last case. Fix: refuse a lane that adds the file.
4. **From a worktree of an older main checkout the tools break on a cloud machine**, as in this review. `env.sh:77` links `~/.claude/bin/res` to the main checkout's `cloud-res.py`, which main does not have yet: `boxrun.sh` ends 127 and records it as a failed run, and `pregate.sh` plans with the main checkout's `boxrun.sh`. Run. In a clone whose main checkout is on this branch both work. Fix: link the script's own folder's copy, or say in the README to switch the main checkout.
5. **`cloud-push.sh` pushes to a published base or another session's branch.** After `git switch cloud/base-low`, which git makes from origin's, a commit and a push move `cloud/base-low`, "a branch that never moves". `cloud-push.sh:11`. Run: `writes.sh names`. It is a fast-forward, so no commit is lost. Fix: refuse `cloud/base-*` and `cloud/briefs`.
6. **Two machines on one detached commit share a try branch**, `try/cloud-<sha>` (`env.sh:49`), which is also the workflow's concurrency group (`try.yml:34`, cancel-in-progress): the second `tryrun.sh` cancels the first's run. Two reviewers of one tip are such a pair. Names run (`writes.sh names`), the cancel read. Fix: add the session's or machine's id when HEAD is detached.
7. **On a cloud machine the private check passes a gmail address**, as author or in text, and home paths: without `dev-hosts` those rules are off (`scripts/private-check.sh`), and a cloud machine never has that file. Run: `cloudmail.sh`. Fix: apply these two always, or when `dev_cloud` is set.
8. **An empty commit above a report in the middle stops `fetch` for good**: the pick is "now empty". `lanecloud.py:93`. Run: `report.sh`, first case. The lane stays as it was. Fix: `--allow-empty`, or leave out commits that change nothing.
9. **A report with a commit after it is not saved or mentioned**: "no report yet". `lanecloud.py:101`. Run: `report.sh`, case 3. If it told of lost data, nobody reads it. Fix: save the newest report wherever it stands, and say commits follow it.
10. **A cloud branch deleted at GitHub, then one named below it (`cloud/a`, then `cloud/a/b`), stops every fetch**, so `ship` of a lane with no cloud session too, until a prune. `lane.py:491`, as `CLOUD` is now part of it. Run: `names.sh`. git's message names the remedy. Fix: `--prune` for `cloud/`.
11. Texts. `docs/tech-debts.md:9` names `lane-selftest.sh` as skipped; it is `batch-selftest.sh`. Line 10 says no mirror in reach has a newer git: archive.ubuntu.com has plucky's 2.48.1, which runs on 24.04, and the batch test passes with it. Run.
12. `lanecloud-selftest.sh` run alone on a cloud machine fails with a page of refusals, as only `selftest.sh` sets `RS_DEV_CLOUD=` (run); `lane-` and `batch-selftest.sh` share its testbed (read). Fix: set it in `lane-testbed.sh`. The table there also ends with "run lane.py listen", which that machine refuses (run).
13. **Lint's vulnerability check does not run on a cloud machine**: `vuln.go.dev` is outside this environment's network, lint says "skipping" in the middle of its log and ends "every check passed". The README's table does not say so. Run. Fix: allow that host in the environment, or add the line to the table. The gate does run it.

## The questions

1. **Setup**: `cloud-setup.sh` took 49 s from nothing (modules and build 28, pinned tools 21, packages 13) and 5 s again; every step passed. Missing: finding 4. The README says a session may start on `gate/<name>`, but setup fetches only main and `cloud/`.
2. **Writes**: with a stub `gh` and a scratch origin, `tryrun.sh`, `deeprun.sh` and `boxrun.sh` pushed only `try/` branches, `cloud-push.sh` only `cloud/`, never forced; a `TRY_SUFFIX` with `../../gate/` is refused; `land.sh`, `land-after.sh`, `cancel.sh` on another's run, `preempt.py`, `night-dispatch.sh`, `rs-ci.sh` and the changing commands of `lane.py` refuse and send nothing. Exceptions: findings 5 and 6. The tools are the only guard I could see: GitHub reports no protection and no rule on main. Whether the session's git proxy would refuse a bare `git push` to main I did not try.
3. **Commits**: fetched twice, after more commits, after a rebase on the Mac (twice), with a report between, and a second branch from the middle of the first: every commit there once and in order, by `patch-id --verbatim` (`both.sh`, `two.sh`). Both sides with commits: refused, nothing changed. Lost: finding 1. Landing unread: findings 2 and 3. A second branch fetched before the first counts the shared commits as its own, as the README's "fetch the lower one first" implies; the output lists them.
4. **Secrets**: `publish` refused a host, a private word a later commit removed, one in a message, a gmail author and a key's name in a file name, and pushed nothing (`secret.sh`). An uncommitted file does not go along. What reaches a cloud machine is the published branch and the brief; no tool copies `dev-hosts`, keys or the table there.
5. **Undone lines** (`undo.py`, ten instead of five; against `lanecloud-` and `cloud-selftest.sh`; `lane.py:398` also against `lane-` and `batch-`, `boxrun.sh:424` against `boxrun-` and `ghrun-selftest.sh`):

   | Line undone | Test that fails |
   | --- | --- |
   | `lanecloud.py:74`, a commit picked by hand is no news | lanecloud: "commits picked by hand stop a fetch" |
   | `lane.py:411`, `beneath` goes by the record | lanecloud: "up went without low" and 3 more |
   | `lanecloud.py:169`, `same` with the old base | lanecloud: "its review holds" |
   | `cloud-push.sh:15`, the private check | cloud: "nor sends a private value" |
   | `ci-supply.py`, 3 jobs a machine | cloud: "10 asks get 3 hosted jobs" and 2 more |
   | `lanecloud.py:171`, ready only if the move changed nothing | **none** |
   | `lane.py:398`, the lane left what it stood on | **none** |
   | `machines.py:12`, `fetch`, `publish`, `restack` refused in the cloud | **none** |
   | `boxrun.sh:424`, each hosted run its own branch name | **none** |
   | `lanecloud.py:45`, a base that ends in a report | **none** |

   The first of the untested ones matters most: a restack that changed a reviewed commit would leave the lane ready.
6. **Lanes with no cloud session**: the `lane-selftest.sh` of d9dd7646d, batches included, passes on the new tools (220 s, git 2.48.1). Finding 10 is the one new way such a lane can be stopped.

`beneath()` and its comment, by `stack.sh`: right for a lower lane amended, rebuilt shorter, or moved with `--update-refs`, and for an upper lane amended or restacked; wrong for an upper lane rebased by hand (finding 2).

## Checks

All on this machine (4 CPUs), several at once, so the times are upper bounds.

- `scripts/lint.sh` at 36e53683c: passed, 416 s, but for the vulnerability check (13). It ran `dev/selftest.sh`, `land-test`, `plants-test`, `gate-branch-test`, `sweep-test` and `seeds-full-due-test`.
- `scripts/dev/selftest.sh`: passed, 146 s, without `batch-selftest.sh`, which passed by itself with git 2.48.1, 108 s.
- `scripts/`: `conform-test` 10 s, `dep-paths-test` 11 s, `fault-cost-test` 11 s, `home-cluster-test` 21 s, `model-gate-test` 45 s, `private-check-test` 4 s, `sizes-test` 67 s, `sqlite-test` 2 s, `workflow-scripts-test` 3 s: passed.
- `scripts/triage-test.sh`: **failed**, 116 s, "its near search, from before the first state breaking it": 0 counterexamples found. It fails the same way at d9dd7646d, and this branch changes nothing it reads. For whoever owns the nightly.
- `scripts/posix-selftest.sh`: **failed**, 260 s, with no FAIL line; its log says "System has not been booted with systemd" and "Terminated" at each suite. The branch does not touch it. I take it for this machine's lack of systemd, and did not prove that.
- `pregate.sh` from a clone on this branch, hosted kept out: lint and `./tools/sweep` ran here, both ok, 416 s; the second waited for the first in the ledger, as it should.

## Not checked

- The real Mac: launchd, macOS's bash and git, `res`, the watchdog's notification.
- GitHub itself: no run was started, no `try/` branch pushed; `gh` was a stub in every test of a write.
- Whether Remote Control of a Mac session sets `CLAUDE_CODE_REMOTE`; `env.sh` says it does not.
- `scripts/k8s-pods-test.sh` and `k8s-restart-test.sh`, which need the k3s cluster, and `gate-test.sh`, which is the gate's test run and no selftest.
