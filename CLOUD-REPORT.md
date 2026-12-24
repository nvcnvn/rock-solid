READY: the four commits stand on base-stack2 with six small ones after them; every check passes and the fresh round is complete. One conformance trace of 553 fails, a gap of the purge trace mapping that the base has too (finding 1).

# Finish #482: a late second copy of a request changes nothing (last round)

Drop this commit before landing. To land: the ten commits under it, `origin/cloud/base-stack2` (63ff59e77) `..48d996fed`, plain, no merges.
Your note of 12:50 in the mailbox I found and followed (below). No other note.

| Commit | |
| --- | --- |
| b38d58c1, 8a8818f7, bff3a74f, e7809bb2 | The four of #482. "Fixes #482" is in 8a8818f7 |
| 14b1baef | The excuse of seed 32566900 (point 2) |
| 52276c93 | The late close, mount and owner together (point 4) |
| 6a7d8c5e | **The base's fault, not #482's:** `internal/meta/ctlhost.go` has 1,001 lines on base-stack2, so lint fails there. One method moved. Drop it if the base has its own fix |
| c693d274 | Your c9d32856, picked |
| 4c0bec37 | A comment on what the copies after the answer are now |
| 48d996fe | A plant's fixed seed that the four commits moved (below) |

## 1. The four commits on base-stack2

The tip in the brief, `805701d7a`, names no commit: the first eight characters do, `805701d77`. Two conflicts, both in 8a8818f7; the other three went on unchanged (`git range-diff`).
- `docs/design/protocol-models.md`: each side adds rows to one table. Both kept.
- `internal/fsclient/runchecks_test.go`: the base took out the seed scan of `TestTheAdversaryCatchesAReadPastAWrite` for a script; the four only moved its first seed, to 1159. The base's side kept, so finding B3 is void.

## 2. Seed 32566900: the test's gap, not a product fault

- **The design says every change of every process fails.** `docs/design/sessions.md:125`: while a lock is left the mount answers `EIO` "to every request that changes the file system, of any file and process", and rejects refusing only the owner's or only the locked file's. (`fsclient.go:633`, `locks.go:963`.)
- **Cause, run on 805701d77:** client 138's unlock failed with `EIO` just after its session was fenced, so it still held the lock. The run ended the hold when the unlock was called (`mixRun.letGo`), so its excuse for left locks did not see it. On base-stack2 this seed passes, as its draws moved; with the fix put on 805701d77 it passes there too.
- **The excuse now** (`leftUnlocked`, `mixrun_test.go`) needs both: the daemon itself says it refuses changes (`Mount.Refusing`), and a process's unlock failed before the new session and its close has not returned. Only for a write or append.
- **It still catches the rest:** nine cases, among them the daemon silent, no longer refusing, the unlock done, the file closed. A new plant, `leftSticks` (a mount that never forgets a left lock), fails the mixed run at 40 of 40 seeds and a script.

## 4. The late close after a reconnect: harmless

There was no such test: `TestAConnectionReadLateCarriesNoMessage` is the driver alone, `internal/meta/lateclose_test.go` the owner alone. New: `TestALateCloseOfAnEarlierConnectionFreesNoFileOpenedSince`
(`internal/driver/tcp/lateclose_test.go`), a real mount and a real owner over the TCP driver on sockets. The close stalls on one connection, goes again on the next, the file is opened again and unlinked, and then the
owner reads the first connection's bytes. They are the hello alone; the file stays until its last close. With `sendUnheard` planted, the owner frees the open file.

Not through the kernel: `/dev/fuse` was not used here.

## Your note: the made-up copy

- Picked, `after()` kept. `TestACallOnANameIsDoneOnceWithACopyOfAnyTxn`, 60,000 seeds from 2147483923000, 2147483927348 among them: PASSED.
- The copies after the answer are the same `x.late`, so none is made up now and none had to be kept: over 2,000 seeds the shard refuses 1,016 for the mark.
- **What it costs:** with the mark planted out, over the default 500 seeds the `Unanswered` test still catches a copy doing its work (seed 75), while `AnyTxn` fails only as no copy was refused for the mark. The scripts and the late-copy run still show the harm.
- **Can such a copy come about? I found no way** (read, not run). The router sends a Txn again unasked only after `NotLeader` or `ErrBehind` (`route.go:419`), and a replica gives both only before it proposes (`shard.go:231`, `floor.go:213`). A new owner's ask moves Reads in flight, never Txns (`route.go:333`). A lost connection, an answer that does not decode and an overload all reach the mount, which marks the call as sent twice (`txn.go:42`).
- A Read that opens or closes a file does go to a new owner unasked while the old one may still hold the first copy. Its later open goes behind it on that same connection, and a new connection ends the old one, so it stays in order. Read, not run.

## Findings of the checks

1. **`purge-truncate-33` finds no step at line 129** (scan). Not #482's: a gap between the purge spec's trace mapping and the code, both the same as on the base. A mount closes a file while a drain waits for it, its answer comes after the close, and it opens the file again before the drain ends.
   The code takes the answer (`openreg.go:474`); the mapping lets it pass as a stutter, so the spec waits for that mount again once it is back in `reg`. The code is safe there as I read it: the new open came after the cut.
   Shown: the trace is the same byte for byte with the mark planted out; with the three lines of the reopening cut out TLC passes the scan; the base's own code gives that sequence in a script. Not shown: the base at another seed (none of 182 has it), as seed 33 runs otherwise there and passes. Left as it is.
2. **`TestPlantedDropAtEveryRestartFailsTheAdoptionRun` failed on this branch**, not on the base: its seed 2 no longer shows the planted bug, as the runs' request numbers changed. 26 of 31 seeds do; it scans now (48d996fe).
3. By the way, on the base: `purge-truncate-1082` and `-1172` find no step for a `txn` line (257, 203). Not looked into.

Known and left, as you said: `recall-mixed-32566726-2`, `purge-truncate-32566725`, `purge-run-32566717`, the truncate fault of #509. None came up at my seeds.

## Checks

Tips: A = 6a7d8c5e, B = 4c0bec37, C = 48d996fe, the final one. A, B and C differ in test files of `internal/fsclient` alone. Fresh seeds start at **401018438**, drawn here.

| Check | Tip | Result | Time |
| --- | --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | C | PASSED | 371 s |
| `internal/fsclient`, whole | C | PASSED | 1,056 s |
| `internal/node`, whole | B | PASSED | 1,282 s |
| `internal/meta`, whole | A | PASSED | 141 s |
| `internal/driver`, `loop`, `sim`, `ops`, `trace`, `frontend` | A | PASSED | 247 s |
| `cmd/rock-solid`, whole | A | PASSED | 348 s |
| `scripts/models.sh ci replay connect`, 9 configurations | A | PASSED | 39 s |
| `scripts/pathcost.sh --check`, 7 models | A | PASSED | 90 s |
| `scripts/fault-cost.sh` | A | PASSED | 83 s |
| Conformance, recall, seeds 0 to 39 | A, B | 318 traces PASSED | 3,075 s |
| Conformance, purge, seeds 0 to 39 | A | 124 PASSED, 1 FAILED (finding 1) | 982 s |
| Conformance, 10 fresh seeds | B | 80 recall and 30 purge PASSED | 1,006 s |

**The fresh round is complete, no failure:**

| Package | Tests | Seeds of each | Tip |
| --- | --- | --- | --- |
| `internal/meta` | 20 | 300 | e7809bb2; its test binary is the same on 52276c93, and A only moves a method |
| `internal/node` | 23 | 100 | A, but 9 of 177 parts on 52276c93 |
| `internal/fsclient` | 27 | 300 | A; the three interleaving tests again with your correction |

About 3 hours of 3 processes. GC was relaxed (`GOGC=400`), which changes no result.

Two runs were lost to my own handling and done again: a whole `internal/node` killed for memory (I had set no limit), and a lint I stopped by mistake.

## Left

- Finding 1's gap in the purge trace mapping, and the two of the base in finding 3.
- Not checked: `deep` configurations, a real cluster, `scripts/fuse-review.sh kernel`.
