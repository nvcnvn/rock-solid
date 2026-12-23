#!/bin/bash
# rwx-bench.sh [--short|--check]: rock-solid against the NFS a Kubernetes RWX volume is usually served
# by, on Linux as root through sudo: the v0.1.0 bar's measurement (docs/benchmarks/rwx-nfs-longhorn.md).
# Started by hand, never by a gate or a schedule.
#   --check  names what is missing or left of a run that was killed, how busy the machine is and the disk room it needs, and measures nothing
#   --short  one round of small runs, NFS against rock-solid, under 15 minutes: near the bar or not, not a result
# SYSTEMS ("nfs rs1 rs3") are measured in turn, REPS (3) times, each round starting with the next one: nfs is knfsd exporting ext4 over NFSv4.2 with
# sync, rs1 rock-solid with one copy on one storage node, rs3 with three copies on three nodes, each with a
# control-plane voter; longhorn, a Longhorn RWX volume of LONGHORN_COPIES (1) copies, needs a k3s with Longhorn
# whose data path is under RS_BENCH_DIR. Every disk is a file on the one drive under
# RS_BENCH_DIR; each node, the NFS server and both clients have a network namespace joined by a bridge in
# another, so no port or interface of the host is touched.
# WORKLOADS ("fio meta pgbench git stall") run on both clients at once: fio sequential 1 MiB buffered and
# random 4K O_DIRECT, reads once with the NFS server's page cache emptied of the file and once full; create,
# stat (of the other client's files) and unlink; a Postgres on each client under pgbench; a git clone and a
# go build. stall kills what serves the data under fio and takes the longest wait a client saw; on rs3 twice a round, a
# machine whose voter leads the control plane and one whose voter does not.
# After the rounds rock-solid runs once more with cpu profiles and trace rings (PROFILE=0 leaves it out; --short
# profiles its one round). A machine busier than MAX_BUSY (0.5) cores before a turn ends the run, exit 3.
#   RS_BENCH_DIR  a directory on the drive under test (default /mnt/rs/bench), DISK_GB (16) per rock-solid disk
#   ON_ROOT=1     lets it be on the file system of /, refused otherwise, as a drive not mounted looks like that
#   RS_BENCH_OUT  where results.jsonl, report.md and the logs stay (default $HOME/rwx-bench/<time>)
#   KEEP_CPUS     cpus nothing of the run uses, for what else the machine serves (default 2)
#   RUNTIME s per fio job and pgbench (20), SIZE MiB of each client's fio file (2048), FILES per client (5000)
{
set -euo pipefail
[ $EUID != 0 ] || { echo "rwx-bench: start it as a user who has sudo, not as root: Postgres refuses to run as root" >&2; exit 2; }
cd "$(dirname "$0")/.."
short='' check=''
case ${1:-} in --short) short=1 ;; --check) check=1 ;; '') ;; *) sed -n '2,/^{/p' "$0" | sed '$d; s/^# \{0,1\}//' >&2 && exit 2 ;; esac
if [ -n "$short" ]; then : "${REPS:=1}" "${RUNTIME:=5}" "${SIZE:=512}" "${FILES:=1000}" "${DISK_GB:=8}" "${STALL_S:=20}"; fi
systems=${SYSTEMS:-nfs rs1 rs3} workloads=${WORKLOADS:-fio meta pgbench git stall}
reps=${REPS:-3} runtime=${RUNTIME:-20} size=${SIZE:-2048} files=${FILES:-5000} disk_gb=${DISK_GB:-16} stall_s=${STALL_S:-40}
data=${RS_BENCH_DIR:-/mnt/rs/bench} out=${RS_BENCH_OUT:-$HOME/rwx-bench/$(date +%Y%m%d-%H%M%S)} nums=$PWD/scripts/rwx-bench.py
for s in $systems; do case $s in nfs | rs1 | rs3 | longhorn) ;; *) echo "rwx-bench: unknown system $s" >&2 && exit 2 ;; esac; done
for w in $workloads; do case $w in fio | meta | pgbench | git | stall) ;; *) echo "rwx-bench: unknown workload $w" >&2 && exit 2 ;; esac; done
has() { [[ " $1 " == *" $2 "* ]]; }
kube() { sudo env KUBECONFIG="${KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}" kubectl "$@"; }
PATH=$PATH:/usr/sbin:/sbin
pgbin=$(find /usr/lib/postgresql/*/bin -name initdb 2>/dev/null | sort -V | tail -1 || true)
pgbin=${pgbin%/initdb}

missing=()
need() { command -v "$1" >/dev/null || missing+=("$1 ($2)"); }
need fio fio; need jq jq; need python3 python3; need go "Go, on PATH"; need curl curl; need ip iproute2; need git git
if has "$systems" nfs || has "$systems" longhorn; then need mount.nfs nfs-common; fi
if has "$systems" nfs; then for t in rpc.nfsd rpc.mountd exportfs nfsdcld; do need $t nfs-kernel-server; done; fi
if has "$systems" longhorn; then need kubectl "k3s with Longhorn"; fi
if has "$workloads" pgbench; then [ -n "$pgbin" ] && [ -x "$pgbin/pgbench" ] || missing+=("initdb, postgres and pgbench (postgresql; or leave pgbench out of WORKLOADS)"); fi
sudo -n true 2>/dev/null || missing+=("sudo without a password")
top=$data
while [ ! -d "$top" ]; do top=$(dirname "$top"); done
part=$(findmnt -no SOURCE --target "$top" | sed 's/\[.*//') fs=$(findmnt -no FSTYPE --target "$top")
drive=$(lsblk -ndo PKNAME "$part" 2>/dev/null | head -1 || true) drive=${drive:-$(basename "$(readlink -f "$part")")}
[ "$fs" = ext4 ] || missing+=("ext4 under $data, found $fs on $part")
! has "$(findmnt -no OPTIONS --target "$top" | tr , ' ')" nobarrier || missing+=("$part mounted without nobarrier: with it an fsync does not reach the drive")
if [ "$(stat -c %d "$top")" = "$(stat -c %d /)" ] && [ "${ON_ROOT:-}" != 1 ]; then
	missing+=("the drive under test mounted: $data is on the file system of / (ON_ROOT=1 measures that one)")
fi
nodes=0
has "$systems" rs1 && nodes=$((nodes + 1))
has "$systems" rs3 && nodes=$((nodes + 3))
room=$((nodes * (disk_gb + 1) + 4 * size / 1024 + 8)) free=$(($(df -Pk "$top" | awk 'END {print $4}') / 1048576))
[ "$free" -gt "$room" ] || missing+=("$room GiB free under $data, found $free")
if has "$systems" nfs && [ -e /proc/fs/nfsd/threads ] && [ "$(sudo cat /proc/fs/nfsd/threads 2>/dev/null || echo 0)" != 0 ]; then
	missing+=("the host's own NFS server stopped: its threads are counted with ours")
fi
# leftovers: the commands that remove what a run left that a kill -9 or a reboot ended, nothing when there is none.
leftovers() {
	local tmp=${TMPDIR:-/tmp} dirs spaces mounts n p
	mapfile -t dirs < <(ls -d "$tmp"/rwx.[0-9]*.* "$data"/rwx.[0-9]*.* 2>/dev/null)
	mapfile -t spaces < <(ip netns list 2>/dev/null | grep -o '^rwx[0-9]*-[a-z0-9]*')
	for n in "${dirs[@]##*/rwx.}" "${spaces[@]#rwx}"; do
		n=${n%%[.-]*}
		! grep -aqs 'rwx-bench[.]sh' "/proc/${n:-none}/cmdline" || { echo "  # wait for the run of process $n, or stop it" && return; }
	done
	if [ ${#spaces[@]} -gt 0 ]; then
		echo "  sudo pkill -QUIT -f 'postgres -D $tmp/rwx[.]'; sleep 2; sudo pkill -KILL -f '$tmp/rwx[.]'; sleep 2"
		mapfile -t mounts < <(awk -v w="$tmp/rwx." 'index($5, w) == 1 {print $5}' /proc/self/mountinfo)
		[ ${#mounts[@]} = 0 ] || echo "  sudo umount -f ${mounts[*]}"
		for n in "${spaces[@]}"; do
			for p in $([[ $n != *-s1 ]] || sudo ip netns pids "$n"); do
				[ "$(ps -o comm= -p "$p")" != sleep ] || echo "  sudo nsenter -t $p -n -m -u rpc.nfsd 0"
			done
		done
		echo "  for n in ${spaces[*]}; do sudo ip netns pids \$n | xargs -r sudo kill -9; sudo ip netns del \$n; done"
	fi
	[ ${#dirs[@]} = 0 ] || echo "  sudo rm -rf --one-file-system ${dirs[*]}"
	if has "$systems" longhorn; then
		for n in $(kube get namespace -o name 2>/dev/null | grep -o 'rwx[0-9]*$'); do echo "  sudo kubectl delete namespace/$n storageclass/$n"; done
	fi
}
left=$(leftovers)
if [ -n "$left" ]; then
	printf 'rwx-bench: an earlier run is not gone; what removes it:\n%s\n' "$left" >&2
	missing+=("nothing left of an earlier run")
fi
if [ ${#missing[@]} -gt 0 ]; then
	printf 'rwx-bench: needs %s\n' "${missing[@]}" >&2
	[ -n "$check" ] || exit 2
fi
# quiet ends the run unless the machine is idle within 2 minutes.
quiet() {
	local seen
	for _ in $(seq 24); do
		if seen=$(python3 "$nums" quiet "$drive" "${MAX_BUSY:-0.5}"); then
			echo "== quiet: $seen" >&2
			return
		fi
	done
	echo "rwx-bench: too busy to measure: $seen (MAX_BUSY=${MAX_BUSY:-0.5} cores)" >&2
	exit 3
}
if [ -n "$check" ]; then
	echo "drive $drive ($fs on $part), $free GiB free, $room needed; $(nproc) cpus, the run would use $(($(nproc) - ${KEEP_CPUS:-2}))"
	! has "$systems" longhorn || echo "longhorn reaches the machine's other work: each cold read empties the whole page cache, and the host gets 10.77.0.253/24 on a link of its own$(ip -4 route show root 10.77.0.0/24 | sed 's/^/; that network is IN USE here: /')"
	quiet
	exit $((${#missing[@]} > 0 ? 2 : 0))
fi
quiet
all=$(nproc)
cpus=0-$((all - 1 - ${KEEP_CPUS:-2}))
taskset -pc "$cpus" $$ >/dev/null

sudo mkdir -p "$data"
work=$(mktemp -d "${TMPDIR:-/tmp}/rwx.$$.XXXXXX")
ddir=$(sudo mktemp -d "$data/rwx.$$.XXXXXX")
sudo chown "$(id -u):$(id -g)" "$ddir"
chmod 755 "$work" "$ddir"
mkdir -p "$out" "$work/pids" "$work/m1" "$work/m2"
ns=rwx$$ results=$out/results.jsonl rs=$work/rock-solid
: >"$results"
m=("$work/m1" "$work/m2")

hub() { sudo nsenter --net=/run/netns/$ns-hub "$@"; }
addr() { case $1 in s*) echo "10.77.0.${1#s}" ;; c*) echo "10.77.0.1${1#c}" ;; esac; }
netns() {
	local n
	sudo ip netns add $ns-hub
	sudo ip -n $ns-hub link set lo up
	sudo ip -n $ns-hub link add br0 type bridge
	sudo ip -n $ns-hub addr add 10.77.0.254/24 dev br0
	sudo ip -n $ns-hub link set br0 up
	for n in s1 s2 s3 c1 c2; do
		sudo ip netns add $ns-$n
		sudo ip -n $ns-$n link set lo up
		sudo ip -n $ns-hub link add p$n type veth peer name eth0 netns $ns-$n
		sudo ip -n $ns-hub link set p$n master br0 up
		sudo ip -n $ns-$n addr add "$(addr $n)/24" dev eth0
		sudo ip -n $ns-$n link set eth0 up
	done
}
# start <name> <namespace> <command...>: a daemon as root in that namespace, its pid in pids/<name>.
start() {
	local name=$1 n=$2
	shift 2
	rm -f "$work/pids/$name"
	sudo setsid bash -c 'echo $$ >"$0" && exec "$@"' "$work/pids/$name" nsenter --net=/run/netns/$ns-"$n" "$@" >>"$out/$name.log" 2>&1 </dev/null &
	disown
	for _ in $(seq 50); do [ -s "$work/pids/$name" ] && return; sleep 0.1; done
}
# end <signal> <names...>: signals the daemons and waits until they are gone.
end() {
	local sig=$1 n p
	shift
	for n in "$@"; do [ ! -s "$work/pids/$n" ] || sudo kill -"$sig" "$(cat "$work/pids/$n")" 2>/dev/null || true; done
	for n in "$@"; do
		[ -s "$work/pids/$n" ] || continue
		p=$(cat "$work/pids/$n")
		for _ in $(seq 100); do sudo kill -0 "$p" 2>/dev/null || break; sleep 0.1; done
		sudo kill -KILL "$p" 2>/dev/null || true
		rm -f "$work/pids/$n"
	done
}
# An umount writes back what a workload cut short left dirty, so an NFS server must still run; one stuck in the kernel
# cannot be killed, so nothing here waits for it past 2 minutes.
unmount() {
	awk -v w="$work/m" 'index($5, w) == 1 {print $5}' /proc/self/mountinfo | sort -r | while read -r d; do
		sudo umount "$d" 2>/dev/null &
		if timeout -s KILL 120 tail -s 0.1 --pid=$! -f /dev/null; then
			wait $! || { echo "rwx-bench: $d was busy: detached" >&2 && sudo umount -f -l "$d"; } || true
		else
			echo "rwx-bench: the unmount of $d does not end: it is left to the kernel" >&2
			sudo umount -f -l "$d" 2>/dev/null || true
		fi
	done
}
abort_fuse() {
	awk -v w="$work/" 'index($5, w) == 1 {i = 7; while ($i != "-") i++; if ($(i + 1) ~ /^fuse/) {split($3, d, ":"); print d[2]}}' /proc/self/mountinfo |
		while read -r c; do echo 1 | sudo tee "/sys/fs/fuse/connections/$c/abort" >/dev/null || true; done
}
sys='' watcher='' nfs_ns=''
cleanup() {
	local rc=$? p left
	# A closed terminal sends a second HUP and takes no more output: neither ends the cleanup early.
	trap '' HUP INT TERM PIPE
	trap - ERR
	set +e
	[ -z "$watcher" ] || kill "$watcher" 2>/dev/null
	# A postgres told to quit removes its shared memory; one killed leaves it.
	for p in $(pgrep -f "^${pgbin:-none}/postgres -D $work/"); do
		kill -QUIT "$p" 2>/dev/null || true
		timeout -s KILL 10 tail -s 0.1 --pid="$p" -f /dev/null || true
	done
	abort_fuse
	# The workloads and daemons of a run cut short, which name its directory.
	mapfile -t left < <(pgrep -f "$work/")
	for p in "${left[@]}"; do sudo kill -KILL "$p" 2>/dev/null || true; done
	# The kill may have come while the stall had the server stopped.
	[ -z "$nfs_ns" ] || [ "$(nfs cat /proc/fs/nfsd/threads)" != 0 ] || nfs_server || true
	# A process killed in the middle of NFS I/O goes once the server answers it, and keeps its mount busy until then.
	for _ in $(seq 600); do [ -n "$(ls -d /proc/none "${left[@]/#//proc/}" 2>/dev/null)" ] || break; sleep 0.1; done
	unmount
	[ -z "$nfs_ns" ] || nfs rpc.nfsd 0 || true
	if has "$systems" longhorn; then
		kube delete namespace $ns --wait=false >/dev/null 2>&1 || true
		kube delete storageclass $ns >/dev/null 2>&1 || true
		sudo ip link del $ns 2>/dev/null || true
	fi
	# shellcheck disable=SC2046 # names of daemons, one word each
	end KILL $(ls "$work/pids")
	for n in s1 s2 s3 c1 c2 hub; do sudo ip netns del $ns-$n 2>/dev/null || true; done
	sudo rm -rf --one-file-system "$ddir" "$work"
	[ ! -d "$out/recorder" ] || sudo chown -R "$(id -u):$(id -g)" "$out/recorder"
	[ ! -e "$out/ended.txt" ] || cat "$out/ended.txt" >&2
	if [ "$rc" != 0 ]; then echo "rwx-bench: stopped (exit $rc) before the end; what it measured and the logs are in $out" >&2; fi
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM PIPE
trap 'echo "rwx-bench: line $LINENO: $BASH_COMMAND failed" >&2' ERR

# gone: whether a daemon ended by itself. A row measured without it would count as a good one. Its name and the end of its log
# are the last the cleanup prints, below what the workloads say of their failed I/O.
gone() {
	local f p now log
	for f in "$work"/pids/*; do
		p='' now=''
		{ read -r p <"$f"; } 2>/dev/null || continue
		[ ! -e "/proc/$p" ] || continue
		# kill_rs takes the file away before it kills.
		{ read -r now <"$f"; } 2>/dev/null || true
		[ "$now" = "$p" ] || continue
		log=$out/${f##*/}.log
		[ -e "$log" ] || log=$out/nfs.log
		{
			tail -n 8 "$log"
			echo "rwx-bench: $sys, round $round: the daemon ${f##*/} ended by itself, so nothing of this turn counts; above, the end of its log"
		} >"$out/ended.txt"
		return
	done
	return 1
}
# watch ends the run within a second of a daemon's end. A workload may then wait in the kernel for good, so its mounts are aborted.
watch() {
	while sleep 1 && kill -0 $$ 2>/dev/null; do
		! gone || { abort_fuse; kill -TERM $$; return; }
	done
}

# rock-solid, $1 its number of copies: voter k and storage node 3+k are killed together, as one machine.
copies() { case $1 in rs1) echo 1 ;; rs3) echo 3 ;; esac; }
rs_addrs() {
	local k
	ctl='' storage=''
	for k in $(seq "$(copies "$1")"); do ctl+=,$k=$(addr s$k):7000 storage+=,$((3 + k))=$(addr s$k):7100; done
	ctl=${ctl#,} storage=${storage#,}
}
start_node() {
	local k=$2 d=$ddir/$1
	start ctl-$k s$k "$rs" ctl -node $k -admin "$(addr s$k):7090" -voters "$ctl" -disk "$d/ctl-$k" ${3:+-format -disk-bytes $((512 << 20)) -max-replay-bytes $((64 << 20))} -recorder "$out/recorder/$1/ctl-$k"
	start storage-$k s$k "$rs" node -node $((3 + k)) -admin "$(addr s$k):7190" -ctl "$ctl" -listen "$(addr s$k):7100" -peers "$storage" -device "$d/dev-$k" -recorder "$out/recorder/$1/storage-$k"
}
start_clients() {
	local i d
	for i in 1 2; do
		start client-$i c$i "$rs" node -node $((9 + i)) -admin "$(addr c$i):7190" -role client -ctl "$ctl" -listen "$(addr c$i):7100" -peers "$storage" -mount "1:${m[i - 1]}" -recorder "$out/recorder/$sys/client-$i"
	done
	for d in "${m[@]}"; do
		for _ in $(seq 90); do mountpoint -q "$d" && break; sleep 1; done
		mountpoint -q "$d" || { tail -5 "$out"/client-*.log "$out"/storage-*.log >&2; echo "rwx-bench: $sys: $d never came up" >&2; exit 1; }
	done
}
rs_healthy() {
	local nodes='' k n rc
	n=$(copies "$1")
	for k in $(seq "$n"); do nodes+=,$(addr s$k):7090,$(addr s$k):7190; done
	for _ in $(seq 150); do
		rc=0
		hub "$rs" status -nodes "${nodes#,}" -kubectl none >"$out/status-$1.txt" 2>&1 || rc=$?
		# A pool of one copy is a warning of its own.
		[ $rc -gt $((n == 1)) ] || return 0
		sleep 2
	done
	cat "$out/status-$1.txt" >&2
	echo "rwx-bench: $1 is not healthy after 5 minutes" >&2
	exit 1
}
make_rs() {
	local n k
	n=$(copies "$1")
	mkdir "$ddir/$1"
	rs_addrs "$1"
	for k in $(seq "$n"); do
		# Written, not fallocated: ext4 would convert an unwritten extent inside the store's fdatasync.
		dd if=/dev/zero of="$ddir/$1/dev-$k" bs=16M count=$((disk_gb * 64)) oflag=direct status=none
	done
	for k in $(seq "$n"); do start_node "$1" "$k" format; done
	for _ in $(seq 120); do hub "$rs" pool 1 -ctl "$ctl" -replicas "$n" -min-live $((n / 2 + 1)) -failure-domain disk -pg-count 8 -timeout 5s >>"$out/setup.log" 2>&1 && break; sleep 1; done
	hub "$rs" volume create -pool 1 -size $((64 << 30)) -ctl "$ctl" -peers "$storage" -timeout 90s >>"$out/setup.log" 2>&1 ||
		{ tail -5 "$out/setup.log" >&2; echo "rwx-bench: $1: no volume" >&2; exit 1; }
	start_clients
	sudo chmod 777 "${m[0]}"
	down_rs "$1"
}
up_rs() {
	local k
	rs_addrs "$1"
	for k in $(seq "$(copies "$1")"); do start_node "$1" "$k"; done
	start_clients
	rs_healthy "$1"
}
down_rs() {
	unmount
	end TERM client-1 client-2 storage-{1..3} ctl-{1..3}
}
# leader: the voter that leads the control plane, whose facts alone hold a leader's state.
leader() {
	local k
	for _ in $(seq 50); do
		for k in $(seq "$(copies "$1")"); do
			! hub curl -sf -m 5 "http://$(addr s$k):7090/facts" | jq -e '.leader != null' >/dev/null || { echo $k && return; }
		done
		sleep 0.2
	done
	echo "rwx-bench: $1: no voter leads the control plane" >&2
	return 1
}
# aim_rs <system> <victim>: the node to kill. The one that does not lead is the next after the leader.
aim_rs() {
	dead=$(leader "$1")
	case $2 in
	leader) killed="the storage node whose voter leads the control plane, kill -9, stays dead" ;;
	follower) killed="a storage node whose voter does not lead, kill -9, stays dead" dead=$((dead % $(copies "$1") + 1)) ;;
	only) killed="the storage node and its voter, kill -9, started again at once" ;;
	esac
}
# With three copies the node stays dead; with one it is started again at once, as nothing else has the data.
kill_rs() {
	local p
	p=$(cat "$work"/pids/{storage,ctl}-"$dead")
	rm "$work"/pids/{storage,ctl}-"$dead"
	# shellcheck disable=SC2086 # two pids
	sudo kill -KILL $p
	[ "$1" != rs1 ] || start_node "$1" "$dead"
}
mend_rs() { [ "$1" = rs1 ] || start_node "$1" "$dead"; rs_healthy "$1"; }

# knfsd: the server's own mount namespace holds its state and nfsd's control files, which are per network namespace.
nfs() { sudo nsenter -t "$nfs_ns" -n -m -u "$@"; }
nfs_server() {
	nfs rpc.nfsd -N 3 -V 4.2 16
	for p in $(pgrep -x nfsd); do sudo taskset -pc "$cpus" "$p" >/dev/null; done
}
make_nfs() { sudo modprobe nfsd && mkdir "$ddir/nfs" && chmod 777 "$ddir/nfs"; }
up_nfs() {
	local i p
	start nfs-ns s1 unshare --mount --uts sleep infinity
	p=$(cat "$work/pids/nfs-ns")
	# Until unshare has run sleep, what is mounted there is mounted on the host too.
	for _ in $(seq 100); do
		[ "$(cat "/proc/$p/comm")" != sleep ] || [ "$(sudo readlink "/proc/$p/ns/mnt")" = "$(readlink /proc/self/ns/mnt)" ] || { nfs_ns=$p && break; }
		sleep 0.1
	done
	[ -n "$nfs_ns" ] || { echo "rwx-bench: the NFS server got no namespaces of its own" >&2; exit 1; }
	nfs sh -ec 'hostname rwx-nfs
		mount -t tmpfs tmpfs /var/lib/nfs
		cd /var/lib/nfs && mkdir rpc_pipefs v4recovery nfsdcld && touch etab rmtab
		mount -t rpc_pipefs rpc_pipefs rpc_pipefs
		mount -t nfsd nfsd /proc/fs/nfsd'
	sudo setsid nsenter -t "$nfs_ns" -n -m -u sh -c 'echo $$ >"$0"; exec nfsdcld -F -p /var/lib/nfs/rpc_pipefs -s /var/lib/nfs/nfsdcld' "$work/pids/nfsdcld" >>"$out/nfs.log" 2>&1 </dev/null &
	sudo setsid nsenter -t "$nfs_ns" -n -m -u sh -c 'echo $$ >"$0"; exec rpc.mountd -F -N 3' "$work/pids/mountd" >>"$out/nfs.log" 2>&1 </dev/null &
	sleep 1
	nfs exportfs -o rw,sync,no_subtree_check,no_root_squash,fsid=7001 "*:$ddir/nfs"
	nfs_server
	for i in 1 2; do nfs_mount $i "$(addr s1):$ddir/nfs" 4.2; done
}
# nfs_mount <client> <export> <version>: the host name of its own keeps the server from taking both clients for one.
nfs_mount() {
	sudo nsenter --net=/run/netns/$ns-c"$1" unshare --uts sh -ec 'hostname "$0"; exec mount -t nfs -o "vers=$1,hard" "$2" "$3"' "rwx-c$1" "$3" "$2" "${m[$1 - 1]}"
}
down_nfs() {
	unmount
	nfs rpc.nfsd 0
	nfs exportfs -ua
	nfs_ns=
	end TERM mountd nfsdcld nfs-ns
}
aim_nfs() { killed="the NFS server, stopped in order and started again at once"; }
kill_nfs() { nfs rpc.nfsd 0 && nfs_server; }
mend_nfs() { :; }

# Longhorn: its RWX volume is an NFS export of a share-manager pod behind a service address, which each client mounts
# as kubelet would; a pod that only holds the claim keeps it attached. The clients reach the service through a link to
# the host, for which k3s forwards.
make_longhorn() {
	kube apply -f - >>"$out/longhorn.log" <<END
apiVersion: v1
kind: Namespace
metadata: {name: $ns}
---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata: {name: $ns}
provisioner: driver.longhorn.io
parameters: {numberOfReplicas: "${LONGHORN_COPIES:-1}", staleReplicaTimeout: "30", fsType: ext4}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: bench, namespace: $ns}
spec: {accessModes: [ReadWriteMany], storageClassName: $ns, resources: {requests: {storage: $((4 * size / 1024 + 8))Gi}}}
END
	sudo ip -n $ns-hub link add phost type veth peer name $ns netns 1
	sudo ip -n $ns-hub link set phost master br0 up
	sudo ip addr add 10.77.0.253/24 dev $ns
	sudo ip link set $ns up
	for n in c1 c2; do sudo ip -n $ns-$n route add default via 10.77.0.253; done
}
up_longhorn() {
	local share i
	kube apply -f - >>"$out/longhorn.log" <<END
apiVersion: v1
kind: Pod
metadata: {name: hold, namespace: $ns}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: hold, image: "rancher/mirrored-pause:3.6", volumeMounts: [{name: v, mountPath: /v}]}]
  volumes: [{name: v, persistentVolumeClaim: {claimName: bench}}]
END
	kube -n $ns wait --for=condition=Ready pod/hold --timeout=10m >>"$out/longhorn.log"
	pv=$(kube -n $ns get pvc bench -o "jsonpath={.spec.volumeName}")
	share=$(kube -n longhorn-system get volumes.longhorn.io "$pv" -o "jsonpath={.status.shareEndpoint}")
	share=${share#nfs://}
	for i in 1 2; do nfs_mount $i "${share%%/*}:/${share#*/}" 4.1; done
	sudo chmod 777 "${m[0]}"
}
down_longhorn() {
	unmount
	kube -n $ns delete pod hold --wait >>"$out/longhorn.log"
	kube -n longhorn-system wait --for=jsonpath='{.status.state}'=detached "volumes.longhorn.io/$pv" --timeout=5m >>"$out/longhorn.log"
}
aim_longhorn() { killed="the share-manager pod, deleted by force"; }
kill_longhorn() {
	kube -n longhorn-system delete pod "share-manager-$pv" --force --grace-period=0 >>"$out/longhorn.log" 2>&1
}
mend_longhorn() { :; }

# evict <file>: a client's file leaves the server's page cache; rock-solid's storage nodes keep none. Longhorn's
# server has its own mount of the volume, so there the machine's whole page cache goes.
evict() {
	case $sys in
	nfs) dd of="$ddir/nfs/${1##*/m?/}" oflag=nocache conv=notrunc,fdatasync count=0 status=none ;;
	longhorn) sync -f "$1" && echo 1 | sudo tee /proc/sys/vm/drop_caches >/dev/null ;;
	esac
}
# warm <file>: a client's file is read into the server's page cache.
warm() {
	case $sys in
	nfs) cat "$ddir/nfs/${1##*/m?/}" >/dev/null ;;
	longhorn) dd if="$1" of=/dev/null bs=1M iflag=direct status=none ;;
	esac
}

# both <function> [arguments]: runs it for client 1 and 2 at once, and fails when either does.
both() {
	local a b rc=0
	"$1" 1 "${@:2}" & a=$!
	"$1" 2 "${@:2}" & b=$!
	wait $a || rc=$?
	wait $b || rc=$?
	return $rc
}
daemons() { for p in "$work"/pids/{client,storage,ctl}-*; do [ ! -e "$p" ] || basename "$p"; done; }
admin() { case $1 in client-*) echo "$(addr c"${1#*-}"):7190" ;; storage-*) echo "$(addr s"${1#*-}"):7190" ;; ctl-*) echo "$(addr s"${1#*-}"):7090" ;; esac; }
snap() {
	local n args=()
	for n in $(daemons); do
		args+=("$n=$(cat "$work/pids/$n")")
		[[ $n != client-* ]] || args+=("@$n=$(admin "$n")")
	done
	hub python3 "$nums" snap "${1##*/}" "$1" "$drive" "$(IFS=, && echo "${m[*]}")" "${args[@]}"
}
# measure <workload> <seconds to profile> <function> [arguments]: one row of the results; the function leaves its
# result in $cur/result.json.
measure() {
	local w=$1 secs=$2 n t0=$SECONDS jobs=() prof=()
	shift 2
	cur=$work/cur
	sudo rm -rf "$cur"
	mkdir "$cur"
	sync -f "$ddir"
	snap "$cur/before"
	if [ -n "$profiling" ] && [[ $sys == rs* ]]; then
		mkdir "$cur/prof"
		for n in $(daemons); do
			hub curl -sf -o "$cur/prof/$n.pprof" "http://$(admin "$n")/debug/pprof/profile?seconds=$secs" & jobs+=($!)
		done
		prof=("$cur/prof" "$rs")
	fi
	"$@"
	snap "$cur/after"
	[ ${#prof[@]} = 0 ] || for n in $(daemons); do hub curl -sf -o "$cur/prof/$n.rings" "http://$(admin "$n")/rings" || true; done
	for n in "${jobs[@]}"; do wait "$n" || echo "rwx-bench: $sys $w: a profile is missing" >&2; done
	python3 "$nums" row "$sys" "$round" "$w" "$cur/result.json" "$cur/before" "$cur/after" "${prof[@]}" >>"$results"
	echo "   $sys $w: $(tail -1 "$results" | jq -r '"\(.value * 10 | round / 10) \(.unit)"') in $((SECONDS - t0)) s"
}

fio_client() {
	local i=$1
	shift
	fio --name=rwx --filename="${m[i - 1]}/fio-$i" --size="${size}m" --output-format=json --output="$cur/fio-$i.json" "$@"
}
fiojob() {
	local unit=$1
	shift
	both fio_client "$@"
	python3 "$nums" fio "$unit" "$cur"/fio-{1,2}.json >"$cur/result.json"
}
run_fio() {
	local c d cache rt=--runtime=$runtime
	measure seqwrite-1m "$runtime" fiojob MiB/s --rw=write --bs=1m --ioengine=psync --end_fsync=1
	for c in "seqread-1m MiB/s --rw=read --bs=1m --ioengine=psync" \
		"randread-4k-qd1 IOPS --rw=randread --bs=4k --direct=1 --ioengine=psync" \
		"randread-4k-qd32 IOPS --rw=randread --bs=4k --direct=1 --ioengine=io_uring --iodepth=32"; do
		read -ra c <<<"$c"
		for cache in evict warm; do
			for d in 1 2; do $cache "${m[d - 1]}/fio-$d"; done
			# No time_based: a cold read never comes back to a block it has read.
			measure "${c[0]}-${cache/evict/cold}" "$runtime" fiojob "${c[@]:1}" "$rt"
		done
	done
	measure randwrite-4k-qd1 "$runtime" fiojob IOPS --rw=randwrite --bs=4k --direct=1 --ioengine=psync "$rt" --time_based
	measure randwrite-4k-qd32 "$runtime" fiojob IOPS --rw=randwrite --bs=4k --direct=1 --ioengine=io_uring --iodepth=32 "$rt" --time_based
	rm -f "${m[0]}"/fio-{1,2}
}

meta_client() {
	local d=$1
	[ "$2" != stat ] || d=$((3 - $1))
	python3 "$nums" meta "$2" "${m[$1 - 1]}/meta-$d" "$files" >"$cur/ns-$1"
}
metajob() { both meta_client "$1" && python3 "$nums" calls "$files" "$cur"/ns-{1,2} >"$cur/result.json"; }
run_meta() { for c in create stat unlink; do measure $c 4 metajob $c; done; }

pg_start() {
	local d=${m[$1 - 1]}/pg$1
	mkdir -p "$work/pg$1"
	mkdir "$d"
	"$pgbin/initdb" -D "$d" -A trust -U bench >"$out/pg$1.log" 2>&1
	printf "listen_addresses = ''\nunix_socket_directories = '%s'\n" "$work/pg$1" >>"$d/postgresql.conf"
	"$pgbin/pg_ctl" -D "$d" -l "$out/pg$1.log" -w -t 120 start >/dev/null
	"$pgbin/pgbench" -h "$work/pg$1" -U bench -i -q -s 10 postgres >>"$out/pg$1.log" 2>&1
}
pg_run() { "$pgbin/pgbench" -h "$work/pg$1" -U bench -n -c 8 -j 2 -T "$runtime" postgres >"$cur/pgbench-$1" 2>>"$out/pg$1.log"; }
pg_stop() { "$pgbin/pg_ctl" -D "${m[$1 - 1]}/pg$1" -w -t 120 -m fast stop >/dev/null && rm -rf "${m[$1 - 1]}/pg$1"; }
pgjob() { both pg_run && python3 "$nums" pgbench "$cur"/pgbench-{1,2} >"$cur/result.json"; }
run_pgbench() {
	both pg_start
	measure pgbench "$runtime" pgjob
	both pg_stop
}

# timed <file> <command...>: the seconds the command took.
timed() {
	local t=$EPOCHREALTIME f=$1
	shift
	"$@" || return
	echo "$t $EPOCHREALTIME" | awk '{print $2 - $1}' >"$f"
}
git_clone() { timed "$cur/s-$1" git -c advice.detachedHead=false clone -q "file://$work/src.git" "${m[$1 - 1]}/git$1"; }
# Its cache, its temporary files and its output are on the volume; only the modules it downloaded are not.
go_build() {
	local d=${m[$1 - 1]}/git$1
	mkdir "$d/.cache" "$d/.tmp"
	(cd "$d" && GOFLAGS=-buildvcs=false GOCACHE=$d/.cache GOTMPDIR=$d/.tmp timed "$cur/s-$1" go build -p 2 -o "$d/built" ./tools/fuselayers)
}
gitjob() { both "$1" && python3 "$nums" seconds "$2" "$cur"/s-{1,2} >"$cur/result.json"; }
git_rm() { rm -rf "${m[$1 - 1]}/git$1"; }
run_git() {
	[ -d "$work/src.git" ] || git clone -q --bare . "$work/src.git"
	measure git-clone 8 gitjob git_clone $((2 * $(git ls-files | wc -l)))
	measure go-build 8 gitjob go_build 2
	both git_rm
}

# stall: 4K reads and durable writes of one client each, one at a time, so its longest wait is what it saw of the
# kill, 5 s in. fio waits for an I/O that outlasts its runtime.
stall_client() {
	timeout -k 5 $((stall_s + 400)) fio --name=stall --filename="${m[$1 - 1]}/stall-$1" --size=256m --rw=randrw --bs=4k --direct=1 --ioengine=psync --runtime="$stall_s" --time_based \
		--write_lat_log="$cur/stall-$1" --log_unix_epoch=1 --output-format=json --output="$cur/stall-$1.json"
}
run_stall() {
	local i victim=only
	[ "$sys" != rs3 ] || victim="leader follower"
	for i in 1 2; do fio --name=lay --filename="${m[i - 1]}/stall-$i" --size=256m --rw=write --bs=1m --end_fsync=1 --output=/dev/null; done
	for victim in $victim; do stall "$victim"; done
	rm -f "${m[0]}"/stall-{1,2}
}
stall() {
	local at pid t0=$SECONDS
	cur=$work/cur dead=0
	sudo rm -rf "$cur"
	mkdir "$cur"
	both stall_client & pid=$!
	sleep 5
	"aim_${sys%%[13]*}" "$sys" "$1"
	at=$(date +%s%3N)
	"kill_${sys%%[13]*}" "$sys"
	wait $pid || { echo "rwx-bench: $sys: an I/O failed or never came back after the kill" >&2; tail -3 "$cur"/stall-*.json >&2; exit 1; }
	python3 "$nums" gap "$at" "$cur"/stall-{1,2}_clat.*.log | jq -c --arg s "$sys" --arg r "$round" --arg k "$killed" --argjson n "$dead" --argjson at "$at" \
		'. + {system: $s, round: $r, workload: "stall", killed: $k, node: $n, at_ms: $at}' >>"$results"
	echo "   $sys stall: $(tail -1 "$results" | jq .stall_ms) ms, killed $killed, in $((SECONDS - t0)) s"
	"mend_${sys%%[13]*}" "$sys"
}

# first_create: each client creates and removes a file, so the wait for the last turn's sessions to end, which a user
# meets after a full restart, is a row of its own and not in the first workload.
first_create() { timed "$work/first-$1" sh -ec 'echo x >"$0" && rm "$0"' "${m[$1 - 1]}/first-$1"; }

turn() {
	sys=$1 round=$2
	quiet
	echo "== round $round: $sys, $SECONDS s in"
	"up_${sys%%[13]*}" "$sys"
	watch & watcher=$!
	disown
	both first_create
	sort -n "$work"/first-{1,2} | tail -1 | jq -c --arg s "$sys" --arg r "$round" '{system: $s, round: $r, workload: "first-create", seconds: .}' >>"$results"
	echo "   $sys first create: $(tail -1 "$results" | jq .seconds) s"
	for w in $workloads; do
		# A profiled stall would time nothing new.
		[ "$round/$w" = profile/stall ] || "run_$w"
	done
	kill "$watcher"
	watcher=
	! gone || exit 1
	"down_${sys%%[13]*}" "$sys"
	sys=
}

CGO_ENABLED=0 go build -o "$rs" ./cmd/rock-solid
if has "$workloads" git; then go build -o /dev/null ./tools/fuselayers; fi
{
	echo "# rwx-bench${short:+ --short (NOT A RESULT)}, $(date -u +%F), $(git describe --always --dirty)"
	echo
	echo "$all cpus ($cpus used) of $(sed -n 's/^model name.*: //p' /proc/cpuinfo | head -1), Linux $(uname -r), governor $(cat /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor 2>/dev/null || echo unknown), drive $drive $(lsblk -dno MODEL "/dev/$drive" 2>/dev/null)."
	if [ "$(cat "/sys/block/$drive/queue/write_cache" 2>/dev/null)" = "write through" ]; then
		echo "The drive says it keeps no write in a volatile cache, so the kernel sends it no flush: a drive that needs them slows every system's durable writes."
	fi
	[ -e "/sys/block/$drive/device" ] || echo "$drive is no drive but made of some: it counts no flushes."
	echo "fio jobs and pgbench of $runtime s, a file of $size MiB, $files files and 8 pgbench connections a client."
	cat <<END

Not equal, and in whose favour:

- Copies: nfs and rs1 keep one, rs3 three. All three are on the one drive, which a cluster would spread over three: rs3 pays each write and flush three times in one queue, and its three nodes share the cpus with the clients.
- Memory: the NFS server caches files in its page cache, rock-solid's storage nodes keep none. A warm read is NFS from memory, a cold one from the drive. pgbench, git-clone and go-build read there from that memory too, and count.
- Disks: rock-solid's are files on the drive's ext4, NFS exports a directory of that ext4: rock-solid pays for both its own log and the ext4 under it.
- Durability: NFS (a sync export) and rock-solid flush the drive for each fsync and O_DIRECT write. Longhorn's iSCSI target answers a flush without one, so on a drive with a volatile cache its durable writes skip what the others pay.
- Network: all on one machine over virtual links, no wire. A real network adds its round trip to each of NFS's RPCs, and to rock-solid's messages, which go to the copies side by side; a FUSE request never leaves the client.
- Failure: NFS is stopped in order, not killed, and NFS and rs1 are started again at once, the best their users can hope for: a dead machine stalls them until it is back. rs3's node stays dead.
- Cpus: only the run's processes keep to $cpus; the kernel's own workers (the NFS client's, ext4's journal, writeback) use any, slightly in NFS's favour.

Equal: the drive, both clients and the data. rock-solid's flight recorder is on, as by default; it writes to the output directory.
END
	echo
} >"$out/head.md"
netns
echo "== setting up: $systems"
for sys in $systems; do "make_${sys%%[13]*}" "$sys"; done
sys=
profiling=$short
read -ra order <<<"$systems"
for round in $(seq "$reps"); do
	for s in "${order[@]}"; do turn "$s" "$round"; done
	order=("${order[@]:1}" "${order[0]}")
done
if [ -z "$short" ] && [ "${PROFILE:-1}" != 0 ]; then
	profiling=1
	for s in $systems; do [[ $s != rs* ]] || turn "$s" profile; done
fi
{ cat "$out/head.md" && python3 "$nums" report "$results"; } | tee "$out/report.md"
echo "== done in $((SECONDS / 60)) min $((SECONDS % 60)) s; kept in $out"
exit
}
