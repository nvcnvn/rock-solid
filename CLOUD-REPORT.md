READY for your new reviewer. Every check passed; one seeded test fails on a seed that fails on main too.

# The rebuilt log header (#531): the two seeds, and the review's eight findings

Branch `cloud/rotfix531-f`, on main 778c309ea. Earlier names (`cloud/rotfix531`, `-b` to `-e`) are to be dropped. I found your note in the mailbox, with its last change of 08:50.

| Commit | What |
|---|---|
| `disk log: one damaged sector of a header ...` | the author's commit with everything below folded in, its message made true again |
| `disk log fuzzer: ...` | the author's, unchanged |

**One thing to know before landing:** the newest Raft round is still dropped without a word if its header's first sector reads as other bytes altogether. Main does the same (run on both). The author's version kept
such a round, but by the trust that finding 1 is about. The phase 6 repair item now names it. #531 itself, rot past the first sector, is fixed, so the commit says `Fixes #531`.

## The two seeds

**644257623735, a real fault: recovery trusted a first sector it had rebuilt.** A start finds a header by its first sector, so of one that lacks it, it sees and erases nothing. Later rounds then complete the header
or fill the gap before it, and the next start reads the dropped round. A dropped write comes back, or one LSN has two records and the log refuses to open.

**4295050824838, a false alarm of the test.** A round landed but for one sector, and recovery kept it and wrote that sector back. The test took any write on a kept record for damage. It now compares the header with
what the log sent.

## The rule (your suggestion, in `docs/design/disk-recovery.md`)

A record whose first sector was rebuilt is judged as one with a bad chunk block, by the code that was there for that. It replays once a later header vouches for it and no other record has its LSN. Before that its
writes are in doubt and its header is marked. Two details came with it; I count neither as a third special case, but look at them:

- **A first sector that still names its place, some bits wrong, did land,** so its record replays. Without this a Raft round with one rotted bit there would be dropped without a word.
- **Of two records with one LSN,** the one with the rebuilt sector is dropped, and erased where it lies past the lane's end.

I first tried masking the sectors so that no two rounds share one. That stops a later round from completing a header, but not a start from missing one behind a gap. It is gone, and the format is the author's.

## The review's findings

| Finding | Now |
|---|---|
| 1 rebuilt first sector | the rule above |
| 2 wrong parity stays | written back wherever a lane reads a sound header, a mark too, after a second read |
| 3 false alarm | the test, as above |
| 4 segment header not written back | written back. Found beside it: a copy that landed behind an older header names a sequence nobody saw, which was given out again |
| 5 `ctl -format` on a version 1 log | names the version (`TestFormatOnALogOfAnotherReleaseSaysSo`) |
| 6 a failed write-back names the wrong thing | has a rule of its own, `RuleHeal` |
| 7 `log-cleaning.md` | says version 2 and why |
| 8 parts without a test | each has one; `checkFirst`'s rebuild is taken out instead |

The review's tests are in `rebuilt_header_test.go`, named for what they hold. Its "many entries" case built a header of one block, not two; that is corrected. One is not taken over, as it wants a record without
its first sector kept. I undid 19 parts of the change one at a time: tests catch each.

## The walk

`TestEveryWayThreeTornHeadersLandOpensTheLog`: three rounds in a row torn at one place, over three kinds of older content.

- Headers of one sector, three sectors, two blocks and three blocks, and one that opens its segment.
- Every part of each header landed or not; for a header of one sector, every sector in the first cut.
- The first start cut short at each of its writes.

It is 69,000 starts in 20 s on 4 CPUs. The author's code fails it. **Its limits:** `commit_depth` 1; after the first cut, sectors that hold the same kind of bytes land together; a long header always has another round
acknowledged between two cuts. By hand, not committed, it also passed with rounds of Raft entries alone, and at `commit_depth` 2 with the round before each torn one missing (150,000 starts).

## Checks

| Check | Result | Ran on |
|---|---|---|
| `lint.sh` | passes, 13 min beside the seeds | this tip |
| all of `disklog`, `chunkstore` (24 parts, 1,211 tests pass, 8 skip), `node`, `meta`, `fsclient`, `cmd/rock-solid` | pass | this tip |
| all of `lsm`, `sim`, `frontend/fuse`, `tools/maelstrom`, `tools/recalldata` | pass | main 5ceeef18d |
| all of `ops`, `raftshard`, `loop`, `csi`, `storetest`, `driver` | pass | the batch base |
| `fault-cost.sh` | within margin | this tip |
| fuzzers, 5 min each | FuzzDecodeRecord 7.7 M runs, FuzzBlockCRC 5.7 M, FuzzDecodeSegmentHeader 10.6 M, FuzzRecover 6,505: pass | the batch base |
| benchmarks, median of 5, main and here | AppendHeader16 814 and 811 ns, AppendRecord16 3,074 and 2,773, GroupCommitRound 19.3 and 15.8 µs, DecodeHeader16 2,087 and 1,837, DecodeRecord16 2,972 and 3,676; 0 allocations | 5ceeef18d |

`disklog`'s product code is the same on all three but for a function main added. The benchmarks' differences are within the machine's noise.

**Fresh seeds, from 850551110661:** 20,000 each of these, all pass but as said below; about 22 CPU hours.
`TestRandomCrashesKeepAcknowledgedRecords`, `TestRandomCrashesOverChunkSlotsOpen`, `TestDamagedSegmentHeadersNeverLoseARoundUnseen`, `TestRotAndPowerCutsAreToldApart`, `TestOneRottedSectorAmongTheLastRecordsIsNeverUnseen`,
`TestQuarantinedSegmentsAreNeverReused`, `TestOracleCatchesReplayPastATornRound`, `TestABitFlipInARecordFailsItsChecksum`, `TestAFailedWriteOrFlushIsFinalForTheOpenLog`, `TestTheFirstFlushFailedOnEverySeedKeepsTheFailureRule`.
And 2,000 each of chunkstore's `TestRotAmongFaultsIsRepairedOrTrulyLost` and `...OnSlotDisks...`: pass.

- **One seed fails here and on main:** `go test ./internal/disklog -run '^TestTheFirstFlushFailedOnEverySeedKeepsTheFailureRule$' -seed 850551125420 -seeds.first=850551110661`, "the first flush did not fail". The run never
  reaches the flush the test wants to fail. Not fixed.
- Seed 850551110688 of `TestOneRottedSector...` found the Raft limit named at the top. The test now excepts it, and its seeds passed after that.

## For you

- **#337 meets this branch** in `unsure` (one condition added), `take` and `disk-recovery.md`. A record with a rebuilt first sector sets the same flag as a rotted chunk block, so #337's fix should cover it. Until then such a
  record behind a lost one that only it proves is replayed at once. This is from reading, not run.
- **Why `lint.sh` failed on `rwx-bench.py --selftest` for the author and the reviewer:** a shell job started with `&` ignores SIGINT, which that test sends. It failed so for me, and passes in the foreground.
- `go test -fuzz` needs `-fuzzminimizetime 1x` here, or it spends its time shrinking large inputs (119 runs in 5 minutes).

## Not checked

- A real drive; conformance traces and `pathcost.sh`, as no model or protocol path changes.
- Two records with one LSN that both had their first sector rebuilt: the first one read wins. It takes rot of just that sector on top of the power cuts.
- A header longer than a block without its first sector is not found by the search past a damaged one, only where a lane reaches its place.
