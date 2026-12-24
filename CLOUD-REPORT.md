NOT READY at a5209a0d8: two gate failures that come back every time, neither a bug of the product and both already fixed on cloud/base-stack-g (cc95dc5f8), where the two commits are the same patches (fe8a0835, 71aa2453); the fresh random round passes whole

Drop this commit before landing. "Below" is de63996e7, the commit below the two; main is faf6c4bcf.

## What fails the gate at a5209a0d8

| | What | Where it comes from | Fix |
| --- | --- | --- | --- |
| 1 | `TestTheTruncateRunKeepsItsInvariants` with its own ten seeds: "1389 truncates seen", the test asks for 1,400 | Only the stack together: main sees 1,506, below 1,421, b8cda4e9 (rm and mv) 1,389. Chance, no coverage lost: over 100 seeds from 1000 main sees 15,132, below 15,291, b8cda4e9 15,396 | aac1d6de on base-stack-g asks for 1,200; the test passes there. My 47489364 (1,300) does the same: drop it |
| 2 | `scripts/lint.sh` stops: "docs/checklist/phase-6-testing.md is 62106 bytes, over the limit of 61440" | The three commits on direct writes: below has 62,106 bytes too, main 59,152 | Done since base-stack-e (59,377 bytes) |

Replay of 1: `go test -count=1 ./internal/fsclient -run '^TestTheTruncateRunKeepsItsInvariants$'`

## Checks

First seeds drawn: 276130888 for the seeded runs, 54029 for conformance. 4 CPUs, 2 h 55 min in all.

| Check | On | Result | Time |
| --- | --- | --- | --- |
| Fresh seeds, `internal/fsclient`: 300 of each of 23 tests (the three lock runs and `...RecreatingFiles` too), 20,000 of each of the three `TestACallOnANameIsDoneOnce...` | a5209a0d8 | pass | 68 min |
| Fresh seeds, `internal/node` 100 of each of 19 tests, `internal/meta` 300 of each of 20 | a5209a0d8 | pass | 37 min |
| `internal/sim/seeds` | a5209a0d8 | pass; it holds no seeded test, so it ran whole | 45 s |
| `internal/fsclient` whole | a5209a0d8 | 770 pass, 1 fails (1 above) | 9.5 min |
| `internal/node`, `internal/meta` whole | a5209a0d8 | pass | 6.5 and 1 min |
| `cmd/rock-solid`, `internal/frontend/fuse` whole | (a) | pass | 5 min and under 1 s |
| `CI=true scripts/fuse-review.sh kernel` | (a) | 74 pass, none skipped | 8 min |
| `scripts/fault-cost.sh` | (a) | pass; `node-reboot` out of margin at first, within it over 72 seeds | 104 s |
| `scripts/pathcost.sh --check recall purge sessions` | (a) | pass | 15 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE=de63996e7` | (a) | fails at the file size (2 above), before most of its checks | 7 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE=efab8465` (the commit below the two there) | base-stack-g and 965875d6 | "every check passed"; whether govulncheck ran is not in its output | 7 min |
| Conformance, 30 seeds: purge (90 traces), sessions (`TestConformLease`, 30) | base-stack-e | 117 pass, 3 fail (below) | 14 min |
| Conformance, 30 seeds: recall (240 traces) | base-stack-e | 239 pass, 1 fails (below) | 33 min |

(a) a5209a0d8 with the two trial commits, which change one test's number and the trace check of the purge model.

`internal/fsclient`, `internal/node` and `internal/meta` ran split by test name into three processes, every test once, so no test followed the one before it in its file.

## The four traces that fail

None comes from the two commits: each fails below them as well. The gate's own window, seeds 0 to 39, was not run.
Replay: `RUN='^<test>$' FIRST=<seed> COUNT=1 scripts/conform.sh`.

| Trace | Fails at | Below | Main | Cause |
| --- | --- | --- | --- | --- |
| `purge-registry-54044` (`TestConformPurgeRegistry`) | line 84 of 220, `reclaimed` of s2 | same | same, the trace is byte for byte the same | Not looked into |
| `purge-truncate-54053` (`TestConformPurgeTruncate`) | line 88, a Txn that settles a file | same | same line | Not looked into; #502 is about this run |
| `purge-truncate-54029` (`TestConformPurgeTruncate`) | line 63 of 287, a size commit | same | passes, the run takes another order there | A gap of the check, explained below, with a fix |
| `recall-mixed-54034-2` (`TestConformRecallMixed`) | line 32 of 37, `ExtensionNeverExposes` | same step | passes, another order there | A gap of the check, as the records read; no fix tried |

**54029.** Session 13 sends a size commit. It is refused, as session 12 set the size since. The node reads the attributes and sends
the commit again; then its session is fenced, and the commit applies after, which the spec allows (`FenceAck`). The check let a node take
the new attributes only right before the line that raises the size, which here is after the fence, where the spec drops the write.
`models/purge/trace_purge.tla` is the same file on main, so main has the gap too. Fix: 965875d6, seven lines there. With it the trace passes.
On base-stack-g with it, the 30 traces of this test fail at 54053 alone, and `scripts/conform.sh plants purge` still catches all 16 plants (7 min each).

**54034-2.** Node 26 writes from byte 28,672 of an empty file and finds node 27's bytes in its gap, so it settles the gap. Node 27 answers with its
mark, 8, for the 8 bytes it acknowledged and has not committed, and the purge starts at byte 8. Then node 27's daemon dies, its handle is
told of the loss, and node 26's commit of 36,864 shows those 8 bytes. `docs/design/freeing-space.md` accepts this ("A client that dies may leave
bytes under another's mark"); the recall model has no settle and says no commit ever shows them. It is another case than
the seed 34 that 9f6e50987 fixes. Reading this as allowed is mine: the design's text has the bytes land after the other
node looked, here they landed before and the settle spared them. Worth a look by whoever owns the model.

## Mailbox

Two notes found. 09:05: conformance ran on cloud/base-stack-e, as it asks; the others stayed where they were, after I read that e changes only what
traces record. 10:15 (base-stack-g): came after the rounds were over. `TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther` did not hit the
false alarm it names. On g I ran lint, the truncate run with its ten seeds, and the purge check with its fix, nothing else.
