#!/bin/bash
# usage: variants.sh <seconds> <variant>... : for each variant (stock, or a dir under ~/k/ko holding fuse.ko),
# load that fuse module and run repro/run.sh; output to ~/k/results/<kernel>-<variant>-<seconds>s.txt
secs=$1; shift
mkdir -p ~/k/results
for v in "$@"; do
	ko=stock; [ "$v" = stock ] || ko=~/k/ko/$v/fuse.ko
	out=~/k/results/$(uname -r)-$v-${secs}s.txt
	{ ~/k/swapfuse.sh "$ko" && ~/k/repro/run.sh ~/k/libfuse/build "$secs"; } > "$out" 2>&1
	echo "$v: $(grep -E '^(writes|== result)' "$out" | tr '\n' ' ')"
done
