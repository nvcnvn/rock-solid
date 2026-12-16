#!/bin/bash
# SPDX-License-Identifier: GPL-2.0
# Runs fuse-wb-deadlock on libfuse's unmodified example/passthrough_ll, with the fuse module now loaded.
#
# usage: run.sh <libfuse build dir> [seconds] [openers]      (as root: it reads /proc/<pid>/task/*/stack)
# Exit status: 0 no hang; 1 a hang, after printing each thread's kernel stack and killing the program; 2 it did not run.
set -u
fusebuild=$(cd "$1" && pwd) || exit 2
secs=${2:-30}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'fusermount3 -u -z "$work/mnt" 2>/dev/null; rm -rf "$work"' EXIT
mkdir "$work/mnt" "$work/src"
gcc -O2 -Wall -pthread -o "$work/fuse-wb-deadlock" "$here/fuse-wb-deadlock.c" || exit 2
"$fusebuild/example/passthrough_ll" -o source="$work/src" "$work/mnt" || exit 2
mountpoint -q "$work/mnt" || exit 2

"$work/fuse-wb-deadlock" "$work/mnt/f" "$secs" "${3:-2}" > "$work/out" &
pid=$!
while kill -0 $pid 2>/dev/null && ! grep -q HUNG "$work/out"; do sleep 1; done
echo "kernel $(uname -r): $(cat "$work/out")"
if grep -q HUNG "$work/out"; then
	for t in /proc/$pid/task/*; do
		echo "-- thread ${t##*/}"
		cat "$t/stack"
	done
	kill -9 $pid
	wait $pid 2>/dev/null
	exit 1
fi
wait $pid || exit 2
