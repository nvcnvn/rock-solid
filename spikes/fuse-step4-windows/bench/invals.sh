#!/bin/bash
# usage: invals.sh <libfuse build dir> <seconds> <variant>...: runs bench.sh's mixed load once per variant with the
# function profiler on invalidate_inode_pages2_range, and prints how often the page cache was dropped.
fb=$1; secs=$2; shift 2
T=/sys/kernel/tracing
for v in "$@"; do
	echo invalidate_inode_pages2_range | sudo tee $T/set_ftrace_filter >/dev/null
	echo 0 | sudo tee $T/function_profile_enabled >/dev/null
	echo 1 | sudo tee $T/function_profile_enabled >/dev/null
	out=$(~/k/bench/bench.sh "$fb" "$secs" 1 "$v")
	echo 0 | sudo tee $T/function_profile_enabled >/dev/null
	n=$(sudo sh -c "cat $T/trace_stat/function*" | awk '$1=="invalidate_inode_pages2_range" {s+=$2} END {print s+0}')
	echo "$out; invalidate_inode_pages2_range calls $n"
done
