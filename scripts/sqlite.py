"""sqlite.py: SQLite in rollback-journal mode on a mount, for scripts/fuse-review.sh and scripts/soak.sh.

Each transaction reads the counter, writes it back one higher and records (who, seq) in the same
transaction, so the counter equals the row count unless an update was lost or a commit doubled.

  init DB                      create the database, in rollback-journal mode
  count DB N                   N transactions; print the ms waited for the first
  write DB WHO ACKED STOP      transactions until file STOP exists, each committed one's "WHO seq"
                               appended to ACKED; one failing with an I/O error (IOERR, CANTOPEN) prints
                               "<epoch it began> ..." and exits 3, with a busy one (BUSY, LOCKED) 4;
                               any other error, such as a corrupt page, ends in a traceback. SQLite calls
                               a read() that fails EIO a malformed database too: that is an I/O error here.
                               Either way the file as it was is copied to ACKED-<epoch>-db
  check DB [ACKED...]          check every acknowledged row present once, the counter equal to the
                               row count and integrity_check ok; print the counts
"""
import collections, ctypes, errno, os, sqlite3, subprocess, sys, time
import _sqlite3

# Long enough to wait out a lease: a holder stopped or cut off (the soak's nemesis: 59 s at most).
TIMEOUT = 120


def connect(db):
    return sqlite3.connect(db, timeout=TIMEOUT, isolation_level=None)


def file_errno(c):
    """errno of the last system call that failed on the database's file: SQLite's unixRead turns EIO into SQLITE_CORRUPT."""
    LAST_ERRNO, got = 4, ctypes.c_int()
    db = ctypes.c_void_p.from_address(id(c) + object.__basicsize__)  # the first field of Python's Connection
    ctypes.CDLL(_sqlite3.__file__).sqlite3_file_control(db, b"main", LAST_ERRNO, ctypes.byref(got))
    return got.value


def keep(db, to):
    """Copies the database and its journal as they are; by another process, as closing the file here would drop its locks."""
    for end in "", "-journal":
        try:
            if os.path.exists(db + end):
                subprocess.run(["cp", db + end, to + end], timeout=60, check=False)
        except subprocess.TimeoutExpired:
            print(f"no whole copy of {db + end}: cp took over 60 s", file=sys.stderr, flush=True)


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
    log, seq, c = open(acked, "a", buffering=1), 0, None
    while not os.path.exists(stop):
        seq += 1
        began = int(time.time())
        try:
            c = c or connect(db)
            tx(c, who, seq)
        except sqlite3.DatabaseError as e:
            primary = "_".join(e.sqlite_errorname.split("_")[:2])
            if primary == "SQLITE_CORRUPT" and c:
                no, kept = file_errno(c), f"{acked}-{began}-db"
                print(f"{e}: the file's last errno {no}, to be copied to {kept}", file=sys.stderr, flush=True)
                keep(db, kept)
                if no == errno.EIO:
                    primary, e = "SQLITE_IOERR", f"disk I/O error: a read() gave EIO, the database as it was is in {kept}"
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
