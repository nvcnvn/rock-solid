READY: review of cloud/base-client8 over cloud/base-delete7-c. Verdict: LAND. Nothing blocking in the change; the base under it fails lint (section 5).

# Review: #477, #478 and #504

No mailbox note was found, at any look. Nothing was fixed. Repros: `internal/fsclient/review_client8_test.go` and `review_client8_trace_test.go`
on this branch. The two dropped scripts, ready to take, are on `cloud/review-client8-b`.

## 1. Findings

All MINOR. None loses data or returns old bytes where the base did not.

1. **A chmod, utimes or truncate held in a lapse keeps the file taken, so the owner's drain gets no answer** (run). `showable`, `attrs.go:131`,
   keeps the inode's lock over its second read. The base answers such a call in the lapse, and then the drain. A LOOKUP or GETATTR held in a lapse does
   not hold a drain back, and the author's test asks for that; for a SETATTR nothing does. The freeing of the cut space, and another node's
   extension over it, wait until the lease runs. An eviction for the silence is refused while the control plane kept the node from serving
   (`freeing-space.md`, read). `TestReviewADrainIsAnsweredWhileAChmodIsHeldInALapse` fails here, and the same steps pass on the base.
   Fix: in `showable`, after the fetch, `if !o.trunc { m.unhold(o, ino, out) }`; the change has landed, and a CREATE still needs the lock for its open.
   Tried: this test and every new test of the change pass with it. Not run over seeds.
2. **A handle can be told twice of one loss, after a restart** (run). Two handles of a freed file: the first's fsync fails, the daemon restarts, the
   second's fsync fails, and then the first's next fsync fails again. A successor takes a `Lost` handle as uncommitted writes (`adopt.go`, `n.wrote`), its
   commit finds the file gone, and `commitLost` (`io.go`, `commit`) tells every handle anew. Before #504 the results were 5, 5, 0, 0; now 5, 5, 5, 0.
   It is a false error, never a missed one. `TestReviewAToldHandleIsNotToldAgainAfterAnotherCrash`.
   Fix: where the uncommitted writes are only those a predecessor already gave as `Lost`, end the claim without telling again.
3. **An open(2) that made its file can hide a close from a later open, for up to 1 s** (run on the machine, the kernel's part read; older than this
   change). Another node renames the new file and closes it with data before the CREATE is answered; a process here opens the new name, and its
   LOOKUP is in hand when the CREATE answers size 0 with a timeout of 1 s. The kernel then drops the LOOKUP's attributes. The message of 468f581c5 calls this
   answer harmless, as "no request sent before names" the inode; this LOOKUP comes after, by another directory. MKNOD answers the same way (read).
   `TestReviewACreateThatMadeItsFileHidesNoCloseFromALaterOpen`. Fix: no timeout in `handOut` and `create` when a later request waits
   for the inode or `looking` holds, as `landedEntry` does.
4. **Beside a SETATTR, a new open followed by `mmap` or `sendfile` can keep the old size until something asks for the attributes** (read; older). A LOOKUP that has
   not read its entry does not make the SETATTR read again (`showable` counts only `overtaken`), its own attributes are dropped, and neither call fetches
   them. `guarantees.md` speaks only of a program that opened the file before the change. Fix: a sentence there.

## 2. Every reply that carries attributes

| Reply | What keeps it from being older than what the kernel has |
| --- | --- |
| LOOKUP, GETATTR, STATX | `current`: fetched again after a later request, an own change or a lapse; parked in a lapse |
| SETATTR | `showable`, once landed: read again beside a later request for the attributes or in a lapse; no timeout for a file |
| The undoing of a failed direct write | the same, by `undone` |
| LINK | the same; its Txn checks the attributes whole; no timeout beside an unread LOOKUP or after a failed read |
| CREATE that cuts its file | the same; registered again after an owner's failure or a restart it answers from that read (`createRegistered`) |
| CREATE that opens a file already there | `stale`, the strictest rule, and parked in a lapse |
| CREATE, MKNOD, MKDIR, SYMLINK that make it | nothing: finding 3; in a lapse the timeout is 0 |
| READDIRPLUS | node ID 0: the kernel takes no attributes |
| FALLOCATE, WRITE, COPY_FILE_RANGE, OPEN | carry none; the first three move `attr_version`, as the design says |
| A resent request's, an adopted daemon's | fetched by the successor, so after any answer of the predecessor; its requests are read before the first is served |

- **Lapse, stopped process, resume:** `Leased` moves `ran`, so every earlier fetch is stale, whether or not a pass saw the lapse.
- **Nothing hangs beyond the lease itself** (read, but for the runs named). `Leased` runs each parked request once; no path ends or parks one twice. A fence ends each,
  by EIO through an old handle. After an unmount the handles wait for the parked ones, as their commits would for the lease. A successor gets held ones resent.
  A stream of READs or LOOKUPs holds no SETATTR back, and GETATTRs share a fetch (author's tests, run).

## 3. #504 with the rules of lost-writes.md

Run, for one daemon, for a successor with writes past the size and for one with writes inside it: the first fsync fails, the other handle's reads fail until
its own fsync, and each hears once, but for finding 2. With every write committed there is no error. The loss is counted once, through several
handles and at an unmount. With no handle left to tell, the release counts it (author's test). The file's entry in the list of unreported losses then stays until the unmount, as for any deleted
file. Sibling places that end a claim (`release`, `drain`, a lock's release) tell or keep it (read).

## 4. The dropped model commits

**The base's spec allows every order the author's does** (read, and run on both scripts). `Reopens` forgets the node as its open registers, `DrainLeft` just before; a purge looks
only at nodes both waited for and registered, so no purge starts in one and not in the other. `neg-drain-forgets-waiter` is the
counterpart of `neg-drain-leaves-open`. `DrainAnswer` is the same line in both.

`drainInGrace` and `noDrain` pass on the base's spec, and with their plant each is refused where the purger runs.

**Take `drainInGrace` with one line of 9f5303c63 the base lacks,** `clear(m.drains)` at a new owner in `tools/purgedata/main.go`. Without it an answer to the failed
owner's drain is written as current, the spec has no such ask, and the check passes it as a step that does nothing: unchecked. With it the spec
takes the step. It alters 4 of the 220 traces compared (truncate 26, 54, 67, 92), and they pass. `noDrain` adds two orders `forgetsWaiter` does not have; cheap, take it too.

## 5. Checks

4 CPUs, several at once. First fresh seed: 419380732 for traces, 419480732 for the runs.

| Check | Result |
| --- | --- |
| `internal/fsclient`, `node`, `meta`, `sim` whole | pass: 1,436 s, 863 s, 137 s, 26 s |
| `fuse-review.sh kernel` | pass, 78 tests, none skipped |
| Purge traces, seeds 0 to 39 and 40 fresh | 320 of 320 pass |
| Truncate purge traces, seeds 0 to 99 | all pass, 24, 43 and 57 too |
| Recall traces, seeds 0 to 39 and 40 fresh | 635 of 638 pass; the other 3 are below |
| `conform.sh plants purge`, `plants recall` | every plant caught |
| 300 fresh seeds of each run | 19 runs, 5,700 seeds, no failure: truncate (4), mounts (7, with the one that moves directories), adoption (6, with names made once and saved over), mixed, undoing |
| Each new rule undone, 23 changes | a new test fails for each, but one: telling a loss when `n.wrote` is unset (`io.go`, `commit`) fails none; I found no way to reach it |
| `fault-cost.sh`, `pathcost.sh --check recall` | pass |
| `lint.sh`, `MODEL_GATE_BASE` at the base | **fails: `internal/chunkstore/pool_room_test.go` is not gofmt'd.** It comes from the base, and is not on main. With that file formatted every check passes |

**The base's gofmt failure stops a gate** of anything on top of it; it is not this change's to fix.

**Three recall traces find no step, for a cause older than the change.** Seeds 19 (trace 2), 419380744 (3) and 419380757 (4), each at a `truncated` line. Seed 19 fails at the
same line on cloud/base-delete7-c. The two shapes, as scripts of 16 to 28 lines (`TestReviewTruncatesTheRecallTraceCheckHasNoStepFor`), are
refused here, on the base and on main:
- a node with uncommitted writes truncates the file to the size another node's truncate just left it;
- a node wrote below its size while the commit of that size was in flight, so it counts the whole size as its own; another node cuts the file, then it does.

The file ends as asked in both; the trace check (`TruncateLands`, `models/recall/trace_recall.tla:210`) lacks the step. The fresh 40 seeds had none of these on the base and 2 here; I take
that for the changed histories, as the scripts do not depend on the change. Worth an issue: the nightly window has seed 19.
Replay: `RUN=TestConformRecallTruncate FIRST=19 COUNT=1 scripts/conform.sh`.

recall-mixed-30 and recall-mixed-35-2 pass, after 465 s and 597 s on the loaded machine: past the default limit of 400 s, so a busy runner may give no verdict. All ran with 600 s.

## 6. Not checked

- Findings 3 and 4 on a real kernel; the author's counts of 200 tries on 6.18.44.
- The fix of finding 1 over seeds. No TLC configuration was run, as the change alters no spec but the trace check's.
- `internal/frontend/fuse` and `cmd` outside the kernel tests.
