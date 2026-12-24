RUNNING: every check has passed but the last one, 1,000 fresh seeds of the rot run on slot disks, which is under way.

# One damaged sector of a log header loses no acknowledged write (#531)

**The rule:** the last sector of a record's header is the XOR of its other sectors, so recovery rebuilds any one damaged sector, whatever it
reads as, and need not know whether it rotted or never landed.

Branch `cloud/rotheader-c`, from main d9af85a15 (`cloud/rotheader` and `cloud/rotheader-b` are earlier states, to be dropped). It merges into main fc7e4c9c with no conflict in the text; not built there.

| Commit | What |
|---|---|
| `disk log: one damaged sector of a header ...` | the format change, the fix, the tests, the design pages |
| `disk log fuzzer: ...` | FuzzRecover stopped at a refusal that is right; main fails on the same input |

## The cause

As the issue says. Recovery judged the newest header by its first sector alone, so a rotted byte further on read as a write a power cut tore. The record
was erased without a word, and peering took the silence as proof that its writes were never acknowledged.

**The mailbox had one note,** seed 429601142728: the same cause. I traced it on the base: a header of 15 entries, its byte 2622 rotted, first sector
sound; setting that one byte right makes the checksum hold. It fails on the base and passes here. It needs no issue of its own.

## Why parity, not a checksum per sector

What lay in a sector before a torn write can be anything, chunk data too. A checksum per sector says that a sector is wrong, not whether it landed. A
tag in each sector says so only while the tag itself survives. With parity the question is not asked while one sector is wrong.

- **It also covers the first sector.** A header with one bad sector was a lost record and a refill of the disk's PGs; now it costs nothing.
- **Recovery writes the rebuilt block back** before it serves, so a start that rebuilt a header needs a disk that takes writes.
- **No smaller fix for now.** The two signs the review tried leave cases open, and without a format change I found none that does not. So there is one commit, not two.
- **Old logs do not open.** The format version is 2. The superblock of a version 1 disk says so and nothing is written to it. Dev clusters must be formatted again.
  The error now reads "another release wrote the header", as the other release can be the older one.

**Cost.** 512 bytes of padding, and a block more for a record whose header would end in the last 512 bytes of its block (one write entry alone: from 874 blocks on).
0 allocations everywhere. Medians of 5 runs, base and branch, on a noisy shared machine:

| Benchmark | Base | Branch |
|---|---|---|
| AppendHeader16 | 1,245 ns | 1,104 ns |
| AppendRecord16 | 4,012 ns | 3,926 ns |
| GroupCommitRound | 46.7 µs | 46.3 µs |
| DecodeRecord16 | 4,828 ns | 4,769 ns |
| DecodeHeader16 | 2,563 ns | 3,133 ns (the best run 2,245 and 2,599): recovery and the cleaner, not the write path |

chunkstore's benchmarks: no slowdown outside the noise. The Store ones have 3 or 4 runs, not 5, as a time limit cut them, and `StoreReadSlotBlock` none.

## Other places where damage read as "never landed"

| Place | Before | Now |
|---|---|---|
| **A segment's header** whose one used sector turned to garbage, over the newest round alone (run) | the round dropped; only a line in the node's log | fixed: the block's last sector is a copy |
| **A data block of the newest Raft round** (run) | dropped without a word | **still open**, below |
| A chunk block or slot of the newest record (run) | its writes are reported in doubt | the same |
| The newest manifest, before a segment names it (read) | the older one is loaded and more is replayed | the same |
| The superblock (read) | two copies | the same |

`TestOneRottedSectorAmongTheLastRecordsIsNeverUnseen` rots any sector of the last three records or their segment's header. It fails on the base; here the Raft data block is its one exception.

## Still open

1. **A rotted data block of a Raft round that is still the newest record.** The replica forgets an entry or vote it acknowledged. The checklist has the item
   (phase 6 repair, "A replica's newest round that rots is not forgotten unseen"), which I narrowed to this. A Raft round is mostly small and leaves most
   of its header block empty, so a parity of its data could lie there. Not tried.
2. **Two damaged sectors of a header longer than one sector.** They still read as torn, with the old silence. If a whole 4 KiB block of a longer header goes bad without a read
   error, nothing in the record can tell it from a torn write.
3. **A block that fails its read** is no silent case: the start is refused, as before.

## How likely the old fault was

Not measured; this is reasoning. It needs a byte that the drive returns wrong with no read error, in the header of the one newest record, and a restart before the next
record. Drives check their sectors, so that is very rare per disk. But a round of 5 client writes already has a header longer than a sector, and an idle disk keeps the same
newest record for hours, so a large fleet would meet it.

## Two bugs of my own that the seeds found, both fixed before the commit

- A power cut left an older mark in the first sector and the new header's parity in the last, and an undamaged log reported a loss (`TestDamagedSegmentHeadersNeverLoseARoundUnseen`, seed 175).
  A rebuilt sector now counts only if it names the place being read.
- A mark in doubt over a two-block header left the old parity behind, so rot of the mark would have brought the dropped record back. The mark writes its parity first.

I undid eight parts of the fix one at a time. Tests caught seven; the eighth was a guard that turned out to be in the way, and is gone.

## Model

None changed. `RotHeader` in `models/epoch` rots a newest header and has the restart name the record lost; a rebuilt header is that step not taken. The commit's
`Model: none` line names the promise, to whom, and the Go test. So no conformance traces were run and no `pathcost.sh`.

## Checks

First seed of every fresh run: 28911227352.

| Check | Result |
|---|---|
| `lint.sh`, base d9af85a15 | every step passes, but not in one run: the script tests in one (cut at 10 min), all Go steps in another. In 2 of 5 runs, both in the background beside other jobs, `rwx-bench.py --selftest` failed on its interrupt; it passes alone here and on the base. Not explained, not touched by this branch |
| disklog, chunkstore and every package that imports them: storetest, loop, looptest, nettest, meta, raftshard, node, lsm, ops, sim, uring, fsclient, cmd/rock-solid | all pass |
| `TestRotAmongFaultsIsRepairedOrTrulyLost`, 1,000 seeds | passes |
| `TestRotAmongFaultsOnSlotDisks...`, 1,000 seeds | under way |
| the seeds of the issue and of the mailbox | pass |
| disklog's 15 seeded tests, 100 seeds each | pass |
| chunkstore's seeded tests, 100 seeds each | 45 tests pass |
| fuzzers, 5 min each | FuzzDecodeRecord 2.9 M runs, FuzzBlockCRC 2.6 M, FuzzDecodeSegmentHeader 3.7 M, FuzzRecover 6938: pass. The first three ran before the last small change to recovery's search, which is not in the decoders |
| `fault-cost.sh` | within margin |

The tip differs from the commit the long checks ran on by three lines of one test, which lint asked for.

**Not run:** `round.sh`, as it starts workflows; chunkstore's seeded tests `...OnTheRealGroup`, `TestWriteAdmissionHolds...` and `TestWritesPassTheWriteLimitOnlyWhereAdmitted` over fresh seeds
(their own seeds ran); a real drive.

## Tests I changed, for the reviewer

About 60 tests flipped one byte of a header to lose its record. They now call `disklogtest.RotHeader`, which spoils the parity too and so gives what they gave before.
The steered rot run (`rot_steer_test.go`) spoils the parity of three headers in four that fit a sector, and never of a longer one, since that is open case 2. It draws no new random number, so old seeds replay the same events.

## Where this meets other branches

`cloud/lostrecord2-c` and `cloud/review-lostrecord3` touch the same recovery files, the golden file, `sizes.sh` and the design pages. Their new tests that rot a header
with `FlipBit` (6 and 13 lines by a rough search) must use `disklogtest.RotHeader`, or the header is set right and they test nothing. `recovery.go` is under 1,000 lines now and off the allowlist.
