READY: DO NOT LAND as it is: one commit, 467a3bd99 (#532), lets a node wipe a drive that is somebody else's. The stack without it applies with no conflict and builds (`git rebase --onto 467a3bd99~1 467a3bd99`; its guide page 91d0c2208 goes with it), and I found nothing in the rest that blocks. But #541 is not whole: keep it open.

Reviewed: the nine commits of cloud/base-batch1225k over 1e3d40a6b. Nothing of them is changed here. The two probe files (`zz_review_*_test.go`) are mine, not to land; several of their tests fail on purpose.

# BLOCKING

**B1. A node that waits for a held drive formats it as soon as it is let go, whatever the holder kept on it** (467a3bd99; `cmd/rock-solid/node_linux.go`, `tryClaim`). Run.
- What a user sees: a drive with a mounted btrfs is in a node's `-device` list by mistake. The node waits. The owner unmounts the drive, and a second later the node has formatted it and joined it to the cluster. btrfs no longer mounts. The commit before gave the drive up after 2 s and left it alone.
- Why: a node formats a drive whose first 4 KiB block and superblock copy are zeros (`chunkstore.StartDevice`). btrfs leaves its first 64 KiB blank. By their formats (read, not run) so do ZFS and md RAID 1.2 with the first block. ext4, XFS and LVM do not.
- The commit rejects waiting for an absent drive for this very reason, and the new `drive_held` text names "a mount, a RAID or LVM volume" as the likely holders. The node waits without limit, so it needs no restart and nobody looking.
- Failing tests: `RS_REVIEW_BLOCK=1 go test ./cmd/rock-solid -run TestZZAMountedBtrfsIsNotFormattedOnceUnmounted -v` (root, btrfs-progs, a loop device) and, with a plain file, `-run TestZZAForeignDriveLetGoOfIsNotFormatted`. The second passes on c01dfb2e1.
- Suggested fix: once the drive is claimed and before it is handed on, read its first MiB. If block 0 is blank and anything behind it is not, fail the drive as unrecognized. Tried in a scratch tree: both tests pass, and so does `TestADriveHeldAsItsNodeStartsJoinsOnceItIsLetGo`. The guide already has operators zero 64 MiB before reuse.
- Older, not of this stack: a drive like that which is free at an ordinary start is formatted too (`TestZZAFreeForeignDriveIsNotFormattedAtAStart`, run on this tip; `StartDevice` is unchanged). The same check in front of every format would close both.

# NOT BLOCKING, BUT #541 STAYS OPEN

**M1. A woken node's old punch still frees chunks of a restored file** (c68826a66, ab722cb44). Run. It is no regression: the same seed loses the same 3 chunks on 4af979055, before both commits.
- Replay: `ZLAG=0 ZFIRST=165087104 ZN=1 go test ./internal/node -run TestZZOldInterval -v` (3 chunks freed; `ZTRACE=2` prints one chunk's life). Also `ZLAG=0 ZSTAND=2` with ZFIRST 69249081 or 69249425 (4 each), and ZFIRST=165087083 with no ZLAG (1).
- What happens, from the trace. Nodes 4 and 5 stand still with frozen clocks; node 6, with the chunk's other copy, is stopped. The restore commits (session table V3). Both wake. Node 4 still leads the old metadata group, and its purger sends a punch to node 5, which orders it 10 ms after the wake: both hold V1 and the old placement table. Node 5 hears V3 at 994 ms, before any newer placement table, as ab722cb44 promises. At 2,174 ms, with node 6 still away, it peers the placement group in a new interval and completes that punch. Node 6 returns and its good copy is replaced.
- So the sentence in `docs/design/safe-operations.md`, "What it orders in an old interval peering drops", is not true, nor is the same assumption in `voldel.tla`: `Orders(p)` lets no disk of `old` order at all, while the code lets it order and trusts peering. The exceptions the page lists do not cover this either: one copy was on a node that was stopped, and the punch was taken after the restore, not before.
- How likely: it takes frozen clocks, a node that wakes, and enough other members back for the group to serve before the holder of the other copy is. Of 430 runs with two nodes standing still and no network cut, 2 lost chunks (4 each). Of 500 with the woken nodes cut off up to 6 s more, 2 did (1 and 7). In 340 of those 500 the woken node did order punches, so peering drops them nearly always. In a larger cluster one node standing still, purger and primary in one, should be enough (read only).
- Suggested: correct the sentence and the model's comment now, leave out "Fixes #541" or open a new issue. For the fix, model it first: a primary whose table ended a purger does not complete that purger's versions when it peers, if nobody was answered for them. Not tried.

# MINOR

**M2. Nothing tests "sent neither" when a buffer lacks** (`internal/meta/ctlhost.go`, `handOut` and the `KindTableFetch` case). Run: with either `continue`/`break` taken out, so that the placement table goes alone, all of `internal/meta` passes. A test with a full pool would hold it.
**M3. The #508 excuse can hide a second error.** Read. `firstWrite` asks `errors.Is(err, ENOSPC)` of a joined error, so a close that fails with EIO after a pwrite's ENOSPC is retried as well. Ask it of the pwrite's error alone.
**M4. Mixed versions.** Read. A control-plane leader of the old release sends no lowest group, and a node keeps that table until a newer version comes; an old storage node never refuses. So a restore during a rolling upgrade is as unsafe as before. One line in the design would do.
**M5. Older test bug.** `standing` in `nodes_restorestand_test.go` calls `export` before it checks that a leader exists, and panics when there is none (met once in some 170 fresh seeds).

# WHAT HELD

Part 1, a way left to free a restored chunk (read unless said):
- A primary that restarted holds no table and refuses every purger and sweeper until its own fetch is answered; it always asks at its first placement table.
- A late table of an older leader has a lower version and is not taken. The restore's version and its groups commit in one Txn. A second restore only raises the lowest group.
- A punch replicated to a member is taken there unchecked, as the design says; the order was checked at the primary.
- Two restores in a row and a control-plane leader that dies amid the restore were run, in 600 seeds: no chunk freed.
Part 1, a live purger refused for good: no way found. A cluster with no session is sent next ID 1, never 0; the lowest group only rises, and only as groups are dropped. A refused punch is sent again by its client within its usual back-off.
Part 1, a node kept from its placement table: only while the leader has no buffer for the session table; the node asks again. A node behind costs one more message per placement change.
Part 1, the model: it matches the code but for M1. It has no store without a table and one restore only; Go tests have both.
Part 2: a crash after each step of a format leaves one disk. A held drive let go joins; one that served before keeps its disk ID and was down within 9 s; SIGTERM ends a waiting node in 3 ms; the held tests pass under the race detector. A drive declared lost while it is held goes the way of any restart with such a drive (read).
Part 3: it cannot loop, as only the first climb looks for a circle and it starts over once. It reports none that is not there, as a true path names no directory twice. The second climb keeps the bound of 4,096 reads, so only nodes that keep swapping the same directories could still draw ENAMETOOLONG from it.
Part 4: the excuse is narrow. On a healthy disk here the leader counted 0 blocks granted all through the first writes, so an ENOSPC would have failed the test. It covers the first writes only, before any fault.
Every fix taken out makes its test fail, 12 of 14 changes; the other two are M2.

# CHECKS

| Check | Result |
| --- | --- |
| `scripts/models.sh ci voldel` | all pass: ci-copylate 401 s, ci-restore-faults 1,059 s, ci-restore-purge 91 s, ci-restore 404 s, ci-sweep 563 s (2 workers, the machine shared), 14 negatives each violate what they name |
| `scripts/seeds.sh`, first seed 203610011, 3,340 seeds in 1,893 s | all pass. 500 each: `TestNoChunkOfADeletedVolumeOutlivesItsSweep`, `TestOnceAPurgeSettlesNoChunkOfADeletedInodeRemains`, `TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles`, `TestADiskLostMidCopyLeavesNoChunkOfADeletedVolume`, `TestTheDiskRecordKeepsItsIdentitiesAcrossFailovers`, `TestNodesKeepTheirReplicasCurrentAcrossFailoversAndRestarts`; 300 of the fsclient run that moves directories; 40 of the flickering drive |
| Purge through a restore (`TestZZPurgeStanding`), 600 seeds from 8810000 | no chunk freed; 6 seeds ended in the probe's own set-up (no punch sent, or its restore refused). With the lowest group left out of the table, 97 of 300 seeds from 70000 fail, so it can see the bug |
| The same, 1,000 seeds from 70000 | stopped by its time limit; no loss printed, count unknown, so not counted |
| Old interval (`TestZZOldInterval`), 500 seeds from 165087000 and 430 from 69249000 | M1 |
| Sweep through a restore (`standing`), some 170 seeds from 281740000 and 400 from 281740172 | no loss past what the design gives up; M5 ended the first part |
| `TestAMountOnEachOfTwoNodesKeepsCloseToOpenAcrossAPauseAndAKill` on a real FUSE mount, once | pass in 35 s |
| `scripts/pathcost.sh --check voldel` | pass |

Left out, as the brief says: whole suites, lint, the gate's conformance traces, fault-cost. No note was in the mailbox (looked three times, last before this report).
Could not check: md RAID and ZFS for real (no tools here), a real guest suspended by QEMU, M1 with one node standing still in a larger cluster, a true mixed-version cluster.
