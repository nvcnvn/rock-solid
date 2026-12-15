#!/bin/bash
# usage: bench.sh <libfuse build dir> <seconds> <reps> <variant>...
# Mixed load on libfuse's example/passthrough_ll (default cache mode, write-through, auto_inval_data):
# one fio job doing 4 KiB random pwrite()s and four doing 4 KiB random pread()s of one 64 MiB file.
# Runs interleave the variants, rep by rep, so that drift in the machine's load hits each alike.
# Each variant loads its fuse module (stock, or ~/k/ko/<variant>/fuse.ko) via swapfuse.sh.
# PLL_OPTS adds passthrough_ll options (timeout=0). Prints per run: write IOPS, read IOPS, read p50/p99 latency (us), write p50/p99 latency (us).
fb=$(cd "$1" && pwd); secs=$2; reps=$3; shift 3
work=$(mktemp -d); mkdir -p "$work/mnt" "$work/src"
for r in $(seq "$reps"); do
	for v in "$@"; do
		ko=stock; [ "$v" = stock ] || ko=~/k/ko/$v/fuse.ko
		~/k/swapfuse.sh "$ko" >/dev/null || exit 1
		"$fb/example/passthrough_ll" -o source="$work/src"${PLL_OPTS:+,$PLL_OPTS} "$work/mnt" || exit 1
		fio --output-format=json --filename="$work/mnt/f" --size=64M --bs=4k --ioengine=psync \
			--time_based --runtime="$secs" --group_reporting=0 \
			--name=w --rw=randwrite --numjobs=1 \
			--name=r --rw=randread --numjobs=4 > "$work/out.json" 2>/dev/null
		python3 - "$v" "$r" "$work/out.json" <<'PY'
import json,sys
v,r,p=sys.argv[1:]; d=json.load(open(p))
w=[j for j in d['jobs'] if j['jobname']=='w']; rd=[j for j in d['jobs'] if j['jobname']=='r']
wi=sum(j['write']['iops'] for j in w); ri=sum(j['read']['iops'] for j in rd)
def pct(js,k,q): return max(j[k]['clat_ns']['percentile'][q] for j in js)/1000
print(f"{v} run{r}: write {wi:.0f} IOPS, read {ri:.0f} IOPS, read p50/p99 {pct(rd,'read','50.000000'):.0f}/{pct(rd,'read','99.000000'):.0f} us, write p50/p99 {pct(w,'write','50.000000'):.0f}/{pct(w,'write','99.000000'):.0f} us")
PY
		fusermount3 -u "$work/mnt"
	done
done
rm -rf "$work"
