#!/bin/bash
# usage: append.sh <libfuse build dir> <seconds> <reps> <variant>...
# On libfuse's example/passthrough_ll (default cache mode): one dd appending 256-byte records through an O_APPEND
# handle while four fio jobs do 4 KiB random pread()s of the same file (64 MiB to start). Variants interleave rep by
# rep, each loading its fuse module (stock, or ~/k/ko/<variant>/fuse.ko). Prints appends/s and read IOPS per run.
fb=$(cd "$1" && pwd); secs=$2; reps=$3; shift 3
work=$(mktemp -d -p "$HOME"); mkdir -p "$work/mnt" "$work/src"
for r in $(seq "$reps"); do
	for v in "$@"; do
		ko=stock; [ "$v" = stock ] || ko=~/k/ko/$v/fuse.ko
		~/k/swapfuse.sh "$ko" >/dev/null || exit 1
		rm -f "$work/src/f"; head -c 64M /dev/urandom > "$work/src/f"
		"$fb/example/passthrough_ll" -o source="$work/src" "$work/mnt" || exit 1
		fio --output-format=json --filename="$work/mnt/f" --bs=4k --ioengine=psync --size=64M \
			--time_based --runtime="$secs" --name=r --rw=randread --numjobs=4 > "$work/out.json" 2>/dev/null &
		fiopid=$!
		timeout -s INT "$secs" dd if=/dev/zero bs=256 oflag=append conv=notrunc of="$work/mnt/f" 2>/dev/null
		n=$(( ($(stat -c %s "$work/src/f") - 67108864) / 256 ))
		wait $fiopid
		python3 -c "import json,sys; d=json.load(open(sys.argv[1])); print(f'$v run$r: appends {int(sys.argv[2])/$secs:.0f}/s, read {sum(j[\"read\"][\"iops\"] for j in d[\"jobs\"]):.0f} IOPS')" "$work/out.json" "${n:-0}"
		fusermount3 -u "$work/mnt"
	done
done
rm -rf "$work"
