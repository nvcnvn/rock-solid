RUNNING: the code, tests and design pages are done and may be reviewed. What still runs: the 20,000 fresh seeds a test, and the whole of chunkstore and fsclient.

# The rebuilt log header (#531): the two seeds, and the review's eight findings

Branch `cloud/rotfix531-e`, on main 5ceeef18d. Earlier names (`cloud/rotfix531`, `-b`, `-c`, `-d`) are to be dropped.

| Commit | What |
|---|---|
| `disk log: one damaged sector of a header ...` | the author's commit with everything below folded in, its message made true again |
| `disk log fuzzer: ...` | the author's, unchanged |

## The two seeds

**644257623735, a real fault:** recovery trusted a first sector it had rebuilt. A start finds a header by its first sector, so of one that lacks it, it sees and erases nothing. Later rounds then complete the header
or fill the gap before it, and the next start reads the dropped round. A dropped write comes back, or one LSN has two records and the log refuses to open.

**4295050824838, a false alarm:** a round landed but for one sector, recovery kept it and wrote that sector back, and the test took any write on a kept record for damage. It now compares the header with what the log sent.

## The rule (your suggestion, `docs/design/disk-recovery.md`)

A record whose first sector was rebuilt is judged as one with a bad chunk block, by the code that was there for that: it replays once a later header vouches for it and no other record has its LSN; before that its
writes are in doubt and the header is marked. Two details, neither of them a third special case:

- A first sector that still names its place, some bits wrong, did land: its record replays. Without this a Raft round with one rotted bit there would be dropped with no word.
- When two records have one LSN, the one with the rebuilt sector is erased.

I first tried masking the sectors so that no two rounds share one. It stops a later round from completing a header, not a start from missing one behind a gap, so it is gone, and the format is the author's.

## The review's findings

| Finding | Now |
|---|---|
| 1 rebuilt first sector | the rule above |
| 2 wrong parity stays | written back wherever a lane reads a sound header, a mark too, after a second read |
| 3 false alarm | the test, as above |
| 4 segment header not written back | written back. New beside it: a copy that landed behind an older header names a sequence nobody saw, which was given out again |
| 5 `ctl -format` on a version 1 log | names the version (`TestFormatOnALogOfAnotherReleaseSaysSo`) |
| 6 a failed write-back | has a rule of its own, `RuleHeal` |
| 7 `log-cleaning.md` | says version 2 and why |
| 8 parts without a test | each has one; `checkFirst`'s rebuild is taken out instead |

The review's tests are in `rebuilt_header_test.go` under names of what they hold. Its "many entries" case built a header of one block, not two; that is corrected. One of its tests is not taken over: it wants a record
without its first sector kept.

## The walk

`TestEveryWayThreeTornHeadersLandOpensTheLog`: three rounds in a row torn at one place, every part of each header landed or not (for a header of one sector, every sector in the first cut), for headers of one sector, three
sectors, two and three blocks, and one that opens its segment, over three kinds of older content, the first start cut short at each of its writes. 69,000 starts, 20 s on 4 CPUs. The author's code fails it.

Its limits: `commit_depth` 1; sectors that hold the same kind of bytes land together after the first cut; a long header always has another round acknowledged between two cuts.
