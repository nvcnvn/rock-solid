# Does PostgreSQL still lose committed rows with fixes A and B (issue #494)?

**Yes, by a file cut short.** With the suite's usual load, no: ten runs lost no row in 20 `daemon` phases, where no fix lost rows in 7
of 10 and fix A alone in 6 of 10. But with a load that only appends, 3 of 8 `daemon` phases lost 1,070 committed rows. The kill leaves a
file shorter; a backend extends it again and overwrites the rows, and since it reads nothing, B's EIO does not stop it.

**B also stops the server for good.** A kill during PostgreSQL's crash recovery makes a read of the recovery fail, and the postmaster
exits: 38 times, in 12 of the 20 usual `daemon` phases. A new start recovers once no kill meets it, but something other than PostgreSQL has to
make it.

Base: f82e00016 (product code of 5844ea67c) and the `suite:` commits here; PostgreSQL 16.16 (apt.postgresql.org is not
reachable, so not 18), Linux 6.18.44, 4 CPUs, 15 GB; 2026-12-23, UTC.

## Runs

"Kills with unsaved writes" counts adoptions whose "open files with writes lost" is not 0. "Failed recoveries" each ended the postmaster;
the suite started a new one.

| Run | Load | Rounds | Kills | Kills with unsaved writes | PANICs | Lost rows | Suspect | Failed recoveries, by a read (B) | by the last checkpoint's fsync |
|---|---|---|---|---|---|---|---|---|---|
| 1 | usual | 2 | 30 | 29 | 20 | 0 |  | 1 | 0 |
| 2 | usual | 2 | 31 | 29 | 20 | 0 |  | 9 | 1 |
| 3 | usual | 2 | 30 | 29 | 15 | 0 |  | 6 | 0 |
| 4 | usual | 2 | 27 | 27 | 19 | 0 |  | 2 | 0 |
| 5 | usual | 2 | 30 | 30 | 22 | 0 |  | 3 | 0 |
| 6 | usual | 2 | 32 | 32 | 22 | 0 |  | 12 | 0 |
| 7 | usual | 2 | 34 | 33 | 22 | 0 |  | 3 | 0 |
| 8 | usual | 2 | 32 | 29 | 21 | 0 |  | 2 | 0 |
| 9 | usual | 2 | 30 | 27 | 20 | 0 |  | 0 | 1 |
| 10 | usual | 2 | 30 | 29 | 23 | 0 |  | 0 | 0 |
| **usual** |  | 20 | 306 | 294 | 204 | 0 |  | 38 | 2 |
| i1 | append | 2 | 28 | 28 | 23 | 642 | 2, an old size | 0 | 0 |
| i2 | append | 2 | 30 | 30 | 19 | 0 |  | 0 | 0 |
| i3 | append | 2 | 29 | 25 | 20 | 214 | 2, an old size | 0 | 0 |
| i4 | append | 2 | 32 | 30 | 16 | 214 | 2, an old size | 0 | 0 |
| **append** |  | 8 | 119 | 113 | 78 | 1070 | 2, all of them | 0 | 0 |

`late-fsync`, `late-dsync`, `late-read` and `late-read-open` pass in all 14 runs, each after a kill that did lose the write: `cat` of the file
fails until the command that `explain mount` prints was run. Runs 1 and 9 are marked failed for `both`, "no kill met a call in flight",
a fault of the suite. The kills of `lapse` and `both` lost no row in any run.

## The lost rows

The load `KILLS_LOAD=insert` reads `pgbench_accounts`, which nothing writes, then appends a row to `pgbench_history` and one to `seen`.
Lost were whole blocks of 107 rows of `pgbench_history`; the rows of `seen` from the same transactions are there.

| Run, round | Blocks | Rows | Committed | Kill | Block initialised again | Checkpoint between |
|---|---|---|---|---|---|---|
| i1, 1 | 206 to 211 | 642 | 20:52:20.792 to 21.494 | 20:52:24.994 | 20:52:26.980 | none |
| i3, 2 | 671, 672 | 214 | 23:47:51.877 to 52.374 | 23:47:52.975 | 23:47:54.832 | none |
| i4, 2 | 226, 227 | 214 | 23:59:08.920 to 09.406 | 23:59:09.764 | 23:59:11.299 | none |

Block 206 of run i1:

| Time (UTC) | Log position | What |
|---|---|---|
| 20:52:20.541 | 0/98EC110 | the last checkpoint before; the next one completes at 20:52:55.745 |
| 20:52:20.792 to 21.490 | 0/98FFC38 to 0/994E698 | transactions 21784 to 22640 fill the block, the first with `INSERT+INIT`, and commit |
| 20:52:24.994 | | the daemon is killed: 6 open files with writes lost, not the server's log, as no fdatasync of it failed |
| 20:52:26.980 | 0/9B83578 | transaction 30532 extends the file at block 206 again: `INSERT+INIT off: 1`, and commits |
| 20:52:27.301 | | commits stop, as other files read EIO |
| 20:52:55.092 | | PANIC: the checkpointer's fsync reports the loss |
| 20:52:55.636 | 0/98EC188 | redo replays both, the second `INSERT+INIT` on an emptied page |
| after | 0/9EB9350, 0/A295460 | both later full-page images are without the row; the page's LSN is 0/A295EC8, 34 items |

Not suspect 1: no checkpoint completed between the rows' records and the second `INSERT+INIT`, and the log held the rows at the recovery.
That is so for all 1,070 (`lost-rows.txt`, by cloud/pg494a's `classify.py`). None went by an old page, the form B is for.

A write is accepted, and the file ends at the committed size, while it has a loss nobody was told of: that is what is left open. As B does
for reads, extending writes or the size would have to fail until an fsync reported the loss; not tried here. PostgreSQL has a check of
its own, `unexpected data beyond EOF`, which refuses the block while its cache still holds it. It works only until the page leaves the cache.

Run i2 lost no row, but `pg_amcheck` found the index `seen_pkey` damaged after round 1's `daemon` phase: "mismatch between parent key and
child high key", block 3, child 132. A new index page overwritten in the same way would look so. Not shown: the suite did not keep that
round's log then, and does now.

## B ends the server when a kill meets its recovery

Run 1, round 1, `daemon`:

| Time (UTC) | What |
|---|---|
| 20:23:47.097 | PANIC: the checkpointer's fsync of `seen` reports a loss; the postmaster starts a recovery |
| 20:23:47.49 | the recovery fsyncs every file of the data directory, which takes the losses reported so far |
| 20:23:47.598 | redo starts at 0/1300F888 |
| 20:23:48.288 | the daemon is killed again; its successor adopts 6 open files with writes lost |
| 20:23:50.140 | redo of 0/14DBFD90 reads block 9655 of `pgbench_accounts`: `FATAL: could not read block`, Input/output error |
| 20:23:50.147 | `shutting down due to startup process failure`, `database system is shut down` |
| 20:23:50.195 | the suite starts a new postmaster, whose first fsyncs report the loss and whose redo succeeds |

The worst phases had 8 (run 2) and 6 (runs 3 and 6) such recoveries, a kill meeting each new one. `failed-recoveries.txt` has all 40: 38 by a
read during redo, and 2 by the fsync of the recovery's last checkpoint, which needs no fix B. The append load had none. The evidence of cloud/pg494 and cloud/pg494a shows no such exit, but their logs are cut, so this does not prove there was none.

## How long the database was away

Time without a commit, for each outage of the ten usual runs (one can span several kills):

| Phase | Outages | Median | Longest | Under 6 s | Over 15 s |
|---|---|---|---|---|---|
| `daemon`, back within 1 s | 72 | 10 s | 63.6 s | 29 | 34 |
| `lapse`, away 25 s | 38 | 28 s | 85.7 s | 0 | 38 |
| `both`, away 25 s, the server killed too | 20 | 28 s | 32.7 s | 0 | 20 |

- **2 to 6 s** when the kill lost writes of the server's own log: the next commit's fdatasync panics, and the server recovers.
- **Up to 30 s** when it lost only data files' writes: nothing panics, every transaction, or even every new connection, fails with EIO until
  the next timed checkpoint's fsync does. `checkpoint_timeout` is 30 s in the suite and 5 min by default, so expect minutes there. Run 1,
  20:23:20.938: 4,039 reads failed before the PANIC at 20:23:47.097.
- **Longer** when kills met recoveries. `run*-away.txt` lists every kill.

## Is a run without a lost row a pass for a good reason?

- For an old page, yes. 294 of the 306 kills of the usual runs lost writes, 204 PANICs followed, and backends' reads of the old pages failed by
  the thousand. With fix A alone 6 of 10 phases lost rows, so 0 of 20 is no luck.
- For an old size, no. Each transaction of the usual load first reads and changes `pgbench_accounts`, whose EIO, I infer, keeps it from the tables it
  appends to. Backends did try to extend at the old size there; the append load shows what follows.
- The `server` phases kill no daemon and say nothing on #494.
- Suspect 1 did not show, and `late-fsync` tests it directly.

Not covered: only the two insert-only tables are traced row by row, and a passing phase's log segments were not kept.

## Changes to the suite

The three of cloud/pg494 for the page trace and a failed round's files; every round's logs kept, and the data of one whose recovery or index
check failed; the late cases lose a write, and fail when they lost none; `KILLS_LOAD=insert`. No data check was weakened.

`scripts/lint.sh` against f82e00016: passes, its vulnerability check skipped, as vuln.go.dev is not reachable here.

## Evidence, in `pg494b/`

- `run*.log`, the suite's output without the server's lines; `run*-away.txt`, each kill and the time without a commit after it.
- `runi1-round1-daemon/`, `runi3-round2-daemon/`, `runi4-round2-daemon/`: `lost-rows.txt` (each block, the record that took its rows, the kills
  between, its LSN now), `waldump.txt`, `pg.log`, `kills.log`, `adopted.txt`.
- `failed-recoveries.txt`; `run1-logs-1-daemon-pg.log` and `run2-logs-2-daemon-pg.log`, the server's log of two such phases;
  `run1-round1-daemon/`, the first one's kills and daemon.
- `away.py`, `cut.py` and `classify.py` made them.
