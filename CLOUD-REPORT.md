READY: DO NOT LAND

Review of `cloud/base-batch1225l`'s last two commits (#531, a log header's parity). Power cuts alone, with nothing rotted, bring a dropped write back or make a log refuse to open, and one of the project's
own seeded tests fails on a seed every commit runs. The idea holds: with one sector wrong, a header is rebuilt correctly in every case tried. What fails is trusting a rebuilt **first** sector,
and leaving a wrong parity on the disk. The tests are in `internal/disklog/review_rotheader*_test.go`; those that fail are the findings. I fixed nothing.

One mailbox note found (two failing seeds, taken by rotfix531): seed 644257623735 is finding 1, seed 4295050824838 is finding 3.

# Blocking

**1. A write that a start dropped comes back, or the log refuses to open, with no rot at all** (run; the base passes every test here).
A round is cut with its header lacking the first sector and another. Recovery sees no header there (`recovery.go:852`, `candidate` needs the first sector), so it erases nothing, does not
count its sequence and answers that it does not hold the write. The next round at that place is cut too, landing only an empty sector. That completes the old header but for its first sector, and
`heal` (`parity.go:47`) rebuilds it. Before this change a remnant without its first sector could never read as a record.
- `TestReviewALaterRoundsPaddingCompletesNoDroppedHeader`: `commit_depth` 1, one 4 KiB write, two power cuts. LSN 2 replays the dropped write.
- `TestReviewADroppedRoundLackingItsFirstSectorStaysDropped/two_header_blocks`: `commit_depth` 2, a header of two blocks. The search (`recovery_held.go:709`, `seek`) finds one-block headers only.
- `TestReviewAHeaderlessRoundLackingItsFirstSectorStaysDropped/2`: the round opens its segment; `checkFirst` (`recovery_headers.go:90`) rebuilds one-block headers only, and the sequence is given out again.
- `go test ./internal/disklog -run '^TestRandomCrashesOverChunkSlotsOpen$' -seed 644257623735`: the header rebuilt at block 1 of segment 25 repeats acknowledged LSN 78, and an undamaged log refuses as corrupt.

*Suggested fix:* where the first sector had to be rebuilt and no later header names the record durable, do not replay it: report its writes in doubt, and erase or mark the block. That is safe whether it rotted or
never landed. It must not count as a repeated LSN either. With the rebuild of first sectors taken out altogether, all of the above pass (run); the rule itself is not tried. A wider search is not
enough, as the first test shows, and a simple one read 982,788 blocks where `TestAListedSlotSegmentOpenedByARoundInFlightOpens` wants 4,099 (run).

**2. A sound header with a wrong parity stays so, and the next damaged sector does the harm the change is meant to end** (run).
`checkedHeader` (`record.go:700`) does not look at the parity, so recovery never makes it good.
- `TestReviewARoundKeptWithoutItsParityIsSafeAgain`: a power cut leaves out the newest round's parity sector alone; the start keeps and serves the round; one bit rots; the next start drops it with no word. This is #531 again. The base fails it too.
- `TestReviewAFollowingMarkWithoutItsParityStaysAMark`, `TestReviewAMarkWhoseParityNeverLandedStaysAMark`: a recovery is cut with a mark in doubt landed but for its parity. One rotted sector of the mark later, the
  dropped record is back, or the log refuses as corrupt. The base passes the first. `writeMark` (`recovery_held.go:438`) writes the parity first, but with no flush between and in the same block for a short header, so a power cut can land the mark alone.

*Suggested fix:* where a lane reads a sound header whose `sectorSum` is not zero, set the parity and add the block to `r.healing`. Tried in a scratch copy: all three pass. In the package's own tests the only new failure was finding 3's false alarm.

**3. `TestDamagedSegmentHeadersNeverLoseARoundUnseen` fails at seed 1067, one of the 2,000 `scripts/seeds.sh` runs** (run; the base passes all 2,000). Seeds 1620533526 and 1620536930 fail too.
It is a false alarm: the test calls any write on a kept record damage (`header_damage_seed_test.go:138`), and this one is the header's write-back, which changed one sector (checked on the last two and by the
patched test on the mailbox's). *Fix:* let the test accept a write that changes at most one sector of a header that then checks. So patched, 4,000 other fresh seeds pass.

# Minor

4. **A segment's header is never written back**, though `docs/design/disk-recovery.md` ("One damaged sector of a header costs nothing" and the table's row) can be read as saying it is. `classify` (`recovery_headers.go:55`) reads the copy and
   goes on, so the second damaged sector costs the header (`TestReviewASegmentHeaderSetRightIsWrittenBack`). Worse, a power cut can leave the copy an older header's. Once the first sector rots, the segment reads as the old one, and the newest round is
   dropped, named only as `headerless_lsn` (`TestReviewAStaleCopyOverTheNewestRound`; for one flipped bit the base refuses the disk instead). *Fix:* write the block back when the two sectors differ; tried, both pass.
5. **`ctl -format` says a version 1 log "holds data other than a log"** (run with both binaries; `cmd/rock-solid/ctl_linux.go:221`, `superblocks` in `main.go:434`). It writes nothing, but supervisors pass `-format` at every start, so an operator who upgrades voters reads
   that the file is no log. *Fix:* pass `ErrBadVersion` through.
6. **A failed write-back names the wrong thing**: "a record header past the end of the log, which recovery erases or marks" (`recovery_held.go:277`), for an acknowledged record (run).
7. **`docs/design/log-cleaning.md:130` still says the format is version 1 and changes in place until the first release** (read).
8. **Four parts of the change have no test in `internal/disklog`**: `headerLike`'s two new conditions (`slots.go:120`) and the guard for unproven slot segments in `healHeaders`; taken out, the tests I ran pass. So do they with `checkFirst`'s rebuild taken out.

# What held, by the brief's points

1. *Rebuilt sectors:* every subset of landed sectors for headers of 1 and 2 blocks, and for 3 blocks all that land or lack up to 3 sectors and 200,000 drawn, over 8 kinds of older content (zeros, chunk data, dropped headers of the place, marks, the
   record's own mark, an erased one, an earlier pass's). What decodes is the new header lacking at most one sector it needs, or the old one, never a third.
2. *Losses:* findings 1, 2 and 4. The manifest and slots were read only.
3. *Writing back:* a cut landing any of 8 sector sets of that write, for each sector of headers of 1, 1 and 2 blocks, then a clean start: kept. A disk that takes no write refuses the start and opens later. A failed flush was not tried.
4. *Version 1:* a real disk of the base's binary, whole, with block 0 zeroed, and with block 0 rotted. `node`, `ctl` and `inspect` refuse it (`ctl` tried on the first two) and its checksum is unchanged. `troubleshoot.md` has the row and says
   what to do. When block 0 is damaged the message is only `unsupported format version`. `meta restore -disks` was only read: it opens disks as `inspect` does.
5. *Tests:* with `RotHeader` back to a plain flip, 44 tests of `disklog` fail, so they do test the rot. The steered run draws no new random number (read).
6. *Open cases 1 and 2* are in `disk-recovery.md` and the checklist, and truthful, but for findings 1 and 2.

Parts taken out one at a time (tests of `disklog` chosen by name): caught are the rebuild of a later and of a first sector, the segment's copy read and written, the write-back, the mark's parity and its order, and `wasHeader`. Without the place check a test hangs. Not caught: finding 8.

# Checks

| Check | Result |
|---|---|
| `lint.sh` over the change and my tests | passes in 393 s. In the background it failed twice on `rwx-bench.py --selftest`, as the author saw; alone it passes; not explained |
| every test of `disklog`, `storetest`, `loop`, `looptest`, `lsm`, `meta`, `raftshard`, `node`, `ops`, `fsclient`, `tcp`, `uring`, `fuse`, `metamorphic`, `cmd/rock-solid` | pass (`disklog` before my tests were added) |
| every test of `chunkstore` | passes in 12 parts; the first run was killed for memory, by my running too much at once |
| `disklog`'s 15 seeded tests, 200 seeds each, first seed 1620527259 | pass |
| `chunkstore`'s 8 seeded tests of rot, bad regions, lost records and recovery, 100 seeds each, same first seed | pass |
| conformance traces, `pathcost.sh`, `fault-cost.sh` | not run by themselves: my commits change no code, and the change no model |

# Not checked

A real drive; the author's numbers of cost; the other seeded tests of `chunkstore` over fresh seeds; whether finding 1 reaches a client through peering (shown in the log alone). How likely it is was not measured: it takes two power cuts that each split a header's 4 KiB block.
