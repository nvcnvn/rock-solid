READY: rebased, reviewed and #504 fixed; every check asked for passes, but `deep-drain`, which did not finish.

# cloud/staleattr2-c: #477, #478 and the purge model's drain steps on cloud/base-stack-h; #504

Eight commits on 1d0ea7fdb. This branch replaces cloud/staleattr2 and cloud/staleattr2-b, which hold earlier states of the same work.
Both mailbox notes were found and followed: no notification was sent, and seeds 720121 and 720140 are among those #504 passes.

## 1. The rebase

| Conflict | Settled |
| --- | --- |
| `tools/purgedata/main.go`, its test | Two rules for which write explains a settle: the base's (`b011a03b7`: not the settler's own, not one a truncate cut) and this branch's (landed or fenced, not zeroed by a punch since, for each call's own gap). The branch's covers both of the base's cases and stays; the base's test went, as its cases are in `TestASettleIsOverWhatNoPunchZeroed`. The seeds the base's rule was written for, 71 and 134, pass |
| `internal/trace/file.go`, `tools/recalldata` | Both sides added a record and a test (`FileUndone`, `FileShown`): both stay |
| `internal/fsclient/ns.go` | The base moved a SETATTR's answer into `attrSet`; #478's step now ends in it |

Two that git did not show:

- **The undoing of a failed direct write (#488) missed #478's rule** (run). The kernel takes that answer unchecked too, so a read could miss
  another node's close. `ns.go` now sends it through `showable`. `TestTheUndoingOfADirectWriteShowsAnotherNodesClose` failed with size 4096
  after a close of 8192. In #478's commit.
- `TestAReadSeesACloseThoughASetattrIsAnsweredAfterIt` panicked, as the base asks which call sent a truncate. The test answers now.

**The two sets of model rules stand together.** The base lets a raise commit only some of a node's claims; this branch adds `DrainLeft` and
widens `DrainAnswer`. TLC on the merged spec passes all four `ci` configurations that take the drain in steps and `deep-held-faults`; all 37 negatives fail by their own property.

## 2. The four model commits

**`DrainLeft`: the owner cannot free bytes a node has a claim or write on by it.** A close waits for the node's writes and ends its claims.
- A close sent again by a restarted daemon and overtaken by its open: the owner refuses the older incarnation (`purge_close.tla`, `neg-close-late`).
- An answer lost: the daemon opens the file only once the close was answered, and one connection keeps order (read).
- A new owner between: it starts with no drain and a new term.

Each condition broken in the Go code, one at a time, against `internal/meta` whole or `internal/fsclient`'s truncate, drain and close tests (20 seeds):

| Broken | Caught by |
| --- | --- |
| Every waiter dropped / one opener not waited for | `TestAPurgeOfAnOpenFileWaitsForItsDrain` and others |
| A closed waiter never dropped | the same test |
| Any mount's answer counts | `TestALateDrainAnswerCountsForNoLaterDrain` |
| The drain's number ignored | the same test |
| No new drain for a new entry | `TestAWordCountsForItsOwnDrainAlone` |
| **The answer's term ignored** | **nothing.** Each owner numbers its drains from 1, so an old answer could count for the next owner's drain. `TestAnAnswerToAnEarlierOwnersDrainCountsForNoneOfTheNext` is new and fails without the check (`openreg.go:515`). The code was right |
| Drain answered with writes in flight | `TestADrainAnswersOnceTheFilesChunkWritesLanded`, both conformance runs |
| Close does not hold the file | `TestAReleaseBehindAnOpenWaitsForItsRegistration` |
| Claim outlives the close | `TestAReleaseDroppingItsWritesLosesOneInTheCutRun` |

**`DrainAnswer` from a node the new owner does not know.** Every ask it can answer is late, which no owner counts: an invariant saying so, not
in the branch, held in `ci-drain-owner` and `ci-held-owner`. The writes it holds from before the truncate must land first, and it drops their claims, which the truncate cut.

**Traces cut at a settle, seeds 0 to 99.** 7 of 100 truncate traces end early, with 4.4% of the records unread; with the base's rule 24 and 12.4%.
The worst are seeds 43 (86% unread), 19 (81%), 47 (54%) and 5 (53%). No registry or purge run is cut. On the 30 fresh seeds it is 3 and 5.7%. Under the tenth.

**A fenced node's open that does nothing** still catches a daemon that serves through it. Lines forged into a real trace after such an open:
refused by the owner passes; registered, handed out, or a write stored through it is each rejected at that line.

**Found on the way: seed 24, one of the gate's own, gave no verdict in 400 s** on the new history, and seed 57 took all 400 s. The base's spec
stalls on the same trace, so the gate would have failed here for a cause that is older. TLC tried 2^17 sets of chunks when a truncate merges
into a pending purge, and 11! orders of the sessions at its start. The trace check now does neither: 6 s each. A commit of its own; what it accepts is the same.

## 3. #504

A commit that finds the file gone with writes acknowledged since the last commit now tells every open handle once, by EIO, and counts the loss if
none is left. With none since, success (`io.go`, `commit`). The two tests in `gonefile_test.go` failed before.

**EIO, not ESTALE.** NFS gives ESTALE: Linux v6.12 `nfs_error_is_fatal` (`fs/nfs/internal.h`) lists it and `nfs_mapping_set_error` (`fs/nfs/write.c`)
stores it unchanged. fsync(2) lists EIO and not ESTALE, and the daemon already answers EIO for the same loss once it has heard of the fence. Read, not run on NFS.

Recall traces of seeds 39, 54, 720121 and 720140 pass.

## Checks

4 CPUs, several at once. First fresh seed 114197926. Runs of Go code were made on a tip whose Go files are those of this one.

- `scripts/lint.sh`, `MODEL_GATE_BASE` at the base: every check passed, vulnerabilities included.
- Whole packages pass: `fsclient` 1,459 s, `node` 594 s, `meta` 163 s, `sim` 50 s, `frontend/fuse`, `tools`.
- `fuse-review.sh kernel`: 115 tests pass, none skipped, 449 s.
- Fresh random round, no failure: 300 seeds of each of the truncate runs (4), mounts runs (6, with the lapse and sized ones), adoption runs (4), the
  mixed and the undoing run; 100 of each of four `internal/node` runs with client mounts (write-back, a stopped client, a resumed process, purgers). Not run
  fresh: the adoption runs of names made once and saved over, the mounts run that moves directories.
- `conform.sh plants purge` and `plants recall`: every plant is caught.
- Conformance, purge: seeds 0 to 99 (300 traces) and 30 fresh (90) pass. Recall: seeds 0 to 39 (318 traces) and 30 fresh (239) pass, but
  recall-mixed-114197930-3 only with a longer limit: no verdict in 400 s on the loaded machine, 329 s with less beside it. The base passes this seed on another, shorter history.
- TLC: `ci-drain-owner` 27 s, `ci-held-owner` 43 s, `ci-drain` 942 s, `ci-drain-held` 1,215 s, 2 workers beside other runs; `deep-held-faults` 1,519 s, 33.7 million states; `deep-drain` **did not finish**: 74 million states to depth 29 in 57 minutes, no error, its queue still growing; stopped.

## Left

- `recall.tla` still works out every order of the nodes at its start, as `purge.tla` did for traces. Not touched.
- Known and not touched: purge-truncate 193, the seven purge-registry seeds of the scan13 report, #502. Of #502's seeds, 640108625, which had no verdict after 400 s, passes here in 10 s; the others were not run.
- #478's gap in the recall model stays, as its commit says.
