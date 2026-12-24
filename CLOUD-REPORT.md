READY: review of base-client10 is done. #482: LAND. #509: LAND. No blocking finding in either; 5 MINOR ones, and one fault of the base that stops lint.

# Review: #482 (a late second copy of a request) and #509 (cut bytes shown after a truncate)

Reviewed: `origin/cloud/base-client8..origin/cloud/base-client10` (d25b7ca9). No note was in the mailbox. This branch holds only failing tests that show the
findings, for nobody to land: `internal/fsclient/reviewclient10_test.go`, `reviewclient10claim_test.go` and `internal/sim/reviewclient10_test.go`.

**Before the gate:** `internal/chunkstore/pool_room_test.go:61` is not gofmt-clean, so `scripts/lint.sh` stops there. It is the base's (59d36407), not this change's.
With that one line formatted, lint passes.

## #509: LAND

The rule holds. No read of a cut byte was found.
- **Random orders, run:** two nodes' cuts, writes, chmods, opens and purges, with the look at the entry answered late, writing through and back
  (`TestReviewReadsUnderCutsInAnyOrder`). 900 seeds show no cut byte. With the look left out, about half of them do.
- **`m.unpurged(n)` and `n.lowered`, read:** every way a node takes another's attributes, and its own cut, moves the machine's sequence first. So a look sent earlier
  never counts as later. A merge of a settle and a cut counts as a cut (`Purge.Merge`), and a settle is put only with no entry there.
- **Read only:** direct reads, mmap and readahead come as the same READ; `copy_file_range` reads through the same function; an adopted daemon starts with no claim past the
  size; a read held over a lapse fetches the attributes again.

**Waits (point 2), run (`TestReviewWhatALookCosts`).** Yes, a read now waits for the metadata shard where it did not. The state: the node has uncommitted writes past
the stored size, the read reaches past that size, and another node changed the file since the node last found no entry.
- After a chmod or a write of another node: one look, then none.
- While an entry is pending, a settle's too: one look for **every** READ, 10 for 10, until the purge ran. A down disk can make that long.
- With the shard away such a read waits as long as any metadata read does, though its disks answer. I read this in the code and did not run it with a shard down.

### Findings

1. **MINOR, run. A read can be kept waiting without end.** `internal/fsclient/io.go:519` asks again whenever the node took newer attributes during the look. If another
   node keeps changing the file and a process here keeps asking its attributes, that happens each time: after 200 answers the READ had still not gone to the disks. Without
   the look it goes at once. `freeing-space.md` rejects this very wait for a commit, as it starves. It takes a change in every round trip, so expect delays, rarely a hang.
   - Test: `TestReviewAReadPastTheSizeEndsWhileAnotherNodeKeepsChangingTheFile`.
   - Fix: look once per READ (`if o.purgeAt == 0`). A cut that comes after the look overlaps the READ, so either answer is right. With that change this test, the
     change's cut tests I reran and 600 more random seeds pass.
   - **No test guards the second half of that condition:** taking it out fails none of the change's tests.
2. **MINOR, run. Beside the entry of #501 a node no longer reads its own write.** #501, still open, leaves an entry nobody can decode. `io.go:526` takes it for a cut, so
   READs of bytes this node acknowledged end short, with no error, for as long as the entry stays. Before, they were read.
   - Test: `TestReviewANodeReadsItsOwnWriteBesideASettleOfNothing`. It puts the entry there by hand; I did not run the path to it.
   - Fix: fix #501, or go by the entry's settle mark when the rest does not decode.
3. **MINOR, run, the base's.** A node's own truncate leaves its claim at the size it cut to (`internal/fsclient/ns.go:578`), though that size is committed. After a lower cut by
   another node it shows the old size again until the drain. On the base a read there gives 5,000 bytes past the cut; **#509 stops that**, and only the size is wrong now.
   - Test: `TestReviewANodesOwnTruncateEndsItsClaim`. Fix: end the claim when the node's own cut commits a size at or below it.

## #482: LAND

No live request that is refused was found, by reading and in the runs, which check for it.
- **Order:** a request the daemon waits for is in hand and holds the oldest down. A pass writes its replies before its messages go out, so a crash cannot lose an
  answer whose record a later request already dropped.
- **Restore:** the control plane stays and never hands out a session number again, so a restored mark meets no new session.
- **Two mounts of one session:** a process mounts once, so there are none.
- **Request 0:** the export's check, the restore and the purger read no replay key, and the comparison of replicas sees the same mark on each.
- **Upgrade:** as the message says, a replica of the build before is halted beside this one, so a test cluster needs all nodes stopped.
- **A shard that moves:** I found no code that moves a slot between groups. A new voter gets the mark with the snapshot.

### Findings

4. **MINOR, run, test code only. A "late" copy can arrive before the message it copies** (`sendLate`, `internal/sim/network.go`). The sender then hears the answer and frees a buffer
   that is still on its way. With the base's link limit the simulator panics (stale buffer handle); without it, it can report a broken driver contract that is not one.
   The late-copy run of `internal/fsclient` can hit it only rarely, and 300 seeds did not.
   - Test: `TestReviewLateCopiesBesideTheLinkLimitAndKeptRoom`. It passes with `NOLATE=1`, which leaves the copies out.
   - Fix: hold a copy back in `head` until its original has arrived or is lost. With that, 400 seeds pass, 3,268 links broken at the limit among them. Moving only its time
     after the original's is not enough.
5. **MINOR, run.** `TestALateCopyArrivesPastItsConnectionAndLaterMessages` still passes when a late copy keeps its place in the order (the `it.late` case of `head` taken out).

## New tests: the guarded line changed

29 changes, each run against the tests of its part. 27 were caught; the two that were not are in findings 1 and 5. Not tried: the excuse of the mixed run
(`TestAWriteIsExcusedForAFailedUnlockOnlyWhileTheDaemonRefusesChanges`), `TestAWriteSentAgainOverACutIsKeptAndShowsNoCutBytes`, which failed for none of the changes, and
`TestALateCopyOfALockIsHeldUntilTheSessionsNextLockOfTheFile`, which records what is left as it is.

## Checks, on d25b7ca9

Fresh seeds start at **40135058**, drawn here. Four processes side by side; times are of each process.

| Check | Result |
| --- | --- |
| `internal/driver/tcp`, `sim`, `meta`, whole | PASSED, 4 s, 23 s, 134 s |
| `internal/fsclient`, `internal/node`, whole | PASSED, 1,420 s and 1,706 s, in 6 parts each |
| 300 fresh seeds of each of the 47 seeded tests of `internal/fsclient` (27) and `internal/meta` (20) | PASSED |
| `scripts/fuse-review.sh kernel`, as root on `/dev/fuse` | PASSED, 487 s, no test skipped |
| models `replay` (6) and `connect` (3), every ci and negative configuration | PASSED, 43 s and 8 s |
| model `purge`, 35 ci and 42 negative configurations | PASSED; one TLC worker each, so the times say nothing of the budgets |
| Purge traces, seeds 0 to 39 and 40 fresh | 320 PASSED |
| Recall traces, 40 fresh seeds | 320 PASSED |
| Recall traces, seeds 0 to 39 | 2 FAILED, below; the rest PASSED |
| `scripts/conform.sh plants recall`, `plants purge` | PASSED, 55 s and 1,020 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at base-client8 | FAILED at the base's gofmt line; PASSED with it formatted, 764 s |
| `scripts/pathcost.sh --check purge`, `scripts/fault-cost.sh` | PASSED, 13 s and 241 s |

**The two recall traces.** Neither is a fault of this change, but the nightly run over these seeds will show them. `models/recall` is not changed here.
- `recall-truncate-19-3`, no step for line 169: finding 3. base-client8 fails at the same step in its own trace `19-2`. With the compared size corrected, TLC takes the whole trace.
  Replay: `FIRST=19 COUNT=1 RUN='^TestConformRecallTruncate$' scripts/conform.sh`.
- `recall-truncate-25-2`, `ExtensionNeverExposes` at line 342: a false alarm. TLC tries an order in which the other node's truncate landed first, and line 346 says it was
  refused. With that one invariant off, it takes the whole trace. It fails with #482 alone too; base-client8 runs another schedule at this seed and passes, so I have not
  shown it there. Replay: the same with `FIRST=25`.

## Not checked

`deep` configurations; a real cluster; a metadata shard that is down under a real mount; the seeded runs of other packages than the two.
