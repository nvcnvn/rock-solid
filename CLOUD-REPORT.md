DO NOT LAND: a resent `O_TRUNC` open or truncate can drop a write acknowledged after the cut, and an fsync of it returns 0 without it.

Two findings lose synced data. The first is new with this change and blocks it. The second is on main too, and is the answer to your note of 07:36. The rest are follow-ups in the spec. Base: `origin/cloud/base-batch1225p`.

## BLOCKING: the `ctime` guard compares with the wrong ctime
`internal/fsclient/nodes.go:457`, `tookLeft` (run). The call reads the attributes and the purge entry at once. It ends the claim of any write sent under a ctime older than the file's newest one, where the rule needs the cut's. Another node's chmod, chown, link or commit moves the newest one too:

1. The record answers the call. The entry's read is answered first: the cut's purge is still pending.
2. The purge ends. A program on the node writes past the cut and is told the write is done.
3. Another node changes the file's mode.
4. The attributes' read is answered. The write's ctime is older than the file's, so its claim ends.

The node then reads short, and the next fsync returns 0 with the write outside the file's size.

- **Replay:** `go test ./internal/fsclient -run TestAWriteMadeBetweenTheReadsAfterAResentCutStaysThoughTheModeChanges`. Both calls fail with the rule and pass without it (`replayShowsCut`), so this change brings the loss.
- **On a real mount:** by the author's reading of Linux, a truncate lets no write in beside it. An `O_TRUNC` open does. For the open the file must also not be empty when the call is sent again; in the test another node wrote it since and cut it to 1 byte. It is a rare order, and the loss is silent.
- **A fix I tried in a scratch checkout, not pushed:** read the attributes first and keep their ctime for the comparison, then read the entry, and only if a claim is older than that ctime. This test passes with it, and so do the author's tests of the rule but the three that count two reads at once (`resenddeletion_test.go:34`, `:78`, `:156`). It costs a round trip more only where a claim may end. I ran only the tests of resent and replayed cuts on it.
- **The spec hides it:** `purge_resend.tla` takes both reads in one step and says that is safe in any order, as `Doomed` spares a write made since. That comment is wrong once another node moves the version.

## Seed 322167608790: a fault is left, on main too, and a real cluster can meet it
**The first commit does not cure it, it only moves the schedule.** Inode 0x203 was not freed: the truncate run removes no file. I traced the seed with and without the commits (run):

| Time | What happens, the same in both |
|---|---|
| 27,316,169 | client 82 has 23,792 bytes written and 7,080 committed, and truncates to 16,072. The transaction is on its way for 2.8 M ticks. |
| before 30,086,298 | the node's session ends, 23 to 24, which drops the claim of its uncommitted writes |
| 30,084,288 | the transaction lands and leaves a purge entry from 16,072 on |
| 30,086,298 | its answer comes. The node now shows 7,080 bytes, so it takes the truncate for a growth and does not note that a purge is pending |
| 30,113,762 | write 244, 18,768 to 26,720, is acknowledged without waiting for the purge |
| 31,112,560 | the purge has zeroed it and ends |
| 31,170,111 | an fsync of it returns 0 |

The first read that the first commit adds comes at 31,516,752, on another file. The bytes are lost by then, and the later calls differ, so no client reads the zeros.

- **Cause:** `internal/fsclient/ns.go:573`. At the answer `cut` is judged by what the node shows then (`s.Size < shown(n).Size`), not by the transaction it sent. Only `cut` sets `n.lowered`, which makes a write wait for the purge.
- **Scripted:** `TestAWriteWaitsForThePurgeOfATruncateThatOutlivedItsSession` reads three zero bytes of a synced "new". It fails on main's tip too.
- **On a real cluster:** a program truncates a file below its own unsynced writes but above the committed size; the node loses its session before the answer comes; a program opens the file again and writes past the new size before the purge ended. No clock has to be wrong.
- **A fix, not tried:** keep in the op that its transaction was built by `Truncate`, and set `n.lowered` at the answer by that. An `O_TRUNC` open takes the same line.

## FOLLOW-UP
1. **`hist.back` hides a cut byte that comes back** (`models/recall/recall.tla:1518-1523`, run). A landing takes its writes out of `hist.failed`, also those a truncate cut. With `\ CutSince(n)` removed from `S`, a late commit brings a purged byte back into the file, and every invariant of `deep-late-commit` still passes. The spec as written does not do this; the net under it has a hole. `back` should leave out what `tf.pz` covers.
   To see it: `deep-late-commit` with regions {0, 1}, 3 writes, no lock, Tier 1 alone, over the history: a writes 1 and commits, writes 0 and sends the commit, is fenced; b truncates to 0, the purge runs, b writes 1 and commits.
2. **`hist.back` takes in writes that were never lost** (same lines, run). A commit lands, its answer is lost, it is sent again, and the node is fenced: the second landing puts a committed write into `back`, and `Newest` no longer asks it of any reader. It needs `MaxLost` 1 beside a fence and `SplitCommit`, which no configuration has, so nothing is hidden today. `back \cap hist.failed` closes it in the 645,224 states I ran, unfinished; without it TLC fails at 46,508.
3. **`Grant` ends more than the code refuses** (`recall.tla:1420`, `FencedRefused`, run). The code refuses a fenced node's commit under the next lock only if that node held the lock, as the key carries the table. One that held none lands under another node's lock while the leader has not heard of the fence: `TestAFencedWritersLateCommitUnderAnotherNodesLock`. A lock promises nothing against a writer outside it, so the comment and the rule are wrong, not the code.
4. **Five parts have no positive `ci` configuration that fails without them** (run):

| Removed from the spec | `ci-gap-settle-fence` | `ci-late-commit` | Elsewhere |
|---|---|---|---|
| `~PurgedSince` | fails, `NoRegrowOverPurge` | passes | |
| `CutSince = {}` | passes | passes | `PurgedSince` implies it, by reading; both removed fails |
| `\ CutSince` in `S` | passes | passes | follow-up 1 |
| `Uncovered` | fails, `ExtensionNeverExposes` | passes | |
| the commit's own writes in `back` | fails | fails | |
| `failed \ back` | fails | fails | |
| `hist.back` in `Newest` | passes | passes | cache modes, no truncate or lock: fails, `NoStaleReadWriteShared` |
| `Max(store, sn)` of a fenced node | passes | passes | the same with 2 writes: fails; `deep-late-commit` has 1 write |
| `Grant` ending the commit | passes | passes | only `over`, in `neg-fenced-commit-lands`, tells |

## NIT
- `recall.tla:1522`: a fenced node's landing ends another node's close floor of a region whose newer bytes it leaves in place (`Superseded(@, S)`). It takes three nodes, which no such configuration has (run, TLC fails at 53,711 states).

## Your questions
1. **Does the code refuse what the spec refuses?** Yes but for follow-up 3. A late commit is refused over a truncate and back to the same size, and over a settle, with the purge pending and ended (`TestALateCommitIsRefusedOverACutAndASettle`).
2. **`served` and `leftByCut`:**
   - The callers are a read, a copy and an fallocate through `served`, and `tookLeft`. `served` compares no ctime, and a write acknowledged during a read overlaps it, so I found no second fault there (read).
   - A daemon that dies, or a file removed and freed with the cut's entry merged into the deletion's, before any answer the call waits for, ends well (`TestAResentCutEndsWellWhateverComesBetweenItsReads`).
   - An inode number is never used again (`docs/design/metastore-keys.md:130`), so no file comes back under one (read).
3. **A second window:** yes, the blocking finding.
4. **The joined stack:** I found no fault in reading the ten commits against rename, adoption and the symlinks. A successor adopts no claim on a size, so `tookLeft` meets none of a predecessor's.

## Checks
On the base itself, 4 CPUs shared by three to six jobs, so the times say nothing of a budget. My commits add tests alone.

| Check | Result |
|---|---|
| `scripts/models.sh ci`: `recall` 93, `purge` 84, `sessions` 63, one TLC worker each | all as they should |
| Conformance of recall and purge: scripted; seeds 0 to 39 and 20 fresh from 558533790 of the six seeded tests | 718 seeded traces and the scripted ones pass |
| `internal/meta`, `internal/fsclient`, whole | pass, 151 s and 2,170 s |
| 500 seeds from 558533790 of each of 17 tests: 4 of the truncate run, the lapse run, 6 of the adoption run, 5 of the mounts run, the resent calls | one seed fails, below |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | passes, 189 s |

- **The failing seed fails on main's tip too:** `go test ./internal/fsclient -run '^TestTheMountsAdoptionRunKeepsItsInvariantsWritingBack$' -seed 558534199 -seeds.first=558533790`. Client 1's close returns 0 though a flush of its file was refused before it. I did not look for the cause.
- `recall/ci-append-fence` was killed once for lack of memory, which my own runs beside it had used, and passes when run again.

## Not checked
- The deep configurations, `deep-late-commit` and `deep-replayed-cut` among them. The mutations of the cache modes ran on cut-down copies.
- `scripts/pathcost.sh --check` and `scripts/fault-cost.sh` by themselves, the conformance plants, `internal/node`, and a real mount.
- The two follow-ups on `hist.back` as spec changes: I tried them on copies, not over all configurations.

## On the branch
All of it is `internal/fsclient/reviewresend3_test.go`. Two tests fail on purpose, each until its fix: `TestAWriteMadeBetweenTheReadsAfterAResentCutStaysThoughTheModeChanges` and `TestAWriteWaitsForThePurgeOfATruncateThatOutlivedItsSession`. The other three pass.
