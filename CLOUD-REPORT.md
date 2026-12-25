READY for review. Every check passed; no seed failed.

# The rebuilt log header (#531) on the stack, and #559

Branch `cloud/logjoin-b`, on `cloud/base-batch1225z-3` (17ba59fb5). `cloud/logjoin` is the interim push after part 1 and is to be dropped: it lacks two message lines and one test.
Your note of 17:45 was in the mailbox. Its three points: files and tests of `rotfix531-f` equal those of `-e`, only two message lines differ, and they are taken over; its open question is the second row of the table below; I did not move to 803a7f950.

| Commit | What |
|---|---|
| `disk log: one damaged sector of a header ...` | the join, `Fixes #531` |
| `disk log fuzzer: ...` | as it was |
| `disk log: what one start replayed or called lost ...` | `Fixes #559`, with a sibling in chunk slots |
| `disk log tests: the run over torn and rotted disks ...` | finding 3, the judge |

No `Introduced-by:` line: I did not look for the commits.

## Part 1: where the two rules meet

I took out each choice marked * and its test failed.

| Place | Chosen | Held by |
|---|---|---|
| **The header written over a lost record (#405) and the parity** * | It gets a parity of its own. Over the old one, a long header whose later sectors read badly at one start and well at the next was rebuilt, and the lost record came back. This was a real fault of the plain merge | `TestTheParityDoesNotBringALostRecordBack` |
| **A rebuilt header behind a lost record that it alone proves** (your question) * | The join holds it: the record is in doubt at every start and never replays, and the lost one stays lost. With the author's `lsn == r.expected` in `unsure` it is replayed at once | `TestARebuiltHeaderBehindALostRecordIsInDoubt`, every write and flush of the first start cut |
| **Order of the writes** * | Write-backs, headers over lost records, marks; one flush; erasures; flush. The header an erasure takes may be all that vouches for the rebuilt record | `TestARebuiltHeaderIsWrittenBackBeforeTheHeaderThatProvesItIsErased` |
| **A rebuilt Raft round and the marks in doubt** * | The round is erased, and the records dropped within `commit_depth` after it go in doubt, as behind a Raft round with a rotted block | `TestAWriteBehindARaftRoundWithARebuiltHeaderIsInDoubt` |
| A lost Raft round whose header was rebuilt * | Its header is written back, as it says whose rounds are lost | `TestARebuiltHeaderOfALostRaftRoundIsWrittenBack` |
| Reading a block again for up to 2.1 s, and rebuilding * | The last read alone counts; what an earlier one had set right is forgotten | `TestAHeaderThatReadsWellInTheEndIsNotJudgedByItsMisread` |
| A block that fails its read | Never rebuilt, as eight sectors are gone. Tried anyway, 128 bad blocks cost 8,771 failed reads where the test allows 524 | `TestAStartWaitsOnceForAllItsBadBlocks`, which failed on the plain merge |
| A rebuilt record whose LSN was given out again * | It is no torn round: not in doubt, and it does not end the log | `TestARebuiltHeaderOfAnLSNGivenOutAgainIsNotInDoubt` |

The golden file has the author's lines; its line for the header over a lost record is new, its checksum worked out by a second program. Version 2 and the `ctl -format` messages are the author's; `holdsLog`, the base's name, now gives them.
16 test files rotted a header of the base's newer tests with one flipped bit, which is now set right; they spoil the parity too (`disklogtest.RotHeader`).

## Part 2: #559

**The cause.** A record with a rotted block is kept on the word of a header past the log's end, and the start then erases that header. The next start has nothing that says the record was durable, and ends the log before it.

**The repair** is the reviewer's: that header is marked in doubt instead (`proveKept`, `internal/disklog/recovery_proof.go`). Both tests fail on the base and pass now, in six variants each. Three things came with it; please look at them:

1. **A sibling (run, it fails on the base too):** the same with a chunk slot whose data rotted. Such a record is kept with its slots unread, so nobody knew. The slots of at most the last `commit_depth` kept records are read now, and only when no kept record proves them.
2. **A refusal gone (run, the base refuses):** a lost record that only a Raft round proves whose own data never landed made the log "corrupt". The tail rule says lost, so it opens and says so (`TestALossOnlyARoundThatNeverLandedProvesOpensAtEveryStart`). It changes the condition of the loop at the head of `endReplay`.
3. **Marks no longer breed.** The rule that a round behind a mark goes in doubt left one more mark at each power cut. It now ends once a record behind the mark in its lane has the mark's LSN or a lower one, which only a finished start allows (`settleMarks`).

**No false loss:** a mark names an LSN that was durable when its round went out, and no start ends the log before it, so no LSN given out later is at or below it. That is by reading. By running: 40 lives with a power cut each, in two landings (`TestTheMarkOfAKeptRecordStaysAloneAndNamesNoLoss`), and the judge's rule below on 2,000 fresh disks.
**No pile:** in those 40 lives the one mark stays the only one, and a checkpoint is due only until a kept record names a newer LSN.

**Finding 2, half repaired.** With one damaged sector in the header between, the case is gone through #531 (`TestAWholeRaftRoundIsNotCutOffBehindALostOneAndARottedHeader`). With two, the round still goes without a word, as it always did behind a sound record.
On the disk that is the same as a power cut that tore one round in flight and landed the next. Refusing it, as main does, fails a disk for a power cut that lost nothing acknowledged. disk-recovery.md now names it.

**Finding 3.** The judge works out from the headers left what the disk can still prove, and holds every start to it; up to three records are damaged, each its own way; the first start is cut at each of its first four writes and flushes. The first seed that finds each rule taken out:

| Rule taken out | Seed |
|---|---|
| each missing LSN needs its own word | 1 |
| a mark's word counts at the log's end | 1 |
| an unreadable block behind a lost Raft round refuses the start | 4 |
| marks land before erasures | 59 |
| a torn round behind a lost record is asked for its data | 161 |
| (new) the header that alone proves a kept record is marked | 183 |

`TestTheTornDiskRunFindsPlantedBugs` holds them all. The judge excuses what disk-recovery.md says goes unseen (`excused`): **that list is the part to read**. A seed takes about 0.13 s, twice what it did.

## Findings, not repaired

- **Two faults (run):** a header that does not read, behind a record in doubt that nothing proves, is dropped without a word: its writes are unknown. The page says so already. Such a header still names an LSN durable when only its LSN field rotted, which could prove the record before it.
- The reviewer's finding 4 (`lostUnknown` against the store's replay LSN) is as it was.
- `internal/disklog/recovery.go` has 998 of 1,000 lines: the next change there has to split it.

## Checks

Lint and internal/disklog ran on the final tip, d33bf0d01. The rest ran on 89f91708b, which lacks one test of `rebuilt_doubt_test.go` and is the same otherwise. 4 CPUs, shared by the runs, so times are upper bounds. First fresh seed: 7715247317.

| Check | Result |
|---|---|
| scripts/lint.sh, `MODEL_GATE_BASE` at 17ba59fb5 | every check passed, 562 s, no vulnerability found. Two earlier runs failed in `rwx-bench.py --selftest` alone, as I had started them with the hang-up signal ignored |
| internal/disklog whole, 464 tests | passes, 364 s |
| internal/chunkstore whole, in 6 parts | passes, 3,487 s in all; 1,259 tests on part 1 alone too |
| internal/node whole, in 4 parts | passes, 819 s in all |
| internal/raftshard, cmd/rock-solid | pass, 44 s and 510 s |
| the other packages that import the log: fsclient, meta, lsm, loop, looptest, ops, uring, storetest, metamorphic | pass |
| 2,000 fresh seeds of each of the 10 seeded tests of internal/disklog that crash, fail or rot | no failure |
| TestRotAmongFaultsIsRepairedOrTrulyLost, 300 fresh seeds; on slot disks, 60 | no failure |
| conformance: scripted traces; epoch and voter models on seeds 0 to 39, and on 10 fresh ones | pass |
| scripts/fault-cost.sh; scripts/pathcost.sh --check epoch voters | pass |

## Where I meet other branches

Only the two the brief names: `cloud/rotfix531-f` (all of it is in the join) and `cloud/review-torn337b` (its tests under names of what they hold, in `rot_kept_test.go`).

## Left

- The conformance plants, TLC (no model changed), and a real node on such a disk.

Tokens: session=7c911d28-06b7-5bd6-9af5-acdba262bd2b fresh=422364 cached=31933210 out=132830
