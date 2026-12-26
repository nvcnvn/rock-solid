# disklog: handoff after item 1
Branch wip/disklog, one commit on 05fb4e19f. Items 2 to 6 are not started. CHECKS and tip: see the end.

## The bug
PassLost writes a dead header (LSN L) over every place that may have hidden lost record L. A cut lands some of them. If the one over
X's place lands and L's own reads well again, the next start replays L, meets dead(L) at X's place, and ends the log there with no word of X.
Fails on 05fb4e19f at commit_depth 2 with two bad reads, at depth 1 with two bad reads and a Raft round whose data rotted (both run);
at depth 1 with three bad reads the disk was refused, "log corrupt" (run).

## The rule (recovery_lost.go strayDead, gaveUp; recovery_tail.go take, rottedAt, fillHole, unprovenLost)
1. A dead header is a *stray* when its LSN is past the replay point and its record was found whole elsewhere, or its LSN is outside the
   LSNs its place can have (the lane's records around it). A stray takes the next missing LSN in its range as lost, past the end too.
   PassLost then writes that LSN over it, so it is said once. "Past the replay point" keeps an old, settled dead header quiet for good.
2. Any unused dead header says that all before the record it hid was durable (gaveUp). A missing LSN before it with a hole is lost; a
   record there with bad data and no other proof is lost, not in doubt, as a doubt ends the log and hides what is behind.
3. fillHole moves an LSN to another hole when a later one needs its hole (matching). It was first come, first served.
What the size buys: 1 alone is about 20 lines and holds the review's test. Without 2, acknowledged writes still vanish with a third damaged
record (run: t3.txt). Without 3, three bad headers at depth 1 are refused (run). A smaller fix did not hold the test.

## Cost
- Plain power cut: none. No dead header exists unless a start lost a record, so rules 1 and 2 never run; 3 only when a hole is short.
- Bad reads, then a cut in the start that met them: the next start may call lost a place that held nothing; the whole disk is peered as lost
  and refilled. The cut start would have said the same. One lane opens a new segment.
- L's LSN given out again in another lane while its dead header is last in a quiet lane (four faults): one needless loss, once
  (TestANewRecordIsReplayedBesideADeadHeaderOfItsLSNInAnotherLane holds it). In the same lane: none.
- A store that hosts Raft shards refuses a log past a record lost with its header, but it refused at the first start too, before any write.

## Orders tried (TestAStartCutAsItWritesOverTheLostDropsNoAcknowledgedWrite)
Five acknowledged one-block records; all 16 layouts of two lanes (hot first); depth 1, and depth 2 with 2+3 and 4+5 going out together; each
two or three headers unreadable; no more damage, or the data of one other record rotted, as a chunk write or a Raft round. Start 1 cut at
each write and flush with every subset of the unflushed writes landing, then all reads well; start 2 cut in the same ways; then a start to
the end, two writes, one more start. All 16 pass (run once); the committed test runs 3 layouts.
Not in it: a second start whose blocks still fail and heal later (see Left open), depth 4, long headers, slots, more than one segment
a lane, a checkpoint in between.

## Rejected
- Likeliest place first, then a flush: any one place may be the wrong one. - No record whose LSN a dead header names: hides a new one.
- Stray only when L was *replayed*: L may be found but not yet taken, or be out of range (run: refused at depth 2).
- Replaying the bad-data record as rot: it may never have been acknowledged, and a member would then hold a version with no source.

## Left open, on 05fb4e19f too (run): a disk that opened is refused later
Two unreadable headers, one of them past the log's end; no cut. The first start passes the second as "covered by the loss" and leaves it.
New writes take its LSN; it reads well again; "log corrupt at LSN 5" at every later start. The same with a cut and a mark in doubt or an
erased Raft round in front of it, which looks like finding 5 (not checked with its seed). The committed test excuses refusals only where a record's data rotted.
A tried but unproven fix is $S/disklog-item1-plus-heal.patch (against 05fb4e19f, holds an older form of item 1 too; apply it to a scratch tree
and carry over only the rest) with its test $S/lost_places_test.go.full (`healings` true and false):
- a mark in doubt is a hole of its LSN, last in rank (passMark, `hole.mark`), its entries not used, as the LSN may have been given out again;
- after the marks are flushed, each unread place past the end gets a dead header with LSN 0, flushed before the erasures (`blind`, `steps`).
  Zeros there do not do: of two such places one lands, and the other's header then names a blank durable.
It ran 2.5 minutes of its walk with no failure, then was stopped. The rest of the package was never run on it.
At commit_depth over 1 there is a likely sibling (read, not run): an unread block past a blank is passed with no loss at all and never written over.

## Items 2 to 6
- 2: trial cherry-pick of 5095b67e2^..66983feba on the tip. Conflicts: disk-recovery.md in 5095b67e2 (keep both; my text is the bullet that
  starts "Where several places could hide", its Rejected bullet, and half a sentence on holes in "A lost record"), and recovery_tail.go in 226594487:
  in endReplay use `(r.rotted(g) || r.gaveUp(g) || r.vouched(g) && !r.deafToMarks) && r.fillHole(g)`; take unprovenLost out of recovery_tail.go and give the
  one in recovery_proof.go its loop (backwards, stop at the first rotted). `d.markBlock(recordMagic)` in take becomes `d.marked(recordMagic)`.
  66983feba changes the for line of take too: keep `|| r.gaveUp(g)` beside `oneWord`.
  With those four merged so in a scratch tree (removed since), run: my walk, both dead-header tests, TestATornAndRottedDiskOpensAtEveryStart at 200 fresh
  seeds, and the tests named Rebuilt, TornHeaders, RottenByte, OneStart, TornParity and Damaged all pass. The rest of the package was not run there.
- 3: strays make a half-landed dead header matter more: isDead must stay true for one whose parity sector alone did not land, or gaveUp and strayDead miss it.
- 4: matching (rule 3) should already end finding 3's refusal: in the scratch merge seeds 9426115132 and 9426115241 pass (run); its test was not run. `case h.ents != nil: return 0` is still worth having:
  without it a Raft round with a hole of its own may take, and have written over, another record's place.
- 5, 6: nothing known.

## Traps
- `rotted(g)` looks at used holes too; `own` says whether the LSN a hole is used for was proven by a header. Do not write h.rot on use again: moving needs it.
- TestSlotRoundsKeepTheTraceRules at 200 seeds takes minutes a run and crashes nothing.

## Checks (tip 8abb982d7, first fresh seed 6995279542; all run)
- internal/disklog whole: pass, 732 s. It ran just before an amend that changed one helper in lost_places_test.go; the lost-record and dead-header tests ran again after it.
- 200 fresh seeds each, pass: torn and rotted disk, damaged segment headers, random crashes (both), rot and power cuts told apart, failed write or
  flush, bit flip. TestSlotRoundsKeepTheTraceRules (no crash in it): stopped after 4 minutes, not finished at 200.
- internal/chunkstore, 50 fresh seeds each, pass: both rot runs, both sticky-bad runs, lost-record restart, whole past lost records, give-ups, cleaner
  crashes, crash oracle.
- go vet of both packages, sizes, `MODEL_GATE_BASE=05fb4e19f scripts/lint.sh`: pass. (Lint started with `nohup &` fails in rwx-bench.py's selftest: a
  background shell ignores SIGINT. Run it in the foreground.)
- Not run: conformance traces, TLC, internal/node, the review's many-lives and starts-cut runs, a round.
- Leftovers to delete in the scratchpad: *.test, cpu.prof, base_recovery_*.go, ov.json, keep_test.go, rl.keep, p1.py to p8.py, t1.txt to t9.txt.
