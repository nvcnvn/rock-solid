# Checks of cloud/base-dsyncone-2 (tip 4f2baff0f) and a review of 4f2baff0f

Machine: a cloud session's, 4 CPUs, 15 GB, Linux 6.18, root, FUSE. The branch adds only tests, in
`internal/fsclient/reviewundo_test.go`, `reviewundo2_test.go` and `cmd/rock-solid/reviewundo_linux_test.go`; six of them fail on purpose,
each showing a finding below.

## Part 1: the checks

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE=1f9e72fc7` | passed; govulncheck skipped, its host is refused here | 235 s |
| `go test -count=1 -timeout 60m ./internal/fsclient`, whole | **passed** | 1,676 s |
| `internal/node` | passed | 902 s |
| `internal/chunkstore` | passed, on a second run: the first met a 30 min limit I gave it on a loaded machine, with no test failed | 2,405 s |
| `internal/lsm` | passed | 1,766 s |
| `internal/disklog` | passed | 890 s |
| `cmd/rock-solid` (without `RS_FUSE_DIR`, so its mount tests skip) | passed | 308 s |
| `internal/meta`, `internal/raftshard`, `internal/sim` | passed | 224, 82, 34 s |
| `internal/driver/uring`, `internal/loop/looptest`, `internal/loop/nettest`, `internal/chunkstore/storetest`, `internal/loop` | passed | 102, 75, 23, 18, 15 s |
| `internal/`: `csi`, `driver/tcp`, `frontend/fuse`, `lease`, `ops`, `sim/lincheck`, `sim/toy`; `tools/`: `filehist`, `fuselayers`, `maelstrom` | passed | under 5 s each |
| `scripts/fault-cost.sh` | passed; `node-reboot` left its margin at first and was in it over the script's own 72 seeds | 203 s |
| `scripts/pathcost.sh --check`, the 7 models with a path cost | passed | 117 s |
| `scripts/fuse-review.sh kernel` | stopped after `internal/frontend/fuse`, at a skipped test: this machine's fault, finding 6. That test passes without its guard, and the script's 18 tests of `cmd/rock-solid`, run by hand on real mounts, all pass | about 8 min |

The packages are those the three commits change and all that import them, tests included. No test failed, so nothing was replayed at
1f9e72fc7. The machine was loaded throughout, so the times are upper bounds. A first lint run failed in `rwx-bench.py --selftest` because
my launcher left SIGINT ignored; the run above is with default signals.

## Part 2: 4f2baff0f

**Verdict: FIX.** The rule of the commit is right and I found no way to lose an acknowledged byte with it, on the undoing node or
another. One side change, the raise that no longer commits the size, breaks the volume's quota between nodes (finding 1).

### Findings

**1. BLOCKING, run. `O_DIRECT` growth is uncounted in the volume's size until an fsync or close.** `internal/fsclient/io.go:282`.
A node's quota check adds up committed sizes and its own uncommitted growth; other nodes' growth reaches it only by a commit, "which an
`alloc_end` raise commits at least every 16 chunks: the volume overshoots by about one cache period's writes"
(`docs/design/capacity.md:162`; `docs/operator/concepts/guarantees.md:124` promises "a few seconds' writes"). A direct write's raise
commits none now, so the overshoot has no bound but each node's own check.
- Two real mounts, a volume of 1,024 MiB, the second node writing 12 s after the first, neither calling fsync: the volume then holds
  files of 1,536 MiB, and node 1 stats 0 of the 768 MiB node 0 wrote. Buffered, the same run stops at 1,088 MiB and node 1 sees 704.
  `RS_FUSE_DIR=<dir> RS_URING_DIR=<dir> go test -run 'TestReviewDirectGrowthCountsOnTheOtherNode$' -v ./cmd/rock-solid`
- In the machine, a volume of 80 chunks takes 120 at 4f2baff0f and 92 at b08a0e270.
  `go test -run TestReviewAnotherNodesDirectGrowthCountsInTheVolumesSize -v ./internal/fsclient`
- `docs/design/file-frontend.md:75` ("with the size written so far, which lets other nodes watch a large file grow") and
  `docs/design/freeing-space.md:10` are no longer true of direct writes either.
- Suggested fix, tried: a direct WRITE's raise commits what `written` was at the node's raise before it,
  `b.Size = max(a.Size, min(n.raisedAt, n.written))`, with `n.raisedAt = n.written` set where the raise's answer doubles `n.step`. The
  overshoot is then at most two raises (108 of the 80 chunks above; my test's limit of 96 needs widening), and every undo and append
  test of the commit passes, as do the mixed clients run and my random one. A call longer than a raise can leave a committed part, which Guarantees already allows. Putting the old
  commit back is one line, but fails `TestAFailedDirectWriteOfOneNodeLeavesTheSize`.

**2. MINOR, run. The new EIO hits a program that did nothing wrong, on a file one node alone writes.** `internal/fsclient/undo.go:43`:
`undone` recognises the kernel's undoing but leaves `n.failed` set. A later `ftruncate` through an io_uring then fails with EIO, though
the truncate it is mistaken for has come and been answered, and though a stat came between. On a real mount: errno 5, then 0 when asked
again. b08a0e270 answers 0. Guarantees says "on an `O_DIRECT` file that several nodes write", which is not so any more.
- `go test -run TestReviewATruncateAfterAnUndoingAnsweredIsTheProgramsOwn ./internal/fsclient`; real mount: `TestReviewUndoing/ring`.
- Suggested fix, tried: `undone` sets `n.failed = false`. The kernel holds the inode lock from the failure to its truncate, so no other
  failed call's undoing can be outstanding. All the commit's tests pass. The guide should drop "that several nodes write" all the same,
  for a failed write whose own undoing can't be told.

**3. MINOR, run. An untold caller's failed write now leaves its part in a file one node alone writes.** `undo.go:59`. A direct write by
io_uring, or any on a node with `ptrace_scope` 3, that fails midway past the end: the undoing gets EIO, so the file keeps the landed part
and its size. b08a0e270 cut it back. Guarantees' "any part of it may be in the file" covers it; `docs/design/failed-direct-writes.md`
doesn't list it among the cases. `go test -run TestReviewAnUntoldUndoingOnAFileOfOneNode ./internal/fsclient`

**4. MINOR, run. Bytes of an undone call can show inside a later failed call.** `internal/fsclient/gap.go:90` (`reach`). Call 1 lands
page 1, fails page 2 and is undone. Call 2 writes both pages: page 2's WRITE doesn't look at page 1, as that WRITE is in flight and counts
as reached; page 1 then fails and page 2 lands. If another process's fsync commits before the undoing, or the caller can't be told, page 1
reads as call 1's bytes: neither zeros nor call 2's. b08a0e270 punched them. It needs two failed calls over one range and shows only what a
program wrote at that place, so a line in failed-direct-writes.md is enough.
`go test -run TestReviewALaterFailedCallShowsNoBytesOfAnUndoneOne ./internal/fsclient`

**5. MINOR, run, older than this commit (the same at b08a0e270).** `undo.go:43` lowers `written` without `m.changed = true`, so the state
file still lists the handle Lost: a daemon crash right after gives the program a false EIO at its next fsync.
`go test -run TestReviewAnUndoingLeavesNoLossInTheState ./internal/fsclient`

**6. MINOR, run, older (b08a0e270). `CallsReadable` can warn for nothing.** `internal/frontend/fuse/call.go:65` takes process 1 for any
other. Here PID 1 holds one capability this root lacks, so its `syscall` file is refused while every other process's is readable: the
mount logs that it can't tell callers, and `scripts/fuse-review.sh kernel` stops at the skipped test. Asking about a child of the daemon's
own, or the calling thread's when one comes, would say what is meant.

### The questions

1. **Can the node show or commit too small a size?** Not found. `TestReviewUndoingBesideAnotherNode` runs random calls of two nodes
   against a model of the bytes: parts failing in any order, fsyncs and stats between failure and undoing, fallocates, truncates both ways,
   across a chunk's end, with and without write-back; 1,600 seeds of each pass. A commit in flight: `TestReviewAnUndoingBesideACommitInFlight`
   passes. On two real mounts 422 calls failed and were undone beside a buffered and a direct writer of the same node and one of the other;
   each `fstat` covered the writer's last acknowledged byte and no page was missing after the fsyncs. Moved appends (`shift`): the
   commit's tests, and the argument by reading that a stale `shift` is only ever too large, which keeps bytes. A restart between failure
   and undoing: the author's tests, run; my random run has none.
2. **Page cache and size.** Right on 6.18: the next stat, a buffered and a direct read past the end (0 bytes), a load past the end of a
   mapping (SIGBUS), an append at the true end, and a cached read after it (`TestReviewUndoing/cache`). The answer's mtime is 1 ns short
   with no timeout, so the next fetch drops the pages.
3. **Bytes past the end.** Zeros from both nodes, cached and direct, after a write, a truncate up and a fallocate, by the node or the other,
   and again after a second failed call over the settled gap (`TestReviewUndoing`, 6 cases of 2 rounds). Exceptions: finding 4, and by
   reading, a write of another node that looked at its gap while the failed call ran, as its settle spares bytes below the old mark. The
   design page should name both. A daemon restart after the undoing: by reading only; the look keeps nothing in memory between calls.
4. **The new EIO.** Met by io_uring (run), every program under `ptrace_scope` 3 or a mounter outside the callers' PID namespace, and
   32-bit programs' writes, by reading. Not by another user's process or one in its own user namespace (run). It comes once per failed
   direct write, overwrites that fail inside the file included, and never for ever, but it does hit innocent programs: finding 2. By
   reading, one more, older: on a log that another node keeps extending, each commit between the `fstat` and the retry gives EIO again.
5. **What relied on the raise's commit:** the volume's quota and other nodes' view of a growing file (finding 1), and two design pages. Clearing
   a restored file's chunks compares the allocation alone and is right. A crash now loses the size of all since the last fsync rather than since
   the last raise; the handle is told either way.
6. **Each product line undone,** by a build overlay, against the undo and append tests:

| Line undone | First of the author's tests that fail |
| --- | --- |
| io.go: a direct raise commits no size | `TestAFailedDirectWriteOfOneNodeLeavesTheSize` |
| ns.go: `undone` taken | `TestTheKernelsUndoingReachesNoOtherNode`, and 8 more |
| ns.go: `mayUndo` taken | `TestATruncateOfAnUntoldCallerFailsUntilTheKernelKnowsTheSize`, and 6 more |
| ns.go: `others` lowered whatever `n.attr` is | **none**; lowered never: `TestATruncateOfAnUntoldCallerOfTheNodesOwnBytesIsTaken` |
| ns.go `attrSet`: mtime 1 ns short | `TestASetattrAfterACommitLeavesItToTheLocksNextHolder` |
| ns.go `attrSet`: `told` | `TestATruncateOfAnUntoldCallerOfTheNodesOwnBytesIsTaken` |
| undo.go: `written` lowered | `TestTheKernelsUndoingOfAFailedDirectCallCutsThatCallAlone` |
| undo.go: `+ n.shift` in `undone` | `TestTheKernelsUndoingKeepsAnAppendCutByARestart` |
| undo.go `mayUndo`: `s.Size >= size`; `s.Size >= keep` | `TestATruncateOfAnUntoldCallerOfTheNodesOwnBytesIsTaken` |
| undo.go `mayUndo`: `n.told >= keep` | `TestATruncateOfAnUntoldCallerFailsUntilTheKernelKnowsTheSize` |
| undo.go `mayUndo`: `n.failed`; its reset; the resend | `TestATruncateOfAnUntoldCallerThatMayUndoAWriteFailsOnce` |
| undo.go `mayUndo`: `odirect`; `n.others` in `keep` | `TestATruncateOfAnUntoldCallerFailsUntilTheKernelKnowsTheSize` |
| undo.go `mayUndo`: `n.shift` in `keep` | `TestATruncateOfAnUntoldCallerKeepsAMovedAppend` |

   The one that no test sees changes nothing that I could find: the truncate's own answer tells the kernel the size, so `told` covers it.
7. **"Model: none" is right for the undoing, not for the raise.** The two rules the gate lists for undo.go and ns.go
   (`neg-grant-trunc-held-size`, `neg-truncate-shown`) are untouched, and the spec's `WriteFails` has a live node's stored bytes that no commit
   covers. But `Raise` in `models/purge/purge.tla:412` "commits the size its claims reach" and ends the claims; a direct write's no longer
   does, and the line doesn't say so. I let `Raise` leave size and claims alone (`\E direct \in BOOLEAN`, claims `{}` and `hi = size` when
   true): 10 `ci` configurations of `purge` then pass (`extend`, `create`, `orphan`, `grow-fail`, `held-cut`,
   `settle-primary`, `settle`, `write`, `drain`, `grow`; at most 11,468,579 states), and `neg-extend-over-purge` and
   `neg-extend-unsettled` still fail by the invariant they name. So the step is safe, and the patch is 3 lines. With finding 1's fix a raise commits part of what the claims reach, so the spec needs that patch either way.

### Not checked

- `scripts/seeds.sh`: not run by itself; the seeded tests ran at the counts plain `go test` gives them.
- The other `ci` configurations of `purge` under the patched `Raise`; `ci-settle-cut` had not ended after 9 minutes and I stopped it.
- `ptrace_scope` 3 (this kernel has no Yama), a mounter outside the callers' PID namespace, and 32-bit programs: only read.
- An io_uring's failing direct write on a real mount: in the machine alone (finding 3).
- A daemon restart between a failed write and its undoing on a real mount, and in my random run.
- Kernels other than 6.18, arm64, and the rest of `fuse-review.sh` past its kernel tests.
- The suggested fixes of findings 1 and 2 passed the undo and append tests, `TestTheMixedClientsRunKeepsItsInvariants` and my random run,
  not the whole of `internal/fsclient`.
