"""sqlite.py: SQLite in rollback-journal mode on a mount, for scripts/fuse-review.sh and scripts/soak.sh.

Each transaction reads the counter, writes it back one higher and records (who, seq) in the same
transaction, so the counter equals the row count unless an update was lost or a commit doubled.

  init DB                      create the database, in rollback-journal mode
  count DB N                   N transactions; print the ms waited for the first
  write DB WHO ACKED STOP      transactions until file STOP exists, each committed one's "WHO seq"
                               appended to ACKED; one failing with an I/O error (IOERR, CANTOPEN) prints
                               "<epoch it began> ..." and exits 3, with a busy one (BUSY, LOCKED) 4;
                               any other error, such as a corrupt page, ends in a traceback
  check DB [ACKED...]          check every acknowledged row present once, the counter equal to the
                               row count and integrity_check ok; print the counts
"""
import collections, os, sqlite3, sys, time

# Long enough to wait out a lease: a holder stopped or cut off (the soak's nemesis: 59 s at most).
TIMEOUT = 120


def connect(db):
    return sqlite3.connect(db, timeout=TIMEOUT, isolation_level=None)


def tx(c, who, seq):
    c.execute("BEGIN IMMEDIATE")
    n = c.execute("SELECT n FROM c").fetchone()[0]
    c.execute("UPDATE c SET n = ?", (n + 1,))
    c.execute("INSERT INTO r VALUES (?, ?)", (who, seq))
    c.execute("COMMIT")


def init(db):
    c = connect(db)
    c.execute("PRAGMA journal_mode=DELETE")
    c.execute("CREATE TABLE c(n)")
    c.execute("CREATE TABLE r(who, seq)")
    c.execute("INSERT INTO c VALUES (0)")


def count(db, n):
    c, start, who = connect(db), time.monotonic(), os.urandom(8).hex()
    for i in range(int(n)):
        tx(c, who, i)
        if i == 0:
            print(int((time.monotonic() - start) * 1000))


def write(db, who, acked, stop):
    log, seq = open(acked, "a", buffering=1), 0
    c = connect(db)
    while not os.path.exists(stop):
        seq += 1
        began = int(time.time())
        try:
            tx(c, who, seq)
        except sqlite3.OperationalError as e:
            primary = "_".join(e.sqlite_errorname.split("_")[:2])
            code = {"SQLITE_IOERR": 3, "SQLITE_CANTOPEN": 3, "SQLITE_BUSY": 4, "SQLITE_LOCKED": 4}.get(primary)
            if code is None:
                raise
            print(began, f"{who} {seq}:", e, flush=True)
            sys.exit(code)
        log.write(f"{who} {seq}\n")
        time.sleep(0.02)


def check(db, *acked):
    c = connect(db)
    c.execute("BEGIN")
    n = c.execute("SELECT n FROM c").fetchone()[0]
    rows = collections.Counter(c.execute("SELECT who, seq FROM r").fetchall())
    ok = c.execute("PRAGMA integrity_check").fetchone()[0]
    c.execute("COMMIT")
    # A writer's last line may be cut where its copy was taken.
    want = [l.split() for f in acked for l in open(f).read().split("\n")[:-1]]
    missing = [w for w in want if (w[0], int(w[1])) not in rows]
    twice = [r for r, k in rows.items() if k > 1]
    total = sum(rows.values())
    print(f"{total} rows, counter {n}, {len(want)} acknowledged, {len(missing)} missing, {len(twice)} twice, integrity {ok}")
    if missing or twice or n != total or ok != "ok":
        sys.exit(f"missing {missing[:5]}, twice {twice[:5]}, counter {n} for {total} rows, integrity {ok[:200]}")


if __name__ == "__main__":
    {"init": init, "count": count, "write": write, "check": check}[sys.argv[1]](*sys.argv[2:])
