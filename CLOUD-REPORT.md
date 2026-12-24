READY: LAND `cloud/growpast-wait14-b` (82528cf4, two commits on `cloud/base-wait14`). No finding blocks it. One sentence of its documentation is wrong (finding 1) and one rule is half done (finding 2); both can follow.

Reviewed: the check that holds recordings against `models/recall`, which now takes a settle and a refused truncate. No note was found in the mailbox. This branch adds only this report.

# Answer to the four questions

1. **What it accepts that it should refuse:** one kind of trace the base refused, finding 1. In return it refuses more: of 164 recordings made with a bug planted in the client, it refuses 22 and the base 11, and it accepts none of those 11.
2. **A dropped order can hide a real exposure in one case: when no answer ever came.** A client that commits over a dead client's bytes and dies, or loses its answer, passes, as "that commit never landed" explains the run. The base passes it too, so
   nothing is lost here. If any later line shows the size, the check refuses at that line. "No step for line N" is still certain (no order explains the run), but N can be later than the harm and no longer names the rule.
3. **The new spec step is true to the design.** It does no more than `purge.tla`'s `Settle` and `freeing-space.md` allow. Both negative configurations fail for the reason they name; I read their counterexamples (below).
4. **The claim on `recall-mixed-26-2` holds, by the operator's guide too.** `guarantees.md` says a write not synced *can* be lost, not that it will be, and "reads see only acknowledged writes": client 38's write was acknowledged. One thing the
   guide does not say, finding 4.

# Findings

**1. Medium, run. A client that never settles now passes if the other client's death is recorded late.** `models/recall/recall.tla:1021` (`Spared`), `docs/design/protocol-models.md:157`.
- Trace: B writes 64..128 and answers a drain; A writes 128..192 with no settle; then B's successor adopts, with its writes lost; A commits 192. The commit shows B's bytes. Base: `ExtensionNeverExposes` broken. Here: ok. The same with the adoption before A's write is refused.
- The planted client `unsettled` writes that trace. It is a real exposure if B's process was dead before A's write, as the adoption is recorded only when the successor starts.
- It cannot simply be refused: a right client writes the same lines if it looked at its gap before B's bytes landed, and a look has no line.
- So the sentence "one that did not fails where its commit shows a dead client's bytes, if a drain had the spec store them" is false. It should add: "and the client's end is recorded before the write". A line for the look would close the hole.
- Why it does not block: the bug is still caught by `TestADeadClientsBytesAreGoneBeforeAnySizeCoversThem` (run), and by `gap_test.go` and the truncate run's plants (read). On seeds the recall check never caught it: 70 recordings of the truncate run with `unsettled` pass on the base and here.

**2. Low, run. A truncate reported refused still passes if it had raised the size.** `models/recall/trace_recall.tla:129` and `:226`. Older than the branch, but its second commit says "a refusal is now taken only for a truncate ... that has not changed the file".
- A truncate to a size its node's own uncommitted writes reach commits them first (`Fsync` in `TruncateLands`), and that step does not mark the request as landed.
- Trace: A writes 64..128, sends truncate to 128; B writes 128..192 and commits comparing 128, so it saw A's size; A's truncate is then refused. Passes on the base and here. A truncate to 128 over writes up to 192 passes too.
- Tried, not pushed: `ask` gets a field `half`, FALSE as a truncate is sent and TRUE at that `Fsync` step, and the refusal also asks `~a.half`. Both traces are then refused; the six scripted traces and 80 fresh truncate recordings still pass.

**3. Low, run. After a fence any refusal passes,** `trace_recall.tla:79` (`Late`, `OTHER`): a truncate, or a commit, that another client saw land and that its own fenced client then reports refused. Same on the base. Only a mount already cut off can tell its program that.

**4. Low, read. The operator's guide does not say that lost bytes can turn up later.** In `recall-mixed-26-2` client 38's program gets `EIO` at its next `fsync`, and `troubleshoot.md` says "Those writes are gone". They lay past the size and become readable once another client extends the file.
A sentence in `guarantees.md` under "Writes that were not synced can be lost" would do. Not caused by this branch.

**5. Low, run. `gaporders_test.go:332` misses a planted bug that one more departure finds.** With `settleDone` taking a settle whose check failed as done (`gap.go:244`), all 10 cases pass at two departures. At three, "a write below them" fails (picks `[0 0 1 1 1]`, by the 535th order).
Three departures for that case alone would cost little. Two limits, seen in the code: a lost settle answer is always one that landed, so a client that takes a lost answer as settled passes; and a poll is never answered while the entry is there, so one that stops waiting after some polls passes.

**6. Note, read.** `ci-gap-settle*.cfg` have `MaxFailovers = 0`, so the line of `OwnerFailover` that forgets the marks counted is checked by no recall configuration together with a settle. `models/purge`'s `ci-settle-owner` covers the rule. A commit sent after the last
drain answer but before the punch also passes, as the purge has no line there; the base refused every commit over the bytes of an adopted client, right ones too.

# Traces written by hand

Session 7 is A, 8 is B; "B dead" is B's bytes stored by a drain, then its adoption or fence. All are lines of `written()` in `conform_test.go`.

| Trace | Base | Here |
| --- | --- | --- |
| A never settles, B dead before A's write: adopted | refused | refused |
| the same, B fenced | **passes** | refused |
| A's write sent before, acknowledged after B's adoption | refused | refused |
| A never settles, B's adoption after A's write | refused | **passes**, finding 1 |
| the same, B fenced | passes | passes |
| A settles, all answer, A commits (right) | refused | passes |
| B answers the settle, dies, A commits (right) | refused | passes |
| B dies before it answers, A commits without the purge | refused | refused |
| A commits before B's successor answered | refused | refused |
| A's settle refused, it goes on | no verdict: the base does not know the line | refused |
| A's settle never answered, no drain, it goes on | the same | refused |
| Truncate refused, another client committed over the cut size | passes | refused |
| Truncate refused, another client's drain saw the cut | passes | refused |
| Truncate refused, the cut size seen only after the refusal | passes | refused |
| Truncate refused, nothing cut (right) | passes | passes |
| Truncate refused that raised the size (two traces) | passes | passes, finding 2 |
| Truncate or commit refused after a fence, though it landed | passes | passes, finding 3 |
| Size grown back over a cut before the drain | refused | refused |
| Commit over dead bytes, never answered, or its client dies | passes | passes, question 2 |
| the same, and a drain's answer then has the new size | refused | refused |

# Checks

First seed drawn: 858256. The machine had 4 CPUs, shared by these runs.

| Check | Result |
| --- | --- |
| `ci-gap-settle`, `ci-gap-settle-fence` (2 workers) | pass, 346 s and 91 s, 1,960,599 and 650,857 states |
| `neg-gap-unsettled`, `neg-settle-unawaited` | fail as named, 11 s and 13 s. In the first the dead client's byte is stored, the other writes past it and commits; in the second it commits with the entry still there |
| `conform.sh plants recall` | all 20 caught, 57 s |
| 20 fresh recordings each of `TestConformRecallMixed` and `TestConformRecallTruncate`, seeds 858256 on | 160 of 160 traces pass |
| Recordings of the client with `extendOverPurge`, seeds from 0 (54 mixed, 40 truncate) | refused: 22 here, 11 on the base |
| Recordings with `unsettled`, truncate run (70) | none refused, on either |
| `gaporders_test.go` | passes, 3.4 s. My planted bug, a mount whose mark counts the write that waits for the settle, fails it in the first order of each case I saw (the output was cut after the first five) |
| `tools/recalldata` tests | pass |

For the base, the lines it does not know (a settle's answer or refusal) were taken out of the recordings and plant traces.

# Not checked

- The other ci and negative configurations of recall, though `Punch`, `Fence`, `CommitLost` and `HoldsWrites` changed for all of them. The author ran all 89 on `growpast-f`, and on this branch only the four new ones. **The gate should run them here.**
- `recall-mixed-26-2` and `recall-truncate-25-2` were not replayed; the author's table has them.
- Mixed recordings with `unsettled`: my run wrote none, and I did not look into why. The truncate run with `unsettled` did not end within 100 s at some seed past its 70th trace; a planted run, not looked into.
- The whole `fsclient` suite, `scripts/lint.sh`, `pathcost.sh`, `fault-cost.sh`, and the merge with main.
- The author's two older failures, `recall-mixed-493540098-3` and `recall-truncate-493540121-2`. I agree each is worth an issue.
