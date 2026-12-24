# cloud/scan13: the run of seed 13 that the purge model refused

**Which of the three: (b), a step the model lacks. The code always had it.** The two fixes (#477, #478) only moved seed 13
onto it. No data is at risk, and no code outside tests and the trace tool changed.

The branch is four commits on 924065b8f, below the two fixes, which are unchanged on top.

## What happened

File 3, before line 392 of the trace:

1. Node s14 truncates the file from 53 to 13 (positions in the trace's own scale). That leaves an entry to free the bytes from
   13 on, `<<13, {0}, FALSE>>`. The owner starts a drain that waits for the two nodes with the file open, s12 and s14.
2. s14 closes the file. The owner hears the close. The owner's ask then reaches s14, which answers that it has nothing left.
   The owner counts that answer.
3. s14 opens the file again. s12 answers.
4. The owner has both answers, and the purger frees the bytes from 13 on. That is the right place, and the one the entry names.

The model took no answer from a node that had closed the file. It left such a node out only as long as it stayed closed. With
s14 registered again, the model waited for a second answer, which the owner never asks for.

**Proof that it is older than the fixes.** `purge-scripted-noDrain`, a scripted run of the real owner in `internal/meta`, takes
the order on 924065b8f, without the two fixes. The old model refuses it. The script has the code's three orders: the answer
counted while the file is closed, the purger's pass that finds the node gone (`drained` in `openreg.go`), and the answer that
arrives after the new open.

**Worst case for data: none.** For the owner to free too much, a node would need a write or a claim from before the truncate
when it is dropped. A close comes only after the node's writes returned, and ends its claims; the new open brings the
attributes the truncate left. TLC checks this in every `ci` configuration that takes the drain in steps.

## What changed

| Commit | Refused runs | Cause | Change |
| --- | --- | --- | --- |
| `models/purge: a drain waits no more ...` | 13 | (b) | `DrainLeft` in `purge.tla`; `neg-drain-leaves-open`, caught by `NeverDeletesNewer`, with its row (`meta.noDrain`); the script above |
| `models/purge: a node answers a failed owner's drain ...` | 71 | (b) | `DrainAnswer` also from a node that has the file open but has not registered with the new owner; `purge-scripted-drainInGrace`; the tool calls a failed owner's asks late |
| `purgedata: a settle is over bytes that landed ...` | 47, 159, 184, 289 | (c) | the tool ends a trace at a settle over bytes the model does not have; it counted zeroed, unanswered and the caller's own writes |
| `trace_purge: a client that has not heard of its fence ...` | 189 | (c) | the open of a fenced node is a step that does nothing |

Seeds 71, 159 and 289 are refused on 924065b8f's own code too. Seeds 47, 184 and 189 pass there: the fixes moved them.

`neg-drain-leaves-open` has no plant of its own. It shares `meta.noDrain` with `neg-no-drain`.

## Refused runs left, each another cause

None is new in this branch's commits. I tested each explanation with a throwaway edit, or a test, that is not in the branch.

1. **purge-truncate-193** (refused on 924065b8f's own code too). A truncate that looks at its gap a second time, after another
   truncate lowered the size, reads again from the first byte it has not seen to the end. `Looked` in `purge.tla` finds only
   bytes not seen before (`Unseen`). The code then settles once more than the model expects: time, no data. With `Covered` for
   `Unseen` in `found` the trace passes. I did not commit that: it changes every look, may hide orders where the code does not
   read again, and needs all `ci-settle*` and `ci-held*` configurations again.
2. **purge-registry-122, 163, 207, 242, 276, 281, 291** (122 and 163 run on 924065b8f and are refused there; `internal/meta`
   has the same code in both). A node closes a file and opens it again while the owner fails over. It registers the file with
   the new owner though its close is still on its way and its open unanswered. The model registers only files a node has open.
   The owner then knows of one open too many, so it frees an unlinked file later, never too early. When the trace check lets
   the new open take over the old registration, all pass but 242, which has a second failover before the open is answered.
3. **recall-truncate-39-3 and recall-mixed-54-3.** A node's session is fenced, its commit is refused, and its close (FLUSH) is
   then answered with success. **Worth a decision.** A print in `commit` (`io.go`) shows why in both: the file is gone. It had
   no name left, and the owner deleted it once the session was fenced. The refused commit reads the file again, finds none,
   and answers 0. The writes were lost, but no name leads to the file. The recall model has no unlink. On 924065b8f a ten-line
   test of the mount (write, the file's key deleted, FLUSH) gives the same records: commit, refused, synced. Seeds 39 and 54
   themselves pass there, on another history. `cloud/rejected`'s model refuses both traces too. The program is told nothing;
   whether an `fsync` should fail there is a question for the coordinator.

## Checks

On the final tree unless a line says otherwise. The machine has 4 CPUs and ran several of these at once.

- `scripts/lint.sh` with `MODEL_GATE_BASE=924065b8f`: every check passed.
- **Conformance, seeds 0 to 299** of the truncate, registry and purge runs, 0 to 99 of the recall ones. Refused are the runs of
  "left" above: truncate 193, seven registry seeds, two recall traces. The runs were made while the fixes came in, and only
  the traces whose steps the last tool changes were checked again: 47, 71, 159, 184, 189 and 289 pass.
- `scripts/conform.sh plants purge`, seeds 0 to 9: every plant is caught. The two new scripts are caught under theirs,
  `noDrain` and `drainInGrace`. All 38 scripted traces of `conform.sh` pass.
- **TLC, `models/purge`**: all 37 negatives are caught. Every `ci` configuration that takes the drain in steps passes:
  `ci-drain`, `ci-drain-held`, `ci-drain-owner`, `ci-held-owner`. So do the other `ci` ones, but for three that **had not finished
  at four hours**: `ci-settle-cut` (13 million states, no error), `ci-write` (8 million, no error) and `ci-settle-files` (not
  started). `DrainLeft` and `DrainAnswer` cannot happen in those three, as no drain runs in steps there.
- Cost: `ci-drain-held` has 15.9 million states, 14.5 before; 386 s here with 4 workers and nothing beside it, within the gate's
  2,000 s. Its row in `scripts/model-times.tsv` says 150 s, and was low before this.
- `go test`: `internal/meta`, `internal/fsclient`, `internal/trace` and `tools` whole, `tools/purgedata` again on the final tree;
  `cmd/rock-solid`, `chunkstore`, `storetest`, `csi`, `disklog`, `driver/tcp`, `driver/uring`, `frontend/fuse`, `lease`, `loop`,
  `looptest`, `nettest`, `raftshard` pass. `driver/uring` failed twice for want of disk space and passed once there was some.
- **Not finished: `internal/node`, `internal/ops`, `internal/lsm`, `internal/sim`.** Outside tests this branch changes no Go file of
  `internal/` or `cmd/` against the reviewed tip 8176083b, only `tools/purgedata`.

`origin/cloud/base-purgeblock` changes the purge model too. A trial merge conflicts in `models/purge/trace_purge.tla`,
`internal/meta/conform_test.go` and `docs/design/sessions.md`; `purge.tla` and `tools/purgedata` merge by themselves, unchecked.
