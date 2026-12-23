#!/usr/bin/env bash
# sqlite-test.sh: scripts/sqlite.py's check fails on a lost commit, a doubled one and a lost counter
# update, and its writer exits 3, the code the soak excuses after a fault, on a read() that fails EIO, which SQLite
# words as a malformed database, and never on a corrupt page.
set -euo pipefail
py=$(realpath "$(dirname "$0")/sqlite.py")
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
cd "$d"
python3 "$py" init db
python3 "$py" write db a acked-a stop & w=$!
python3 -c 'import time; time.sleep(1)'
touch stop
wait "$w"
python3 "$py" check db acked-a >/dev/null
cp db good

python3 -c 'import sqlite3; c = sqlite3.connect("db"); c.execute("DELETE FROM r WHERE rowid = 1"); c.execute("UPDATE c SET n = n - 1"); c.commit()'
! python3 "$py" check db acked-a >/dev/null 2>&1 || { echo "a lost commit passed the check"; exit 1; }
cp good db
python3 -c 'import sqlite3; c = sqlite3.connect("db"); c.execute("INSERT INTO r SELECT who, seq FROM r LIMIT 1"); c.execute("UPDATE c SET n = n + 1"); c.commit()'
! python3 "$py" check db acked-a >/dev/null 2>&1 || { echo "a doubled commit passed the check"; exit 1; }
cp good db
python3 -c 'import sqlite3; c = sqlite3.connect("db"); c.execute("UPDATE c SET n = n - 1"); c.commit()'
! python3 "$py" check db acked-a >/dev/null 2>&1 || { echo "a lost counter update passed the check"; exit 1; }

cp good db
python3 -c 'f = open("db", "r+b"); f.seek(4096); f.write(b"\xff" * 64)'
rm stop
rc=0
python3 "$py" write db b acked-b stop >out 2>&1 || rc=$?
[ "$rc" != 3 ] || { echo "a corrupt page exited 3, which the soak excuses after a fault: $(cat out)"; exit 1; }

cp good db
for cp in works hangs; do
rm -f acked-c*
rc=0
python3 - "$py" $cp >out 2>&1 <<'E' || rc=$?
import ctypes, errno, os, subprocess, sys
import _sqlite3

lib = ctypes.CDLL(_sqlite3.__file__)
lib.sqlite3_vfs_find.restype = ctypes.POINTER(ctypes.c_void_p)
vfs = lib.sqlite3_vfs_find(None)


@ctypes.CFUNCTYPE(ctypes.c_ssize_t, ctypes.c_int, ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int64, use_errno=True)
def broken(*_):
    ctypes.set_errno(errno.EIO)
    return -1


XSETSYSTEMCALL = 18  # in pointers from the start of struct sqlite3_vfs
replace = ctypes.CFUNCTYPE(ctypes.c_int, ctypes.c_void_p, ctypes.c_char_p, ctypes.c_void_p)(vfs[XSETSYSTEMCALL])
sys.path.insert(0, os.path.dirname(sys.argv[1]))
sys.dont_write_bytecode = True
import sqlite
connect = sqlite.connect


def breaks(db):
    c = connect(db)
    for name in b"read", b"pread", b"pread64":
        replace(vfs, name, ctypes.cast(broken, ctypes.c_void_p))
    return c


def hangs(argv, timeout, **_):
    raise subprocess.TimeoutExpired(argv, timeout)


sqlite.connect = breaks
if sys.argv[2] == "hangs":
    subprocess.run = hangs
sqlite.write("db", "c", "acked-c", "stop")
E
[ "$rc" = 3 ] || { echo "a read() failing EIO exited $rc, not 3, where the copy $cp: $(cat out)"; exit 1; }
grep -q 'errno 5' out || { echo "the errno is not printed where the copy $cp: $(cat out)"; exit 1; }
[ $cp = hangs ] || cmp good acked-c-*-db || { echo "no copy of the database was kept"; exit 1; }
done
echo "sqlite-test: ok"
