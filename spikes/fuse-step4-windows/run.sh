#!/bin/bash
# SPDX-License-Identifier: GPL-2.0
# Runs fuse-ws4 against libfuse's example/passthrough (attr_timeout=0, auto_inval_data on by default,
# O_DIRECT opens answered with direct_io, the backing file opened with the caller's flags), changed in one
# line: xmp_open() opens the backing file without O_DIRECT, whose alignment libfuse's read buffer lacks.
# The "other client" writes the backing file directly and sets a new mtime.
#
# usage: run.sh <libfuse build dir> [seconds] [case...]
#   none    control: one reader on a cached handle, the other client's writes; no local thread
#   readers W1: four readers on that handle, no local thread (each applied answer moves attr_version)
#   write   W1: a local cached pwrite() to other pages of the file
#   extend  W1: a local cached pwrite() past the end (FUSE_I_SIZE_UNSTABLE), ftruncate back every 64
#   dwrite  W3: a local O_DIRECT pwrite() stream to other pages
#   dread   W3 control: a local O_DIRECT pread() stream
#   append  W2: the other client and a local O_APPEND handle both append; pread and mapped readers
# Every case but readers and append has one reader. WS4_ARGS adds fuse-ws4 options to every case. WS4_COUNTER=1
# makes the daemon answer every attribute request for a regular file with a new mtime, as rock-solid's daemon does
# for a WriteShared file: before 6.13 (no multigrain timestamps) a write sets the backing file's coarse mtime to a
# value the kernel may already hold, and stale reads show even in the control.
# Exit status: 1 if a case other than the controls saw a stale read.
set -u
fusebuild=$(cd "$1" && pwd)
secs=${2:-30}
shift 2 2>/dev/null
cases=${*:-none readers write extend dwrite dread append}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d -p "$HOME")
trap 'fusermount3 -u -z "$work/mnt" 2>/dev/null; rm -rf "$work"' EXIT
gcc -O2 -Wall -pthread -o "$work/fuse-ws4" "$here/fuse-ws4.c" || exit 2
mkdir -p "$work/mnt" "$work/src"
fusesrc=$(cd "$fusebuild/.." && pwd)
sed 's/res = open(path, fi->flags);/res = open(path, fi->flags \& ~O_DIRECT);/' "$fusesrc/example/passthrough.c" > "$work/pt.c"
grep -q 'fi->flags & ~O_DIRECT' "$work/pt.c" || { echo "passthrough.c: xmp_open not found"; exit 2; }
if [ -n "${WS4_COUNTER:-}" ]; then
	sed -i '/^static int xmp_getattr/,/^}/ s/^\treturn 0;$/\tif (S_ISREG(stbuf->st_mode)) {\
\t\tstatic unsigned long long n;\
\t\tunsigned long long c = __atomic_add_fetch(\&n, 1, __ATOMIC_RELAXED);\
\t\tstbuf->st_mtim.tv_sec = 2000000000 + c \/ 1000000000;\
\t\tstbuf->st_mtim.tv_nsec = c % 1000000000;\
\t}\
\treturn 0;/' "$work/pt.c"
	grep -q '__atomic_add_fetch' "$work/pt.c" || { echo "passthrough.c: xmp_getattr not found"; exit 2; }
fi
gcc -O2 -Wall -D_FILE_OFFSET_BITS=64 -I"$fusesrc/include" -I"$fusebuild" -I"$fusesrc/example" -o "$work/pt" \
	"$work/pt.c" -L"$fusebuild/lib" -lfuse3 -Wl,-rpath,"$fusebuild/lib" -lpthread || exit 2
echo "kernel $(uname -r), libfuse $(cd "$fusebuild/.." && git describe --tags 2>/dev/null)"
fail=0
for c in $cases; do
	"$work/pt" "$work/mnt" || { echo "$c: mount failed"; exit 2; }
	case $c in
	readers) args=(-r 4) ;;
	append) args=(-a -r 4 -m 1) ;;
	*) args=(-r 1 -l "$c") ;;
	esac
	echo "== $c"
	"$work/fuse-ws4" -t "$secs" "${args[@]}" ${WS4_ARGS:-} "$work/mnt$work/src/f" "$work/src/f"
	rc=$?
	fusermount3 -u "$work/mnt"
	[ $rc = 2 ] && exit 2
	case $c in none|dread) ;; *) [ $rc = 0 ] || fail=1 ;; esac
	rm -f "$work/src/f"
done
echo "== result: $([ $fail = 0 ] && echo 'no stale reads' || echo 'STALE reads')"
exit $fail
