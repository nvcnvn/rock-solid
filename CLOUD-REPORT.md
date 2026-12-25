RUNNING: every seed named is a fault of a check or of the simulated kernel, none of the product, and main has them all. Repaired here: 1 to 4, 6 and 7. The last checks run.

The branch is cloud/mixseeds-b, from cloud/base-batch1225z-3 (17ba59fb5): four commits of tests, one of them with three lines of text for operators. It replaces cloud/mixseeds,
which holds the same work in more steps. I found a note in the mailbox (16:00 and 16:05) and answer it below.

| | Seed | What it is | Repair |
| --- | --- | --- | --- |
| 1 | mixed 107393437702 | check: a purged chunk taken for a missed one | dfdb50f0e |
| 2 | mixed 107393437710, 7200000618 (main) | check: an error the kernel hides taken for none | 3b2cd8d9f |
| 3 | write-back 62970127 | check: a chunk unfound by design, excused in part only | 71bcebe28 |
| 4 | no write fails for space 171798693326 | test's sum: a lease lost during the wait is not in it | 4b40488c6 |
| 5 | mixed 7200000089 (main) | simulated kernel: a write runs beside a truncate that Linux would have it wait for | none, see below |
| 6 | mixed 7200000318 (de66480c6) | as 2 | 3b2cd8d9f |
| 7 | mixed 7200000648 | as 2, in the write-back run's check | 3b2cd8d9f |

## 1. "a purge never misses a chunk written before a crash" (run)
The history of inode 0x1c2, seen with prints added:
1. Daemon 0 raises the allocation to 1 chunk and writes chunk 0. Two synced direct writes past the end fail with EIO, as they report an earlier loss, and
   the kernel takes each back with a truncate to the size it held, 0. The second truncate leaves no allocation and a purge entry for chunk 0.
2. The purger zeroes chunk 0 and removes the entry. The inode is still there, as it is open.
3. The last handle closes. The inode goes with no allocation, so it leaves no second entry.

No program was told that a byte of the file was stored, so the cut is right, and so is the purge. The check remembered purge entries of inodes already gone alone.

## 2, 6, 7. A loss "returned errno 0" (run)
A synced write through a direct handle goes out as several WRITEs. The first is stored and answered; then another program's buffered bytes of the file are lost,
as the daemon dies (2, 6) or a disk refuses a flush (7). The mount fails the second WRITE with that loss, and the kernel drops the error of a WRITE that follows others
(`fuse_direct_io`): the program gets 4,096 of 4,264 bytes. docs/design/lost-writes.md has it so: that error counts as a close's does, and the next sync fails too.
One cause explains yours and main's: 7200000618 fails on main and passes with the repair.

What the rule leaves open, for you to judge, not changed: a program that ignores the short count, never syncs again and trusts its close hears nothing. A program
that writes the rest, as it must, gets the EIO.

## 3. "every system call succeeds" (run)
The call is a read, not a write: `Input[0]` is 514, kind 2 (read) of inode 2. PG 1.7, two copies:
1. 1.198 of chunk 0 is acknowledged on disks 3 and 4. Disk 4 logs 1.199 over it, and disk 3's node crashes before it does. No client hears of 1.199.
2. Interval 4 keeps 1.198 and lists disk 4 for a refill. 145 ms later disk 3's node crashes and its drive is wiped, before the refill.
3. No disk can serve 1.198 by itself, so the chunk is unfound and its reads fail EIO until a give-up, as docs/design/epochs.md says.

No acknowledged byte is lost: with the repair the run goes on, gives the chunk up, and reads every file back whole. It is #226 with a kept version that was acknowledged.
#521 and #524 are not it: there a disk holds the kept version, and such a chunk still fails the run.

## 4. A write waited 39.5 s of 35 (run)
The old leader crashes at 15.1 s; the new one has its lease at 19.3 s and counts the dead mount's 20 s. At 34.5 s the simulator steps that leader's raw clock to -1.85%, over the 1%
of `lease_drift`, which ends its lease for 0.1 s. It stays the leader and starts the count over, as docs/design/capacity.md says; the dead mount is shut out at 55.7 s.
So the test's sum was too short, for a cause that is neither a second election nor a missed retry. The operator's guide did promise too much ("only while the leader keeps
changing"): it, the design page and status's rule name the lost lease now. A finding on the way: the case "the leader's disk hangs" hung it once, not twice (run), repaired.
A proposal, not done, as it changes the sessions' protocol: a leader that takes back the lease it just lost could go on with its counts, less the gap.

## 5. A counter read 0 after an increment (run on main; Linux's part read, not run)
Client 45's synced write fails, and the kernel truncates the file back to 0 (SETATTR sent at 9,726,889, answered at 9,738,740). Meanwhile client 46, on the same node, takes the file's lock,
writes 8 bytes and gets OK (9,735,640 to 9,738,690). The truncate then ends the write. On Linux that write cannot start: the failed call holds the inode lock through its own truncate
(`fuse_direct_IO` runs under it when a write grows the file), and a buffered write takes the same lock. The simulator says of itself that it does not hold it
(internal/sim/fusedirect.go, `WriteSynced`). To repair: have the simulated kernel hold writes of an inode while its own truncate runs. That moves the schedule of every seeded
run with synced writes, so it wants a change of its own.
