#!/bin/bash
# usage: counter.sh <variant>...: every case with the daemon reporting a new mtime at every answer (WS4_COUNTER=1).
cd ~/k
for v in "$@"; do
	ko=stock; [ "$v" = stock ] || ko=~/k/ko/$v/fuse.ko
	out=results/$(uname -r)-$v-counter-30s.txt
	{ ./swapfuse.sh "$ko" && WS4_COUNTER=1 ./repro/run.sh ~/k/libfuse/build 30; } > "$out" 2>&1
	echo "$v: $(grep -E '^(==|other)' "$out" | tr '\n' ' ')"
done
echo batch-done
