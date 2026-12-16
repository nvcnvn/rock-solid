#!/bin/bash
# SPDX-License-Identifier: GPL-2.0
# Runs lock-stale and sqlite-stale in a directory of the filesystem under test (needs gcc and SQLite's headers).
#
# usage: run.sh <directory> [seconds per test]
# Exit status: 0 no bad read; 1 a bad read; 2 a test did not run.
set -u
dir=$(cd "$1" && pwd) || exit 2
secs=${2:-20}
here=$(cd "$(dirname "$0")" && pwd)
bin=$(mktemp -d)
work=$(mktemp -d "$dir/lock-tests.XXXXXX") || exit 2
trap 'rm -rf "$bin" "$work"' EXIT
gcc -O2 -Wall -pthread -o "$bin/lock-stale" "$here/lock-stale.c" || exit 2
gcc -O2 -Wall -o "$bin/sqlite-stale" "$here/sqlite-stale.c" -lsqlite3 || exit 2
echo "kernel $(uname -r), $(stat -f -c %T "$dir")"
worst=0
t() { "$@"; local rc=$?; [ $rc -le $worst ] || worst=$rc; }
for l in slot page file; do t "$bin/lock-stale" -t "$secs" -l $l "$work/lock-$l"; done
t "$bin/lock-stale" -t "$secs" -l slot -p 1 -w 3 -r 3 -o 1 "$work/lock-one-page"
for j in delete wal; do t "$bin/sqlite-stale" -t "$secs" -j $j "$work/db-$j"; done
exit $worst
