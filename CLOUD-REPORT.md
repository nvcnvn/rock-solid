READY. LAND, once #419 below it is settled: nothing BLOCKING in the eight commits. Four MINOR findings (2 to 5), and a lost acknowledged write that the base has too (finding 1), to file as its own issue.

# Review of peering in pages and one step a pass (#466, #490), cloud/base-pages5 at af44d657

One of the commits below this change has a FIX FIRST of its own: `cloud/review-lostrecord3` finds that `Store.unbroken` (#419) lets a disk serve old bytes. This change can't land before that is settled. I did not check that finding.

Mailbox: one note, on `TestReadsAndWritesAreAnsweredThoughWritesWouldFillEveryPool` (#516). I saw that failure, and no other in the two packages.

Findings 1 to 4 are failing tests in `internal/chunkstore/review_pages5_test.go` on this branch: `go test ./internal/chunkstore -run '<name>'`. For 1 to 3 I tried the fix below in a scratch copy, and the finding's test passed with it. I ran no wider suite on those fixes, and they are not on this branch.

## Findings

**1. An acknowledged write is lost when a list of a primary's earlier run lands behind it. The base has it too. Not this change's: file it as its own issue. (run)**
This is the author's last "Left" point, and it needs no link that reorders.
- The primary decides interval k, then adopts a table that leaves the PG alone, and tags its list with it. The member lacks that table, so the list is parked (`replica_peer.go:524`, `replica_park.go:43`).
- The primary's process restarts onto a table from before k, learns k's table, peers in k again (only the first table asks for a new interval), activates, and acknowledges write W.
- The newer table reaches the member, which takes the parked list. `persistedBefore` (`replica_peer.go:546`) knows only the last list it logged, so the older one is logged behind W. The member's next replay settles the chunk below W, and its veto drops W on every disk. The read gives the bytes from before W.
- The list has to wait about 4 s, the restart wait; `parkFor` allows 8 s.
- Test: `TestAListOfAPrimarysEarlierRunIsNotLoggedBehindAWrite`. It fails alike on `cloud/base-lostrecord3`.
- Fix I tried: `peerLost` drops the parked `KindPersist` messages of that peer; the sender sends them again. The model leaves this order out by its own comment (`peerpages.tla`, `Collect`: "An older decision's list landing behind a newer one's leaves the list"), so it wants the rule first.

**2. MINOR. A recovery copy that counts after a split does not number the answer anew. (run)**
The sibling of the author's finding 4. `Replica.commit` (`replica_work.go:121`) looks the copy's PG up by number. After a split that number is a half of another PG, which may be in the copy's interval, so the number stays.
- Seen: the primary's own answer for new PG 2 says the chunk is listed, its store says it is held, and both carry number 0. The invariant "a member's answer put together from its pages is what its store says at once" breaks.
- No write is at risk that I can see: the chunk is copied once more. A seeded split run could fail a gate on it; 1,200 fresh seeds of `TestP7SplitsAPoolWithWritesInFlight` did not.
- Test: `TestACopyThatCountsAcrossASplitNumbersTheAnswerAnew`.
- Fix I tried: `r.table.named(v.u.PG)` in place of `entry`, and number anew when it gives nil too.

**3. MINOR, not reachable today. A page does not say which chunk it goes on behind. (run, with messages delivered in an order no link gives)**
`takePage` (`replica_pages.go:65`) matches run, number and page index. An answer that starts again under a new number may have its first page end at another chunk. A late copy of the old second page then fits by all three, and the chunks between are in no page. In the test the primary takes the member to lack a chunk it holds, and an acknowledged write reads as zeros.
- It needs a reply that arrives after a later one. The TCP driver delivers in order and closes the older connection when a peer connects again, so I know of no way there. The author's finding 3 guarded lists against the same order.
- The model cannot show it: its pages are fixed places in a list of fixed length.
- Test: `TestAPageBehindAnotherChunkIsNotPutTogether`.
- Fix I tried: the reply carries `After`, and `takePage` ignores a page whose `After` is not the last chunk it has. It adds a field to the wire, which this change breaks anyway, so now is the cheap time. The hand-made pages of `TestAMembersAnswerIsWholeAndOfOneMoment` then need the field.

**4. MINOR for landing, but the documented limit is wrong. Taking a list into the index costs far more than epochs.md says. (run)**
`Index.forget` (`resend.go:191`) reads the PG's whole resend table for each chunk of the list. All of it is in the pass that takes the end of the log's round, which is not counted as a step.

| One PG, each chunk overwritten while a disk was away | that pass |
| --- | --- |
| epochs.md, 100,000 chunks | 0.14 s |
| 25,000 chunks, no write outstanding | 0.18 to 0.22 s |
| 25,000 chunks, up to 64 requests back in the table | 0.26 s |
| 25,000 chunks, up to 512 back | 1.03 to 1.04 s |

- epochs.md puts the limit of a step at half a second and 100,000 chunks a PG. With 512 back, a PG of 25,000 is already past it. One pass also took up to four lists at once (25,000 chunks in 32 PGs).
- I did not show that disks flap from it. `slowPeering`, the cost the simulated restart charges, counts a list when it is handed to the log and not this pass.
- The author's older base costs the same (0.26 s and 1.15 s, beside three other runs), and `forget` is on main, so neither this change nor the mixture brought it.
- Test: `TestAListsCostDoesNotGrowWithTheWritesOutstanding`: 4,000 chunks take 42 ms with none outstanding and 256 ms with 500. It compares times, so it is no test to land as it is.
- Suggested, not tried: one scan of the table for the whole list. Until then, correct the figure in epochs.md and the "about 100,000" in performance.md.

**5. MINOR, documents. (read)**
- `upgrade.md:150` says "builds of 2026-12-25 and later". Change the date if this lands later.
- `upgrade.md:146` says that the first node never reads HEALTHY again. It does not say that every PG with that node up as a member stops serving until it is put back; on three nodes under `rep3` that is every PG.

## What the brief asked

| Question | Answer |
| --- | --- |
| 1. `unbroken`, `chosen` and pages | `unbroken` decides once, as the store opens (`keepLost`), so it can't change between pages. A page zeroes "whole" for its own chunks only; Lost and Decided come from the last page, and only a logged list changes them, which changes the number. `chosen` appends inside the loop over chunks, so lists stay in order; `isImage` runs after `keep` sorts the images. (read; `TestPagesOfAnySizeAddUpToTheWholeAnswer` ran) |
| 1. `PeeringLost` and a give-up | A disk counts as lost once its last page came. While another up member has not sent its first page, a lost disk with more than one page is not named, and `pg give-up` is refused until the detector marks the silent one down. A give-up starts a new interval, and pages wait until its drops are done. (read) |
| 1. A disk the PG left (#498) | While an interval that needs it is unactivated, the table names it and it drops nothing. After that a drop raises the number. (read) |
| 1. `versionFailed` (#408) | It is not part of an answer. A failed write changes one chunk's report, which is on one page. (read) |
| 2. Writes to what an answer is made of | Index entries, gated operations, versions in doubt, chunks past a lost record, decisions, drops of a give-up, drops of a disk that left, a primary's own copies, the index's rebuild. All raise the number or the run, or are resolved before a page is read, but for finding 2. (read) |
| 3. Lists | Finding 1. A list on its way to the log when the pool splits is safe: no page is answered while one is. (read) |
| 4. Upgrade | 40,000 random peering frames each way between this build and the base: neither decodes one of the other's, so nothing is misread. (run) A mixed PG then stops, and the change writes no new kind of record, so a roll back finds its disk as it was. (read) A mixed group and a roll back as a cluster: not run. |
| 5. The model | All eight negatives break the property they name, for the reason they name: I ran each and read how its counterexample ends. No counterpart in the model: a list that waits for its pass, a copy acknowledged unlogged, a list the log refuses, a split, an older list behind a newer one (finding 1), pages whose places move (finding 3). |
| 6. The limits | Finding 4. On this machine, others paused, 100,000 chunks with nothing missed: the decision 0.28 s, activation 0.07 s. The run with 100,000 overwritten failed in my harness, a write went unanswered, so that row stops at 25,000. |

## The change's own tests

I broke the guarded line of each of its 31 new tests in turn. 28 failed at the first break. Three needed a second one, and then failed:
- `TestAListThatComesTwiceIsNotLoggedBehindAWrite`: the first break did not compile.
- `TestPagesOfAnySizeAddUpToTheWholeAnswer`: a page's end bound changes nothing when removed, as the page is cut again.
- `TestPGsPeerThoughTheirAnswersOrListsTogetherPassALinksQueue`: it passes without the window on asks, which `TestAPrimaryAsksForFirstPagesFirstWithinEachDisksWindow` guards, and with lists in one part each; it fails with whole answers.

## Checks

Machine: amd64, 4 CPUs, 15 GB; they ran side by side. On af44d657. First fresh seed drawn: 2640117.

| Check | Result | Time |
| --- | --- | --- |
| `internal/chunkstore` whole | 1,210 pass, 8 skip, 1 fails: the known #516 test | 5,425 process-seconds |
| `internal/node` whole | 190 pass, 1 skip | 991 process-seconds |
| The 11 peering tests at 3 times their count | pass, 10,080 seeds | 10,399 process-seconds |
| The 16 tests of `internal/node` the author did not run, 100 seeds each | pass, 1,600 seeds | 4,270 process-seconds |
| 40 of the 41 other seeded tests of `internal/chunkstore`, 100 seeds each, the give-ups' 600 | pass, 4,500 seeds | 6,808 process-seconds |
| Conformance: scripted traces, 20 seeds of the sweep and resend runs from 2640117 | pass, 71 traces; #515 did not show | 832 s |
| `scripts/conform.sh plants slow`, `COUNT=4`: four primary-change plants, then the scripted, voter and lease ones | pass | 647 s |
| `scripts/fault-cost.sh` | pass | 99 s |
| `scripts/pathcost.sh --check epoch` | pass | 5 s |
| `scripts/models.sh ci peerpages` | pass, the negatives too | 70 s |
| `scripts/lint.sh`, base at cloud/base-lostrecord3 | pass. A first run failed in the self-test of `rwx-bench.py`: I had started it in the background, where Ctrl-C is ignored | 441 s |

## Not checked

- `TestWriteAdmissionHoldsAt90And95PercentFull` at fresh seeds: 100 were too many, I stopped it after more than an hour with no verdict. It is skipped in the whole-package run too.
- A cluster of two builds and a roll back, as a run.
- What a list's cost (finding 4) does to a real cluster: no run with disks that flap from it.
- The resend and other primary-change plants, the `deep` configuration of peerpages, `internal/fsclient`, `internal/meta` and `cmd/rock-solid`, arm64, real disks and TCP.
- Whether the fixes tried for findings 1 to 3 pass anything but the findings' own tests.
