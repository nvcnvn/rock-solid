#!/bin/bash
# SPDX-License-Identifier: GPL-2.0
# Runs fuse-wt-stale against libfuse's unmodified example filesystems.
#
# usage: run.sh <libfuse build dir> [seconds]
#   needs: a libfuse source tree built with meson (example/passthrough, example/passthrough_ll),
#          /dev/fuse usable by the caller, gcc.
#
#   A  example/passthrough (high-level; attr_timeout=0, auto_inval_data on by default):
#      each read fetches attributes; an mtime changed by the previous write drops the page cache.
#   B  example/passthrough_ll (default cache mode: opens without FOPEN_KEEP_CACHE): openers drop it.
#   C  example/passthrough_ll -o writeback (writeback_cache: the page cache owns the data); the control.
#   D  as B, with auto_inval_data turned off (one added line in lo_init()): opens are the only trigger.
# Exit status: 1 if A, B or D saw a stale read, 0 if none did.
set -u
fusebuild=$(cd "$1" && pwd)
secs=${2:-30}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'fusermount3 -u -z "$work/mnt" 2>/dev/null; rm -rf "$work"' EXIT
gcc -O2 -Wall -pthread -o "$work/fuse-wt-stale" "$here/fuse-wt-stale.c" || exit 2
mkdir -p "$work/mnt" "$work/src"
fusesrc=$(cd "$fusebuild/.." && pwd)
sed '/^\tbool has_flag;$/a\
\tfuse_unset_feature_flag(conn, FUSE_CAP_AUTO_INVAL_DATA);' "$fusesrc/example/passthrough_ll.c" > "$work/pll_noinval.c"
gcc -O2 -Wall -D_FILE_OFFSET_BITS=64 -I"$fusesrc/include" -I"$fusebuild" -I"$fusesrc/example" -o "$work/pll_noinval" \
	"$work/pll_noinval.c" -L"$fusebuild/lib" -lfuse3 -Wl,-rpath,"$fusebuild/lib" -lpthread || exit 2
echo "kernel $(uname -r), libfuse $(cd "$fusebuild/.." && git describe --tags 2>/dev/null)"

run() { # name mount-command... -- file-in-mount stress-args...
	local name=$1; shift
	local mcmd=()
	while [ "$1" != -- ]; do mcmd+=("$1"); shift; done; shift
	local file=$1; shift
	"${mcmd[@]}" || { echo "$name: mount failed"; return 2; }
	echo "== $name: ${mcmd[*]##*/}"
	"$work/fuse-wt-stale" -t "$secs" "$@" "$file"
	local rc=$?
	fusermount3 -u "$work/mnt"
	return $rc
}

fail=0
run A "$fusebuild/example/passthrough" "$work/mnt" -- "$work/mnt$work/src/a" -r 4 -m 1 -o 0 || fail=1
run B "$fusebuild/example/passthrough_ll" -o source="$work/src" "$work/mnt" -- "$work/mnt/b" -r 4 -m 1 -o 2 || fail=1
run C "$fusebuild/example/passthrough_ll" -o source="$work/src",writeback "$work/mnt" -- "$work/mnt/c" -r 4 -m 1 -o 2
run D "$work/pll_noinval" -o source="$work/src" "$work/mnt" -- "$work/mnt/d" -r 4 -m 1 -o 2 || fail=1
echo "== result: $([ $fail = 0 ] && echo 'no stale reads in A, B or D' || echo 'STALE reads in A, B or D')"
exit $fail
