DO NOT LAND: the last commit, 8025d09e3, opens a way to cut bytes another node has fsynced, which its base does not have. It needs one more condition in one line. The eleven commits below it can land.

Reviewed: the last twelve commits of origin/cloud/base-attrjoin (5d522e527 to 8025d09e3, over #556's b59affd87). "The base" is 2f9c456e1, below #556. No mailbox note was found.
Every test named here without another place is in `internal/fsclient/reviewattrjoin_test.go`, which stays out of what lands until its fixes are in.

# Findings

## 1. BLOCKING: a refused mapped page takes the O_DIRECT mark off a handle (run; worse than the base)

`internal/fsclient/fsclient.go:665`, commit 8025d09e3. A program has a file open with O_DIRECT and also mapped.

1. Its node lost its session and refuses every change, as a process there still holds a lock from before.
2. A write past the end through io_uring is refused.
3. The kernel writes a mapped page back through the same handle. That WRITE carries no open flags, and is refused too. The daemon now notes "not O_DIRECT" from it.
4. The lock is let go, and Linux's truncate that undoes step 2 arrives. The daemon takes it for a program's and cuts what another node wrote and fsynced.

- Replay: `go test ./internal/fsclient -run TestAMappedPageRefusedForALeftLockKeepsTheHandleDirect`. It fails here. It passes on the base, and here with the note put back behind the refusal: there a refused WRITE changed no mark.
- That the kernel does step 3 so was seen on Linux 6.18.44 with a small FUSE server: the write through the handle came with flags 0140002, the mapped page with flags 0 and FUSE_WRITE_CACHE on the same handle, and then the truncate after the failed write.
- Fix, tried and not committed: note the flag only of a WRITE without `fuseproto.WriteCache`. Both tests of findings 1 and 2 then pass, and so do 836 scripted tests of the package.

## 2. FOLLOW-UP: the same with no lock left behind (run; as on main)

The same line, older than this branch: a mapped page that is written back normally between the failed write and the truncate does the same. `TestAMappedPageWrittenBackBeforeAnUndoingCutsNothingCommitted` fails here, on the base and on origin/main. The fix of 1 closes it. The list of what can still be lost in docs/operator/concepts/guarantees.md does not have this case.

## 3. FOLLOW-UP: a LINK sent again after a restart leaves a claim that a commit ended (run; no worse than the base)

`internal/fsclient/nodes.go:483`, `tookLeft`. It sets `since`, which belongs to the call that holds the file. A LINK holds no lock on the file, so it writes over the `since` of an fsync on its way, and the node goes on showing its old size after another node's truncate: #550 again, after a restart.
`TestALinkAnsweredFromItsRecordBesideAnFsyncLeavesNoClaim` fails. On the base it fails with and without the LINK. Setting `since` only where `n.busy == o` makes it pass, with the same 836 tests. By reading, it can only keep a claim too long, never end one early.

## 4. FOLLOW-UP: #550's expected failure is still listed (run)

`scripts/conform.sh:60` still lists `recall-truncate-2-3` under #550. It passes now, and the script says so. The issue says that the fix removes the entry. No commit says `Fixes #550`.

## 5. FOLLOW-UP: a test that holds nothing, and three rules with no test (run)

43 rules were changed one at a time, each against the 836 scripted tests that take up to 1.2 s. 26 changes made a test fail. The 17 others:

| Rule taken out | What it would do | Now |
| --- | --- | --- |
| `count`: the first write after a told loss has the state written anew (`owed`) | a later loss is told to nobody | `TestAWriteAfterAToldLossChangesTheState` is meant for it but passes without the rule: its fsync commits what the file owes. `TestAWriteBeforeAnyFsyncOfAToldLossChangesTheState` fails without it |
| `cutTo` also cuts `since` | a commit answered after its session ended brings back a claim on a lost write, and the next fsync makes the file longer | `TestAnAnswerAfterTheSessionsEndBringsBackNoClaim` fails without it |
| `past` ends the answered end alone | a crash reports a loss that never was | `TestASizeThatCoversTheAnsweredWritesEndsTheirClaimAlone`, of the function alone |
| a create answers with what its open's registration read | it answers size 0 over another node's close | `TestACreateShowsTheCloseItsRegistrationRead` fails without it |
| a settle's drain keeps the claim inside the size | unknown | NIT: no test; 20 seeds of the truncate run and its plants pass without it too |
| `tookLeft`'s `carries` for a SETATTR, and its exception for a raise | a claim kept too long, if anything | NIT: no test |
| `create` takes a replayed answer's attributes; `add`'s `>=` at the same end | unknown | NIT: no test |
| a drain beside a pending truncate keeps what lies past the size | the `replyCuts` plant, which is the same change | the planted truncate run catches that plant (the whole package passed) |
| `cut-any-size`, `times-no-carries`, `cut-no-cutTo`, `past-acked-cut`, `undone-raw`, and `read` or `passed` alone in `create` | nothing: another line does the same | read: no test needed |

## 6. FOLLOW-UP: the trace check takes a recording the store can't produce (run; the base refuses it)

`models/recall/trace_recall.tla:145`, commit 50d5becfc. A truncate with no answer may now land until its node's next call that sets the size or the times. A commit of the same node in between should end that too: it moves the mtime, and the truncate compares all attributes, so the store refuses it. The check lets it land. It would pass a daemon whose abandoned truncate cuts bytes its own later fsync stored.

- Replay: `CONFORM_DIR=$d go test ./internal/fsclient -run TestReviewPlantsOfALateTruncate`, then `scripts/conform.sh $d/recall-review-late-*.trace`. `after-its-own-commit` is accepted here and refused on the base. `after-its-own-truncate` is refused on both.
- No daemon that does this was found. The other loosening, b288234ec, still refuses its plant (`forgetsBeside`).

# What was looked for and not found

- **A claim ended too early (question 1, read).** Each Txn that ends one compares the size it was built on (Extend, Touch and SetAttr do), so the size covered the writes at that moment. A later smaller size is then another node's, and the writes lie in chunks it cut. Holds for a refused call, one with no answer, a late answer, a truncate up, a write that ends at the size and a truncate that leaves no purge entry.
- **Code against model (2).** Two differences, both older: a direct write's raise stores less than the node shows, and a drain that comes late keeps writes past the size. Neither is in recall.tla. The trace check is finding 6.
- **A program's own ftruncate (3, read).** It is never swallowed silently. Where the daemon can't tell the caller it answers EIO, and only on a handle that writes with O_DIRECT or was opened for direct I/O. 8025d09e3 adds the handles whose direct writes were all refused.
- **Three nodes, a restart (4).** A resent create reads the file again, so it can't put old attributes over newer ones (read). The runs that restart daemons and mix nodes passed.
- **With #556 (5, read).** The kernel lets no write of the node beside its own ftruncate, and one beside an open with O_TRUNC may come before it. No order was found that needs both changes.
- **Cost (7, run).** Overwrite, append, extension, fsync, small synced write, raise and truncate, with and without write-back: the same Txns, the same number of operations in them, and the same state writes as the base. Counting a write allocates nothing; `BenchmarkABufferedWrite` 0 allocs/op on both.

# Checks

On 8025d09e3 plus this review's tests. 4 CPUs, most of it side by side.

| Check | Result |
| --- | --- |
| `internal/fsclient` whole | pass, 1,401 s |
| `internal/sim/...`, `driver/tcp`, `frontend/fuse`, `trace`, `tools/recalldata`, `cmd/rock-solid`, `node` | pass; node 876 s, cmd 416 s |
| `scripts/fuse-review.sh kernel`: real FUSE mounts on Linux 6.18.44 | pass, 81 tests, 489 s. The author had run none |
| Recall and purge traces, scripted and seeds 0 to 39 | 509 pass, 63 min |
| The same, 40 fresh from 888462780 | 509 pass |
| `conform.sh plants recall`, `plants purge` (seeds 0 to 9) | all caught |
| All 62 negative recall configurations | each fails as it should |
| `pathcost.sh --check recall purge`, `fault-cost.sh` | pass, 18 s and 168 s |
| `lint.sh`, `MODEL_GATE_BASE` at the base | pass, 333 s |
| 1,000 fresh seeds each from 437604615 of 23 runs: the truncate run in its 4 forms, the crash run in 4, the adoption run in 4, the lapse, mixed clients, sized, lock and hand-on runs, the undoing of direct calls, the two runs of racing names, moving directories, every call resent after a restart, and late copies of a Txn | 23,000 pass |

# Not checked

- The `ci` and `deep` recall configurations; no round.
- Findings 1 and 2 end to end on a real mount: the daemon's side is scripted, the kernel's side was seen with the small server.
- `heard` across a rollback to an older release, only read.
- The changes of the simulated kernel (22be1c927) were not taken out one by one.

Tokens: session=8bc759db-380c-5c44-a7b9-97b990e2a2da fresh=336567 cached=20157914 out=88711
