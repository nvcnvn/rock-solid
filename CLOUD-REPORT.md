READY: LAND from `base-batch1225f-6`, not from `-f` to `-f-4`. One FOLLOW-UP wants a fix soon: a new connection fails while the pool is full (finding 1).

# Review: late copies of a request, connections in order, and what a node shows after a truncate (#482, #509)

Reviewed: the last 12 commits of `base-batch1225f`. A note was in the mailbox: the base moved to `-f-3`. My commits are there now, on this branch, `cloud/review-batchf-b`
(`cloud/review-batchf` is the same on the old base). The 12 commits have the same patches on `-f-6`, but for two corrected tests. This branch holds tests of the review only, nothing to land.

**What stopped the first base, all fixed by you on `-f-6`:**
- `TestNoCommitRaisesTheNodesOwnTruncateOverALowerOne` and `TestALockHandsOverATruncatesSize` failed from the last commit on. They rested on the old size rule. Fixed on `-f-3`.
- `TestALossNotedByNobodyFailsTheMountsRuns` failed, before the 12 commits too: its scan from seed 9 caught nothing. Fixed on `-f-3`.
- `scripts/lint.sh` stopped on `-f-3`: `protocol-models.md` and `scheduler.go` were over their size limits. Fixed on `-f-5`; lint passes on `-f-6`.

## Findings

1. **FOLLOW-UP, run. A new connection fails at once when the sender's pool is full.** `internal/driver/tcp/driver.go:781` closes the dial if its hello finds no buffer. Before a7fc07b84 the hello
   and the messages behind it waited up to 8 s, as on a link that is up. Neither the commit nor `modularity.md` says that this changed, and `modularity.md` rejects closing at once (#22).
   - A pool full for a moment: the message is lost, with a `PeerLost`. Test: `TestReviewADialWhilePoolIsFullForAMomentKeepsItsMessage`.
   - A pool full of writes that wait for a recovery: the recovery's image never goes out, in 2,000 tries over 20 s, though it has a reserve of its own.
     Test: `TestReviewARecoverysImageGoesOutOnADialWithThePoolFull`. Both tests pass on the commit before the 12.
   - Why not BLOCKING: no data is lost, the machines send again, and the image goes out as soon as the peer dials (`TestReviewAPeersOwnDialLetsTheImageOutWithThePoolFull`).
   - A way out, not tried: a buffer for the hello that is not of the pool.
2. **FOLLOW-UP, run. A rule of the recall check is held by no recording now.** The rule: a settle's ask that a truncate overtook cuts nothing (`models/recall/trace_recall.tla:264`). The recording
   `cut-settle` and the plant `settleCuts` held it. With the rule turned round, the 6 recordings of seeds 0 to 39 that reach it all pass, and the scripted ones never reach it.
   - The code is still guarded, by `TestASettlesDrainKeepsTheWritesPastTheSize` and by `settleCuts` among the purge plants.
   - Replacement: `overtakenSettle` in `internal/fsclient/reviewbatchf_test.go`, which needs no truncate of the node's own. Its trace passes, the planted one is refused, and it catches the rule turned round.
3. **NIT, run on the daemon alone. A small write during the node's own truncate keeps the old claim.** The truncate stores 9,000, the node's writes reach 8,192, and a write of bytes 0 to 500 is
   acknowledged meanwhile. After another node's cut to 1,000 an open still shows 8,192. The design says such a write keeps the claim, but only one past the stored size needs to (`internal/fsclient/io.go:918`).
   - Linux keeps writes and truncates of one file apart, so I expect it only for a mapped page written back during an `fallocate`. That is from what I know of the kernel, not run.
   - Test: `TestReviewASmallWriteDuringTheOwnTruncateKeepsNoClaim`.
4. **NIT, run. A dial that is never answered ends after 8 s only if its frames overflow the queue.** With one small message it stays open as long as the peer's kernel answers keepalives, 100 s in the test, as
   before the change. `modularity.md:196` reads as if every such dial closed. Test: `TestReviewADialNeverHeardEndsWithOneSmallMessage`, which fails on the commit before the 12 too.

## The five points

1. **The last review's findings are fixed.** Its tests of `internal/fsclient` pass, but for the one on an entry nobody can decode (finding 2 there), which puts the entry in by hand;
   the base has fixes for #501, whose path I did not run. Its simulator test needs the link limit, so `TestLateCopiesBesideKeptRoomKeepTheContract` stands for it here.
   For finding 3's fix, 6,000 random orders of the node's writes (through and back), truncates, fallocates and fsyncs, with another node's cuts and late answers (`TestReviewOwnSizesUnderCutsInAnyOrder`):
   no size shown or committed below an acknowledged write, no lost mtime, no old size after another's cut. With the fix taken out, 801 of the 6,000 fail.
   - `guarantees.md` still does not say that a node shows its own uncommitted writes over another node's lower cut until its drain.
2. **`ErrForgotten`: no live call can meet it, read.** The mount takes held requests in order, resent ones first, and names no oldest while the kernel resends. So the mark never passes a call that still waits.
   Only a kernel that numbers out of order can cause it: the call then fails with `EIO` and does nothing (`TestAKernelThatNumbersOutOfOrderFailsOneCallAtMost`).
3. **Connections, run and read.** Two nodes dialling at once settle on one link. The acceptor's hello comes only after it read the dialer's, in the build before too, so the connection itself allows an upgrade node by
   node. The marks of #482 do not: replicas of the two builds differ and are halted, as `file-frontend-ops.md` says. Cost: one round trip per connection. The gap is finding 1.
4. **The held read is right, read; its test passes.** A copy (`copy_file_range`) goes the same way. An `fallocate` that looks past its lease is stopped at its transaction.
5. **The join.** `git range-diff` with `clientfix10-b`: besides finding 2, only `LinksFull` is gone from the late-copy test, as this base has no link limit. Put it back when that limit lands.

## Checks

Fresh seeds from **828446835**, drawn here. Three to five processes side by side, one CPU each. "f" is `base-batch1225f`; its code in these packages is that of `-f-3`.

| Check | On | Result |
| --- | --- | --- |
| `internal/driver/tcp`, `loop`, `sim`, `meta`, whole | f | PASSED, 3 s, 18 s, 30 s, 155 s |
| `internal/fsclient`, whole | f | FAILED: the three tests above; 2,398 s |
| `internal/fsclient`, whole | f-6 | PASSED, 1,057 s |
| 200 fresh seeds of each of the 27 seeded tests of `internal/fsclient`, and of the swarm run | f, the last ones f-3 | PASSED, 17,905 s |
| `scripts/fuse-review.sh kernel`, as root | f-3 | PASSED, 456 s, no test skipped |
| Recall and purge recordings, seeds 0 to 39 | f | all 498 PASSED, none refused, `recall-truncate-25-2` (#519) among them |
| The same, 10 fresh seeds | f-3 | all 131 PASSED |
| `scripts/conform.sh plants recall`, `plants purge` | f, f-3 | PASSED, 113 s, 853 s |
| models `replay` and `connect`, every ci and negative configuration | f-3 | PASSED, 43 s |
| model `recall`, the 24 configurations with a truncate | f-3 | PASSED, one TLC worker each; `ci-truncate-own` 1,605 s |
| model `purge`, the 4 ci with `ReadsOwnWrites` and the 2 negatives on reads | f-3 | PASSED; `ci-drain-held` 1,618 s |
| `scripts/pathcost.sh --check` recall and purge, `scripts/fault-cost.sh` | f-3 | PASSED, 17 s, 217 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` before the 12 commits | f-3 | FAILED at the file sizes |
| the same | f-6 | PASSED |

## Not checked

- The 67 recall configurations with no truncate and the other purge ones: the 12 commits change nothing they can reach. The gate runs them, as the spec files changed.
- `deep` configurations; `internal/node` beyond the swarm run, so not its four tests you name; `cmd/rock-solid` beyond its kernel tests.
- Finding 1 on a real cluster: how often a loop's pool is full to the last block as it dials.
