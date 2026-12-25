READY, but the base itself is red in two tests of internal/fsclient and one recall trace (below), none from this branch

**The result is `cloud/fulldisks4-c`**, on `cloud/base-batch1225x` at `23df85e4c`: `f0d76bddf` only moves code (1d03fd543, applied cleanly), the next commit is
the work (db613d8a4 brought over), and this report is to drop before landing. `cloud/fulldisks4` and `cloud/fulldisks4-b` are earlier
states: ignore them. No note was in the mailbox.

## Red on the base, before this branch (ran)

Two tests need other numbers. Both pass on main at `e90a94864` and fail from `88a357763` ("a drive is formatted only if its first 64 MiB read as zeros"), the first
commit of the batch, on through its tip, with the same numbers with or without this branch. I take the cause to be the reads before a
format, which shift every seed's schedule; that part is read, not proved. I did not change either test, as they are not in the brief.

| Test | What it says | What more seeds say |
| --- | --- | --- |
| `TestTheTruncateRunKeepsItsInvariants` | 14 buffered flushes refused, floor 30 | 160 seeds of the base: ten have 34 on average, the 16 tens lie from 14 to 51 and 7 of them are under 30. No invariant breaks; the floor is too high here. By the neighbours' rule (mean less 2.5 standard deviations, 11 to 13 for ten) it would be about 5 |
| `TestReviewDumpsCutLineReachesAFailureDump` | none of 6 dumps names the cut pass | over seeds 1 to 40, 17 of 40 do: six seeds are too few |

**A recall trace is rejected, and I did not look into why**: `recall-truncate-2-3`, "no step for line 154 of 432". The base writes the same
trace byte for byte and it is rejected there too; main's seed 2 writes another, which passes. So it is either the product or the trace check, on a schedule
the batch brought up, and wants a look before the batch lands. Replay:

    RUN=TestConformRecallTruncate FIRST=0 COUNT=3 scripts/conform.sh

## What the merge needed beyond keeping both sides

A synced write of main's goes out as up to 4 WRITEs. A full disk can refuse one while the others land and commit, which the product means
to leave in the file (`TestAFailedSyncedCallKeepsTheFileBeforeIt`). The harness took a refused call as wholly not written.

- **Size check.** The file may reach as far as the devices took WRITEs of the call, no further (`takeBack`, `runProc.took`).
- **The next writer** went on only to the end of the last write that succeeded, so older words stayed behind its close and a read broke
  close-to-open. It now goes on to where the file may reach, which also covers a write that a crash left unanswered.
- **A loss of a crash.** A refused synced write stands for its report, and the next sync may report it still, as either WRITE's error may be
  the call's (`lostCall`, `toldTwice`). With no such loss, that next sync has no excuse: I first had it wider and narrowed it.

The excuse itself (`refusedThrough`) did not change: ENOSPC, bytes of the call, refused by a disk at its limit, heard while the call ran.
`TestAFullDiskExcusesOnlyTheWriteItRefused` now runs each case for a plain and a synced write. The scripted tests for the rest are
`TestARefusedWriteReachesNoFurtherThanItsWRITEsThatLanded` and `TestAFullDiskMayLeaveASyncedWritesLossToTheNextSync`.

One place stays loose: after a synced write fails ENOSPC, main's `lossReported` clears what the handle is owed, as it cannot tell whether the
call reported an earlier refused flush. That was so for every failed synced write before, and is now also so for a full disk's.

`TestTheAdversaryCatchesAReadPastAWrite` is in `readpastwrite_test.go` on main and was not brought back.

## Plants, of the 17 seeds of 0 to 59 with small disks (ran on the final checks)

| Plant | Through | Back |
| --- | --- | --- |
| `refusedAcked` | 16 | 16 |
| `refusedCounted` | 12 | 15 |
| `refusedSyncAcked`, new: a synced write alone | 14 | 15 |
| `refuseEarly` | 17 | 16 |
| `refuseOver` | 17 | 16 |

The older plants' scans draw big disks, so I did not measure their catch rates on small ones again on this base.

## Is a run idle? No (ran, the same 17 seeds, small disks beside big)

Medians for a run, the least in brackets. Refusals are of all 17 seeds, synced ones in brackets.

| Run | Writes, small | Writes, big | Least ratio | Fsyncs, small | Fsyncs, big | Writes refused |
| --- | --- | --- | --- | --- | --- | --- |
| Through | 1132 (785) | 1290 (899) | 0.49 | 171 (111) | 195 (144) | 852 (141) |
| Back | 1208 (842) | 1385 (971) | 0.63 | 180 (117) | 187 (133) | 2624 (237) |
| Copying | 1100 (806) | 1178 (896) | 0.65 | 172 (114) | 177 (134) | 1165 (168), and 910 copies |
| Closing silently | 1156 (954) | 1363 (996) | 0.59 | 176 (135) | 195 (143) | 1869 (166) |

Over 300 fresh seeds every small disk filled. Of the 85 seeds with one, 9 to 17 a run had no write refused.

## Floors

From those 300 seeds a run: mean less 2.5 standard deviations, as the neighbours; for the skewed counts of refusals, near what 1 draw in 170 falls under.

| Run | Writes after a refusal: default seeds, floor | Synced refused | Copies refused |
| --- | --- | --- | --- |
| Across crashes | 7341, 4000 | 25, 5 | |
| Writing back | 7687, 4500 | 139, 5 | |
| Closing silently | 4781, 1100 | 63, 1 | |
| Copying | 4690, 1700 | 31, 1 | 206, 20 |

Two neighbours in the crash run come down: abandons 180 to 170 (twenty seeds have 269 on average) and lateTables 50 to 45 (85).
`scripts/seed-times.tsv` keeps main's times, which these runs stay under on this machine.

## Fresh seeds: no product bug found

First seed 3001342826, 300 of each, all pass on the final code: across crashes, closing silently, copying, writing back, truncate,
adoption, lapse, sized. Only the first four draw small disks. Failures on the way, all the harness's:

| Seed | How I know it is the harness's |
| --- | --- |
| 24 and 25 across crashes, 45 copying | the file ends exactly at a WRITE that landed of a refused synced call (3600, 4080 = 3 x 1360, 3264 = 3 x 1088), and the next writer stopped before it. They pass once it goes on |
| 3001342890 copying | the same, with a synced write that a crash left unanswered (2400 = 2328 + 72). It passes too |

So there is no issue text and no bug branch.

## Checks

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | passes |
| internal/fsclient, every test, 4 at a time | 904 pass, 8 skip, 2 fail: the two above |
| internal/node, driver/tcp, frontend/fuse, cmd/rock-solid | pass; with fsclient 15 min |
| 100 fresh seeds from 3001342826 of each of the 10 other mount, truncate and mixed runs | 1000 pass, 13 min |
| 100 fresh seeds from the same of each of the package's 9 other seeded tests (locks, late copies, name calls, undoing) | 900 pass |
| conformance, recall and purge | seeds 0 to 39: 478 of 479 traces pass, the other is the base's above; 10 fresh from 3001342826: all 126 pass |
| `pathcost.sh`, `fault-cost.sh` | not run: outside tests only three plants, off in production, are new |

The fresh seeds of the four small-disk runs ran before the floors and pages were last edited; nothing they run changed after.

## Left

- The two red tests and the rejected trace of the base.
- The truncate, adoption, lapse, mixed and sized runs still draw big disks alone.
