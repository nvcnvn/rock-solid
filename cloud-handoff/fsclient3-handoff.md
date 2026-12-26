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

# Round 2 (after $S/review-fsclient-2.txt), on 1232c6b8c
What the claim must be after a call that stores a size (tookLeft and the -1 steps). C is what the node claims as unstored; the claim noted when a build was made is
"noted", and writes counted later are added to it. A cut by another node ends an unstored write at its drain.

| Built | Landed | Answer | What the node knows | Claim after | Other: nothing, grew, wrote | Other: cut before the answer or the reread |
|---|---|---|---|---|---|---|
| once | it | own | it landed | noted | stat = max(file, C); fsync 0, all writes there | stat = the cut size at once; fsync 0; restart: fsync 0 |
| once | it | record | it landed | noted | same | same |
| twice | last | own | the last landed | noted | same | same |
| twice | last | record | was not known: the bug; now a stamp in the record tells | noted | same | same |
| twice | first | record | an earlier build landed; which writes it covered is not kept | all past the size read | same | stat may show the node's older write until the drain, fsync 0; a restart before the drain: a false EIO |
| twice | both | - | can't be: one replay ID, the later copy gets the record | - | - | - |
| any | neither | refused, or sent again | nothing landed | unchanged | built again, or as above | as above |
| any | any | none, ever | the call fails EIO (session lost) | whole claim kept | fsync decides | the drain decides |

Calls: write raising the allocation, copy, fallocate, zero range, truncate up (also with the mtime set back), utimes, fsync, close go through every row. Truncate down
and open O_TRUNC keep the file locked, so the drain and the purge wait and their first copy lands never. A CREATE makes a new file: no write of the node before it.
A plain write has no Txn; its size is stored by the calls above.

- Item 1 done: b04227a89. The record now tells the last build by a stamp (meta.FS.Stamp), so foreign() is true only for an earlier build. tookLeft unchanged.
  The table is claimtable_test.go: 1,476 orders; 18 failed at 1232c6b8c, 6 with the review's repair. What can't be told: (a) an earlier build landed: which writes it
  covered is not kept; (b) a write that ended while the call was under way: before or after a cut. Both keep the claim, so no synced write is lost.
- Item 2: b04227a89's message says what is true now.
- Item 3 (CREATE): tookLeft's carries does nothing there (n.since is read by no later step: garbage in it fails no test; the next build notes it anew). What matters is
  that the claim itself stays: TestAnOpenAnsweredByTheCutOfAnEarlierDaemonKeepsTheClaimOnWhatCameAfter, fails when the CREATE ends the claim.
- Item 4 (finding 3): not a fault of the daemon. The review's rv_two_test.go replaced the daemon and sent again a WRITE that was answered in the same step, which no
  kernel does; that copy ran after the fsync, so a stat rightly showed it. With settle() before the replacement both seeds pass, and 8,000 orders from 290417000 show no
  SIZE (the open fault of the docs 5 times, as before). Harness mended in $S/f3/rv_two_test.go.
- Item 5 (finding 2) done: bd1b95176. A failure recorded for an earlier build sends the call on under ID|1.
- Final checks on bd1b95176, all run, all pass: logs $S/f3/checks-bd1b95176/ (fsclient, meta, node, cmd, others, 27 seeded tests x 100 from 733400000, fault-cost, pathcost),
  $S/f3/conf-bd1b95176-*.txt (43 recall plants caught, recall and purge seeds 0-19), $S/f3/lint2.txt, $S/f3/ord-bd1b95176-*.txt (38,000 orders: no synced write lost,
  no wrong size, the open fault 14 times). Both reviews' tests pass on it. No spec changed in round 2.
- Left: the open fault of the docs (needs a decision); a stat too long until the drain, or a false EIO after a restart, where an earlier build landed and was cut.
