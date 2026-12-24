RUNNING: the fixes are in; the last seeds run

# What review-sync15 found in the synced writes (#452)

Branch: `cloud/syncfix15-b`, over `cloud/base-wait14`. `cloud/syncfix15` was a milestone of the same work; ignore it. No note was in the
mailbox. "Run" means seen here, "read" from source alone.

I disagree with none of the findings. Finding 1 is wider than the review says: Linux truncates after such a write since **6.13**, not only in
6.18 (read in v6.12 to v6.18; 6.12.60, 6.12.63 and 6.12.90 still ask for `O_DIRECT`).

## Per finding

**1. A reported loss cut what another node fsynced.** A failed write counts as one Linux may undo if its handle is direct, with `O_DIRECT`
or not (`internal/fsclient/undo.go`, `undoes` and `undoesWrite`). Folded into "a synced write that no fsync follows reports a loss".

| Held by | Without the fix |
| --- | --- |
| `TestAFailedRingWriteThroughADirectHandleCutsNothingAcknowledged` (the review's two, and a plain write that fails on a full pool) | fails, run |
| `TestALossReportedToARingCutsNoOtherNodesBytes` (cmd, a real mount as root; `scripts/fuse-review.sh` runs it) | the file is cut from 12,288 bytes to 4,096, run |
| the truncate run with the rule planted out | 11 of 60 seeds fail, run |

Every place that asks for `O_DIRECT`:

| Place | Now | Why |
| --- | --- | --- |
| `mayUndo`, `mayBeUndoing`, `fail`, `empty` | direct handle too | the finding |
| `io.go`, `raised` | direct handle too | **not in the review:** a raise in the middle of a call committed a part of it. libaio's failed call then kept a longer file. `TestAFailedDirectWriteOfOneNodeLeavesTheSize` has the case |
| `mustSync` | stays | it asks for both already |
| the two that set `handle.odirect` | stay | they record the flag |
| `undone` | stays | a write call sent the truncate, whatever the handle |
| `refusedSync`, `losses.go` | stays | it asks for the direct handle alone, on purpose: only there can Linux drop the error |
| the log line in `cmd/rock-solid/mount_linux.go:191` | stays | it says "a failed O_DIRECT write"; still true, not complete |

The pages: `guarantees.md`, `failed-direct-writes.md`, and `lost-writes.md`, which named the flag too.

**Why no seed found it.** A commit of its own, the last. Through a direct handle the simulated ring writes without `O_DIRECT`; from 6.13 its
WRITEs go out together and a failed one past the end is truncated, before they go one by one with no truncate; the truncate's caller is
unknown. `TestAFailedRingWriteIsUndoneAsItsKernelDoes` holds it for 7.3, 6.18, 6.12 and 5.15.
**The runs leave out one case:** a daemon that restarts between the failed write and the truncate. That is the rare loss
`guarantees.md` names, and the more faithful kernel reached it at once (adoption run with file calls, seed 1: that run has no purger, so the
file's later calls waited for ever). See "Left".

**2. The trace checks.** Each of the seven traces passes. No rule of either model changed.

| Trace | Correction | Refused before it |
| --- | --- | --- |
| purge 18, 29 | `purgedata` matches a failed write by its bytes | `TestAWriteThatFailsBesideAnotherIsNotTakenForIt` |
| purge 17, 25 | a write that passes through a chunk it raised is one there too | `TestAWriteThroughAChunkItRaisedIsOneThereToo` |
| purge 37 | `LateCommits` in `trace_purge.tla` | `purge-scripted-late-commit` |
| recall 34 | a commit sent twice with no replay record is "unanswered" | `recall-scripted-commit-again` |
| recall 22-3 | the `adopted` line in `trace_recall.tla` | `recall-scripted-unanswered-sync` |

- **`LateTxns` has no commit, now `LateCommits`.** The order it takes: a node's first commit applies; it reads the attributes again and sends
  its second; its fence is recorded; the second applies. It is right because a fenced node sends nothing, so it read and sent before
  the fence, and because the late commit still checks what it read: with another session's commit between, it is refused
  (`purge-plant-lateCommitUnchecked`, a new plant).
- **`adopted`.** The order it takes: a synced WRITE's bytes land; its daemon dies with no answer sent; the successor tells no loss, and the
  kernel sends the WRITE again. It is right because no program was told that the write worked. It is taken only while such a WRITE is
  unanswered, nothing is buffered and every acknowledged write lies within the size; a daemon that forgets an acknowledged write beside it
  is refused (`recall-plant-forgetsAnswered`, a new plant).
- These are two commits of their own, not folds: each is a topic, and the purge one does not depend on #452.

**3. A commit sent again under a later session.** The first commit of the branch. Only the two reservations pass, by opcode. The opcode alone was
not enough: the mount's own requests had no session noted, so each dropped commit would have been given up as a loss. They note it now.
`TestTheMountsOwnCommitIsSentAgainUnderItsOwnSessionAlone`: a close, an unlock and a quit, each with its session gone on and ended.
**On main** the test fails, and passes with the same two lines (run). There they are in `fsclient.go`, not `txn.go`, so a cherry-pick conflicts.

**4.** One sentence in `file-frontend.md`; two rows in `docs/benchmarks/fuse-single-node.md`, with the review's counts, not counted again.

**5.** `mustSync` tests the flag first.

**6.** Formatted here for lint, not committed.

**`Model: none` lines.** The two named now say the promise, to whom, and the test that breaks. So do the new ones.

