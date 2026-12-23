# Does PostgreSQL still lose committed rows with fix A (issue #494)?

**Yes, by suspect 2 alone.** Five runs, ten rounds: 6 of the 10 `daemon` phases lost committed rows, 8,174 in all, after 12 of
their 110 kills. Every one of them fits suspect 2 and none suspect 1. Fix A does what it is for, and a second fix is needed. That fix
has to cover the file's **size** as well as its bytes: 6,832 of the rows went by a file that was shorter after the kill.

Base: d0fb197b0 (the suite on fix A, 525f855ac) and the `suite:` commits below; no product code changed. PostgreSQL 16
(apt.postgresql.org is not reachable from here, so not 18), Linux 6.18.44, 4 CPUs, 15 GB.

## Runs

"That lost writes" counts the kills whose "adopted at" line ends with more than 0 files. "Rows lost" counts rows a committed
transaction inserted into the two insert-only tables, `pgbench_history` and `seen`, and that are gone after the last recovery; in brackets
those an old page took and those an old size took (below). The two `server` phases of each round kill no daemon and lost nothing,
20 of 20; they are left out.

| Run | Round | Phase | Kills of the daemon | that lost writes | PANICs | Rows lost (old page / old size) | Suspect |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | 1 | daemon | 11 | 10 | 6 | 4,590 (123 / 4,467) | 2 |
| 1 | 1 | lapse | 3 | 3 | 7 | 0 | |
| 1 | 1 | both | 1 | 1 | 0 | 0 | |
| 1 | 2 | daemon | 11 | 11 | 8 | 0 | |
| 1 | 2 | lapse | 3 | 3 | 6 | 0 | |
| 1 | 2 | both | 1 | 1 | 0 | 0 | |
| 2 | 1 | daemon | 10 | 10 | 7 | 965 (459 / 506) | 2 |
| 2 | 1 | lapse | 3 | 3 | 6 | 0 | |
| 2 | 1 | both | 1 | 1 | 0 | 0 | |
| 2 | 2 | daemon | 10 | 10 | 9 | 0 | |
| 2 | 2 | lapse | 3 | 3 | 7 | 0 | |
| 2 | 2 | both | 1 | 1 | 0 | 0 | |
| 3 | 1 | daemon | 11 | 11 | 10 | 174 (174 / 0) | 2 |
| 3 | 1 | lapse | 3 | 3 | 5 | 0 | |
| 3 | 1 | both | 1 | 1 | 0 | 0 | |
| 3 | 2 | daemon | 11 | 10 | 8 | 1,546 (86 / 1,460) | 2 |
| 3 | 2 | lapse | 3 | 3 | 6 | 0 | |
| 3 | 2 | both | 1 | 1 | 0 | 0 | |
| 4 | 1 | daemon | 11 | 9 | 6 | 0 | |
| 4 | 1 | lapse | 3 | 3 | 7 | 0 | |
| 4 | 1 | both | 1 | 1 | 0 | 0 | |
| 4 | 2 | daemon | 11 | 11 | 8 | 0 | |
| 4 | 2 | lapse | 3 | 2 | 7 | 0 | |
| 4 | 2 | both | 1 | 1 | 0 | 0 | |
| 5 | 1 | daemon | 12 | 12 | 8 | 574 (282 / 292) | 2 |
| 5 | 1 | lapse | 3 | 2 | 4 | 0 | |
| 5 | 1 | both | 1 | 1 | 0 | 0 | |
| 5 | 2 | daemon | 12 | 12 | 9 | 325 (218 / 107) | 2 |
| 5 | 2 | lapse | 3 | 2 | 4 | 0 | |
| 5 | 2 | both | 1 | 1 | 0 | 0 | |
| **All** | 10 | | 150 | 143 | 138 | 8,174 (1,342 / 6,832) | 2 |

## How the rows went

Each lost row's log record is there. After a later kill of the daemon, with no checkpoint begun and completed in between, a backend
wrote the row's block again without the row. The next recovery replayed the row, then that record over it. Two forms:

- **An old page** (1,342 rows): a backend read the page from before the lost write and changed it; the first full-page image of the block after the
  kill lacks the rows.
- **An old size** (6,832 rows): the kill lost the writes that extended the file. A backend found its end too early, extended it again and
  logged an insert that initialises the block (`INSERT+INIT`), which replay runs on an emptied page. That backend read no old
  byte, so failing reads alone does not stop it: `lseek` to the end has to fail too.

The window runs from the kill to the server's PANIC. The backends that had the files open get EIO and end; new ones open the files and see
the state from before the loss with no error, as `docs/design/lost-writes.md` says of a handle opened after a loss. If the log lost a write too,
its next fdatasync panics within about 2 s. If only data files did, the server works on until the checkpointer's fsync. Of the 12 kills,
8 had no PANIC before the next kill, and at the other 4 the checkpointer's fsync did panic, 1.9 to 5.8 s after the kill, **too late**: the old
page was in the log by then (`pg494a/takers.txt`).

### An example: block 58 of `pgbench_history`, run 1

| Time (UTC) | What | Log position |
| --- | --- | --- |
| 19:59:35.07 | the end-of-recovery checkpoint completes | 0/0E0AA048 |
| 19:59:35.17 | rows 39 to 107 are inserted and committed (transactions 7473 to 7544) | 0/0E0CD378 to 0/0E1B9708 |
| 19:59:37.05 | a checkpoint starts; it never completes | |
| 19:59:38.26 | the daemon is killed; 11 open files lost writes | |
| 19:59:39.9 | the old backends' reads fail with EIO and their clients end | |
| 19:59:39.92 | a new backend (transaction 11714) inserts row 39 again: a full-page image with 38 old rows and its own | 0/111F0768 |
| 19:59:43.55 | the daemon is killed again | |
| 19:59:44.70 | PANIC at the log's fdatasync; the recovery replays from 0/0E0AA0C0, that image included | |
| after | none of the 69 rows is on the page, whose LSN is 0/29F91460 | |

## Suspect 1 is gone

- No lost row fits it: none had a checkpoint begin after its record and complete before its block was written again.
- `late-fsync`, repaired to lose a write for real, passed in runs 2 to 5: the fsync through the file opened later says EIO. With fix A
  reverted (a local build, not pushed) the same case fails: that fsync says 0 and the write is lost.
- After 15 kills the first PANIC came from the fsync of a data file.
- Of the 143 kills that lost writes, one had a checkpoint complete between it and the recovery (run 3, 20:29:28.271). It was syncing at the moment
  of the kill, and had synced the one file that lost a write 11 ms before.

## Is a run without a lost row a pass for a good reason?

Only by luck. Run 4 lost nothing, and its `daemon` phases had 20 kills that lost writes and 14 PANICs, much like the others': the load met the
window and no backend wrote an old block that a committed row needed. One run cannot show a fix works: 4 of 10 `daemon` phases passed with
the bug there. All 10 `lapse` phases passed, with 27 such kills and 59 PANICs: past the lease every call fails, so the server
panics as the daemon comes back. All 10 `both` phases passed: the server dies with the daemon, so no backend is there to write.

Run 4 is marked failed all the same, for `both` of one round: "no kill met a call in flight", a matter of timing.

## Without fix A

`cloud/pg494` (its run 1, 2 rounds) lost 12 rows of the catalog `pg_attribute`, by suspect 2 as well. So these runs show no change in that suspect
from fix A. They cannot show how much suspect 1 cost before it, as neither branch saw a row lost that way.

## Not covered

- Updates of accounts, tellers and branches, and the catalogs, are not traced row by row. The four sums, which must agree, did not in
  all six failed phases (run 1: accounts 326,366, tellers and branches 382,265, history 221,796), and pg_amcheck
  found an account row its index lacks in run 1.
- Of a phase that passed only the logs were kept, so its rows were checked by the suite alone.

## Changes to the suite

- Each round's logs are kept, and a failed round's data directory and log segments. Run 1 ran with this one only.
- The late-open cases keep the daemon writing before the write that is to be lost, and fail when none was. In run 1 both passed without
  a test: after an idle second the daemon has no space grant and writes through, so the kill lost nothing.
- `pg_trace` found no record: bash took its query's quotes, and `pg_waldump` was given one segment.

No data check was weakened.

## Evidence, in `pg494a/`

- `run<n>-round<n>-daemon/`: `lost-rows.txt` (each block with lost rows: their records, the record that took them, the kills between, its LSN
  now), `waldump.txt` (examples, and the checkpoints), `pg.log`, `kills.log`, `adopted.txt`.
- `takers.txt`: the 12 kills rows were lost after. `kills-all.txt`: every kill of the daemon and what the server did next.
- `classify.py`, `kills.py` and `takers.py` make them from the kept rounds.
