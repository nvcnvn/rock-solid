RUNNING: question 1 is answered for the recorded run, no bug; a test of the other orders and the model's step are being written.

# Question 1, the recorded run (`recall-mixed-26-2`)

Seed 26 was run again with the owner's and the purger's steps recorded beside the clients' (run, not read). File 770, times in microseconds:

| Time | Step |
| --- | --- |
| 29,896,980 | client 40 wrote up to byte 67296, its daemon dies at 29,898,980 with none of it committed |
| 29,917,731 | client 38, alive, has written up to 53248; 49152 is committed |
| 29,920,011 | client 40's new daemon writes past the gap, finds the old bytes and puts a settle's entry from 49152 |
| 29,927,863 | the owner has counted both answers, marks 0 and 53248, and the purger zeroes from 53248 |
| by 29,931,143 | the entry is gone |
| 29,934,503 | client 38's daemon dies too: its bytes from 49152 to 53248 are now a dead client's |
| 29,938,553 | client 40 sends its write, and at 29,943,653 its commit sets the size to 69632 |

- The bytes the settle was asked for are zeros 12 ms before the size that covers them commits.
- The bytes the check complains of are others: client 38's, which was alive as the settle asked and died after it answered. The settle spares them, and the commit shows
  them. That is the written rule, not a slip: `docs/design/freeing-space.md`, "A client that dies may leave bytes under another's mark", as a crash may keep a write no
  fsync covered; `models/purge/purge.tla` has it at `Looked` ("a byte ... whose writer dies later may show").
- So the recall model is short twice: it has no step that frees bytes, and it counts every byte of a dead client as one no commit may show.

Mailbox: no note found.
