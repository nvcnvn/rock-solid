# The findings on peering in pages (#466) and one step a pass (#490)

`cloud/pages-3`, seven commits on 7d0285cb1 and this report. Machine: amd64, 4 CPUs, 15 GB; other runs were beside most checks, so times are upper bounds.

**Done.** All findings of `cloud/review-pages` and `cloud/review-slowpeer` are answered below, some in another way than suggested, which the tables say. The branch it started from had 23 more failing tests than the first review could see, all from #490; they are cured too.

| Commit | What |
| --- | --- |
| 19f84d87 | sim: a link closes once it has as much queued as the TCP driver allows |
| 28f1380f | peerpages: a model of peering's answers in pages and missing lists in parts |
| c86766aa | chunkstore, peerpages: peering's answers come in pages and missing lists go in parts |
| 343b7359 | fsclient: two planted bugs are caught whatever the storage's message timing |
| 7d01eb15 | sim: a machine's pass can take time |
| 4518ba5e | looptest: an I/O that finished during a long pass is not judged by the pass's length |
| 9c8708a4 | chunkstore: a pass of a disk's loop does one step of peering |

## The review of #466

| Finding | What was done |
| --- | --- |
| 1, seven tests | Below. Two of them, both in `fsclient`, were cured in the base already (cc870fe6a) |
| 2, the number | Raised, but for each PG apart (`answerOf`), not one number for the disk: with that, a list logged for one PG has every other PG's answer start again. The review's two tests are in; the one that loses an acknowledged write fails with the rule planted out (`silentList`) |
| 3, the model | `Collect` changes the member's list, `ListNumbered` numbers it, `neg-silent-list` breaks `AnswerWhole`. An older decision's list that lands behind a newer one's changes nothing in the model, or its states have no end. `ci`: 1,423,688 states; `deep`: 41,055,600 |
| 4, five rules | The two tests are in. Each of the five rules was removed again, and each removal fails one |
| 5, memory | Measured at 5 million chunks, not scaled: 1.9 GB held, 3.3 GB with garbage (372 MB and 0.6 GB for a million). In epochs.md and the guide. The review thought 0.4 GB still covers a million: with garbage it does not |
| 6, each event | `peerSend` walks only when something for it came: 7 ns an event with 512 PGs waiting, 49 us before. Checked with the walk run anyway wherever it was to be skipped, over the seeded peering runs: it never had anything to send |
| 7, seeds | All plants of `chunkstore` catch at their first seed at the tip |
| Part 2, 5: mixed versions | upgrade.md has no list of builds, only the section "Builds that change a wire". That section now says that builds of 2026-12-24 and later changed the chunk store's wire. **If this lands on a later day, change the date** |
| Part 2, 8: smaller steps | Not done: neither is small. #496 has it already, so there is no new issue; a text for it is at the end |

### The seven tests

| Test | Why it failed | Cure | Shown by |
| --- | --- | --- | --- |
| `TestARefillOnADiskTwoPoolsShare…` | The leader grants only once a heartbeat told it each disk's fill | Asks again after a heartbeat, up to three | All 24 seeds get the grant |
| `TestARecoveryAckCarriesAFreshFill` | Read the count before the acknowledgment came | Waits until the copy has ended | Fails with the old sum in the acknowledgment |
| `TestAMemberDeadAcrossAFailover…` | A heartbeat still on its way made the new leader know the disk, which is then probed first: a second more | The node dies 10 ms before the new leader starts. The bound stays 2 s | 20 of 20 seeds pass; with the rule out, 20 of 20 fail |
| `TestHeldWritesAreOrderedAgain…` | `quiet` took the retry to a cut-off disk for work | It is periodic once a page or part went unanswered before | Fails with `reorderAfterOther` |
| node `TestMountsWriteBack…` | None of 11 seeds shows a recovery read | Runs on, up to 40 more seeds, until all counts show (`seeds.RunOn`). Took one more here. Not run on arm64 | |

## The review of #490

| Finding | What was done |
| --- | --- |
| B1, 23 tests | Below |
| B2, seed-times.tsv | Was in already |
| B3, a decision's square | Images and the primary's own list are looked up by halves. One PG of 100,000 chunks, all overwritten while a disk was away: the longest pass is 0.43 s, 24 s in the review. The review's test is in, and fails with the scan back. epochs.md and the guide have the new limit: about 100,000 chunks a PG on this machine's core |
| B4, lists that became durable | In epochs.md, not a step: 0.14 s for 100,000 chunks |
| B5, settling before the step | The step is taken first. If the log still has to resolve something, it goes to another PG |
| B6, the simulator | Both cases follow `loop.Loop` now, with the review's four tests |
| Lines undone | The rule that a waiting step has a pass coming is checked in the slow-node run, and three new scripted tests cover the rest. Not covered: a list taken twice, looking for unsettled chunks, the second send; each costs only time |
| 8, the documents | Rewritten as a list; the guide says that a PG past the limit may never finish and that more PGs help |

After B6 the simulated limits of #490 were run again. All four rows hold or got better; the table in the commit message has the new ones.

### Its tests

- **node, 9:** the harness threw timers away and its clock stood still. It now takes the pass peering asks for.
- **The marked tests, 5:** they wait until the list is handed to the log.
- **`TestABlockThePrimaryMaps…`:** the primary answers the member only while its lease runs, 3 s from the cut, and the scrub came at any time. The test makes it due then: 40 of 40 seeds. The review saw no scrub find that block in 60 s. In my traces each pass finds it and asks: past the lease the primary does not serve it, the third disk lacks the write, and the ask is over within 0.4 ms, before a test that looks later. The next pass asks again. No fault that I see, as the primary is cut off there.
- **`TestRotOnAnotherChunks…`:** needs both records in flight together on both disks, which 6 of 16 seeds have. It looks for that and takes the first seed that has it: found from each of 40 first seeds.
- **`TestPGsPeerThough…`, lists whole:** a congested link keeps the lists together: 8 of 8 seeds.
- **Seeds:** moved. `TestALeftPGNeverSettled…` scans now, and two that look for something to show run on until they do.

**Rare plants.** `clearNoSource` is caught in 4 of 900 seeds, `fenceOnArrival` in about 1 of 300 and `writeOnUnfound` in 1 of 100. A change that moves messages will lose them again: they are worth a script each.

## Checks, at the tip

| Check | Result | Time |
| --- | --- | --- |
| `internal/chunkstore`, whole, in four processes | 1143 pass, 8 skip; every planted bug is caught at its first seed | 1,375 s |
| `internal/node`, whole, in three processes | pass | 392 s |
| `internal/fsclient`, whole, in four processes. The known failure, seed 1102, did not come up | pass | 538 s |
| `cmd/rock-solid`, `internal/sim`, `internal/loop` and below, and the 16 other packages that import a changed one | pass | up to 1,461 s each |
| `scripts/lint.sh`, `MODEL_GATE_BASE=7d0285cb1` | pass; govulncheck cannot reach its host | about 7 min |
| `scripts/models.sh ci peerpages` | pass, eight negatives break the property they name | 46 s |
| `scripts/models.sh deep peerpages` | pass | 2,313 s |
| `scripts/conform.sh`: scripted traces; seeds 0 to 5 of the epoch model's primary-change, resend and lease runs and of the voter, recall and purge runs | pass | about 45 min in all |
| `scripts/fault-cost.sh` | pass, no row out of margin | 128 s |
| `scripts/pathcost.sh --check epoch` | pass | 17 s |
| `scripts/seeds.sh`, the 52 seeded tests of `chunkstore` at their own counts | pass | about 110 min |
| Each commit builds, tests included | yes | |

The node, fsclient and other packages, conformance and fault-cost ran at the final product code; only tests of `chunkstore` and commit messages changed after them.

**A seed found on the way.** Seed 437 of `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne` failed at e976b9224 too: the check that an answer put together is what the store says (`invWholePages`). No answer was mixed. A member names a chunk it has nothing of while its own recovery copy of version 0 waits, and names it no longer once that ends. The check leaves such chunks out now, and a new test shows over 20,000 random sets of answers that the keep rule decides the same with and without them.

## Not checked

- arm64, real disks and TCP, an index that does not fit in memory.
- The limit on the M4 Pro: the 7 us a chunk of the old text was not measured again, so the documents name this machine.
- govulncheck: its host is not reachable here.

## For #496

> A decision no longer grows with the square of the chunks overwritten while a disk was away. Measured on one core of a cloud machine, one PG of 100,000 chunks: deciding takes 0.37 s with nothing missed and 0.43 s with all missed, activating up to 0.24 s, taking a list into the index once it is durable 0.14 s. So a step reaches half a second at about 100,000 chunks a PG, or 13 million small files on 3 disks with the default PG count, and at a tenth of that on a core ten times slower. The table's 7 us a chunk should be measured again.
>
> Next, in this order: the longer bound for a disk wrongly marked down, for the probe and `node_down_after` both, as only that covers every kind of long pass; then a decision over several passes, as its answers are in memory and do not change. Not a list in parts: a checkpoint could pass its first parts.
