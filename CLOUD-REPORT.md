# Review of cloud/base-resendmodel at 4ec8310d

**Verdict: FIX.** One thing blocks: commit 1 (ddf22655) breaks all ten configurations of `models/sessions/sessions_bye.tla`. The fix is one line in each. Nothing else found blocks; no byte is lost by commits 2 to 4 in any run here.

Repros are in the two commits before this one. A test named `TestReview...` that fails does so on purpose.

## Findings

### 1. BLOCKING: `UnlockWaitsTxns` is unset in every `sessions_bye` configuration
`models/sessions/sessions_txn.tla:44` adds the constant. `sessions_bye.tla` extends that module, and its ten configurations (`ci-bye-lease`, `ci-bye-lock`, `ci-bye-txn`, `deep-bye-lock`, `deep-bye-restart`, `deep-bye-txn`, `neg-bye-handoff`, `neg-bye-late`, `neg-bye-leased`, `neg-bye-old-lease`) do not set it. Run on the tip: `ci-bye-txn` and the four negatives. The other five lack the same line and were not run on the tip.

    scripts/models.sh ci sessions/ci-bye-txn.cfg sessions/neg-bye-late.cfg
    Error: The constant parameter UnlockWaitsTxns is not assigned a value by the configuration file.

The four negatives pass on main and fail on the tip ("did not violate ..."). Lint does not see it.
Fix: `UnlockWaitsTxns = TRUE` in all ten. Tried in a scratch tree: the three `ci-bye-*` and four `neg-bye-*` then pass; the three deep ones were not run.

### 2. Minor: a truncate that returned can still show the old size and the cut bytes, and an append then lands past them
`internal/fsclient/ns.go:550`, `nodes.go:439`, `models/purge/purge_resend.tla:21`. `foreign()` is true for any call sent again that a record answers, also when the record is of this daemon's *own* Txn, whose first answer was lost. The claims made before that cut then stay until the purge's drain, though the call has returned.

    go test -run 'TestReviewAResentCut|TestReviewAnAppendAfter' ./internal/fsclient

After a cut to 0 bytes returned: a stat says 6, a read gives `"\x00\x00\x00abc"`, and "new" appended under the file's lock is stored as six zero bytes and then "new". An open with O_CREAT and O_TRUNC does this on main too. `truncate` does it only on this branch: main passes that half.
Not blocking, as Linux lets no write of the node be acknowledged beside a resent truncate (below, a), so the truncate half was reached only in the harness. The open half needs a daemon's death before the cut landed, a lost answer to its successor's cut, and a write between.
It answers (e): the window is not only "a write on its way". The spec has it as well: `scripts/models.sh ci purge/neg-review-returned-cut.cfg` reaches it in 3 s.
Suggested fix, not tried: when a record answers a call sent again, end the claims the pending purge's drain would end (`wctime` before the cut's ctime, as `drainAnswer` in `io.go` does). At the least, `purge_resend.tla:21-24` and the comment at `nodes.go:439` should name this case.

### 3. Minor: an unlock does not wait for the raise of a mapped page's writeback
`internal/fsclient/locks.go:552` (`carry`) against `models/sessions/sessions_txn.tla:20`. The spec lets a holder go with none of its daemon's Txns on their way, and says that this holds as the process has no call on its way. A WRITE of the kernel's writeback belongs to no call. If the node has no other uncommitted write, the key is freed while that WRITE's raise is in flight, and the raise lands under the next holder.

    go test -run TestReviewAnUnlockWaitsForTheRaise ./internal/fsclient

Same on main. A program that wrote through a mapping and did not `msync` before it unlocked was promised nothing, so the note should say so, or `carry` should wait for the file's WRITEs.

### 4. Minor: commit 3's rule has no ci or negative configuration
`models/recall/recall.tla:326` (`DVAt`). With the new conjunct out, `ci-late-commit` still passes (3,500,798 states). The commit message says only two deep configurations reach it. `deep-lock-peers` with `MaxLocks = 1` breaks `LockCarriesWrites` at depth 15 in 174 s on 2 workers here, so it fits as a negative, given a constant for the rule. The configuration is `review-resend/landed-read.cfg`; it fails only with the conjunct taken out.

### 5. Minor: a sentence of recall.tla is not what the code does
`models/recall/recall.tla:54`: the lock's next holder "shows and sends nothing of the file before" its first look. A write inside the size it holds is sent with no look (`go test -run TestReviewTheNextHolderLooks ./internal/fsclient`, same on main). By reading, this does no harm: such a write saw nothing, so a late commit after it leaves what one before the grant would.

### 6. Minor: no test tells `!o.foreign()` from `!o.replayed`
That mutant of `ns.go:550` passed the resend, truncate and fallocate tests (a subset, not the whole package). It would bring finding 2 to every truncate whose answer is lost. `TestReviewALiveDaemonsCutAnsweredByItsRecordEndsEarlierWrites` passes on the tip and fails on the mutant: worth keeping.

## The brief's questions
- **a.** SETATTR and FALLOCATE both end in `setattr`'s step -1. CREATE with O_TRUNC goes by `byAnother`, which clears `o.trunc` first. I found no other path. This is from reading, plus the real mount.
- **Real mount** (Linux 6.18, two client nodes; the daemon killed between the Txn and its answer, the successor's answer held for 3 s while a descriptor and a mapping write): truncate, ftruncate, a truncate up, fallocate and the open all end with the expected bytes, the same on both nodes. No write was acknowledged, and no page written out, beside a truncate. A build with the new condition removed gives the same bytes, so the mount does not show that the condition is needed; the harness tests do. The open went out as a SETATTR: a CREATE needs another node to make the name between the kernel's lookup and its create, which I did not stage.
- **b.** Shown for the kernel: beside an unanswered FALLOCATE a mapping's page is written out (`sync_file_range` returned), while `msync` waits for the inode's lock. A lost byte was not shown on a mount. By reading, that takes a kernel size above what the dead daemon committed (say, an earlier daemon's lost claim), and the dead daemon's Txn landing after its successor read the file.
- **c.** No harm found. A leader that has not seen the fence takes the late commit only while the file is as it compares: after another node's truncate, truncate and regrowth, append or unlink it changes nothing, and after a write inside the size both stand (`go test -run TestReviewAFenced ./internal/fsclient`, passes). `floor.go` refuses it once a message of the next holder's carried the newer table.
- **d.** `CutSince` for every node, not only a fenced one: `ci-late-commit` has the same 3,516,966 states, so it hides nothing there. Leaving out `OwnGapReadsZeros` does hide finding 2.
- **e.** Not all: see finding 2. In the file itself the cut bytes do not come back, as a commit past the size waits for the purge. The wrong size can become durable through an append under a lock, and the bytes through any program that copies them.

## f. Each guard taken out, one at a time
| Where | Fails, so it is needed | Survives |
|---|---|---|
| `ns.go:550` | `!o.foreign()`, also for SETATTR or FALLOCATE alone | `!o.replayed` for `!o.foreign()` (finding 6). The three older conjuncts survive a small subset of tests; not run on the whole package |
| `purge_resend.tla`, on `ci-replayed-cut` | `held' = held` in `RNext`; `ReplayedCutRereads` (its negative) | `Ready`, `Free`, `~Own` in `CutSend` and in `CutReplayed`; `Ready` in `CutAnswer`; `inc'`, `purger'.at` and `ghost'.trunc` in `RNext`; `Past`'s bound; a live answer that ends no claim at all |
| `recall.tla`, on `ci-late-commit` | `to # was => CutSince = {}`; `failed \ back`; `FencedRefused` (its negative) | `DVAt`'s conjunct (finding 4); `\ CutSince` in `S`; `fenced` and `sn # 0` in `CutSince`; `~over` in `back`; `Max(store, sn)`; `hist.back` in `Newest`; `~fenced[m]` in `Grant` |
| `sessions_txn.tla` | `UnlockWaitsTxns` (its negative) | |

`~Own` in both places and `Free` in `CutReplayed` also survive a configuration with two truncates and one write (5.7 million states). A survivor is a guard that these configurations do not need, not a fault. The recall ones ran on `ci-late-commit` alone.

## Checks on the tip
| Check | Result |
|---|---|
| `MODEL_GATE_BASE=924065b8f scripts/lint.sh` | passes |
| `purge/*replayed*`, ci and negative | 2 of 2 pass |
| `sessions/*txn*`, ci and negative | 8 of 9 pass; `ci-bye-txn` fails (finding 1) |
| `models/recall`, negative | 56 of 57 pass; `neg-release-forgets-peers` not run |
| `models/recall`, ci | 24 of 29 pass, `ci-late-commit` and every `ci-lock*` among them; not run: `ci`, `ci-late-attrs`, `ci-raise`, `ci-raise-lapse`, `ci-commit-drain-two` |
| `internal/fsclient`, whole | passes, 1,422 s |
| its importers `internal/frontend/fuse`, `internal/node`, `cmd/rock-solid` | pass |
| scripted conformance traces, recall and purge | pass |

## Fresh random round
- **Seeded tests of `internal/fsclient`, first seed 214387074:** no failure. 14 of the 21 tests ran all 400 seeds. The other 7 ran out of time: `TestAMountsHistoriesKeepTheirInvariantsCopying` ran 100, and these ran 50 each: `...HistoriesKeepTheirInvariantsWritingBack` and `...ClosingSilently`, `TestTheTruncateRunKeepsItsInvariantsClosingSilently`, `TestTheMountsAdoptionRunKeepsItsInvariantsClosingSilently`, `TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther` and `TestTheMountsSizedRunKeepsItsInvariants`.
- **Conformance sweep, first seed 114244225, 40 seeds:** 433 of 440 traces pass and 7 fail. I replayed all 7 on main (924065b8): six fail there at the same line, and `recall-mixed-114244246` gives no verdict on either side (402 s on the tip, 521 s on main). None is this branch's, but a gate that draws them fails:
  - `TestConformPurgeTruncate`: 114244234 (line 139), 114244239 (line 115), 114244261 (line 416)
  - `TestConformRecallMixed`: 114244251 file 3 (`ExtensionNeverExposes` at line 95), 114244246 (no verdict)
  - `TestConformRecallTruncate`: 114244238 file 3 (line 312), 114244251 file 4 (line 85)

  Replay: `RUN=<test> FIRST=<seed> COUNT=1 scripts/conform.sh`. I did not look for their cause.
- The sessions model has no conformance traces, so nothing was swept for it.

## Not checked
- The recall configurations and the seeds named above as not run: the machine's five hours ran out.
- No deep configuration, `deep-late-commit` and `deep-replayed-cut` included.
- `govulncheck`, skipped as the brief says.
- The kernel's source: what I say of Linux is what 6.18 did here.

To run the real mount: apply `review-resend/hook.patch`, build `cmd/rock-solid`, then as root `python3 review-resend/real.py <binary> 21000` (killed after the Txn landed) or `real-send.py` (killed before it was sent).
