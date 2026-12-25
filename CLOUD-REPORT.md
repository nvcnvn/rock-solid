READY: every seed named is a fault of a check or of the simulated kernel, none of the product, and main has them all. Repaired: 1 to 4, 6 and 7. Left, with a proposal: 5, and 8, a new seed.

The branch is cloud/mixseeds-c, from cloud/base-batch1225z-3 (17ba59fb5): four commits of tests, one of them with three lines of text for operators. It replaces cloud/mixseeds and
cloud/mixseeds-b, the same work in more steps and under another author. I found a note in the mailbox (16:00 and 16:05) and answer it below.

| | Seed | What it is | Repair |
| --- | --- | --- | --- |
| 1 | mixed 107393437702 | check: a purged chunk taken for a missed one | 3f41f81b4 |
| 2 | mixed 107393437710, 7200000618 (main) | check: an error the kernel hides taken for none | c67eac815 |
| 3 | write-back 62970127 | check: a chunk unfound by design, excused in part only | e42a72dff |
| 4 | no write fails for space 171798693326 | test's sum: a lease lost during the wait is not in it | 13f3ebd4d |
| 5 | mixed 7200000089 (main) | simulated kernel: a write runs beside a truncate it waits for on Linux | none, see below |
| 6 | mixed 7200000318 (de66480c6) | as 2 | c67eac815 |
| 7 | mixed 7200000648 | as 2, in the write-back run's check | c67eac815 |
| 8 | mixed 1634114903, new, found by the checks here | as 5: two failed direct writes at once | none, see below |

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

## 5, 8. Bytes gone after another call's synced write failed (run on main and on the base; Linux read in fs/fuse/file.c, 6.6, 6.12 and 6.18)
The simulated kernel lets calls on one file run side by side where Linux has the second wait. A direct write that grows the file, and every buffered write, hold the inode lock
alone until the call ends, and the truncate by which the kernel takes a failed direct write back runs inside it (`fuse_dio_wr_exclusive_lock`, `fuse_cache_write_iter`,
`fuse_direct_IO`: "For extending writes we already hold exclusive lock"). The simulator says of itself that it does not hold it (internal/sim/fusedirect.go, `WriteSynced`).
- Number 5, 7200000089 on main: client 46 writes the counter and gets OK while the truncate after client 45's failed write is in hand. The truncate, to 0, then ends it.
- Number 8, 1634114903, new, fails on the base as here: "a read of a range in a handle opened after the range's writer closed". Clients 120 and 121 of one node each have a synced write past the end
  fail at the same time, and the kernel sends two truncates to 29,568. The mount fails the first, whose caller it cannot tell, as it must (`mayUndo`, internal/fsclient/undo.go), and with that forgets that
  a direct write failed: one flag stands for both. It takes the second for a program's, and cuts what another node had written, closed and been told was stored, 53,248 bytes.

Number 8 would be a loss of acknowledged data if Linux could have two such calls in hand on one file; by the source it cannot. The mount's guard rests on that lock, and nothing in the code or the design says so.
Not repaired: the repair is to have the simulated kernel hold an inode's writes while a growing direct write, its truncate included, is in hand. It moves the schedule of every seeded run
with synced writes, so it wants a change and a seed round of its own. Until then the mixed run fails so about once in some hundred seeds, on main too.

## Checks
On 13f3ebd4d, the last commit before this report; no file of a model, and no Go but a text of status and tests, changes, so no conformance trace, pathcost or fault-cost was run.
- scripts/lint.sh with MODEL_GATE_BASE at the base: passed, 121 s.
- Whole packages: internal/ops, internal/fsclient (in parts, some 21 min of cpu; in one run it passes go test's 10 minutes), internal/node (in parts, 514 s), internal/meta, cmd/rock-solid, internal/csi,
  internal/frontend/fuse, internal/driver/tcp, internal/loop/looptest: passed. The planted bugs of fsclient are caught as before (275 s, 272 s on the base).
- The seeds named: 107393437702, 107393437710, 62970127, 171798693326, 7200000618, 7200000648 pass here; 7200000318 passes at de66480c6 with these repairs and fails there without.
- 300 fresh seeds from 1634114754: TestMountsWriteBackUnderTheLeadersGrants, passed; TestTheMixedClientsRunKeepsItsInvariants, 299 passed and 1634114903 failed (number 8, on the base too:
  `go test ./internal/fsclient -run '^TestTheMixedClientsRunKeepsItsInvariants$' -seed 1634114903 -seeds.first=1634114900`).
- 300 fresh seeds from 3544915642 of each case of TestNoWriteFailsForSpaceWhileAPoolWithRoomCountsMountsNotHeardFrom, passed.
- From 1634114754, passed: 300 seeds of the mounts' crash, lapse and adoption runs; 100 (I cut 300 for time) of the adoption run writing back, copying, closing silently, with names made once and names saved over,
  of the histories copying, writing back and closing silently, of the moving directories, sized and truncate runs, and of TestAStoppedClientProcessResumesWithItsLocksLeft.
- Each new test fails with the old check planted back; for number 3 the old rule has no such case, and its seed is the proof.

## Left
- The simulator's inode lock (5 and 8), with a line in docs/design/failed-direct-writes.md that the mount's guard rests on it.
- Your judgement on the close after a short write (2) and on the leader that takes its lease back (4).

Tokens: session=43c6cebc-0b79-5071-9f6c-d1ee7cb089f7 fresh=508424 cached=31467682 out=105910
