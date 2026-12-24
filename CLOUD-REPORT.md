READY

# #497, buffers that outlive the daemon: the build's first three commits

Take `cloud/keepbuild-e`. `cloud/keepbuild`, `-b`, `-c` and `-d` are milestones, `-c` and `-d` with an older state of the second build commit (its tests
and its message changed since, not its code but for a comment). The report commit on top is dropped before landing. Base: `origin/cloud/base-keepbuf`. No mailbox note was there at any look.

| Commit | What |
| --- | --- |
| models, docs: what a crash keeps, checked against the lost-write code | First |
| models, docs: an append sent again after a crash is placed by the state's list | Second |
| frontend/fuse, fsclient: where the write-back buffers will lie | The layout |
| fsclient: a buffered write's entry is set and ended in the order a crash needs | Buffers and entries |
| core, meta: a successor takes its predecessor's buffers at their places | The successor's pool and grant |

No mount keeps anything yet, and a user sees no difference.

## First: do the specs and the page still say what the code does

| In `losses.go` (and beside it) | `loss.tla` | `keepbuf.tla` | The pages |
| --- | --- | --- | --- |
| `nameGone`: a removal ends a loss only with no handle open and no open under way | Left a removal out without saying so; its head now does | **Wrong**: an unlink ended every promise at once. `Durable` now needs the file closed too; holds | `lost-writes.md` says it |
| `mayBeUndoing`: a cut to 0 that may be the kernel's own ends no loss | As above, now said | No failed direct write; said now | `lost-writes.md` says it |
| `undone` (`undo.go`): the kernel's undoing lowers the node's end by its size plus the append's shift | Not its subject | **A gap in the design**: a successor had no shift | `kept-buffers.md`: a new field of the entry |
| `unsynced`: an untold handle's reads and size fail until its own fsync | `UntoldReadsFail`, `UntoldSizeFails` | Not its subject | Says it |
| `sizeless`: a size through a handle fails | `SizeFails`; the same condition | Not its subject | Says it |
| `reportTellsAll` | The plant of `neg-untold-handle-reads` | Not its subject | Says it |

The gap, run: `TestAKeptAppendOutlivesTheUndoingOfAFailedDirectCall`. An append placed past another node's, answered and kept, then a crash, then the
kernel's undoing of a failed `O_DIRECT` call: without the shift the answered append is cut from the file and nobody hears of it.

## Second: an append sent again

The state's list alone keeps the promise, if the state that lists the append is written **before** its entry is set. As the code stood it was
not: an append buffered and answered in one request was in no state. So the entry loses its two fields, `ci-append*` and two negatives stay with new
rules, `neg-append-generation` goes, and a file's next append no longer waits. The case to look hard at, bytes flushed and committed before a second
crash, holds: the list goes only with the answer (`neg-append-forgotten`; also run in `TestAnAppendResentToAKeptBuffersSuccessor`).

What it costs: a state write in the middle of an append under a lock, and one after it: 0.4 us each with 10 files open, 1.2 us with 100, 17 us with
1,000, 165 us with 10,000. If a user with thousands of open files and many locked appends matters more than the simpler rule, the entry's two fields
are the way back; the design page says what they would take.

## Checks, on the final tip unless a commit is named

All passed; nothing failed that also fails on the base. Run side by side on 4 CPUs, so the times are long.

| Check | Result |
| --- | --- |
| TLC on the base, ci and neg of both models | 52 of 52 |
| TLC after the first commit, and after the second (the spec has not changed since) | 52 of 52, then keepbuf 36 of 36: ci-append 718,254 states in 63 s, ci-append-drop 1,445,691 in 61 s. The deep configurations were not run |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | Passed |
| `internal/fsclient`, 821 tests | Passed in 657 s, and with `-kept` in 643 s. In the `-kept` run one coverage floor failed (26 refused flushes, 30 wanted), as the area's own pool shifts the run; it is left out with `-kept` now, and that test passed again. The run without `-kept` was before the last changes to tests alone |
| Fresh seeds, first 361249: the 10 seeded tests of `internal/fsclient` that write back or lock, 100 seeds each, without and with `-kept` | 2,000 runs passed |
| Every other package that imports a changed one, 30 with `cmd/rock-solid` (323 s), `internal/node` (190 tests, 323 s), `internal/chunkstore` (1,141 tests, 1,642 s) and `internal/raftshard` | Passed |
| Conformance | No trace is of the two models touched. The recall and purge traces of `internal/fsclient` are the same bytes as the base's: 361 on seeds 0 to 39, 90 on 10 seeds from 21955. So TLC was stopped part way through checking them |
| `scripts/pathcost.sh --check` (7 models), `scripts/fault-cost.sh` | Passed |
| Benchmarks, no allocation in any | A buffered write 288 ns, 316 ns with its entry; the base 313 to 497 ns in the same minutes. `BenchmarkSetEntry` 34 ns. `BenchmarkFUSEWritePath` 4.1 us on both |
| `FuzzKeptEntry`, 20 s | 427,727 runs, nothing found |
| Beyond the brief, code not kept: the cluster's write-back run and the swarm run with the real `fuse.Kept` as their area, 30 seeds each from 112622 and 150149 | Passed |

Not checked: nothing ran on arm64 or on a mapping of a real memfd, which is **Switched on**.

## Handoff for **A machine from entries**

Every claim on writes goes through `Machine.keep` (`internal/fsclient/kept.go`). Whatever changes `n.written`, `n.wrote`, `n.wctime`, `n.shift` or `n.wb`
calls it before the answer or call that counts on the change; a loss calls `tellNow` first. `go test ./internal/fsclient -kept` finds a place that forgets.
`cloud/cutback`, `cloud/staleattr2-b` and `cloud/latetxn3` change such code: run that after each merge.

What the plan had wrong, or did not say (the checklist and the page are corrected):
- `undone`, a raise that commits the size, a file found gone and a drain's cut **before its answer** end claims too.
- The volume's pool has to be in the state: the first heartbeat goes out before the volume's record can be read (`State.Pool`).
- The files not kept are a mark on each handle, not a list.

Traps:
- **`n.entry.Ino` must be set on an adopted node**, and `n.entry.Index`, or `keep` sets a second entry beside the old one. `NewKept` is for new memory
  alone: a reader of an old area has to take each entry's number and the free places from it. `decodeEntry` is ready for that.
- **`decodeEntry` says "none" for an entry it cannot trust.** Its handles are Lost in the state, so a Lost handle with no entry is a loss to tell.
- **A loop that reads the whole index through the mapping gives the memfd its 2 MiB of pages.** `pread` or `SEEK_DATA` does not.
- **`mayUndo` asks whether the handle is `O_DIRECT`, which a successor does not know** (`h.odirect` is false on an adopted handle). Where `/proc` cannot
  say which call sent the kernel's undoing, it is taken for a program's truncate and would cut a kept append with no error. Read, not run.
- **A larger buffer needs the old one beside it.** A pool of just the mount's 32 MiB share refuses that sooner than today's, and the write then goes
  through. Read, not measured.
- **`SetSession` writes the state before it ends the entries, but under the old generation:** drawing the new one is **Leaving a session**.
- **The appends of a predecessor count as listed** (`adoptAppends`), so the successor's own first state must be written before it ends an entry. Its first pass
  does so today, as `adopt` marks the state changed.
- `tools/keptdata` can take the test area's log (`keptarea_test.go`) as its records.

Left: all from **A machine from entries** on. The `keepbuf/neg-*` rows of `scripts/model-rules.tsv` stay open but for `neg-append-again`, which now has a
plant and a scripted test.

Files shared with other branches: `cloud/latetxn3`: `fsclient.go`, `fsclient_test.go`, `runadopt_test.go`, `rundaemon_test.go`; `cloud/cutback`:
`fsclient.go`, `io.go`, `ns.go`; `cloud/staleattr2-b`: `fsclient.go`, `io.go`, `losses.go`, `ns.go`; all three `model-rules.tsv` and `model-times.tsv`.
