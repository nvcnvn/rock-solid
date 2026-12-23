# Review of cloud/unlinkrace (issue #476), at 8d5adfaa8

Drop this file and the `review:` commit; neither lands.

## Verdict: LAND

The change does what it says. No call did its work twice in any interleaving I could build that keeps to what the
transport and the leader allow, and every race answers what a local file system could answer. It brings no finding I call
blocking. Four things get slightly worse than before the change (1 to 4 below), each only when another node acts within
the few milliseconds of one call. The harm to directories (1) also exists on the base, in a window of up to a second,
and deserves an issue of its own. Squash the two commits, as the author says.

## Findings

All are MINOR for this branch. "Base" is ed52e3cbd. The kernel tests need root and `RS_FUSE_DIR=<a directory>`; they
mount FUSE on this machine's kernel, 6.18.44, with the daemon's state machine over one in-memory store. Replay each with
`go test ./internal/fsclient -run <name> -v`.

1. **A directory replaced during `rmdir` or `mv` leaves this node's kernel wrong about the directory that was moved
   away.** Run. `internal/fsclient/ns.go` `unlink`, `rename.go` `rename`. The daemon goes on with the new directory, but
   the kernel applies the success to the inode it looked up.
   - `rmdir d` while another node does `mv d k; mv e d`: answers 0. If a process here has the old `d` open, `ls k` and
     `touch k/new` then fail ENOENT on this node, though nobody removed `k`. It still failed 1.5 s later; from the
     kernel's source (it marks the inode dead) it lasts until the kernel drops that inode.
     `TestReview476RmdirOfAReplacedDirectoryLeavesTheMovedOneUsable`.
   - `mv d g` in the same race: for up to 1 s (`cacheTime`) `g` is the old directory here, so `touch g/new` returns 0 and
     the file is in `k`. `TestReview476RenameOfAReplacedDirectoryNamesTheOneItMoved`.
   - `mv d e` with `e` replaced: the old `e` is dead in the same way.
     `TestReview476RenameOverAReplacedDirectoryLeavesTheMovedOneUsable`. The base does this too.
   - The base answers ENOENT in the first two races and does no harm. But when the other node was done 0.3 s *before* the
     call, base and branch both do the first two harms, as the kernel still caches the name:
     `TestReview476EarlierADirectoryReplacedBeforeTheCallIsMade`.
   - Suggested fix for the race: when a try after a failed check finds another *directory* than the try before, answer
     `ESTALE`. The kernel then walks the path again and sends the call once more. I tried this in a scratch tree: the
     three race tests pass and the calls still return 0. A second replacement during that one repeat would show the
     program `ESTALE`. The older 1 s window needs more: the daemon would have to know which inode it last gave the
     kernel for the name.
2. **The sticky bit is checked against the old file.** Run. In a sticky directory uid 65534 removes or moves its own
   `f`; root on another node renames root's file over it meanwhile; the call then takes root's file. The kernel checked
   the owner of the file it had looked up, and the daemon checks nothing. For `mv` this is new. For `rm` the base does it
   as well, when its first try came from the cache. NFS checks on the server, so it would refuse.
   `TestReview476AStickyDirectorysFileOfAnotherUserStays`. Suggested fix: `ESTALE` as in 1 when the directory is sticky
   and the owner differs, so that the kernel checks again (not tried).
3. **A retry has no end, and `kill -9` does not end it.** Run. Numbers are under question 4. `Machine.interrupt`
   (`locks.go:802`) looks only at lock calls. `TestReview476AKilledRmOfANameReplacedAtEveryTryEnds`: an `rm` lived 4.5 s
   after SIGKILL, until the other node stopped, over 3,823 transactions. A `mv` whose *target* is replaced had this
   before. Suggested fix: note the interrupt on the request, and once a try's check has failed, so that nothing was
   done, answer EINTR in place of the next try. Then correct "retries without a bound" in `file-frontend-ops.md`.
4. **`mv` and `rmdir` can answer ENOENT and do their work later, from a copy of their own transaction.** Run at the
   state machine and a real `meta.Server`; that a socket delivers such a copy is read only. The connection to the leader
   is lost, so the daemon sends the transaction again (`Router.OnEvent`, `EvPeerLost`). The second one finds the name
   moved away and the call answers ENOENT. Another node moves the file back, and then the first copy is read from the old
   connection. Before the change, the failure was recorded and the copy did nothing.
   `TestReview476ALateCopyDoesNothingOnceItsCallFailed` fails for `rmdir` and `rename` here and passes on the base. `rm`
   is safe, as it also checks the file's ctime. A *dead* daemon's copy is safe too: the leader refuses it, `ErrFenced`.
   Suggested fix, tried in a scratch tree: at `case !c.Final` in `TxnDone` clear `o.settled`, and let `unsure`
   (`rename.go:21`) also take a request whose transaction was dropped once. The ENOENT is then recorded first. With it
   this test and 8,000 seeds of each interleaving run pass.
5. **A rule no test holds: `mv f g` where both name one file.** Run. In `(*FS).Rename`, take out
   `f.named(r.DstDir, r.Dst, r.Child, r.ChildMode)`, or make it final: no test of the branch fails: with it taken out the whole `fsclient` package passes (22 min), and so does `meta`. Without it, `mv`
   answers 0 and leaves `f` in place when another node saved over `g` meanwhile.
   `TestReview476ARenameOntoAnotherLinkOfTheFileSeesTheNameReplaced` holds it, passes on the branch, and could be taken
   as it is.
6. **The rule is in the wrong place in the docs.** Read. See question 7.
7. **`op.cached` need not be a field any more.** Read. Only `unlink` reads it, within one call. A local would do, and the
   half-line of comment left on the field could go.

## Answers

### 1. Can going on hit something the caller did not mean?

By name, no: each call acts on what the name holds when its transaction applies, which is what "the other node came
first" gives on a local disk. The exceptions are 1 and 2 above, where the kernel had decided something from the old file.
Each row was run, by the author's test or `TestReview476MoreRaces` (13 races, with and without a case index), and POSIX
allows every answer.

| Race | Answer |
| --- | --- |
| `unlink f`, a file renamed over f | 0, the new file goes |
| `unlink f`, f gone or moved to another directory | ENOENT, the moved file stays |
| `unlink f`, a directory took the name | EISDIR |
| `unlink f`, f now another link of the same file, or of g | 0, one link fewer; the other name stays |
| `rename f g`, f replaced | 0, g is the new f |
| `rename f g`, g replaced or gone | 0, g is f |
| `rename f g`, f moved to another directory | ENOENT, g untouched |
| `rename f g`, g is now a link of f | 0, both names stay, as POSIX says |
| `rename f g`, one of them now a directory | EISDIR or ENOTDIR |
| `rename` of a directory, target filled | ENOTEMPTY |
| `rename` of a directory into one that was moved under it | EINVAL |
| `rmdir d`, an empty directory renamed over it, or removed and made again | 0, the new one goes |
| `rmdir d`, filled, or a full one renamed over it | ENOTEMPTY |
| `rmdir d`, a file took the name | ENOTDIR |

A local disk locks the directory, so there the call comes wholly before or after the other. An NFS server looks the name
up itself and acts on what it finds, as this change does, but it also checks permission there (from knowledge, not run).

### 2. Can a call that did its work do it again?

Not found. `TestReview476ACallIsDoneOnceInEveryInterleaving` draws, for `rm`, `rmdir`, and `mv` of a file and of a
directory: another node saving over the name, moving it away and back, removing it or changing its type; answers lost
with the leader, the daemon or the session, any number of times. It counts how often the call's transactions changed
anything, and wants one for an answer of 0 and none for an errno.

| Run | Seeds | Result |
| --- | --- | --- |
| Lost answers, restarts, lost sessions | 20,000 | pass |
| The same, and a late copy of a transaction that got no answer | 20,000 | pass |
| The same, and a late copy of any transaction, answered ones too | 20,000 | 2 calls answered an errno and did their work: finding 4 |

It never saw a call's work done twice. The author's statement holds: a try that failed leaves no record, and the one that
did the work leaves one under the same ID. That ID stays above the mount's oldest while the call is in hand, so its
record stays too. I did not count an EIO with nothing done as wrong, as `file-frontend.md` accepts it.

A new owner of the group was run as a lost answer and a send again, on one store. The author's seeded run has real
elections.

### 3. Are checks, times, counts and caches taken from the new file at each try?

- From the new file at every try: its attributes, link count and ctime, the target's too, and for a cross-directory
  `mv` the parents. The cached count is lowered on the file really removed. The author's tests hold these.
- Open handles: the last link's removal makes the new file an orphan in the same transaction, which its owner keeps while
  any node has it open (read).
- Directory times move on by a bump, so the call's own start time, which every try keeps, never takes them back.
- Left from the first look: the kernel's permission check, of which only the sticky bit depends on the file (finding 2),
  and the kernel's own idea of the inode (finding 1). A regular file's name is not cached, so files are not harmed there.

### 4. How long does one `rm` wait?

`TestReview476HowLongAnUnlinkWaitsForFourNodesReplacingItsName`: real state machines on a simulated clock, 20 s each, a
message 0.1 to 0.2 ms one way, a commit 0.3 ms more, four nodes that save over the name without a pause.

| Processes on each node | The `rm`'s node is | Median | 99% | Longest | Most transactions |
| --- | --- | --- | --- | --- | --- |
| 1 | as near | 5.7 ms | 11 ms | 14 ms | 11 |
| 4 | as near | 4.8 ms | 39 ms | 94 ms | 78 |
| 16 | as near | 27 ms | 166 ms | 329 ms | 274 |
| 1 | 2 times as far | 77 ms | 397 ms | 474 ms | 227 |
| 4 | 2 times as far | 1.0 s | 2.7 s | 3.0 s | 1,426 |
| 1 or 4 | 4 times as far | never ended in 20 s | | | over 5,100 |

So there is no worst case: a node farther from the leader than the ones that replace the name can starve. This is a load
no real program makes. Meanwhile the `rm` holds no lock and no I/O buffer, only its request. It keeps the mount's oldest
request ID down, so the replay records of the mount's later calls pile up in the store until it ends (read). An interrupt
or SIGKILL does not end it (finding 3).

### 5. Product lines undone, one at a time

The scripted tests of `meta` and `fsclient` that touch names, links, renames and resends, about 1 min each. "Hangs" is a
test that then loops without end.

| # | Undone | Caught by |
| --- | --- | --- |
| 1 | `named` final again | `TestACallOnANameAnotherNodeReplacedGoesOnWithWhatItNamesNow` (below: "the table") and 6 more |
| 2 | `drop` does not check the name | the table and 2 more |
| 3 | `Rename` does not check the source | the table and 4 more |
| 4 | Two names of one file: target not checked | **none**, finding 5 |
| 5 | Over a directory: target not checked | the table |
| 6 | Over a file: target not checked | none; it changes nothing, as the check of the target's attributes fails too: every move or removal of a name moves the file's ctime (read) |
| 7 | Over a directory: target check final | the table |
| 8 | Over a file: target check final | the table |
| 9 | Two names of one file: target check final | **none**, finding 5 |
| 10 | New name: its absence final | the table |
| 11 | New name: its absence not checked | the table |
| 12 | The branch removed from `TxnDone` put back | none; right, as nothing reaches it |
| 13 | A lost check does not set `again` | `TestARaisesRereadFromBeforeTheMachinesOwnUnlinkIsReadAgain` |
| 14 | A lost check goes on under the second ID | `TestACallOnANameReplacedAtEveryTryEndsOnceTheReplacingDoes` and 4 more |
| 15 | A retry of `unlink` takes the cache | hangs `TestAnUnlinkFromAStaleCacheGoesAgainFromFreshReads` |
| 16 | A retry of `rename` keeps the old target | hangs the table's "target gone" |
| 17 | A replayed `rename` lowers a cached count | `TestAResentRenameWhoseFirstSendAppliedKeepsTheReplacedFilesCachedLinkCount` |
| 18 | A replayed `unlink` lowers a cached count | `TestAResentUnlinkWhoseFirstSendAppliedKeepsTheCachedLinkCount` |
| 19 | `Rmdir`'s emptiness not final | `TestUnlink` |
| 20 | A second lost check of a name answers ENOENT | `TestACallOnANameReplacedAtEveryTryEndsOnceTheReplacingDoes` |

### 6. `open(O_CREAT)` answers EEXIST

Confirmed: `TestReview476AnOpenWithOCreatNeverFailsEEXIST` fails with errno 17. The smallest right fix, not built: for a
CREATE without `O_EXCL`, make the check in `(*FS).create` that the *entry* is absent not final (the case index's stays
final), and in `createFetch` and `createOpened`, when the file is gone, start again from step 0 with fresh reads under
the same ID and a new inode, not by `rerun`. In `TxnDone` the case that goes to `createOpen` must then come before
`!c.Final`, or the daemon loops without opening the file. The truncate that follows under the second ID stays. It would
retry without an end, as finding 3. Answering `ESTALE` in place of `EEXIST` is one line, but only moves the limit.

### 7. Docs

What they say is true and plain, but for "no bound", which should say that a kill does not end the wait. The place is
wrong. The rule for `rm`, `rmdir` and `mv` of a replaced name is in the bullet "Replayed requests are idempotent" of
`file-frontend-ops.md`, a page about restarts and Kubernetes, in a race table of `metastore-keys.md`, and in the
checklist. The section a reader opens, "Namespace operations" in `file-frontend.md`, has the same rule for `create` and
nothing for these. That file is 59,436 bytes of its 61,440, which may be why. I suggest a file of its own for namespace
operations, with this rule, `create`'s and the resend rules, and a link from the restart page.

## Checks

| Check | Result | Time |
| --- | --- | --- |
| The new seeded run, 300 seeds from 900000, two halves side by side | pass; 5,534 takes of the name during a save, no errno but 0 and a fault's EIO | 10 min 20 s |
| The three interleaving runs, 20,000 seeds each | 2 pass, 1 fails (finding 4) | 9 min 26 s |
| Kernel tests on the branch | 6 fail: findings 1, 2 and 3 | 15 s |
| Kernel tests on the base | 3 fail: `mv` over a replaced directory, `rm` under the sticky bit, and the earlier replacement | 15 s |
| More races, a case index, two names of one file | pass | 1 s |
| 20 lines undone | 16 caught, 2 change nothing, 2 are finding 5 | about 25 min, and 22 min for the whole package on line 4 |

## Not checked

- `scripts/lint.sh`, `scripts/seeds.sh` and the whole package tests on the branch: the author ran them, but for
  `seeds.sh` over its whole list. No finding needed them.
- A real cluster. The kernel tests use one kernel; the other node is a second state machine on the same store.
- Whether a lost connection's bytes can be read after the ones sent again (finding 4).
- NFS's behaviour, which I did not run.
- Kernels other than 6.18.
