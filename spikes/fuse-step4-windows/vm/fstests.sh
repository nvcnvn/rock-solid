#!/bin/bash
# usage: fstests.sh <variant> <check args...>: load the variant's fuse module, run fstests (local.config: FSTYP=fuse,
# libfuse's passthrough_ll), keep the summary in ~/k/results/<kernel>-<variant>-fstests-<tag>.txt
v=$1; shift
ko=stock; [ "$v" = stock ] || ko=~/k/ko/$v/fuse.ko
tag=$(echo "$*" | tr ' /' '__')
out=~/k/results/$(uname -r)-$v-fstests-$tag.txt
~/k/swapfuse.sh "$ko" > "$out" 2>&1 || exit 1
cd ~/k/fstests && sudo ./check "$@" >> "$out" 2>&1
grep -E '^(Ran|Not run|Failures|Failed|Passed)' "$out" | cut -c1-300
