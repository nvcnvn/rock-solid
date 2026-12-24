READY: the five findings are fixed and held by tests; finding 1 is confirmed and gone on a real Linux 6.18 mount

# What review-sync15 found in the synced writes (#452)

Branch: `cloud/syncfix15-c`, over `cloud/base-wait14`. `cloud/syncfix15` and `-b` were milestones of the same work; ignore them. "Run" means seen here, "read" from source alone.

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

## The mailbox

One note, found after all checks were done:

1. `handOutFirst`: the scan starts at seed 0, which catches it. Measured on this tip: 24 of seeds 0 to 299, and the row says so. The test passes.
2. `recall-mixed-22-3` and 3. `recall-truncate-34` are two of finding 2's traces, settled in the trace spec and in the record. The note's two
   commands pass on all eight traces they make.

## Checks, on the final tip

First fresh seed: 275924 for the traces; 276924 for the seeded runs.

| Check | Result |
| --- | --- |
| internal/fsclient whole; the same with `-kept` | pass, 3 parts of 358 to 503 s; 3 of 401 to 530 s |
| internal/sim, internal/node whole | pass, 38 s; 735 s. node ran before the last change to the simulated kernel, which it does not use |
| cmd/rock-solid whole, not root's mounts | pass, 694 s |
| its 14 mount tests as root that restore nothing | pass, Linux 6.18; 9,736 synced writes answered before a kill, 0 lost |
| its mount tests of a metadata restore | **3 fail here**, "no answer from group 259's leader". `TestEveryFileThatLostDataIsListedByTheRestore` fails alike on `base-sync15-b` (run); the other two were not tried there, and I stopped the rest of them |
| the 27 seeded runs of fsclient, 300 fresh seeds each | 26 of 27 pass all; `TestTheTruncateRunKeepsItsInvariantsClosingSilently` fails on seed 276992 and passes on the other 299. It fails with the same words on `base-sync15-b`: a RELEASE of a session the mount left, still unanswered at the run's end. I did not look into it |
| recall and purge conformance, seeds 0 to 39, no FAIL_FAST | 358 of 358 pass; `expected` stays empty |
| the same, 20 fresh seeds | 180 of 180 pass |
| conform.sh plants recall; plants purge | 18 of 18 caught; 20 of 20 caught |
| fault-cost.sh; pathcost.sh --check recall purge | pass, 125 s; 16 s; no baseline changed |
| lint.sh, MODEL_GATE_BASE at base-wait14 | pass, with finding 6's file formatted |
| each commit | go vet of the packages touched, and the tests of the two trace tools |

- After the last change to the simulated kernel I recorded all traces again: 7 had changed, all of the mixed clients' run, and were checked again. Of
  the seeded runs, the five in which no daemon adopts a mount were not repeated.
- Two failures on the way were the case the runs now leave out (seed 1 with file calls, seed 277196 of the adoption run); both pass.

Replay of the seed that fails on the base too:
`go test ./internal/fsclient -run '^TestTheTruncateRunKeepsItsInvariantsClosingSilently$' -seed 276992 -seeds.first=276924`

## Left

- **The rare loss in `guarantees.md`** (the daemon restarts in the middle of a failing call). An idea, not tried: have an adopting daemon
  take each handle that may be direct for one with a failed write, so that the first truncate it can't place fails with `EIO`. The price is
  one false error for a program that truncates by io_uring right after a restart. The simulated kernel can test it now.
- **A truncate that can't be placed and names a larger size than the file has grows it** (read, `mayUndo`): so after another node cut the
  file, a failed ring write may bring the old length back, as zeros. It was so before for `O_DIRECT`. No seed hit it.
- The restore tests on this machine, above.
- Not checked: arm64, a kernel other than 6.18 on a real mount, latency.
