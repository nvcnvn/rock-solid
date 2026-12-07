#!/usr/bin/env bash
# sqlite-test.sh: scripts/sqlite.py's check fails on a lost commit, a doubled one and a lost counter
# update, and its writer exits 3, the code the soak excuses after a fault, only on an I/O or busy error.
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
echo "sqlite-test: ok"
