READY: the run's check was wrong, not the file system. Two commits on origin/main (e90a94864), tests and two design pages only.

CAUSE: the run's check is wrong. The record was lost with a killed daemon before any sync covered it, its writer was told EIO, and a later append landed behind the hole. No promise of the design is broken.

# The holder of a log's lock reads zeros where a record stood (#552)

Branch `cloud/swarm552-b`. `cloud/swarm552` holds only the cause, as pushed before part 2. This report is the last commit and is not to land.

**Mailbox:** I looked at each milestone and found no note.

## The cause in five lines

1. A process appended a record under the lock. Its daemon kept the record in its buffer, answered, and passed the lock on while the close still ran.
2. The next process of the same node appended behind it. Then the daemon was killed, with both calls unanswered.
3. The next daemon told the close EIO, as no committed size covered the first record. It stored the second record where it had been placed.
4. The first record's bytes had reached the disks. The daemon found them in the gap and had them zeroed, as the design asks for what a dead client leaves past a file's end.
5. The run's check let a lost record be missing only if the next one had its place. It knew no hole, so it called the zeros a broken promise.

**What a user would see:** zeros in place of one record in a log that several processes of a node append to without fsync, after a daemon crash. The writer hears EIO at its close. Readers on that node get EIO until an fsync reports the loss. A reader on another node sees the zeros with no error, as on NFS.

**How often:** in 0 of 520 fresh swarm seeds, on main and on the branch. In a run I made for this and did not commit (every process on the log, a daemon killed every 2.5 s on average), 2 of 360 seeds had such a hole.

## The replay of seed 1125000

What happened, by the client's own steps in the replay of seed 1125000 (times in us; inode 2 is the log, mount 1 is the client-only node 8):

| Time | Step |
| --- | --- |
| 51791077 | Client 4 appends record 2099 at byte 134336. The daemon buffers it and answers. |
| 51795649 | Client 4 closes the file. The daemon lets its lock go to the next process of the same node, and starts to flush and commit. The close is not answered. |
| 51806593 | Client 3, on the same mount, gets the lock, and appends record 2100 at byte 134400. That call is not answered. |
| about 51.81 s | The daemon is killed. Record 2099's bytes had reached the disks; the size that covers them was never committed (it stays 134336). |
| 81550351 | The next daemon answers the close, which the kernel sent again, with EIO: the write is lost, and its writer hears so. |
| 81550627 | It serves the append of record 2100, sent again, at the place the first daemon gave it. That leaves a gap over record 2099. The daemon finds bytes there that no commit covers, and has the file settled, which zeroes them. |
| 81557452 | Record 2100's append is answered. Client 3's fsync then fails with EIO, the report of the file's loss. |
| 81569494 | Client 4, back with a new handle and the lock, reads zeros for 2099 and record 2100 behind them. |

Which of the three it is: the oracle is wrong. The bytes are gone for good, zeroed by a settle, but they were never promised:

- The first step that differs from what the check expects is the settle at 81550627. It is what models/purge asks for: `ExtensionNeverExposes` says that no extension shows a byte that a restarted client left past the size. `NeverDeletesNewer` holds too, as it guards writes whose size was committed. No rule of models/purge, models/recall or models/sessions is broken.
- docs/design/lost-writes.md promises that a write lost with its daemon is told, to each open handle and to the first fsync. Both were told before the read.
- The check (`swarmLog.read`, internal/node/swarm_log_test.go) lets a record that is not certain be missing, but only if the next record took its place. It knows no hole. `sim.CloseToOpen` does take zeros where a lost write stood.

It is none of #405, #419, #522, #531, #550 and #503: no disk, peering or stale size takes part.

The steps come from prints I put into the client for the replay and took out again. That the zeroing keeps `ExtensionNeverExposes` I read in the spec and the design; I did not check this seed's trace with TLC.

## The commits

1. **A failing swarm run saves the facts of its client-only node.** The dump left out the node this happened on, so `status --from` counted its mount as out of reach. Now it reads "2 working".
2. **The swarm run takes a hole in the log where a lost record stood** (Fixes #552). Zeros pass only where a record stood that is lost (a call of its writer failed, its daemon died with writes of the handle, or its mount left the session), and only before a later record. The run counts them (`logHoles`). `lost-writes.md` tells what such a log looks like and how to avoid it; `testing-swarm.md` has the rule.
   - `TestARecordLostWithItsDaemonLeavesAHoleItsWriterIsToldOf` plays the order above. It fails with the new rule taken out.
   - `TestZerosInTheLogOfARecordNotLostFailTheRun`: zeros still fail the run for a record let go of with success, one nobody was told of, the reader's own, at the log's end, and where a hole later fills.

Siblings: the other run that appends to a log under a lock (`internal/fsclient/mixrun_test.go`) looks only for records let go of, so it has no such mistake (read, not run).

## Checks, on 77beac9e6

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, base origin/main | passed, 2 min |
| `internal/node`, each of its 229 tests in a process of its own | passed, 4.5 min |
| `cmd/rock-solid`, which imports it | passed, 5.4 min |
| Swarm run, 520 seeds from 613205306, on main | no failure, 7.5 min |
| The same 520 seeds on the branch | no failure, 10.5 min |
| Seed 1125000 | failed on main, passes now with one hole counted |
| The log-only run above, 360 seeds from 23969047 | no failure, 4 min |
| `scripts/pathcost.sh --check purge recall sessions` | passed |
| `scripts/fault-cost.sh` | passed |

## Not checked

- Conformance traces: no model and no code of a protocol changed, so I ran none.
- Real mounts: nothing they run changed.

## For you to decide

A reader on another node gets no error for such a hole. That is the design as it stands. Only a buffer that outlives the daemon (#497) would end it.
