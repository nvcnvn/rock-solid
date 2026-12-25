DO NOT LAND: after a fence, the mount refuses every change while any file open at the adoption stays open, though nobody ever locked one

Under review: 456e6e624 (#454) on cloud/base-adoptfloor. No mailbox note was there at any fetch. Tests: `internal/fsclient/olderstate_review_test.go`.
"Worse than main" was run by planting the commit's rule off (`unlistedTrusted`), which leaves the older behaviour.

The rule itself holds where I attacked it: no write got through under an unlisted lock.

## Findings

1. **BLOCKING. A fenced session refuses files nobody locks** (run; worse than main). `internal/fsclient/mount.go` `take`: when the resumed session was fenced,
   `g.m.leave(g.adoptedLocks)` keeps an unlisted lock for every open file and no scan clears one. Every change on the whole mount then fails with EIO,
   a mkdir too, until each file open at the adoption is closed. A handle does not say how it was opened, so a file held open read-only, such as a running
   program's binary, blocks the mount for as long as it runs. This is the usual case, not a rare one: a session lasts 10 s without its daemon, and the
   operator reads the log, edits the command line and restarts meanwhile. One of the page's four triggers, a node that lost its session, always ends here (read).
   Replay: `go test ./internal/fsclient -run TestAnOlderStateOfAFencedSessionRefusesNothingWhereNobodyLocked`.
   The author tests the refusal after a fence (`TestAnUnlistedLockIsRefusedUntilItsFileCloses`, fenced), but only with a file that was locked.
   A way out (read, not built): a session's `FS.Lock` that deletes a fenced session's key raises the kind's floor key, and so does the unlock of an adopted key.
   So a scan under the new session that finds neither the old session's key nor a floor key says that nobody relies on a lock there.
2. **BLOCKING with 1: the operator's page is wrong for that case** (read). `docs/operator/how-to/upgrade.md:110` says changes fail "where this node holds a
   lock on an open file". After a fence they fail wherever a file is open.
3. **FOLLOW-UP. A second restart before the scans answered refuses files nobody locks** (run; worse than main). The first state written lists each unlisted
   lock as left; the next daemon, whose `oldState` is unset, keeps them undoubted (`adopt.go:283`). The page has the operator remove the flag, a restart, once the log reads
   `adopted under -adopt-older-state`, a line logged before any scan is sent. Normally the window is milliseconds; with metadata slow or away it stays open.
   Replay: `-run TestARestartInDoubtRefusesNothingWhereNobodyLocked`. Doubting again is not enough: a freed key would look like no lock. The floor key of 1 tells them apart.
4. **FOLLOW-UP. One unanswered scan holds every request of the mount, with no bound** (run; worse than main). With one file's metadata group not answering, a write
   to another file waited 100 s with the lease held and was still waiting; before, only requests of that group waited. A Read's error is retried
   for good (`mount.go:936`). INTERRUPT is held with the rest (`mount.go:620`), so a signal does not end a waiting call (read). `status` says "refuses changes ... fail" meanwhile, though
   calls wait (read). FUSE sends no request the unmount waits for, and aborting the connection works (read).
   Replay: `-run TestOneUnansweredScanHoldsNoOtherFile`.
5. **FOLLOW-UP. Adoption is quadratic in the open files** (run; worse than main). Machine time, metadata answering at once: 2,000 files 0.27 s, 10,000 files 9.3 s, before the change 3 ms and
   25 ms. At 10,000 the first pass alone, which sends 20,000 scans, takes 1.7 s; the session's lease is 10 s. Each pass that decides a file also writes the whole state (read).
   Replay: `REVIEW_HANDLES=10000 go test ./internal/fsclient -run TestReviewTimeToAdoptManyOpenFiles -v`.
6. **FOLLOW-UP. A refusal that never ends** (run; worse than main; the commit and the design page say so). A file closed in the predecessor's last pass, another process holding
   its lock then: once that one closed it too, no process has it open and the mount refuses until it is unmounted. Replay: `-run TestAHandleClosedInTheLastPassRefusesNothingOnceTheLockIsGone`.
   The operator's page does not say how to know this case (no process has the inode open) or that unmounting is then the only way out.
7. **FOLLOW-UP. The page names no way to find the file** (read). It says status "names the file"; status gives an inode in hex, no path and no process,
   and only the first of several (`dump.go:126` returns before the count), so the operator finds them one by one. A `find -inum` and `fuser` line would do.
8. **NIT. Rules no test held** (run, each taken out once against the tests of older states): the flock kind, requests held while in doubt (`mount.go:620`), the
   `oldState` gate (without it a second successor finds the key freed and lets the process write). My three passing tests cover these cases. Also uncaught: `fl.doubted` in `beforeListing`;
   `undoubt` in `decide`, in `lockEnded`, and `m.changed` in `decide`, which look redundant with their neighbours (read). The other 12 of 19 were caught.

## The brief's questions

1. Ways past the refusal: none found. Run: write through the old and a later open, after the lock is taken again, beside a flock, after an unlock; `O_TRUNC`, truncate, copy, unlink, rename over it, create.
   Read: mmap and write-back pages arrive as WRITE, a passed descriptor uses the same handle, fallocate is in `changes`. A file opened after the copy cannot be locked without a further state write, which overwrites the copy.
   A key given back during the scan: requests are held, and only the mount's own settle frees keys.
2. Findings 3, 4 and 5.
3. Yes (read, and `TestAScanAnsweredPastTheLeaseClearsNoUnlistedLock`): `decide` asks `m.left`, which comes from `lease.Holder.valid`, both clocks, handed over first in each pass.
4. Without the flag nothing changes but one early return per event (read).
5. Below, with the model runs. No `ci` run checks an ordinary unlock together with a restart on a lagging state any more; `neg-found-key-unlocked` and `neg-unlisted-lock-write` still have
   both, but show only that a broken rule fails. `deep-unlock-restart` differs from the ci one by that unlock alone, and `models-nightly.sh plan` lists every `deep*.cfg`, so it runs nightly from main.
   Not modelled: that a scan past the lease decides nothing, and which files are refused (the spec's restart knows the lock in one step, and says so).
6. Opinion: true. `Mount.succeeds` serves nothing under a resumed session before the node's table lists the new incarnation, and keeps that version in `g.entered`; `txnFloor` already names it. Every floor the predecessor
   held is a version committed before its successor started, so it is lower. With chunk writes and reads naming `max(g.floor, g.entered)` the handed floor adds nothing, and the state needs no version 7, which removes one of the four
   triggers of this whole case. It cannot go at once: the previous release still reads it. The spec needs the change first (`HandoffKeepsFloor`).
7. Findings 2, 6 and 7. That programs get errors is told plainly.

## Checks

All on 456e6e624 itself, 4 CPUs shared between them, so the times are long. No failure in any.

| Check | Result |
| --- | --- |
| Whole packages: fsclient and chunkstore (four parts each), frontend/fuse | pass; the longest part 1,929 s |
| Dependents: cmd/rock-solid, meta, node, ops, csi, driver/tcp, driver/uring, loop and its two test packages, storetest, tools/fuselayers, tools/recalldata | pass; node 1,308 s |
| Seeds: all 27 seeded tests of fsclient, 200 seeds each from 443025418 | pass, 5,400 seeds in 12,365 s. None of them adopts an older state (read), so they check only that nothing else moved |
| Sessions model: every ci and neg configuration, 63, one TLC worker | pass; each neg breaks the invariant its first line names. Here the limit was 20,000 s, not the 600 s budget |
| Scripted conformance, every `TestConformScripted*` | 62 traces, all accepted. `scripted-full-late`, `-next` and `-pending` reached their end but met the 400 s limit while TLC printed |
| Rules taken out once | 19, 12 caught (finding 8) |
| `scripts/lint.sh` on this branch over the reviewed tip; the model gate on the reviewed commit | pass |

My first run of the fsclient and chunkstore packages hit Go's 10-minute limit beside other work; the runs in the table replace it.

**Model against its base** (question 5). Distinct states are the same before and after for ci-read (425,848), ci-bye-lease (65,497), ci-bye-lock (62,186), ci-bye-txn (161,892), ci-txn-restart (1,504,844),
ci-evict (4,355,364), ci-restart (7,449,047) and ci-faults (6,289,828): the new constant changes nothing there. ci-unlock-restart fell from 24,680,919 states (2,333 s here) to 8,786,689 (1,015 s).
**NIT:** ci-unlock, with 38,511,995 states, is within the budget at 548 s in `scripts/model-times.tsv`, so the smaller configuration looks well under it: one with the unlock and a smaller other bound might fit (not tried).

## Not checked

- `deep-unlock-restart`: not run, as the brief says; nobody has shown here that it fits the deep budget.
- That the neg configurations fail by the same trace as before: only the invariant was compared.
- The commit message's claim that the model breaks through the floor alone once the scan is taken out.
- A real FUSE mount, a real kernel's mmap or write-back, and a real rollback between two releases: the findings are from the mount's machine with a simulated kernel and metadata.
- The way out in finding 1: read in `internal/meta/fsops.go`, not built or modelled.
- The seeded tests of chunkstore beyond their default seeds; the seeded conformance traces; `pathcost.sh` and `fault-cost.sh`.

Tokens: session=b49d8c36-5609-5e83-b0bf-288fb875355b fresh=492774 cached=7772853 out=59293
