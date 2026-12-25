LAND, as the first ten commits of `cloud/base-batch1225x` (up to 10238f504), where finding 1 is repaired. Not from `cloud/base-batch1225w` or `-2`, where internal/node fails.

| Group | Verdict |
| --- | --- |
| drives: #544, #532 | LAND with the repair of finding 1. Findings 3, 4 and 6 are for later |
| pool: #536, #542 | LAND. Finding 2 is for later: a pool can still be made too small, less often than on main |
| cleaner: #543 | LAND: the new wait ends in every case tried, and it needs neither of the others for it |

No drive that held anything within the promise (its first 64 MiB, or an md superblock at its end) was formatted in any run. The mailbox had two notes: one
added #543 to the review, one said that finding 1 is repaired and to end checks that cannot change a verdict. Reviewed: `cloud/base-batch1225w` (a6357c35e), its last nine commits, and 69bab92c2 of `cloud/base-batch1225w-2`.
This branch adds only this report and the review's tests, and merges the second base into the first.

## Findings

**1. BLOCKING on the bases under review, repaired on `cloud/base-batch1225x`; run. The plain tests of internal/node fail.** Worse than main.
`go test ./internal/node -run '^TestNoWriteFailsForSpaceWhileAPoolWithRoomCountsMountsNotHeardFrom$'` says "no write waited: the longest took 4 ms", every time
(internal/node/nodes_unheard_test.go:108). It passes on main (5ceeef18d) and at 4ef702f5a, and fails at 431fcb6ab (#544), 871a8e43b, 134a1ccf3, a6357c35e and 69bab92c2.
- Why: a format trims less, which moves every seed's schedule. In the case of the crashed leader the test asks that of its seeds 0 to 3 at least one makes a write wait; now none does.
- The product is not at fault. That case at seeds 0 to 3 and 70 fresh ones, each alone: 42 of 74 seeds make a write wait 100 ms or more here, 45 of 74 before the change; no write failed at any.
- Two of the 74, 62612280 and 62612294, fail with "shows nothing: no node counted a mount not heard from"; none of 74 did before. That too is the test asking its seed to show
  something. Too few to say whether it is more frequent now. Replay: the command above with `-seed 62612280`.
- The repair, in 88a357763, has the test run 10 seeds. The test passes on the tip of `cloud/base-batch1225x`, and internal/node passes whole at 10238f504 (run). By `git range-diff` the
  other nine commits are the ones reviewed, unchanged.

**2. FOLLOW-UP, run. A pool can still be made too small: a new drive counts as "under format" only once its format has begun.** Not worse than main, which never waits.
The node's report (internal/node/node.go:721) says nothing of a drive whose first 64 MiB are being read, or of one that something else holds, though both are likely to join soon.
- With the built daemon: a 1 GiB and an 8 TiB new drive on loop devices, the second under format. `rock-solid pool 1 -preset none` was refused, as it should be. The node was killed with
  `kill -9` and started at once; the same command, repeated, took effect 395 ms later, while only the first drive had joined. The chart's Job repeats the command in just this way, though 10 s or more apart.
- Tests that fail: `TestReviewAPoolWaitsForANewDriveThatIsHeld` (cmd/rock-solid; 128 PGs where 2 drives call for 256) and
  `TestReviewTheHeartbeatCountsANewDriveBeforeItsFormatStarts` (internal/node). `TestReviewAPoolWaitsForTheDrivesOfANodeThatRestartedInItsFormat` (internal/meta) shows what
  the leader makes of such reports: 128 PGs for 12 drives in place of 512. It can pass only if the reports say more.
- A way: report every drive that is neither opened nor failed. A held drive that is the wrong one would then hold the pool back until `-pg-count` is given, so the refusal should name it.
- The operator can repair it by raising `-pg-count`, which doubles a step at a time.

**3. FOLLOW-UP, run. The remedy for an old RAID member cannot be followed while the node runs.** New with #544, as main has no such refusal.
docs/operator/how-to/troubleshoot.md:238, `failed_device` in internal/ops/rules.go:52, and less clearly the error in internal/disklog/recovery_blank.go:28 say to run `wipefs -a <drive>` and
then restart the node. The node keeps a drive it refused open and claimed, so wipefs says "probing initialization failed: Device or resource busy". With the node stopped first it
works and the drive joins. The `dd` works either way. The texts should say to stop the node first, or the node should let go of a drive it refused.

**4. NIT, run. `start_idle_us` of a format can count from up to one write too early.** `formatDone` (internal/disklog/groupcommit.go:1269) notes the time of a trim's or a flush's answer, not a
write's, so a write that took 50 s and its flush 11 s read as 61 s of silence and raise `drive_start_stuck`. `TestReviewFormatIdleCountsFromTheDrivesLastAnswer` (internal/disklog) fails for it.
`startTrims`, the join's own change, is right: each other step's time is right too, also on disks of 16 and 64 MiB, which have no trims.

**5. NIT, run. #543 covers one header, not two.** With two rounds in flight, a second manifest that wants naming while the first header is on its way brings the early "no room" back
(`TestReviewASecondNamingWhileTheFirstHeaderIsOnItsWay`, internal/disklog, fails). `CommitDepth` is 1 and nothing outside tests sets another, so no daemon reaches it.

**6. NIT, run.** troubleshoot.md, a drive something else holds: `sudo fuser -v <path>` prints nothing for a mounted block device (`fuser -vm` was not tried); `lsblk`, named beside it, shows the mount.

## The brief's questions
1. **Not blank, yet formatted?** None found. Loop devices with real ext4, xfs, btrfs, LVM, LUKS2, GPT and swap, an ext4 after `wipefs -a`, and a 20 MiB drive whose last byte alone is set: each refused, every
   byte kept. main formats the btrfs one (run). GPT and ext4 after the documented `dd` are formatted, as documented. md 0.90 and 1.0: refused, on superblocks written by hand that wipefs
   recognizes; there is no md driver here. Loop devices cut short behind the node's back at 32 and at 100 MiB, so that reads fail: refused. A short read counts as a failed one (read,
   internal/driver/uring/sqe.go:251). `ctl -format` refused files with one byte set at 65,600 and at the end of 20 MiB. No trim reaches into the first 64 MiB at any segment size (read).
2. **Blank, yet refused?** None found: sparse files and drives, a new 1 TiB one, an empty file for `ctl -format`. A format cut at each step is made again (the branch's own tests, run).
   A 20 MiB blank drive is refused as too small, and says so.
3. **Held drives.** Let go of: joins. Taken again by another program: waits on, joins later. Removed: failed, "no such file". Replaced behind its path: a blank one is formatted, a foreign one is refused
   and kept. Unmounted ext4: refused, its file still there. After 30 s the note becomes the finding. The node's free drive served all the while; SIGTERM ended a waiting node in 26 ms.
4. **#536:** finding 4.
5. **#542.** A drive that never ends its format holds the pool back until `-pg-count` is given; a node silent for 5 s no longer does (both the branch's tests, run). So a node that dies in its format leaves
   the pool sized without its drives: decided so in the commit, but the operator's page does not say it. The size is set once: the same command again changes nothing, also right behind the report that
   ends the last format (`TestReviewAPoolAskedForRightBehindTheLastFormatCountsItsDisk`, passes). A node that has not joined yet is not waited for, as before.
6. **Wire.** 2, 2 and 1 are right: Disks (maintenance marks, grants not heard from), NodeReport (unread, formatting), Sessions (lowest purger).
   `TestReviewAppendedFieldsAreTheOnesTheDecodersAllowMissing` cuts a message of each kind field by field. The decoder before the change ignores what follows (read).
7. **Pages, followed on loop devices:** findings 3 and 6; the rest works as written.
8. **#543: can the wait last for ever?** No. The lane counts as rolled only once its round is issued, and that round ends durable, which ends the wait, or fails, which ends the log and answers every record (read; the
   write's and the flush's failure run, `TestReviewARecordWaitingForAHeaderThatFailsIsAnswered`). With no segment free and a checkpoint that finds no space beside it, the
   checkpoint fails and the wait ends (`TestReviewACheckpointWithNoRoomBesideAWaitingRecordEnds`).

## Checks
Fuzzing, seeds and suites ran side by side on 4 CPUs, so the times are long. Fresh seeds start at 62612269, except the ones named otherwise.

| Check | On | Result |
| --- | --- | --- |
| internal/disklog, whole | a6357c35e and 69bab92c2 | passed, 508 s and 710 s |
| internal/ops, internal/meta, cmd/rock-solid, whole | a6357c35e | passed, 6 s, 240 s, 546 s |
| internal/chunkstore, whole | 69bab92c2 | passed, 4,022 s on one CPU; on a6357c35e cut off by a restart of the machine |
| internal/node, whole | a6357c35e | **failed**, 1,181 s: finding 1 alone |
| internal/node, whole | 10238f504 | passed, 512 s |
| FuzzDecodeNodeReport, FuzzDecodeSessions, FuzzDecodeDisks | a6357c35e | 5 minutes each, passed |
| `scripts/lint.sh`, MODEL_GATE_BASE at `cloud/base-batch1225w-2` | this branch | passed, 421 s |
| 500 fresh seeds of the 7 seeded tests of internal/disklog that crash, damage or recover a log | a6357c35e | passed |
| 500 fresh seeds of 10 of the 26 seeded tests of internal/node: replicas across failovers, a stopped leader's successor, both auditors, status, purgers, a disk lost mid copy, the swarm, both clean stops | a6357c35e | passed |
| 500 fresh seeds of TestCleanerSurvivesCrashes, TestOverwritesOnASmallDiskKeepTheCleanersInvariants | 69bab92c2 | passed |

## Not checked
- 500 fresh seeds of the other 16 seeded tests of internal/node in `scripts/seeds.sh`, and of the cleaner's tests TestWritesPassTheWriteLimitOnlyWhereAdmitted: ended unfinished, as the second note asked. None had printed a failure.
- The seven later commits of `cloud/base-batch1225x`, and any suite but internal/node on it.
- `scripts/pathcost.sh --check`, `scripts/fault-cost.sh` and the conformance traces: not run; the authors' reports were not searched for them.
- A real md array, dm devices, a real drive that hangs or reads trimmed blocks as anything but zeros, Kubernetes and the chart's Job, arm64.
- The 8 TiB loop device of finding 2 failed its opening flush after the restart, and the node reported it failed. The kernel logged an I/O error of the loop device; its cause was not looked into. 1 TiB worked.
- Whether finding 1's "shows nothing" is more frequent than before the change.
