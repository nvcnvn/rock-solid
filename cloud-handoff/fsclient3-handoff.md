# fsclient, fix round: handoff
Worktree $S/fsclient, branch wip/fsclient, on 9c0266902.
- Item 1 done: 441e17d01. foreign() goes by o.rebuilt (a copy of an earlier build is out); tookLeft keeps every claim past the size read. A
  truncate UP lost a write too, not in the review. Table in recordlatesize_test.go. Scripted fsclient tests pass (run).
  Helper: $S/f3/mut.sh (mutants by overlay), $S/f3/scripted.sh <tag> (scripted suite and random orders from a snapshot).
- Item 4 done: 115fd15f3 (docs).
- Item 2 done: b2616ebbd. Trace spec: field after, TimesOnly, MovesCtime. The review's trace_fix still passed two bad runs (synced write; refused commit in between).
  Store asked in latelanding_test.go. Plants in conformlate_test.go; cutsAfterOwnTruncate dropped (finding 6). recall.tla unchanged: no ci TLC run due.
- Item 3 done: 1232c6b8c. tookLeft is one rule now: n.carries(size read).
- Random orders of the review on item 1: no synced write lost in 40,000. The open fault (item 4) shows as before: seeds 881700000+5000 with crashes 8 at 9c0266902 and the same 8 at 441e17d01; 551200000+20000 (crash) 7, the review had 9 at 9c0266902; 881600000+5000 (death) 1; two other sets of 5,000: 0.
- Final checks on 1232c6b8c, all run, all pass (logs $S/f3/checks-1232c6b8c/): fsclient whole, node, cmd/rock-solid, frontend/fuse, driver/tcp, trace, recalldata, vet;
  27 fsclient seeded tests x 100 seeds from 664100000; fault-cost; pathcost --check recall purge. Lint with MODEL_GATE_BASE=05fb4e19f: $S/f3/lint.txt.
  Recall and purge conformance, scripted and seeds 0-19, and every recall plant: $S/f3/conf-c2-*.txt (tree of 1232c6b8c). The review's tests: $S/f3/tip-rv.txt.
  Review's random orders on the tip, 35,000: no synced write lost, the open fault 8 times ($S/f3/ord-tip-*.txt).
- Left: the open fault of item 4 (needs a decision); a raise whose answer comes from a record while another node's cut lands before the reread still shows the old size
  until that cut's drain (read); a rename built again and answered by an earlier copy's failure was not looked at. Models' ci/deep runs not run: no spec but trace_recall.tla changed.
