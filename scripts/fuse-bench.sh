#!/bin/bash
# fuse-bench.sh: the FUSE mount's end-to-end benchmark on Linux, as root through sudo. It runs fio and
# a metadata workload on local ext4 in $RS_BENCH_DIR and on a FUSE mount of a cluster whose disks are
# files in that same directory, so on the same drive: mounted by the storage node itself ("local"),
# and by a client-role node whose chunk primary is the other process ("remote", over loopback).
# Each job runs $REPS times and prints its median and spread. Before them, on the new cluster, a 4K
# write and a 4K read at queue depth 1, and a create and unlink, on each mount are split by layer
# (tools/fuselayers) from the kernel's FUSE tracepoints and the nodes' trace rings.
#   RS_BENCH_DIR  the directory on the drive under test (default /mnt/rs/bench)
#   RS_FUSE_BASE  where the mount points go (default $HOME/fuse)
#   REPS (3), RUNTIME seconds per fio job (10), SIZE of each fio file (1g), FILES of the metadata run (2000)
#   ONLY, a regular expression of the jobs to run, as "rr4k-qd1|meta"; CONFIGS ("ext4 local remote")
#   AGE, gigabytes of 1 MiB overwrites of a 1 GiB file to age each mount by before its jobs: the 4K
#   write is split again after each 2 GB, its mean set against the fresh mount's
set -euo pipefail
cd "$(dirname "$0")/.."
data=${RS_BENCH_DIR:-/mnt/rs/bench}
base=${RS_FUSE_BASE:-$HOME/fuse}
reps=${REPS:-3} runtime=${RUNTIME:-10} size=${SIZE:-1g} files=${FILES:-2000} aging=${AGE:-0}
only=${ONLY:-.} configs=${CONFIGS:-ext4 local remote}
tr=/sys/kernel/tracing/instances/rs-fuse-bench
mkdir -p "$base"
sudo mkdir -p "$data"
work=$(mktemp -d "$base/bench.XXXXXX")
ddir=$(sudo mktemp -d "$data/run.XXXXXX")
sudo chown "$(id -u):$(id -g)" "$ddir"
out=$work/out
mkdir "$out"
pids=()
stop() {
	for p in "${pids[@]}"; do sudo kill "$p" 2>/dev/null || true; done
	for p in "${pids[@]}"; do while sudo kill -0 "$p" 2>/dev/null; do sleep 0.2; done; done
	pids=()
	awk -v w="$work/" 'index($5, w) == 1 {print $5}' /proc/self/mountinfo | sort -r | while read -r m; do sudo umount -l "$m" || true; done
}
cleanup() {
	stop
	if sudo test -d $tr; then
		echo 0 | sudo tee $tr/events/fuse/enable > /dev/null
		sudo rmdir $tr
	fi
	sudo rm -rf "$ddir" "$work"
}
trap cleanup EXIT
trap "exit 1" HUP TERM INT

go build -o "$work/rock-solid" ./cmd/rock-solid
go build -o "$work/fuselayers" ./tools/fuselayers
rs=$work/rock-solid
git archive HEAD > "$work/src.tar"

# cluster <config> <mount point>: a control-plane voter and one storage node with one file disk in
# $ddir; for remote, a client-role node mounts the volume, else the storage node does.
cluster() {
	local cfg=$1 mnt=$2 port=$((20000 + RANDOM % 20000))
	local ctl="1=127.0.0.1:$port" d=$ddir/$cfg
	mkdir "$d"
	# Written, not fallocated: ext4 would convert an unwritten extent inside the store's fdatasync,
	# a cost a raw device never pays.
	dd if=/dev/zero of="$d/dev" bs=16M count=2048 oflag=direct status=none
	sudo "$rs" ctl -node 1 -voters "$ctl" -disk "$d/ctl-disk" -format -disk-bytes $((512 << 20)) -max-replay-bytes $((64 << 20)) -recorder "" > "$out/$cfg-ctl.log" 2>&1 &
	pids+=($!)
	local mount=()
	if [ "$cfg" = local ]; then mount=(-mount "1:$mnt"); fi
	sudo "$rs" node -node 2 -ctl "$ctl" -listen "127.0.0.1:$((port + 1))" -device "$d/dev" -admin "127.0.0.1:$((port + 10))" -recorder "" "${mount[@]}" > "$out/$cfg-node2.log" 2>&1 &
	pids+=($!)
	client=2 client_admin=127.0.0.1:$((port + 10)) store_admin=127.0.0.1:$((port + 10))
	if [ "$cfg" = remote ]; then
		sudo "$rs" node -node 3 -ctl "$ctl" -listen 127.0.0.1:0 -peers "2=127.0.0.1:$((port + 1))" -role client -admin "127.0.0.1:$((port + 11))" -recorder "" -mount "1:$mnt" > "$out/$cfg-node3.log" 2>&1 &
		pids+=($!)
		client=3 client_admin=127.0.0.1:$((port + 11))
	fi
	until "$rs" pool 1 -ctl "$ctl" -replicas 1 -min-live 1 -failure-domain disk -pg-count 8 -timeout 5s > /dev/null 2>&1; do sleep 1; done
	"$rs" volume create -pool 1 -size $((16 << 30)) -ctl "$ctl" -peers "2=127.0.0.1:$((port + 1))" -timeout 60s > /dev/null
	for _ in $(seq 60); do mountpoint -q "$mnt" && break; sleep 1; done
	mountpoint -q "$mnt" || { tail -50 "$out/$cfg-"*.log; exit 1; }
	sudo chmod 777 "$mnt"
}

# name rw bs depth mode; mode buf is buffered, cached buffered with the whole file read first, direct
# O_DIRECT, fsync and fdatasync buffered with that call after each write.
jobs=(
	"rr4k-qd1-cached randread 4k 1 cached" "rr4k-qd1-direct randread 4k 1 direct"
	"rr4k-qd32-cached randread 4k 32 cached" "rr4k-qd32-direct randread 4k 32 direct"
	"rw4k-qd1-buf randwrite 4k 1 buf" "rw4k-qd1-direct randwrite 4k 1 direct"
	"rw4k-qd1-fsync randwrite 4k 1 fsync" "rw4k-qd1-fdatasync randwrite 4k 1 fdatasync"
	"rw4k-qd32-buf randwrite 4k 32 buf" "rw4k-qd32-direct randwrite 4k 32 direct"
	"sr1m-cached read 1m 1 cached" "sr1m-direct read 1m 1 direct"
	"sw1m-buf write 1m 1 buf" "sw1m-direct write 1m 1 direct" "sw1m-fsync write 1m 1 fsync" "sw1m-fdatasync write 1m 1 fdatasync"
)

# fiojob <dir> <name> <rw> <bs> <depth> <mode> [fio options]: one run, its JSON on stdout.
fiojob() {
	local dir=$1 name=$2 rw=$3 bs=$4 depth=$5 mode=$6 opts=()
	shift 6
	case $mode in
	direct) opts+=(--direct=1) ;;
	cached) opts+=(--pre_read=1) ;;
	fsync) opts+=(--fsync=1) ;;
	fdatasync) opts+=(--fdatasync=1) ;;
	esac
	if [ "$depth" = 1 ]; then opts+=(--ioengine=psync); else opts+=(--ioengine=io_uring --iodepth="$depth"); fi
	fio --name="$name" --filename="$dir/fio.dat" --size="$size" --rw="$rw" --bs="$bs" --runtime="$runtime" --ramp_time=1 --time_based \
		--output-format=json "${opts[@]}" "$@"
}

# A run's IOPS, MiB/s, mean latency in µs counting a sync's time, the p99 of the read or write
# alone and the p99 of its sync (0 without one): fio keeps them apart, so the two do not add up.
fioline='.jobs[0] | (if .read.io_bytes > 0 then .read else .write end) as $d |
	[$d.iops, $d.bw_bytes / 1048576, ($d.clat_ns.mean + (.sync.lat_ns.mean // 0)) / 1000, $d.clat_ns.percentile["99.000000"] / 1000,
	(.sync.lat_ns.percentile["99.000000"] // 0) / 1000] | @tsv'

# metadata <dir>: mean µs of a create (with a 100-byte write and the close), a stat and an unlink
# over $files files, then the seconds to untar the source tree and sync the filesystem.
metadata() {
	python3 - "$1/meta" "$files" <<'EOF'
import os, sys, time
d, n = sys.argv[1], int(sys.argv[2])
os.makedirs(d)
def each(f):
    t = time.perf_counter_ns()
    for i in range(n):
        f(f"{d}/f{i}")
    return (time.perf_counter_ns() - t) / n / 1000
def create(p):
    fd = os.open(p, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o644)
    os.write(fd, b"x" * 100)
    os.close(fd)
print("%.1f\t%.1f\t%.1f" % (each(create), each(os.stat), each(os.unlink)), end="\t")
EOF
	mkdir "$1/untar"
	local t0 t1
	t0=$(date +%s%N)
	tar -xf "$work/src.tar" -C "$1/untar"
	sync -f "$1/untar"
	t1=$(date +%s%N)
	echo "$(((t1 - t0) / 1000000))e-3"
	rm -rf "$1/meta" "$1/untar"
}

# layers <name> <opcode> <command...>: the FUSE requests of one run of command, split by layer,
# one operation counted by its opcode's requests (tools/fuselayers -op).
layers() {
	local name=$1 op=$2
	shift 2
	sudo tee $tr/trace < /dev/null > /dev/null
	echo 1 | sudo tee $tr/tracing_on > /dev/null
	"$@" > /dev/null
	echo 0 | sudo tee $tr/tracing_on > /dev/null
	sudo cat $tr/trace > "$out/$cfg-$name.kernel"
	curl -sf "http://$client_admin/rings" > "$out/$cfg-$name.client"
	curl -sf "http://$store_admin/rings" > "$out/$cfg-$name.store"
	echo
	echo "== $cfg: $name by layer, µs"
	"$work/fuselayers" -kernel "$out/$cfg-$name.kernel" -client "$out/$cfg-$name.client" -store "$out/$cfg-$name.store" -node "$client" -op "$op"
}

# age <dir>: overwrites a 1 GiB file 2 GB at a time in 1 MiB O_DIRECT writes up to $aging GB, and
# after each step splits a 4K write by layer and sets its mean against the fresh one's, with the
# store's index runs and cleaner passes waiting on a job from its facts.
age() {
	local dir=$1 gb fresh mean
	for gb in $(seq 0 2 "$aging"); do
		local io=2g
		if [ "$gb" = 0 ]; then io=1g; fi
		fio --name=age --filename="$dir/age.dat" --size=1g --io_size=$io --rw=write --bs=1m --direct=1 --ioengine=io_uring --iodepth=8 > /dev/null
		layers "4K write at queue depth 1, O_DIRECT, after $gb GB" FUSE_WRITE fiojob "$dir" write4k randwrite 4k 1 direct --size=64m --runtime=3 \
			--output="$out/$cfg-age-$gb.json"
		mean=$(jq '.jobs[0].write.clat_ns.mean / 1000' "$out/$cfg-age-$gb.json")
		fresh=${fresh:-$mean}
		echo "== $cfg: after $gb GB, 4K write mean $(printf %.0f "$mean") µs, $(jq -n "100 * $mean / $fresh | floor")% of fresh;" \
			"$(curl -sf "http://$store_admin/facts" | jq -r '.disks[] | select(.state == "open") | "\(.index_runs) index runs, \(.cleaner_passes_waiting) cleaner passes waiting"')"
	done
	rm -f "$dir/age.dat"
}

# creates <dir> <n>: creates n files as the metadata run does, then removes them.
creates() {
	python3 -c 'import os, sys
for i in range(int(sys.argv[2])):
    fd = os.open(f"{sys.argv[1]}/c{i}", os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o644)
    os.write(fd, b"x" * 100)
    os.close(fd)
for i in range(int(sys.argv[2])): os.unlink(f"{sys.argv[1]}/c{i}")' "$@"
}

# summary <tsv>: each config and job's median of each column and its spread, (max - min) / median in percent.
summary() {
	awk -F'\t' '
	{ k = $1 "\t" $2; if (!(k in n)) order[++m] = k; n[k]++; nf = NF; for (i = 3; i <= NF; i++) v[k, n[k], i] = $i }
	END { for (o = 1; o <= m; o++) { k = order[o]; c = n[k]; printf "%s", k
		for (i = 3; i <= nf; i++) {
			for (j = 1; j <= c; j++) a[j] = v[k, j, i]
			for (x = 1; x <= c; x++) for (y = x + 1; y <= c; y++) if (a[y] < a[x]) { t = a[x]; a[x] = a[y]; a[y] = t }
			md = c % 2 ? a[(c + 1) / 2] : (a[c / 2] + a[c / 2 + 1]) / 2
			printf "\t%s\t%.0f", md, md ? 100 * (a[c] - a[1]) / md : 0 }
		printf "\n" } }' "$1"
}

echo "== $(hostname), $(uname -r), governor $(cat /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor 2>/dev/null || echo unknown), load $(cut -d' ' -f1-3 /proc/loadavg)"
echo "== $data on $(findmnt -no SOURCE,FSTYPE --target "$data"), $reps runs of ${runtime} s per job on a $size file"
for cfg in $configs; do
	if [ "$cfg" = ext4 ]; then
		dir=$ddir/ext4-fs
		mkdir "$dir"
	else
		dir=$work/mnt-$cfg
		mkdir "$dir"
		cluster "$cfg" "$dir"
		if ! sudo test -d $tr; then
			sudo mkdir $tr
			echo boot | sudo tee $tr/trace_clock > /dev/null
			echo 16384 | sudo tee $tr/buffer_size_kb > /dev/null
			echo 0 | sudo tee $tr/tracing_on > /dev/null
			echo 1 | sudo tee $tr/events/fuse/enable > /dev/null
		fi
		fiojob "$dir" layout write 1m 1 buf --size=64m --runtime=1 > /dev/null
		layers "4K write at queue depth 1, O_DIRECT" FUSE_WRITE fiojob "$dir" write4k randwrite 4k 1 direct --size=64m --runtime=2
		layers "4K read at queue depth 1, O_DIRECT" FUSE_READ fiojob "$dir" read4k randread 4k 1 direct --size=64m --runtime=2
		layers "create of a 100-byte file and its unlink" FUSE_CREATE creates "$dir" 200
		rm -f "$dir/fio.dat"
		if [ "$aging" != 0 ]; then
			age "$dir"
		fi
	fi
	for j in "${jobs[@]}"; do
		read -r name rw bs depth mode <<< "$j"
		[[ $name =~ $only ]] || continue
		for r in $(seq "$reps"); do
			fiojob "$dir" "$name" "$rw" "$bs" "$depth" "$mode" > "$out/$cfg-$name-$r.json"
			printf '%s\t%s\t%s\n' "$cfg" "$name" "$(jq -r "$fioline" "$out/$cfg-$name-$r.json")" >> "$out/fio.tsv"
		done
	done
	rm -f "$dir/fio.dat"
	if [[ meta =~ $only ]]; then
		for _ in $(seq "$reps"); do
			printf '%s\tmeta\t%s\n' "$cfg" "$(metadata "$dir")" >> "$out/meta.tsv"
		done
	fi
	if [ "$cfg" != ext4 ]; then
		stop
	fi
done

if [ -s "$out/fio.tsv" ]; then
	echo
	echo "== fio, median of $reps runs; spread is (max - min) / median"
	printf '%-8s %-18s %10s %7s %9s %10s %7s %10s %10s\n' config job IOPS spread MiB/s "mean µs" spread "p99 µs" "sync p99"
	summary "$out/fio.tsv" | awk -F'\t' '{printf "%-8s %-18s %10.0f %6s%% %9.1f %10.1f %6s%% %10.1f %10.1f\n", $1, $2, $3, $4, $5, $7, $8, $9, $11}'
fi
if [ -s "$out/meta.tsv" ]; then
	echo
	echo "== metadata, median of $reps runs: µs per call over $files files; seconds to untar the source tree ($(tar -tf "$work/src.tar" | wc -l) entries) and sync"
	printf '%-8s %10s %7s %10s %7s %10s %7s %10s %7s\n' config create spread stat spread unlink spread untar spread
	summary "$out/meta.tsv" | awk -F'\t' '{printf "%-8s %10.1f %6s%% %10.1f %6s%% %10.1f %6s%% %10.2f %6s%%\n", $1, $3, $4, $5, $6, $7, $8, $9, $10}'
fi
echo
echo "== every job finished, load $(cut -d' ' -f1-3 /proc/loadavg)"
