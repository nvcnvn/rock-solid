# Fix: a read misses a closed write after a daemon's restart (#505), and calls that never end (#518)
Read briefs/common.md on origin/cloud/briefs first (`git show origin/cloud/briefs:briefs/common.md`): it holds the rules for every session. Your NAME is adoptbugs.
Two failures of the mounts' adoption run on main at b271999dd92a. The label "not-reproduced" on both is wrong: triage dropped `-seeds.first`, by which a run draws as well. Replayed on the Mac with it, both fail every time:
```
git worktree add --detach ../replay b271999dd92af6135d336f644d1afc15e4862b9f && cd ../replay
go test ./internal/fsclient -run '^TestTheMountsAdoptionRunKeepsItsInvariantsCopying$' -seed 644245099328 -seeds.first=644245099200
go test ./internal/fsclient -run '^TestTheMountsAdoptionRunKeepsItsInvariantsClosingSilently$' -seed 162086433424 -seeds.first=162086433300
```
#505: a mapped read in a handle opened after another handle's close got zeros where that close had committed bytes (wrong data, if it is the product's fault). #518: four system calls of clients 112 to 115 still unanswered after the quiet period (a hang). On later code (cloud/base-client8, cloud/base-wait14) both seeds pass, but a seed draws other events on other code, so that says nothing.
1. For each: the cause, from the events of the failing run, at b271999dd. Is it the product's or the run's own check?
2. Does the cause still stand on `cloud/base-sync15` (the top of the changes that wait to land)? Several there may cure it: the client's attribute answers (#477 #478 #504, on cloud/base-client8), the late copies of requests (#482 #509, on cloud/base-client10), the ends of drains (#503). Show it with a scripted test, by the rules of `.claude/skills/seed-bug/SKILL.md`: a valid state and event sequence in, the invariant checked on the state out. If a waiting change cures it, name the commit, and give the test alone.
3. If it still stands: fix it. Read what `scripts/model-gate.sh for <file>` lists first; a missing step or rule of a protocol goes into the model first. #505 and #518 in commits of their own, each with its test before the fix.
4. After it: 1,000 fresh seeds of every adoption run (TestTheMountsAdoptionRun...), 300 of each other mounts run.
Branch: cloud/adoptbugs, from cloud/base-sync15. CHECKS: the packages you touch and their dependents whole; recall conformance seeds 0 to 39 if internal/fsclient changes; scripts/lint.sh with MODEL_GATE_BASE at origin/cloud/base-sync15 (its gofmt slip in internal/chunkstore/pool_room_test.go is known: format it in your tree, don't commit it).
REPORT: READY first; per issue: the cause in plain words, what a user would have seen, whether it stands on main, what cures it.
