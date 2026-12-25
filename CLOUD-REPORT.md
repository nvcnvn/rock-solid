LAND

Reviewed: 3eb478a8d and f0d76bddf. I found no way in which the new excuse for a full disk lets a run pass that lost an acknowledged write and
told nobody, but for one narrow rule (finding 1), which is on main in the same width for EIO and which no run of mine met in a way that mattered. Nothing is
BLOCKING. The mailbox had one note (25 December, 15:20); its answer is below.

`review/fulldisks4-plants.diff` (on 3eb478a8d) holds my 14 plants (the commit message says 15; 14 is right), the scan, the counters and two scripted tests.
`review/fulldisks4-last-op.diff` (on 3eb478a8d too) holds the rule the note asks about. Neither is to land as it is. Replay a plant:

    git apply review/fulldisks4-plants.diff
    RP=forgetsLossSynced RUNKIND=back go test ./internal/fsclient -run '^TestReviewPlantScan$' -v     # RUNKIND: through, back, copy, silent, adopt

`lateLand` and `zeroes` stand for a bug of the store but sit in the run's device wrapper, as the author's `refuseEarly` does. The others are in the daemon. None is in a check.

## Findings

**1. FOLLOW-UP: a refused synced write counts as the report of an earlier loss it cannot have told.** `lossReported`
(internal/fsclient/writeback_test.go:386) and `lostCall` (runadopt_test.go:318). Ran.
A device refuses a flush, so acknowledged bytes are gone; then a full disk refuses a write that syncs. The daemon tells the old loss only when a WRITE lands
and goes on as its FSYNC (`syncWrite`), so if every WRITE of the call was refused, the loss is still to be told. Both checks take it as told, and
a next fsync that returns 0 passes.
- Plant `forgetsLossSynced` (the daemon drops the loss as it answers that ENOSPC): caught in 0 of the 17 small-disk seeds of 0 to 59, where it acted
  in 2, and in 0 of a further 66, where it acted in 2.
- How wide: over 300 fresh seeds writing back, 115 with small disks and 745 synced writes refused, a debt was cleared this way once (seed 26868704), and the
  handle did still hold its loss. In the three hits I followed (17, 26868704, and 24 with adoption) the process died or its close failed EIO, so even the
  tight rule could not have caught the plant there. I did not follow the other hits.
- Worse than main? No for the rule: main clears the debt after any failed synced write, and there the same plant on EIO (`forgetsLossEIO`, 67 seeds with
  big disks, acted in 5) is caught in 0. The change adds a second way to get there.
- A narrower rule that works: if the call failed ENOSPC, `refusedThrough` holds and `pr.took == 0`, it told nothing, so keep `owed`, and have
  `lostCall` leave the loss to the next call. `NARROW=1` turns it on. The scripted tests `TestReviewARefusedSyncedWriteTellsNoEarlierLoss` and
  `TestReviewARefusedSyncedWriteTellsNoCrashsLoss` fail without it and pass with it. No false alarm in 151 small-disk seeds (72 writing back, 36 closing
  silently, 43 adopting). `TestAFullDiskMayLeaveASyncedWritesLossToTheNextSync` must then set `took` in its first case.
- `told` (runlate_test.go) also takes any failed synced write for the report of a loss from before the open. Only read; as on main.

**2. FOLLOW-UP: the new clauses of `lostCall` and `toldTwice` run in no run.** runadopt_test.go:318, runlate_test.go:104. A handle is listed Lost only in runs
that adopt, and none of those draws small disks. Over 1200 fresh seeds each clause was met 0 times; only the unit test reaches them. I ran
adoption with small disks (`RUNKIND=adopt`, `adoptthrough`): 77 runs pass, `lostCall`'s clause is met in one of the first 17. So drawing small disks in the
adoption run looks cheap, and would test what the change claims there. Not worse than main.

**3. NIT: the comment of `takeBack` is wrong.** rundisks_test.go:427. It says the WRITEs that landed count "until the kernel sets the size back, and stay if a fault
fails that". They stay with no fault too: 214 of 219 times in the 1200 seeds no fault overlapped the call. That is the product's design (each commits by itself;
`TestAFailedSyncedCallKeepsTheFileBeforeIt`), so the check is right and only its reason is not.

**4. NIT: two floors of `atLeast` are tighter than their margin says.** On fresh groups as large as the default seeds, writes after a refusal
fall under the floor in 1 of 15 writing back (4391, floor 4500) and 1 of 30 copying (920, floor 1700), and synced writes refused in 1 of 30 copying (0, floor 1).
They judge the default seeds alone, which pass, so this costs only when a change shifts the schedule.

## The six questions

1. **The excuse.** It holds. ENOSPC that no full disk gave is caught: every EIO of a chunk write turned into ENOSPC in 12 of 17; ENOSPC answered again without
   asking in 3 of the 5 it acted in (of the 2 others I followed one, seed 19: another WRITE of the same call was refused, so the call fails anyway).
   Refused bytes that land 0.3 to 1 s later over another write: 6 of 16 through, 5 of 17 back. A later write of the refused bytes answered as done but
   not sent: 4 of 5 and 6 of 10.
2. **The size.** No finding. A refused synced WRITE counted for the size: 11 of 15 and 12 of 17. A size 8 bytes past the end: 3 of 10 and 3 of 7; I did not follow the rest.
   None of the four runs truncates, so "a later truncate should have cut it" can't be shown there; the truncate run draws big disks.
3. **The next writer.** No finding. A reader between the refusal and the next close is still held to the last close, and an older word is caught wherever it lies.
   A refusal that zeroes the bytes under it: 3 of 16 and 5 of 17. A refusal after which the file's earlier size is forgotten: 1 of 8 and 3 of 7. An fsync or close after
   a refusal that returns 0 and forgets the writes: 5 of 11.
   In the misses I followed (7), a later write covered the damage, a crash failed the call, or no fsync or close had promised the bytes yet; none was hidden by the new excuse.
   An fsync that merely leaves the commit to the close is caught in 0 of 14 and 0 of 17: the close commits about 2 ms later, and only a crash between them would show it.
4. **The report of a loss.** Findings 1 and 2. A daemon that forgets one of two losses is not caught.
5. **Seeds without small disks.** Unchanged: for 51 such seeds (18 across crashes, 18 writing back, 15 closing silently) the history hashes the same
   as on 23df85e4c, the base; copying was only read. Their check gains the size rule and loses nothing, as every new excuse needs a refusal by a small disk.
   The other faults' floors hold: over 300 fresh seeds across crashes, in 15 groups of twenty, none falls under a floor, nor under
   the two old ones (least abandons 210, lateTables 61). Small-disk seeds have as many faults as the others (abandons 14.3 a seed against 14.1).
   The other three runs have no floors but the small disks' own (finding 4).
6. **The author's plants.** The report has five, over 17 seeds. Each repeated in one mode gives the author's number: `refusedAcked` through 16, `refusedCounted` back 15,
   `refusedSyncAcked` through 14, `refuseEarly` back 16, `refuseOver` through 17.

## The coordinator's note: `lossReported` and two calls at one tick

The change makes it neither better nor worse. It does not touch `lossReported`, and the seeds that hit it have big disks, whose schedule is unchanged. The fault is in
the code under review too: `prior >= op.Invoke` (writeback_test.go:390). Seed 558534199 fails on cloud/base-batch1225p (ff906da3a) and passes on 23df85e4c and on 3eb478a8d,
whose schedules differ. It can only blame the daemon wrongly, not hide a loss.

What happens there: an fsync fails at 15531408, a buffered write begins and ends at that tick, and the next fsync, begun at it too, also fails; its report is taken for the first one's.
The test on time is there because a process takes its last call again while it idles. **The right rule is to remember the operation last counted** and skip only that one.
A plain `>` would let a call that began and ended at one tick be counted again and clear a newer debt, which hides a loss (read, not run).
With the last operation remembered, seed 558534199 passes on cloud/base-batch1225p; `TestReviewAnFsyncCalledAsTheLastReturnedReportsItsLoss` fails without it and passes with it; 40 fresh
seeds each of the adoption run and the crash run, both writing back, pass on 3eb478a8d.

## Checks (ran)

f0d76bddf only moves code: the lines it removes and adds are the same but for one import, by a sorted diff.

| Check | Result |
| --- | --- |
| 300 fresh seeds from 26868679 of each of the four mount runs | 1200 pass; 115 of each 300 have small disks and every one filled |
| internal/fsclient, all 914 tests, on 3eb478a8d | all pass or skip but the two the brief names: `TestTheTruncateRunKeepsItsInvariants`, `TestReviewDumpsCutLineReachesAFailureDump` |
| 14 plants of mine and 5 of the author's | above |

The fresh seeds ran with counters added that change no check. Catch rates are of 17 seeds each, so they are rough.

## Not checked

- `scripts/lint.sh`, conformance traces, TLC, `pathcost.sh`, `fault-cost.sh`: not in the brief. Other packages' tests: not run.
- Plants while copying or closing silently: only the runs without plants.
- Two or more small disks filling at different times: the run fills them together by design.

Tokens: session=1f8da667-8ff2-5069-858a-77c366c8936a fresh=254613 cached=9484635 out=62914
