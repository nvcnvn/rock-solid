# Review of 5c80d1d65 (#477) and eaabfa904 (#478)

**5c80d1d65: LAND.** The rule is right and each of its lines is held by a test.

**eaabfa904: FIX.** The code is a clear gain and nothing it adds loses data, hangs a mount in the runs below or cuts
a file twice. One thing blocks: the guide and the design page say what stays open, and for a truncate that is not what
the kernel does (finding 1). It takes a few words, or the small code change beside it. The rest is minor.

Machine: Linux 6.18.44, 4 CPUs. "Run" means run here; "read" means from source only. Tests named `...RealKernel...` mount
`/dev/fuse` and serve it with the project's own `Machine` over the package's in-memory store:
`RS_FUSE_DIR=<dir> go test ./internal/fsclient -run '^Name$' -count=1 -v`, as root. Without `RS_FUSE_DIR` they skip.
The branch's tests that fail are the findings; they are not meant to land.

## Findings

1. **BLOCKING, run. A truncate still hides another node's close, also one that grew the file.**
   `docs/operator/concepts/guarantees.md:91`, `docs/design/attribute-answers.md:19`, `internal/fsclient/attrs.go:184`.
   The design page says a `SETATTR` leaves open only a write "that left the size alone", and the guide names `chmod`,
   `chown` and `touch` alone. A `SETATTR` of the size is worse: from its request to its answer the kernel drops every
   attribute answer (`FUSE_I_SIZE_UNSTABLE`), and `current` writes the later requests' answers before the `SETATTR`'s,
   so they are dropped. `ftruncate`, `truncate` and `open(O_TRUNC)` of a known file all send it.
   Replay: `TestReviewRealKernelReadBesideALateAnswer`, reads that missed the close, of 200:

   | Call beside the read | Close grew the file: before / after the fix | Size unchanged: before / after |
   | --- | --- | --- |
   | chmod | 200 / 2 to 8 | 200 / 68 to 78 |
   | utimes | 200 / 7 to 11 | 200 / 70 to 73 |
   | link | 200 / 2 to 10 | 200 / 4 to 5 |
   | truncate to its size | 200 / 138 to 151 | 200 / 200 |

   A plain `pwrite` inside the file on the reader's node, with no lock, does it too: 50 of 50, the file grown
   (`TestReviewRealKernelReadBesideALocalWrite`). `cache-coherence.md` and `old-handles.md` know this; the guide says it only
   for a read under a lock, so its new sentence reads as if the three calls were the whole list. `fallocate` and
   `copy_file_range` are the same by reading.
   Fix, words: "Without a lock, any change of the file by another process on the reader's node (a write, `truncate`,
   `fallocate`, `copy_file_range`, `chmod`, `chown`, `touch`) can hide another node's close from one `read` made at that
   moment through a file already open; the next `read` sees it." And in the design page, name the size `SETATTR` as not covered.
   Fix, code: answer a `SETATTR` of the size before the later requests. With that order 61 of 200 missed a grown file, and with
   a gap of 200 us between the replies none; an unchanged size stays 200 of 200.

2. **MINOR, run. A CREATE that opens a file already there is still answered in a lapse**, which is #477 for a CREATE.
   `internal/fsclient/ns.go:92` (`createOpened`) and `ns.go:128` (`createRegistered`, after a `Reclaim`). They check for later
   requests, but not `m.left == 0`, and the mount holds the later ones unseen. The commit's text says the CREATE without
   `O_TRUNC` "had this check before"; it lacks this half.
   Replay: `TestReviewACreateOfAFileThereIsNotAnsweredInALapse`, `TestReviewACreateWhoseFetchIsAnsweredInALapseIsNotAnswered`,
   `TestReviewACreateRegisteredAgainIsNotAnsweredInALapse`; seed 79 of
   `REVIEW_LAPSED_CREATE=1 ... TestReviewMixedAnswersHideNoClose`. On the real kernel a read missed the close in 1 of 300
   (`TestReviewRealKernelReadInALapseBesideAnOpenThatCreates`): the opener asks for the attributes itself right after, which
   mostly heals it. Fix: park it as `current` does (sketch below).

3. **MINOR, run. A CREATE registered again waits for ever under a stream of READs.** `ns.go:129` uses `stale`, which counts
   every request of the file and any `LOOKUP`, where `showable` counts only requests for attributes. It holds the file's lock
   and sends one registration per round trip, so closes of the file wait too, and a drain longer than `RecallTimeout` ends the
   session (last part read). It needs an owner failing during a truncating CREATE. Before eaabfa904 this step used `older` alone.
   Replay: `TestReviewACreateRegisteredAgainIsAnsweredThoughReadsKeepComing` (200 round trips, no answer).
   Fix: `o.unheard && m.overtaken(o.child, o.fetch)`.

4. **MINOR, run. A truncating CREATE resent after a daemon restart, its first cut landed, answers with old attributes and a
   1 s timeout beside a later stat.** The replayed path clears `trunc`, so it passes neither `showable` nor `unheard`; it answers
   from `readLeft`, and `createRegistered` does not take what the registration read. `ns.go:142`.
   Replay: `TestReviewAResentCreateShowsAnotherNodesClose`. Fix: treat `o.replayed` as `o.unheard` there.

5. **MINOR, run. A LINK whose second read fails gives the old attributes for 1 s**, though it knows a later stat's answer will be
   dropped. `attrs.go:142`. A `SETATTR` of a file gives no timeout anyway; a LINK or CREATE should give none here either.
   Replay: `TestReviewALinkWhoseSecondReadFailsGivesNoTimeout`. `TestAnAnswerWithAttributesIsReadAgainOnlyBesideALaterRequest`
   now asserts the timeout, so it changes with the fix.

6. **MINOR, run. Four rules have no test of their own** (question 5).

7. **MINOR, read. "Model: none" gives a true fact but a thin reason** (question 8).

The sketch for 2 to 5 (`ns.go`, `attrs.go`, one bool in `op`): park in `createOpened` and `createRegistered` while `m.left == 0`; in
`createRegistered` use `(o.unheard || o.replayed) && m.overtaken(...)` and `took`; in `tookShown` note the failed read and have
`landedEntry` give no timeout. With it all six failing tests above pass. Of the package's fast tests, two then fail for
the tests' own reasons: the assertion named in 5, and a hand-built mount with no lease
(`TestAHandleACreateGivesOnItsOpenersCredentialsIsListedBeforeItsReply`); five more need `m.left` set on their second machine.

## Answers

### 1. Is the claim about Linux right?

Yes, on 6.18.44 and 6.12.60, read side by side; for these paths they differ only in names and in the `evict_ctr` of 6.18. An answer
is dropped when the inode's `attr_version` is past the one noted at the send, or while `FUSE_I_SIZE_UNSTABLE` is set. Every
taken answer, every write's end, a short read's cut, an unlink and an `inval_inode` move `attr_version`.

| Reply | How its attributes are taken | Its timeout | Can it still hide a close? |
| --- | --- | --- | --- |
| LOOKUP (revalidate and new), GETATTR | checked | as given | No, but for the race of two threads (below) |
| STATX | checked, and only with all basic fields | as given | As GETATTR |
| READDIRPLUS | checked | as given | No: the mount sends node ID 0, and the kernel takes nothing |
| SETATTR | unchecked, also while the size is unstable; pages dropped only at a new size | forced to 0 if another answer came first | Yes: finding 1, and an unchanged size |
| LINK | version 0, so unchecked, but dropped while the size is unstable; pages dropped at a new size or mtime | as given | Only by the race, and finding 5 |
| CREATE of a file there | as LINK, then every page is dropped (no `keep_cache`) | as given | Findings 2 to 4 |
| CREATE of a new file, MKNOD, MKDIR, SYMLINK | version 0 | as given | No: no earlier request names the inode |
| TMPFILE | as CREATE | as given | No: the mount answers EOPNOTSUPP |
| WRITE | carries none; moves `attr_version`, raises the size, marks size and mtime old; the size is unstable while it extends | none | Yes: finding 1 |
| COPY_FILE_RANGE | as WRITE; unstable size if it extends | none | Yes, read |
| FALLOCATE | as WRITE; unstable size unless KEEP_SIZE | none | Yes, read |

The kernel drops pages after it releases the inode's lock (`fuse_change_attributes_i`, `fuse_do_setattr`), so a reader whose answer is
dropped can read an old page in between, with the new size. Two plain stats do that too: 6 and 19 of 300
(`TestReviewRealKernelReadBesideAStat`). So what is left for chmod and link of a grown file is that older window, not a new one.

### 2. On the real kernel

Proved, LINK included: the table in finding 1. Before the fix every read missed the close; the next read was right each time.
The same test at 5c80d1d65 alone gives the numbers from before. The Txn and the read's GETATTR are held by the test, so the
rates are for that order of events, not how often users meet it.

### 3. Can the second read go wrong?

- **Endless wait:** no for a fixed number of processes. With n of them, one new stat each round trip, a chmod takes n more round
  trips (1, 3, 30 and 300 run, `TestReviewRoundTripsOfAChmodBesideStats`); with stats sent back at once it takes one more. New
  processes arriving faster than one per round trip without end would hold it (read). Chmods, links and writes of one inode
  cannot overtake each other: the kernel holds the inode's lock over each (read). Finding 3 is the exception.
- **Deadlock:** none in 1,500 random mixes of chmod, link, CREATE, stat, lookup, read, write, fsync, drain, reclaim and lapse, with
  Txns and reads served early or late (`TestReviewMixedAnswersHideNoClose`): each request ended, none with an error, each chmod
  showed its own mode, and none answered beside a later stat hid a close, a CREATE in a lapse aside (finding 2). Truncates
  are in question 4's runs, not in this mix.
- **A drain in a lapse** now waits behind a parked chmod, as it did behind a Txn held in a lapse. The control plane refuses to
  evict for that (`freeing-space.md`), so no finding.
- **An error for a stored change:** a chmod through a handle, parked in a lapse that ends in a fence, answers EIO though stored;
  before it answered 0. By path it answers 0. The guide says a call in hand at a fence may do so. A truncating CREATE there
  answers EIO with the file cut, and leaves no handle (`TestReviewAChmodHeldOverAFence`, `TestReviewACreateHeldOverAFence`).
- **Attributes older than the change:** no; also with a close's commit landing during a LINK's second read.

### 4. The truncating CREATE

`TestReviewACreateWithAFailureAtEachStep` fails the owner before every step and every pair of steps, and again with a daemon
restart in place of the first: 1,640 runs, beside a stat, with another node writing as soon as the cut landed. Every CREATE
answered with a handle, none cut twice, and the last owner had heard of each handle. With the late registration removed it
fails. `TestACreateRegisteredAgainShowsAnotherNodesClose` holds the registration, its `stale` and its `took`.

### 5. The rules, one at a time

Each row undoes one rule. Every one ran over the package's 534 fast tests; those none of them caught ran over at
least 146 of the 166 slow and seeded ones too, which leave out the tests that plant bugs.

| Rule undone | Existing test that fails |
| --- | --- |
| #477: `current` parks while the lease is out | `TestAReadAfterALapseSeesACloseThoughAnOlderFetchIsAnsweredInIt`, `TestAnAttributeAnswerHeldInALapseEndsWithTheNextSession` |
| #477: the trace line of an answer in a lapse | no Go test; it feeds `scripts/conform.sh plants recall`, not run here |
| `showable` reads again in a lapse | `TestAReadSeesACloseThoughASetattrIsAnsweredAfterIt` |
| `showable` reads again beside a later request | that one, `TestAnAnswerWithAttributesIsReadAgainOnlyBesideALaterRequest`, `TestACreateRegisteredAgainShowsAnotherNodesClose` |
| `setattr` calls `showable` | the same three |
| `link` calls `showable` | `TestAnAnswerWithAttributes...` |
| a failed second read leaves the call a success | `TestAnAnswerWithAttributes...` |
| `tookShown` takes what was read | `TestAReadSeesACloseThoughASetattr...`, `TestAnAnswerWithAttributes...` |
| `stale` at `stepShown` counts no READ | `TestAChmodIsAnsweredThoughRequestsKeepComing` |
| `attrWait` names a call at `stepShown` | `TestAChmodIsAnsweredThoughRequestsKeepComing` |
| no timeout beside a later LOOKUP (`landedEntry`), and its use by a CREATE and by a LINK, each alone | `TestAnAnswerWithAttributes...` |
| the late registration, and `trunc` cleared for it | `TestACreateRegisteredAgain...`, `TestACreateCuttingAFileRegistersAgainWhenItsOwnerFailedMeanwhile` |
| `createRegistered` waits for `stale`; it takes what was read (each alone) | `TestACreateRegisteredAgain...` |
| **the second read is checked at all** (`tookShown` calls `current`) | **none** |
| **`stale` at `stepShown`: a later request overtook the second read** | **none** |
| **`stale` at `stepShown`: the lease ran out and runs again (`m.ran`)** | **none** |
| **`Reclaim` keeps `unheard` once set** | **none** |
| `showable` clears `o.got` | none; the fetch sets what is used, so it guards nothing today |

Not a rule of the commits but tried: `stale` at `stepShown` counting any unread LOOKUP as well. No test notices, so none holds that a
stream of LOOKUPs elsewhere cannot hold a chmod.

The four in bold matter. Tests that fail with each undone and pass at eaabfa904: `TestReviewASecondReadOvertakenGoesAgain`
(the first two), `TestReviewASecondReadFromBeforeALapseGoesAgain` (the first and third),
`TestReviewACreateRegisteredTwiceAgainShowsAnotherNodesClose` (the fourth). `TestReviewMixedAnswersHideNoClose` also catches the first
three. They can be taken as they are.

### 6. Cost

Reads and Txns at the machine, an owner's answer one round trip away (`TestReviewCostOfTheSecondRead`), before and after:

| Call | Alone | One process stats all the time | Three do |
| --- | --- | --- | --- |
| chmod, touch, ln | 2 trips, 1 read, 1 Txn; unchanged | 2 to 3 trips | 2 to 3 trips |
| open(O_CREAT\|O_TRUNC) that finds the file | 5 trips, 4 reads, 2 Txns; unchanged | 13 to about 11, at worst 15 | 13 to 7, at worst 9 |

The CREATE's step before the cut already waited for stats, and how they fall in with it sets its figures more than this change does.
On the real kernel with an owner that answers at once, before and after, three runs each of 3,000 calls on an idle file: chmod
295 to 308 us and 282 to 302 us, touch 334 to 360 and 335 to 360, open with O_TRUNC of a known file 865 to 884 and 866 to 889, with
the same requests of the kernel (`TestReviewRealKernelTimeOfIdleCalls`). No difference shows. A link was not timed.

### 7. Is guarantees.md true and plain?

Plain, yes. True for chmod, chown and touch, though a grown file is missed at times too, as beside any stat. Not complete: finding 1.
**Can the rest be closed cheaply?** Nearly. The later requests' answers are already written first; their threads only need time to
take them. With a gap of 50 us or 200 us before the `SETATTR`'s own answer the 68 misses of 200 became 0 for an unchanged size, and
0 for a grown one (`RS_REPLY_GAP=50us`). A daemon would hold that one answer back for a loop pass, only beside a later request,
at no read or Txn. It narrows and proves nothing: a thread not run for that long still loses. For a truncate it does not help at an
unchanged size, as the kernel drops those answers whatever their order.

### 8. "Model: none"

The facts are right: `recall.tla` has one attribute request per node, and neither `SetTimes` nor `OwnAnswer` touches the kernel's
request. But that says the spec lacks the step, not that no rule was added: a daemon rule that `CloseToOpen` rests on is new,
and CLAUDE.md asks for the model then. The gate lists four rules for `attrs.go`; the second read contradicts none, and
`neg-handle-on-first-answer` still holds. Suggested: keep the code, add a checklist item for a late own answer that moves the kernel's
request, and name the gap in the spec's list of steps "taken as one". 5c80d1d65 did change the trace spec, and its reasons hold.

## Not checked

- `fallocate`, `copy_file_range` and a CREATE's answer with the lease running, on the real kernel; kernel 6.12 other than by reading.
- The whole daemon, a cluster and natural timing: the owner is the tests' in-memory store.
- TLC, the conformance run, `fault-cost.sh`, `pathcost.sh`, lint and the package's whole run, as asked.
