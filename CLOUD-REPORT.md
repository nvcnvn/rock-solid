READY: review of cloud/base-batch1224d, its last seven commits. Verdict: LAND, but this exact tip fails its gate at recall-truncate-18, a gap of the trace check.

No mailbox note was found, at any look. Nothing was fixed. Findings 1 to 3 have failing tests in `internal/fsclient/review_batchd_test.go`, and fail on cloud/base-batch1224e-4 too.
No answer with mode 0 and no loss told to nobody was found.

# Findings

1. **MAJOR, older than the change, and the change's text says otherwise: a CREATE or MKNOD can still hide another node's close, though the LOOKUP that brought it was answered already** (run; the same on base-batch1224c).
   `madeEntry` looks for a LOOKUP that still waits. When it was answered before the daemon heard of the call's Txn, `create` (`ns.go`, case -1) puts its own size 0 over the
   attributes held and answers with them for 1 s. `TestReviewAMakersAnswerHidesNoCloseALookupBroughtAlready`, both cases.
   - **It can lose data** (read in fs/fuse of 6.18.1 and `append.go`): an `O_APPEND` write under no lock goes to the size the kernel holds, 0 here, so over the other node's closed bytes. The same holds
     for the half known open. The message of fab9d1b3 says "No data is lost"; correct it. It is rare: another node must rename and close the file while the store's answer is on its way.
   - Fix, tried, no round trip: in case -1 `bring` only if `!m.passed(n, &o.attr)`, give `madeEntry` `shown(n)`, and in `createRegistered` call `took` always, not only if `there`. The registration has read the fresh size and drops it.
     This test and the package's create, mknod, mkdir and symlink tests pass with it. No seeds were run over it.
2. **MINOR: a told handle is told again after two restarts** (run). fsync of A fails; restart, restart; fsync of A fails again. After the first restart A is handed on as `Wrote`, since `n.wrote` is set for B's sake, and
   that clears `heard`. A false error, never a missed one, but the message of 88ff8594 and `lost-writes.md` promise it away. `TestReviewAToldHandleIsNotToldAgainAfterTwoRestarts`.
   Fix, tried: in `Handles`, no `Wrote` while `n.heard` and another handle of the file is still Lost, which carries the claim. The random runs then find none in 15,000, nor at the eight failing seeds tried.
3. **MINOR: a loss a release counted is counted again by the successor** (run), when the daemon dies before that release's own commit is answered. Only the count of lost files is wrong. `TestReviewALossCountedAtAReleaseIsNotCountedAgainAfterARestart`.
4. **MINOR, a test gap: the simulated kernel is kinder than Linux.** `Create` (`internal/sim/fusenames.go:80`) and `Recreate` (`fusesetattr.go:46`) drop an old CREATE's attributes by their version; Linux passes 0 and
   takes them always (`fuse_create_open`, read). So no seed can show finding 1. With 0 in both, 150 seeds of each of five runs still pass (run): the order is rare. Worth the two-line change.

# What blocks a gate

- **recall-truncate-18 finds no step for line 290** (run twice, the same). It is the second shape of review-client8, the stale claim: a node wrote below its size while the commit of that size was in flight, another node cuts, then it cuts,
  naming 77 regions where the spec holds 40. With 40 in that line the whole trace passes (run). Both scripts of that review are still refused, here and on the base. The histories moved: seed 19 passes now, 18 does not; on the base 18 passes.
  On base-batch1224e-4 seeds 18 and 19 pass, but the check has the same gap, so the next change of histories can hit it again. Replay: `RUN=TestConformRecallTruncate SEED=18 scripts/conform.sh`.
- **One of 1,000 truncate seeds fails, by a too strict check of the run, not by the client** (run, traced). Seed 215168123 passes on the base and fails from f4eb603d on, which moves its history. Node 1 commits size 19352 and
  dies; node 2, whose write lies under that size, dies 1.9 ms later; then the commit lands and shows node 2's bytes. `freeing-space.md` allows that ("A client that dies may leave bytes under another's mark"). `covers` (`truncrun_test.go`)
  counts such a commit only if its daemon died at the same moment as the writer's. With `x.died != 0 && x.died <= w.died` there the seed passes (run). Replay: `go test ./internal/fsclient -run '^TestTheTruncateRunKeepsItsInvariants$' -seed 215168123`.

# By question

**1. `tookShown`, `showable`: held.** `TestReviewAttributeAnswersInAnyOrder` draws chmod, truncate, link and `O_TRUNC` creates beside stats and LOOKUPs, with the store's answers in any order, failed second reads, closes on another node,
lapses, new sessions, restarts, a release and failovers of the owner. 60,000 fresh runs and 9,000 more: no mode 0, no hidden close but the documented ones, nothing unanswered. It draws no WRITE and no file replaced under its name; for those (read):
- Replaced: the call goes on with the inode it began with, which is what a call raced by a rename may do.
- Truncate: the kernel sends no write of the file until the answer (inode lock), a queued commit or drain finds the cut done, and `resizes` changes only the order of the replies.

**2. `node.heard`: nothing untold.** `TestReviewEveryLossOfAFreedFileIsToldOnce` draws writes, fsyncs, closes, restarts, fences, refused flushes (`ENOSPC`), later opens and the last close, writing through or back. 30,000 fresh runs and 28,000 more: none untold; 25 told twice, the 12 of them read all as in finding 2.
The same test on the base finds a loss untold in 69 of 300 runs, so it does see them. `sync` sends an FSYNC per file and has no case of its own.

**3. `madeEntry`, `landedEntry`.** `landedEntry` held. How common the open half is, counted over 160 seeds in all of the mounts, truncate and two adoption runs: of 68,059 files made, 19% were answered beside a LOOKUP that had not read its name, so
dropping the timeout there costs what the author says. 1,024 LOOKUPs found a file whose maker was answered after they were sent, 29 of them (0.04% of the files) at another size. Real mounts see fewer: `open(O_CREAT)` holds the directory's
lock, which the LOOKUP of a new name there waits for (`fs/namei.c`, read). What remains is a name the kernel already holds, as when the other node writes a file and renames it over an old one, or one in another directory. Creates and opens alone, with no rename, do not meet it.
**The way proposed does not fully hold** (read): `fuse_reverse_inval_inode` returns ENOENT while the kernel has no such inode. When the CREATE's thread has not run yet, the notice does nothing, the LOOKUP fills the inode, and the CREATE's size 0 lands
over it for 1 s. It narrows the window from a round trip to a thread's wake-up. Sending the notice again before the answer to the OPEN that follows would narrow it further. Finding 1 needs neither.

**4. The join: held.** `FileShown` and `FileGapSettled` have numbers and kinds of their own, `shown` counts in `TMaxLapses`, and `losses.go` has one order of telling. A trace kept from an older build reads wrong, as `FileShown` came in before `FileGapSettled`; append it instead if traces are ever kept.
`Relayed` is a matter of the epoch model alone; nothing of this change touches it (read).

# Checks (4 CPUs, several at once; first fresh seed 215167699)

| Check | Result |
| --- | --- |
| 1,000 fresh seeds: mounts, lapse | pass, 2,710 s and 1,987 s |
| 1,000 fresh seeds: truncate | 999 pass, 1,913 s; 215168123 above |
| 1,000 fresh seeds: adoption | pass, 1729 s |
| Recall traces, seeds 0 to 39 of the truncate run and 0 to 19 of the mixed one, and the scripted ones | all pass but recall-truncate-18 |
| `conform.sh plants recall` | every plant caught, `lapsedAttrs` too |
| `internal/trace`, `internal/sim`, `tools/` | pass, 95 s |
| `lint.sh`, `MODEL_GATE_BASE` at base-batch1224c | every check passes, 280 s |

19 mutations of the new rules, against 18 test files of the package: 16 caught. The three that no test noticed:
- `showable` lets a CREATE go of its file too: a real bug, as a RELEASE then ends the open it registered. `TestReviewACreateReadingItsAttributesAgainKeepsItsOpen` (`review_batchd_open_test.go`) catches it and passes here; take it.
- `tookShown` puts the call's own attributes back even over newer ones. It matters only when the second read failed, and that answer has no timeout.
- `commitLost` counts a loss heard already: hidden, as a file counts once until the mount logs its losses.

# Not checked

- Nothing ran on a real kernel; what is said of it is read in 6.18.1. The whole of `internal/fsclient`, `node` and `meta`, and `pathcost.sh` and `fault-cost.sh`, were not run, as the brief does not ask for them.
- The purge traces and plants. The runs' variants (copying, writing back, closing silently) over fresh seeds.
