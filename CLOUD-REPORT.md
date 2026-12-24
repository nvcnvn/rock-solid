READY: #509 is found, modelled, fixed and tested; every check asked for passes. #501 has another cause, which stays open and is worse than its issue says.

Final branch: `cloud/cutback-c`, three commits on `origin/cloud/base-stack-j`, then this report. `cloud/cutback` and `cloud/cutback-b` are
earlier states of the same work; drop them. One note was in the mailbox (`notes/cutback.md`), found
before this report was written: the reviewed corrections of the purge model are on `cloud/base-delete7-c`. No purge trace here stalled or
missed a step, so nothing was changed for it; how the two models go together is under "Where this meets the other branches".

- af23b785 models/purge: the rule and `neg-read-past-purge`
- e9145c73 fsclient: the fix of #509
- 78737d86 fsclient: an `fallocate` that made the same mistake (found by reading)

## Read first: #501 is another bug, open, and it leaves a file stuck

#501 (seed 900220) does not have the cause of #509. **A settle can put a purge entry that nobody can decode, and nothing takes it away.**
- A write or a truncate past a gap finds bytes there and settles the file (`Machine.settle`, internal/fsclient/gap.go). If another node
  cut the file to nothing meanwhile, the attributes the settle goes by hold no chunk, and `FS.Settle` (internal/meta/fsops.go:821) writes
  the entry `start 0, end 0, settles`. `DecodePurge` refuses an empty entry (internal/meta/fs.go:322).
- The truncate of the seed reads that entry and answers `EIO` (internal/fsclient/ns.go, `setattr`, step 1). Seen in the run: the value is 16
  zero bytes and a 1.
- Read, not run: the purger passes over such an entry and only counts it (`BadPurges`, internal/meta/purger.go), so it stays. Every later
  truncate of the file then fails `EIO`, and every write or fsync that makes it longer waits for the entry for ever.
- The seed fails on main, and with the fix of #509 alone on main too. It passes on the base because cc95dc5f, a change of the test's
  network, moved its schedule, not because the bug is gone: a script reaches the same entry on this branch. Not fixed, as the brief says.

The script, in the terms of the harness of `gap_test.go`: `gapMount`; `deadWrite(ino, 8192)`; with `held` and `heldLooks` set, a write of
4,096 bytes at 16384, stepped until its look at the gap is out; answer that look; another node's `resize(ino, 0)`; this node's drain;
`purgeNow`; step on. The next read of the purge entry gives `0000000000000000000000000000000001: meta: bad fs value`.
Likely fix: settle nothing when the allocation past the size is empty, and start the call again from the new attributes.

## The cause of #509, in plain words

**The size never grew back.** The stored size is 5632 from the truncate to the end of the run (the purge trace of the seed shows each change).
1. Node B has a write from 8328 to 10424 acknowledged and not committed when node A cuts the file to 5632.
2. The purge has to zero what was cut and first ask B to drain, which ends the claim of B's write. In the seed the purger is held up at
   another file's punch for over 0.4 s, so neither happens yet.
3. A process of B opens the file. B takes the attributes with size 5632, but shows its processes the larger of that and the end of its own
   writes: 10424.
4. It reads at 6968. That is below B's own write and past the cut, so the bytes come from the disks: A's old ones.

An extension waits for the purge entry to go for this very reason. A read did not look at it (`Machine.read`, internal/fsclient/io.go).
A `copy_file_range` from there stored the cut bytes in another file for good.

It is one bug. No refused write raised a size and no purge was skipped. The two `EIO`s of the history are errors the run injects into
metadata reads (`readErrOdds`), one in each call's poll of the purge entry; they play no part.

**The fix** (`Machine.served`): a read past the stored size looks at the purge entry if another node changed the file since the last look.
While a truncate's entry is pending, the read ends at the stored size, since the drain to come cuts the node's writes past it. A settle's
entry cuts none, so those reads go on. It costs one round trip, only in that state. Rejected: a read that waits for the purge, which a
down disk can hold up.

## The models

- **purge** allowed it: its check of a node's reads of its own gap covered bytes that were stale as the write began, not ones cut since. The
  rule is `Served`, checked by `OwnGapReadsZeros`; `neg-read-past-purge` takes it away and fails in 2 s. No action changed, so every
  configuration has the states it had; the check costs 2 to 12% more CPU (two configurations measured).
- **recall** does not allow it: below a node's own writes past the size a read gives zeros (`DVAt`, used by `ReadDirect` and `ReadCached`), so the
  code had left that spec. Its trace check could not say so: no line of a trace records a read. The seed's trace, 386 lines, passes.
- The purge trace check cannot take this seed: it has no line for write-back ("file step 7 has no line"), and the seed writes back.

## Siblings

By a test, failing before the fix (internal/fsclient/cutback_test.go), each writing through and back:
- a truncate, two of them, one with a chmod after it, an open with `O_TRUNC`, a truncate followed by a new owner of the file
- `copy_file_range` from the file in each of these
- `fallocate` and a zero range (one write mode): success with the file left shorter than asked, or a file grown to the end of the write that was cut.
  No cut byte showed. 78737d86, `TestAnAllocationAfterACutGrowsTheFileToWhatItAsked`

By a test that passed before too: a truncate by the same node.
By a test that holds with the fix: a WRITE sent again after a daemon restart, on the disks before or not; a node's reads of its own write while a
settle is pending; a look at the entry that is answered late; bytes written after the purge are kept.

Read only:
- `raised`, `commit` and `setattr` commit a node's writes only with the entry absent, checked in the `Txn`: right.
- `lseek` answers by the size with the node's own write in it: a size too large until the drain, no bytes.
- `stat` and an open show that larger size until the drain too, while reads end at the cut.
- An `O_APPEND` write under a lock (`place`, internal/fsclient/append.go) is placed at that size, so after a truncate made without the lock it can
  land past the new end, over zeros. No cut byte, and not changed.

## Where this meets the other branches

- `cloud/staleattr2-b`: the same function only in `setattr` (this changes the one line that sets an fallocate's size; that branch changes other
  parts), the `plants` struct, and `freeing-space.md`, which conflicts. In purge.tla it changes `DrainStart`, `DrainAnswer`, `DrainTake` and
  `Next`, this one adds `Served` and changes `OwnGapReadsZeros`. A node it no longer waits for closed the file, which ended its claims, so the
  rule here still holds (read, not run). Both together need the ci runs of purge again.
- `cloud/untoldloss4-g`: `read` (one line each, apart), `setattr` and the `plants` struct. It changes `lseek`, not `fallocate`.
- `cloud/base-delete7-c` (the note): purge.tla merges with no conflict, `freeing-space.md` has one. On the merged spec `neg-read-past-purge` fails as
  it must, and `ci-held-cut`, `ci-settle-primary` and `ci-drain-owner` pass; the other configurations were not run on it.
- `git merge-tree` finds no conflict in code or models with the first two; `cloud/untoldloss4-g` conflicts with the base in files not touched here.

## Checks, on 78737d86

First seed drawn: 285530670. Times are wall clock on 4 CPUs shared by all of this, so they are long.

| Check | Result |
| --- | --- |
| Replay of the issue, seed 206026001 | fails on the base in 1 s, passes |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | passes, 136 s |
| `internal/fsclient`, whole | passes, 1,373 s |
| `internal/node`, its client runs: `-run 'Mount\|WriteBack\|Purge\|StoppedClient\|LockerCall\|Session\|ReadBack\|Truncat\|Unlinked\|RestoredVolume\|OperatorFixture'` | passes, 338 s |
| `internal/meta`, `internal/sim/...`, `tools/...`, whole | pass, 252 s; run on 1e89e7d3, which differs only in `internal/fsclient/fileops.go`, `io.go` |
| Truncate run, 1,000 fresh seeds | pass |
| Its three variants (recreating files, xattrs and links, closing silently), 300 fresh each | pass |
| Mount, lapse, adoption and sized runs, ten tests, 300 fresh each | pass |
| Mixed clients run, 300 fresh | pass |
| Undoing run, 2,000 fresh | pass, 135 s |
| `TestConformRecallTruncate`, ten seeds from 206025992, 40 traces checked | pass, 330 s |
| The same, 30 fresh seeds, 120 traces checked | pass, 977 s |
| `scripts/conform.sh plants recall` | 14 of 14 caught, 45 s |
| `scripts/conform.sh plants purge` | 16 of 16 caught, every unplanted trace passes, 627 s |
| purge's ci and negative configurations, all 65 | pass |
| `scripts/fault-cost.sh`, `scripts/pathcost.sh --check purge` | pass, no row changed |

- Of the 1,000 truncate seeds, all are of `TestTheTruncateRunKeepsItsInvariants`; the variants got 300 each rather than 1,000, for time.
- The undoing run caught a mistake of mine on seed 285530684: the first form of the `fallocate` fix (`cloud/cutback-b`) committed the node's
  own write early when another node had only changed the file. It looks at the purge entry now; every seed above ran after that.
- `ci-drain-held` was killed once as the machine ran out of memory, and passed alone in 1,155 s. TLC ran with 2 workers beside the other
  checks, so `ci-settle-cut` (2,490 s), `ci-fence` (2,629 s) and `ci-list` (2,220 s) say nothing about the 600 s and 2,000 s budgets.
- No failure was found that the base has too, but #501 above.

## Left

- #501: the empty settle entry. An entry already on a cluster's list needs a way off it too.
- No trace line records a read, so neither trace check can see a wrong one. A line for the end of a READ's answer would have caught this.
- Not run: `deep` configurations, real kernels (`posix`), the seeds of other packages.
