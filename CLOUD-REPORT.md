CAUSE: the run's check is wrong. The record was lost with a killed daemon before any sync covered it, its writer was told EIO, and a later append landed behind the hole. No promise of the design is broken.

RUNNING: part 2, the check's fix, is under way.

# The holder of a log's lock reads zeros where a record stood (#552)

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
