# disklog, fix round: handoff
Branch wip/disklog on 05fb4e19f.

## A. The commit the landing waits for: 9c08864dba00cae89b1a1182aa810b8e4f9bc7b2
One commit on 05fb4e19f, amended from 8abb982d7; message corrected (what stays open is not always loud).
- Blocker 1: `h.dead < h.lo` is gone from strayDead. It was there for a place whose record cannot be the named one, "outside its range". Below the
  range it adds nothing: the lane went on in front of the place, the named LSN is missing, so the same start loses it anyway.
  Walk, run: all 16 layouts, depth 1 and 2, two and three bad headers, no or one rotted record (chunk or Raft): 63,087 starts, 0 silent, 0 refused
  without rot. The same with the rot in one of the bad records: 50,402 starts, 0. The review's 12 shapes with a second start that fails otherwise:
  0 silent, refusals as before (d4b, d4raft 22+26, d1ccc 1+1).
- Blocker 2: `landed` is a set filled as the lanes are scanned. 4,096 bad blocks, 16,000 records: starts 2 and 3 took 0.69 to 0.72 s (05fb4e19f 0.64 to 0.66 s
  on the same machine, single runs up to 0.76 s); 21 s before.
- Tests: stray_headers_test.go. Finding 6 (cubic fillHole): not touched.
- recovery.go is on the size allowlist, so `window` moved to recovery_held.go and the allowance went down to 1035.
- Checks on exactly that commit, all run, all pass: lint (MODEL_GATE_BASE=05fb4e19f), vet, sizes; internal/disklog whole; 100 fresh seeds from 6292340870 of each of
  10 seeded tests of internal/disklog and 10 of internal/chunkstore (sticky-bad and rot runs on both disk kinds, lost-record restarts, give-ups, crash oracle,
  rebuild, cleaner crashes). NOT to land without A2 (round 3). Not run: TLC and conformance traces (no spec and no traced step changed), internal/node.

## A2. e9358992b846879d568cca29363f5ce337f784d3, on 9c08864db; worktree S/disklogA, branch wip/disklog-a (round 3's fault)
- Fault: a dead header D at place P names LSN L; strayDead took "L's header was found" for "L is safe, so P hid another record", and lost the LSN past the end. A record lost with
  its header known (a write and a Raft round in one record, the round bad) is found AND lost at every start. A Raft host refuses a loss with no header, so for good.
- How L can be accounted for, each with a run unless said:
  1 found whole: D is a stray, as before (TestAWriteOverTwoPlaces..., walks).
  2 lost, its header reads and it holds a write: D says nothing more. New (TestARoundLostWithItsHeaderKnown...).
  3 lost, its header reads and it holds Raft rounds alone: D is still a stray (TestADeadHeaderNamingALostRoundAlone...). See below.
  4 before the replay point: quiet (TestASettledDeadHeaderIsQuiet). Before the chunk index's replay LSN but kept by a halted replica: as 2 (TestARoundAHaltedReplicaPins...).
  5 lost for its own torn chunk data behind another dead header: still a stray. Changing it alters 96 of 2,970 false losses, all on disks that have one already. Left alone.
  6 dropped and its LSN given out again: 9c08864db's stated false loss; B removes it. 7 a mark in doubt (read): not in `landed`. 8 not found (read): lost at its own place, no stray.
- Why not the reviewer's condition (every lost record with entries): PassLost never writes over a lost record of rounds alone when it reads its header. So a D that names one was
  written by a start that could not read that header and did not know the place: P may hide an acknowledged record. And the loss of rounds alone is no word to the PGs, so
  skipping D is silence. Run, commit_depth 1, lanes hccch: LSN 1 a Raft round alone with bad data, headers of 1 and 5 unreadable, start 1 cut with D (naming 1) landed over 5 only,
  then all headers read. His condition: "replayed [2 3 4] up to 4, lost [1]", acknowledged LSN 5 gone with no word. e9358992b: lost [1 5]. In TestDl2AllLayouts with DL_BADROT=1 his
  condition fails 28 of the 32 lane and depth cases. His own tests cannot see it: none loses a record of rounds alone.
- Second way to the refusal, after a cut: D landed, the write over L's bad block did not, L reads well again. His condition leaves it. Fix: a place whose header this start read is
  written and flushed first (settle, `sure`); one flush more, in such a start alone.
- My walk (roundLog; 32 lane sets, both depths, bad free block in either lane or both, cut at every write of starts 1 and 2), as a Raft host, 1,840 logs with a bad one: 05fb4e19f 0,
  9c08864db 640, his condition 320, e9358992b 0. The committed test runs a part of it, all lanes and both depths.
- Round 3's tests on e9358992b: TestReview3ARotRound... passes; TestReview3Layouts 0 refused of 496 (104 on 9c08864db), also when I run four starts each; the store test passes, all
  3 cases. From the patch in S/dl3/r3tree, its refuseUnknown renamed to my hostsRaft.
- Random lives as a Raft host (9,000 in six ranges): refused at the same seeds as 05fb4e19f in the five I compared by seed, the same count in the sixth; 9c08864db 44 more.
- Old disks: 528 left by a start of 05fb4e19f or 9c08864db that ended all open (9c08864db refuses 160). Of 2,224 left by a CUT start of those builds 94 are refused: the bytes do not tell.
- Left: a disk with no Raft shard, bad reads and a cut start gets a false loss (2,970 of 31,016 starts of logs built for it, 0 on 05fb4e19f), then takes its first replica and restarts
  before a checkpoint ends: refused for good. After the checkpoint it opens. Run: dl3/rv/dl3_later_test.go.
- Found, old, on 05fb4e19f too [run, disklog level], not fixed: beside a record lost with its header known, a start passes the NEWEST record's unreadable header. If that was a Raft
  round, it is forgotten and a Raft host opens (dl3/rv/dl3_newest_test.go).
- Checks on exactly e9358992b, all run, all pass: lint (MODEL_GATE_BASE=05fb4e19f), with vet and sizes; internal/disklog whole; internal/chunkstore whole (1,251 tests); 100 seeds from
  11413213113 of each of the 20 seeded tests; the 16-layout walks, 63,087 and 50,402 starts; the 12 shapes: 0 silent, refused 1 (d1ccc), 22 (d4b), 22 (d4raft), as 9c08864db.
- Time, 4,096 bad blocks, busy machine: starts 2 and 3 take 0.70 to 0.86 s, 9c08864db 0.70 to 1.17 s, 05fb4e19f 0.66 to 0.69 s.
- Not run: TLC, internal/node, cmd/rock-solid. B and C are not rebased on this commit: they touch the same lines, and F1 of round 3 is this fault in B's own form.
- Tools: S/dl3/build.sh NAME [CODEDIR] [r3], S/dl3/rv (walk, old disks, later replica), S/dl3/cmp.sh.

## B. 00558cd2a: a header past the log's end that reads well again (findings 3, 4)
- Every place past the end where the scan found no readable record is written over before the log opens. With a loss: a dead header with a lost LSN, also
  one below the place's range (after A such a header says nothing new). With no loss it lies behind a blank and is zeroed. PassLost, endReplay, keptEnds.
- Sibling found and fixed: commit_depth over 1, one bad read after a power cut, nothing lost: the dropped round came back, or the disk was refused.
- Sibling: a two-block header of which one block fails, in the lost record's own segment.
- A mark in doubt is now a hole of its LSN, last in rank (from the plus-heal patch). Without it the full walk found an acknowledged write gone in silence after a
  cut start (depth 2, headers 1 4 5 unreadable, data of 2 rotted).
- Not taken from the patch: LSN 0 dead headers (a new form on disk) and the third flush.
- Failed write there: the start fails and names the block (RuleErase). New for a dead block in the free tail of an open segment.
- Late find, by a random life of the review's tool (seed 3368335, refused on A and 05fb4e19f too): a block in front of a kept mark in doubt was not counted as past the
  end. Fixed; TestAHeaderInFrontOfAMarkThatReadsWellAgainStaysGone.
- Format: none new. Exchange, run on 25f2c0a5d: 349 disks. 87 left by a start that ended open the same here, on 05fb4e19f and on main. Of 262 left by a cut start,
  05fb4e19f is silent on 43 and refuses 2, main is silent on 43, refuses 20, changes 1; this build opens all. Of 294 disks of 05fb4e19f it opens 281, none
  silent; 13 stay refused, as the stale header is on them already.
- Cost, simulator: 4,096 bad blocks past the end: 4,097 writes at start 1 instead of 1, and start 2 zeroes them (about +0.4 s). Then nothing.

## C. 25f2c0a5d: a rotted newest header behind bad data (finding 5)
- The disk can know: the rotted header still names the newest durable LSN of when it went out. Up to that LSN bad data or an unreadable header is lost, not in
  doubt or torn (hole.after, gaveUp). At depth 1 that is every record before it.
- It cannot know at depth over 1 when both were in flight together: a power cut and one rot leave the same bytes as two rots. Documented, unchanged. A first form
  called both lost and broke TestALastHeaderWhoseLSNRottedAmongRoundsInFlight, which holds that decision.

## Checks on the tip 25f2c0a5d (all run; first seed 9590601516)
- Pass: lint (MODEL_GATE_BASE=05fb4e19f), vet, sizes; internal/disklog whole (also on B alone); 100 seeds of each of 10 seeded tests of internal/disklog and 10 of
  internal/chunkstore; chunkstore's TestConformScripted*.
- Walk, 16 layouts: 89,034 starts, and 71,515 with rot in a bad record: no failure. The review's 12 shapes: 0 silent, 0 refused.
- Random lives (3 ranges of 1,500 clean; a fourth, first seed 7100000 with RV_ROT=2: 2 silent, see below, and 3 refused, a Raft round whose own data rotted, by design). All 5 are the
  same on 05fb4e19f, which has 4 silent, 1 forgotten and 24 refused there.
- Time, 4,096 bad blocks inside the log: starts 2 and 3 take 0.69 to 0.74 s, 05fb4e19f 0.64 to 0.67 s: 6 to 9% more, above the noise. 8abb982d7 took 21 s.
- FAILS: cmd/rock-solid, TestTheOperatorsCommandLineOverTCP at admin_linux_test.go:199 ("disk not down"), the rest passes. Alone: 1 of 4 runs here, 2 of 4 on 05fb4e19f, same
  line. Not from this lane. Replay: go test -count=1 -run '^TestTheOperatorsCommandLineOverTCP$' ./cmd/rock-solid
- Not run: TLC, internal/node, internal/chunkstore's unseeded tests.

## Still open (none started)
- Old, on 05fb4e19f too, run: a bad header block in the first 1 MiB of a segment whose first record is a whole chunk fails the start with a plain I/O error
  (phase recFollow does not split the window).
- Silent at commit_depth 2 only, with two damaged records (review tool seeds 7100239, 7100550, RV_ROT=2; on 05fb4e19f too): the case C says a disk cannot know.
- Finding 6 (cubic fillHole) untouched: A does not give it. Items 2 to 6 of disklog.md not started.
- After a cut start with bad reads, a start may lose an LSN no record had (documented price of the rule; seed 7100822).

## How to run, traps
- S/dl2/build.sh NAME, S/dl2/shapes.sh NAME (12 shapes), TestDl2AllLayouts (DL_BADROT=1: rot in a bad record), TestReviewFlaky (RV_FIRST, RV_N, RV_ROT, RV_SHOW=1).
- Mutants that no test catches: strayDead's "h.dead > h.hi", fillHole's "own: true" in take, writing over places that are not `unread` (halves are zeroed
  anyway). I read them as redundant and left them in.
- S/dl2/checksC.sh writes to one fixed directory: let an old run end before a new one starts.
