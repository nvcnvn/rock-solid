# How often PostgreSQL loses a committed row when the mount's daemon is killed (#494)

**Often: 7 of 10 rounds lost committed rows, always in the case that kills the daemon every few seconds. Every one of the 72 damaged pages fits suspect 2: after the kill a backend read the page as it was before the lost write, changed it, and recovery replayed that change over the committed rows. None fits suspect 1, which these runs neither show nor exclude.**

## Measurement

`scripts/kills-cloud.sh 2`, five runs one after another on 2026-12-23 (UTC), on one cloud machine: 4 CPUs, 15 GB, Linux 6.18.44, product code of 8d91c2418. PostgreSQL is 16.16 from the distribution: apt.postgresql.org could not be reached, so it is not 18. Run 1 is the suite at 256a2b63b, runs 2 to 5 have the three repairs below. A round kills the daemon in three cases: `daemon` (again and again for 60 s, back within a second), `lapse` (the same, away 25 s each time) and `both` (once, with the server).

| Run | Rounds | Kills | Kills with unsaved writes | PANICs | Lost rows | Suspect |
|---|---|---|---|---|---|---|
| 1 | 2 | 32 | 26 | 25 | 12: `pg_attribute` | 2 |
| 2 | 2 | 34 | 33 | 26 | 0 | - |
| 3 | 2 | 25 | 22 | 21 | 1,230: history 738, `seen` 370, accounts 122 | 2 |
| 4 | 2 | 28 | 25 | 21 | 2,014: history 1,140, `seen` 204, accounts 670 | 2 |
| 5 | 2 | 30 | 27 | 28 | 3,859: history 1,647, `seen` 1,480, accounts 732 | 2 |
| all | 10 | 149 | 133 | 121 | 7,115 on 72 pages, 8 losses in 7 of 10 rounds | 2, every page |

"Kills with unsaved writes" counts adoptions whose "open files with writes lost" is not 0. A row is counted once per table it is gone from.

| Case | Times run | Kills | With unsaved writes | PANICs | Times rows were lost |
|---|---|---|---|---|---|
| `server` | 20 | 0 | 0 | 0 | 0 |
| `daemon` | 10 | 111 | 99 | 64 | 7 |
| `lapse` | 10 | 28 | 24 | 57 | 0 |
| `both` | 10 | 10 | 10 | 0 | 0 |

## What happens

It is suspect 2 each time, in two forms:

1. PostgreSQL writes a page out of its small cache. The daemon holds the bytes and is killed.
2. The server goes on: only descriptors that were open at the kill are told `EIO`. A backend that opens the file afterwards reads the page as it was before the lost write, without an error (`untold` in `internal/fsclient/attrs.go`: such a handle reads around the page cache). The transactions that did the damage came from pgbench runs, so connections, started after the kill.
3. The backend changes that old page (for loss 1 only its hint bits), and PostgreSQL logs the change:
   - **old content**, 6 pages: a full image of the old page, "without the row";
   - **an empty page**, 66 pages, where the file had become shorter or the page read as zeros (inferred from the record): `INSERT+INIT` or `UPDATE+INIT`, "initialise this page", with no full image. The brief's sign for suspect 2 does not mention this form, and `pg_trace` does not show it as an image.
4. Some seconds later an old descriptor's `fsync` or `close` fails, PostgreSQL panics and recovers. The log still holds the lost rows' records and recovery replays them, then replays step 3 over them.

It does not matter whether the transaction of step 3 commits: many of them aborted.

**Not suspect 1.** In every loss the checkpoint running at the kill never completed; the next to complete was the end-of-recovery one, after the damage. Recovery had the records it needed. So an `fsync` that reports the loss to a file opened later does not by itself prevent these losses: the damage is done by a **read** that returns the old page, before any `fsync` is asked.

## The eight losses

| Loss | Run, round | Kill (UTC) | What was damaged | Rows gone |
|---|---|---|---|---|
| 1 | 1, 2 | 19:55:21.634 or 25.377 | `pg_attribute` block 66 (old content) | 12, the columns of table `seen`: it cannot be read any more |
| 2 | 3, 1 | 20:20:43.673 | history block 175 (old content) and 190, `seen` 108 and 110 | history 203, `seen` 370 |
| 3 | 3, 2 | 20:27:20.372 | history 101 to 105, accounts 16524 and 16525 | history 535, accounts 122 |
| 4 | 4, 1 | 20:35:19.718 | history 45 and 46, `seen` 25 (old content) | history 214, `seen` 19 |
| 5 | 4, 2 | 20:42:48.050 | history 46 (old content) to 54, `seen` 35, accounts 16459 to 16469 | history 926, `seen` 185, accounts 670 |
| 6 | 5, 1 | 20:50:21.550 | history 63 (old content) to 68 and 71, `seen` 39, accounts 16488 to 16490 | history 1,326, `seen` 555, accounts 366, together with loss 7 |
| 7 | 5, 1 | 20:51:00.213 | history 159 (old content) to 164, `seen` 99 and 102, accounts 16577 to 16579 | see loss 6 |
| 8 | 5, 2 | 20:57:35.820 | history 105 to 107, `seen` 67 to 71, accounts 16530 to 16532 and 16537 to 16539 | history 321, `seen` 925, accounts 366 |

`pg494/pages.txt` has a line for each of the 72 pages: the time of its last good record, the kills and checkpoint records between that and the damage, and the time of the damage. For 71 pages there is exactly one kill and no checkpoint record between; the last good record is 1.2 to 4.1 s before the kill, the damage 1.4 to 5.9 s after it. Loss 1 has a checkpoint record between, of a checkpoint that began before the rows were logged and completed before the kill.

- The rows' own log records are all there. Adding up the changes of every transaction the log says committed gives exactly the tellers' and branches' sums, and for losses 2 to 8 no account that is still there has a wrong balance.
- A lost account is not an old balance but **no row at all**: its new version was on a wiped page, and the old one is marked as replaced.
- Loss 1 was visible while the server ran: at 19:55:31.467 four backends said `relation "seen" does not exist`, before any recovery.
- The pages after the run hold what was written after the damage. Their LSNs are in the evidence, except for loss 1, whose data directory was not kept.
- `pg_amcheck` failed for loss 1 only. It **passed** for losses 2 to 8.

## Is a run without a lost row a pass for a good reason?

Partly. Of the 3 rounds without a loss, one is in run 1 and two are run 2: together 50 kills, 46 of them with unsaved writes, and 34 PANICs. So the kills did hit unsaved writes, and a clean round is luck of timing, not a sign that the server is safe.

- PostgreSQL's error "unexpected data beyond EOF" shows that a file is shorter than the server knows, its last pages lost. It followed 4 kills of run 2, which lost nothing, and the kill of each of losses 2 to 8. It is a cheap sign that a round came close.
- The passing rounds are clean in the log too, not only in the sums. `pg494/stale.py` reads a round's whole log and reports each full image older than the block's last record and each page initialised again although it was filled. Over the rounds with kills it reports the damaged blocks above and nothing else. The log's last, unarchived segment is missing for passing rounds.
- `late-fsync`, the case made for suspect 1, passed in all runs and proves nothing: `fsync` through the later file returned 0, but the block **was** on the other node, and the successor said "0 open files with writes lost". The write it makes is no longer in the daemon's buffer at the kill. **Suspect 1 is therefore neither shown nor excluded as a second bug**; no row was lost by it here.
- `lapse` and `both` never lost a row. In `lapse` the calls fail with `EIO` once the lease has run out, and PostgreSQL panics before it can change an old page: a guess from the log, not tested. `both` kills the server with the daemon, so nobody is left to change one. Run 1 also failed as `both:kills`, "no kill met a call in flight": timing, not data.

## What was repaired in the suite

Each is a commit of its own; none changes a data check.

- `pg_trace` read only the first segment of the log, so it would have said "no record" for nearly every lost row.
- `pg_trace`'s query for lost rows was a syntax error (bash dropped its quotes).
- A failed round's data directory and log were removed by the next round. They are kept in `lost.*` beside the run's directory.

Left as it is: `pg_trace` traces three rows of the history only, so it shows neither rows lost from `seen`, `pgbench_accounts` or a catalog, nor the `+INIT` form. The tables here come from the scripts in `pg494/`, run on the kept log.

`scripts/lint.sh`: passes for the commits of this branch (`MODEL_GATE_BASE=256a2b63b`), with its vulnerability check skipped, since vuln.go.dev could not be reached. Against main it stops at 1e0a5b7f, a commit of the base branch without a `Model:` line.

## Evidence

Under `pg494/`: for each loss `*-log.txt` (the server's log and the kills, cut) and `*-wal.txt` (`pg_waldump` lines, what each image holds, the page after the run). With 7,115 rows lost, they are given by block, with the first and last row, record and commit time of each. `pages.txt` is described above; `stale.py`, `lost.py`, `acct.py` and `between.py` are the scripts that found all this.
