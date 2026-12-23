# Seed 1102 of the truncate run: the test is wrong, no promise was broken

Main at 099475670. The failure says that write 930, up to byte 500720, was synced and then lost. The bytes were lost,
but in the window the design leaves open: a truncate returns before the other nodes took it, and until a node took it,
a write that node acknowledges past the new size is cut with the older ones ("What it leaves open" in
docs/design/cache-coherence.md). The test excuses that window. Here it closed the window too early, because it
took a drain that failed for one that had taken the cut.

## Step by step (inode 0x343; daemon 0 has session 46, daemon 1 session 47)

| Time | What happened |
| --- | --- |
| before | Both daemons have the file open at size 2244552. Daemon 1 holds acknowledged writes up to 4141680, not committed. |
| 29529752 | Client 138 (daemon 0) truncates to 358424: this is what set the size. The owner stores it with its purge entry and begins drain 48. The truncate returns at 29530835. |
| ~29530900 | Daemon 1 takes the ask and sends its answer, a read of the attributes. |
| 29533168 | The run's fault injection answers that read "too large" (`answerErr`, 1 read in 200). The owner never saw the answer. Daemon 1 ends the drain with nothing taken (`Machine.failed`): it still holds size 2244552 and the old ctime. The owner is to ask again after 100 ms. |
| same | The test's `noteDrains` sees the drain end, and notes that daemon 1 took the cut. **This is the error.** |
| 29538299 | Client 141 (daemon 1) calls write 930, to 500720. The daemon sends it under the old size and ctime. |
| 29545673 | Client 141 closes. The commit finds the size changed, reads it again, sees the purge pending and waits. |
| ~29633000 | The owner asks again (drain 48). Daemon 1's writes were sent under a ctime before the truncate's, so it drops its claim on them, 930 included, as designed. |
| 29661761 | The purge is done; the close commits size 358424 and returns 0. `checkSynced` blames it: the test holds that daemon 1 knew of the cut before write 930. |

No request carried an old size. The size 358424 is the truncate's own.

## Next

Fix the test so that a daemon counts as having taken a cut only when it holds attributes at or after the cut's; prove
with planted bugs that it still catches a real loss; then the seeds.
