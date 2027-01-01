#!/bin/bash
# soak.sh [--forever]: the soak cluster, on Linux as root through sudo. One `rock-solid ctl` and three
# storage nodes over file-backed disks, and two client nodes each mounting volume 1 through FUSE
# with a descriptor holder of its own, every daemon in a network namespace of its own joined by a
# bridge in a hub namespace, so a partition touches no host interface. On both mounts at once: fsx
# on a file of its own, fsstress in a directory of its own whose tree must then read the same from
# the other mount, and an appender adding lines to one shared file under a lock, every line it saw
# acknowledged checked to be there once, and a SQLite writer in rollback-journal mode committing to one
# shared database, every commit it saw succeed checked there once after each heal and at the end, a
# counter bumped in the same transactions equal to the row count. A nemesis seeded by RS_SOAK_SEED (default the time, logged)
# picks one fault at a time: `kill -9` of a storage node then a restart, `kill -9` of a client
# daemon whose successor must adopt its mount, SIGSTOP of a daemon past its lease, or a node cut
# off; each healed fault must leave `rock-solid status` healthy within RS_SOAK_HEAL seconds (300),
# 600 more while flap damping holds a node down.
# RS_SOAK_FAULTS lists the kinds drawn from (default all: kill-storage kill-client stop-storage
# stop-client stop-ctl partition-storage partition-client), to leave out one whose bug is open.
#
# A workload failure, a daemon exiting unasked, a workload silent for RS_SOAK_HANG seconds (300) or a
# failed check stops the run: it keeps the operator's views (status, facts, explain, a support
# bundle), the daemons' goroutines and logs with the whole run directory as $base/kept.<time>,
# prints a summary and exits 1. Otherwise the nemesis runs RS_SOAK_MINUTES (60), the workloads
# stop, the checks run once more and the run directory is removed.
#
# The build is `go build` of RS_SOAK_TREE (default this checkout). --forever fetches origin's main
# every RS_SOAK_HOURS (6) into $base/src and soaks it that long with that commit's own soak.sh,
# skipping a commit that failed once. `touch $base/stop` ends a run at its next check, as a passing one ends, and ends --forever.
# fsx and fsstress come from xfstests in $RS_POSIX_SRC, built by `scripts/posix.sh fsx`.
# Everything lives under RS_SOAK_BASE (default $HOME/soak); runs under two bases share a host.
set -euo pipefail
self=$(realpath "$0")
cd "$(dirname "$self")/.."
base=${RS_SOAK_BASE:-$HOME/soak}
src=${RS_POSIX_SRC:-$HOME/.cache/rock-solid/posix}
mkdir -p "$base"
# roomy refuses to start a run with under RS_SOAK_FREE_GB (30) free: a run's disks take about
# 12 GB, and a full disk ended the soak with its last failure unkept.
roomy() {
	local free
	free=$(($(df --output=avail -k "$base" | tail -1) >> 20))
	[ "$free" -ge "${RS_SOAK_FREE_GB:-30}" ] || { echo "soak.sh: $free GB free in $base, under RS_SOAK_FREE_GB (${RS_SOAK_FREE_GB:-30})" >&2; return 1; }
}
# prune drops the disks of all but the newest RS_SOAK_KEEP (3) kept runs; an older one keeps its
# logs and views. --forever prunes too, as a build's own soak.sh may not.
prune() { ls -d "$base"/kept.* 2>/dev/null | head -n -"${RS_SOAK_KEEP:-3}" | while read -r k; do rm -f "$k"/dev-* "$k/ctl-disk"; done || true; }

if [ "${1:-}" = --forever ]; then
	exec 8>"$base/forever.lock"
	flock -n 8 || { echo "soak.sh: another --forever runs in $base" >&2; exit 1; }
	while [ ! -e "$base/stop" ]; do
		git fetch -q origin main
		sha=$(git rev-parse FETCH_HEAD)
		if [ -e "$base/failed-$sha" ]; then
			sleep 600
			continue
		fi
		roomy || exit 1
		rm -rf "$base/src" && mkdir "$base/src"
		git archive "$sha" | tar -x -C "$base/src"
		echo "soak.sh: soaking $sha for ${RS_SOAK_HOURS:-6} h"
		RS_SOAK_TREE=$base/src RS_SOAK_BUILD=${sha:0:8} RS_SOAK_MINUTES=$((${RS_SOAK_HOURS:-6} * 60)) "$base/src/scripts/soak.sh" || touch "$base/failed-$sha"
		prune
	done
	exit 0
fi

exec 9>"$base/run.lock"
flock -n 9 || { echo "soak.sh: another run uses $base" >&2; exit 1; }
roomy || exit 1
tree=${RS_SOAK_TREE:-$PWD}
minutes=${RS_SOAK_MINUTES:-60}
seed=${RS_SOAK_SEED:-$(date +%s)}
heal=${RS_SOAK_HEAL:-300}
hang=${RS_SOAK_HANG:-300}
fsx=$src/xfstests/ltp/fsx
fsstress=$src/xfstests/ltp/fsstress
sqlpy=$(dirname "$self")/sqlite.py
[ -x "$fsx" ] && [ -x "$fsstress" ] || { echo "soak.sh: no fsx or fsstress in $src: run scripts/posix.sh fsx first" >&2; exit 2; }

work=$base/run.$(date +%Y%m%d-%H%M%S)
mkdir -p "$work"/{pids,cmd,down,wl}
chmod 755 "$work"
# Named from the base's path, so runs in two bases share a host.
ns=rs-$(realpath "$base" | cksum | cut -d' ' -f1)
# Every address is inside the namespaces, so the port only has to be the same on every run.
port=$((20000 + $(printf soak | cksum | cut -d' ' -f1) % 20000))
addr() { echo "10.77.0.$1"; }
ctl="1=$(addr 1):$port"
storage="2=$(addr 2):$port,3=$(addr 3):$port,4=$(addr 4):$port"
nodes="1 2 3 4 10 11"
admins=$(for n in $nodes; do printf '%s:%d,' "$(addr "$n")" $((port + 100)); done)
admins=${admins%,}
rs=$work/rock-solid
log() { echo "$(date -u '+%F %T') $*" | tee -a "$work/soak.log"; }
hub() { sudo nsenter --net=/run/netns/$ns-hub "$@"; }
fail() { echo "$(date -u '+%F %T') $*" >>"$work/failed"; }

netns() {
	sudo ip netns add $ns-hub
	sudo ip -n $ns-hub link set lo up
	sudo ip -n $ns-hub link add br0 type bridge
	sudo ip -n $ns-hub addr add 10.77.0.254/24 dev br0
	sudo ip -n $ns-hub link set br0 up
	for n in $nodes; do
		sudo ip netns add $ns-$n
		sudo ip -n $ns-$n link set lo up
		sudo ip -n $ns-hub link add p$n type veth peer name eth0 netns $ns-$n
		sudo ip -n $ns-hub link set p$n master br0 up
		sudo ip -n $ns-$n addr add "$(addr "$n")/24" dev eth0
		sudo ip -n $ns-$n link set eth0 up
	done
}

# start runs daemon $1 in node $2's namespace (none: the host's), as root, its command saved for restarts.
start() {
	local name=$1 n=$2
	shift 2
	printf '%q ' "$@" >"$work/cmd/$name"
	echo "$n" >"$work/cmd/$name.ns"
	restart "$name"
}
restart() {
	local name=$1 n enter=()
	n=$(cat "$work/cmd/$name.ns")
	[ "$n" = none ] || enter=(nsenter --net=/run/netns/$ns-$n)
	echo "== soak.sh: started at $(date -u '+%F %T')" >>"$work/$name.log"
	# shellcheck disable=SC2046 # the saved command is quoted by printf %q
	eval "set -- $(cat "$work/cmd/$name")"
	sudo setsid bash -c 'echo $$ >"$0" && exec "$@"' "$work/pids/$name" "${enter[@]}" "$@" >>"$work/$name.log" 2>&1 </dev/null &
	for _ in $(seq 50); do [ -s "$work/pids/$name" ] && return; sleep 0.1; done
}
pid() { cat "$work/pids/$1"; }
alive() { sudo kill -0 "$(pid "$1")" 2>/dev/null; }
signal() { for p in "$work"/pids/*; do sudo kill -"$1" "$(cat "$p")" 2>/dev/null || true; done; }
# procs prints each daemon's state (T: stopped), so a stopped daemon is told apart from an unreachable one.
procs() { for p in "$work"/pids/*; do echo "${p##*/} $(ps -o pid=,stat=,comm= -p "$(cat "$p")" 2>/dev/null || echo "$(cat "$p") gone")"; done; }
status() { hub "$rs" status -nodes "$admins" -kubectl none "$@"; }

# fuse_waits prints each FUSE connection's requests the daemon has yet to answer, and every process
# waiting on one or naming the run in its command: its command, state and wait channel, system call
# (number and arguments, or "running"), open files under the run and kernel stack, which name the
# request and the file of a call that hangs, or show a workload that hangs outside FUSE.
fuse_waits() {
	sudo sh -c 'for c in /sys/fs/fuse/connections/*; do echo "connection ${c##*/}: $(cat $c/waiting) waiting"; done
		for p in /proc/[0-9]*; do
			grep -q fuse $p/stack 2>/dev/null || tr "\0" " " <$p/cmdline 2>/dev/null | grep -q "$0" || continue
			echo "== ${p#/proc/} $(tr "\0" " " <$p/cmdline)"
			echo "state $(cut -d" " -f3 $p/stat) wchan $(cat $p/wchan) ppid $(cut -d" " -f4 $p/stat)"
			cat $p/syscall
			ls -l $p/fd 2>/dev/null | grep "$0"
			cat $p/stack
		done' "$work"
}
# keep saves what explains a failure: the operator's views, a support bundle, every daemon's
# goroutines (SIGQUIT prints them to its log as it ends) and the logs.
keep() {
	local k=$work/kept-views n
	mkdir -p "$k"
	procs >"$k/procs.txt" 2>&1 || true
	fuse_waits >"$k/fuse-waits.txt" 2>&1 || true
	status >"$k/status.txt" 2>&1 || true
	status -o json >"$k/status.json" 2>&1 || true
	hub "$rs" facts --diff -nodes "$admins" -kubectl none >"$k/facts-diff.txt" 2>&1 || true
	for n in $nodes; do
		hub "$rs" facts "$(addr "$n"):$((port + 100))" >"$k/facts-$n.json" 2>&1 || true
		hub "$rs" explain node "$n" -nodes "$admins" -kubectl none >"$k/explain-node-$n.txt" 2>&1 || true
	done
	hub "$rs" explain volume 1 -nodes "$admins" -kubectl none >"$k/explain-volume-1.txt" 2>&1 || true
	hub "$rs" explain mount 1 -nodes "$admins" -kubectl none >"$k/explain-mount-1.txt" 2>&1 || true
	sudo dmesg -T | tail -n 200 >"$k/dmesg.txt" 2>&1 || true
	for p in 0 1 2 3 4 5 6 7; do
		hub "$rs" explain pg "1.$p" -nodes "$admins" -kubectl none >"$k/explain-pg-1.$p.txt" 2>&1 || true
	done
	sudo timeout -k 5 150 python3 "$sqlpy" check "$work/mnt-10/db" >"$k/sqlite-check.txt" 2>&1 || true
	hub "$rs" support-bundle -nodes "$admins" -kubectl none -no-redact -since 2h -o "$k/bundle.tar.gz" >"$k/bundle.txt" 2>&1 || true
	signal CONT
	signal QUIT
	sleep 3
}
# abort ends the FUSE connection of every mount under $work, so no call waits on a dead daemon.
abort() {
	awk -v w="$work/" 'index($5, w) == 1 {i = 7; while ($i != "-") i++; if ($(i + 1) ~ /^fuse/) {split($3, d, ":"); print d[2]}}' /proc/self/mountinfo |
		while read -r c; do echo 1 | sudo tee "/sys/fs/fuse/connections/$c/abort" >/dev/null || true; done
}
nemesis= wls=()
declare -A wln
cleanup() {
	local rc=$?
	trap '' INT TERM
	touch "$work/stop"
	for p in $nemesis "${wls[@]}"; do kill "$p" 2>/dev/null || true; done
	[ "$rc" = 0 ] || procs >"$work/procs-before-heal.txt" 2>&1 || true
	# Heal what the nemesis left mid-fault, so the views show the failure, not a stopped daemon.
	for n in $nodes; do sudo ip -n $ns-hub link set p$n up 2>/dev/null || true; done
	signal CONT
	if [ "$rc" != 0 ] && [ -e "$rs" ]; then keep; fi
	for p in "$work"/wl/*.pid; do [ -e "$p" ] && sudo kill -9 "$(cat "$p")" 2>/dev/null || true; done
	abort
	signal CONT
	signal TERM
	sleep 2
	signal KILL
	awk -v w="$work/" 'index($5, w) == 1 {print $5}' /proc/self/mountinfo | sort -r | while read -r m; do sudo umount -l "$m" || true; done
	for n in $nodes hub; do sudo ip netns del $ns-$n 2>/dev/null || true; done
	sudo chown -R "$(id -u):$(id -g)" "$work" 2>/dev/null || true
	if [ "$rc" = 0 ]; then
		rm -rf "$work"
		return
	fi
	local kept=$base/kept.${work##*/run.}
	# The disks are kept for `rock-solid inspect`; their unwritten ranges need no space.
	for d in "$work"/dev-* "$work/ctl-disk"; do fallocate -d "$d" 2>/dev/null || true; done
	mv "$work" "$kept"
	prune
	summary "$kept" "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# tally prints how many of its input's lines have each value of field $1.
tally() { awk -v f="$1" '{c[$f]++} END {for (k in c) {printf "%s%s %d", s, k, c[k]; s = ", "} if (!s) printf "none"}'; }
summary() {
	local k=$1
	echo "==== soak.sh: FAILED (exit $2), seed $seed, build $(cat "$k/build" 2>/dev/null), $((SECONDS / 60)) min in"
	cat "$k/failed" 2>/dev/null || echo "(no failure recorded: the script itself stopped)"
	echo "faults: $(grep -c ' fault ' "$k/nemesis.log" 2>/dev/null || true), the last ones:"
	grep ' fault \| healed\| healthy' "$k/nemesis.log" 2>/dev/null | tail -6 | sed 's/^/  /'
	echo "expected failures after a fault: $(tally 3 <"$k/expected.log" 2>/dev/null)"
	echo "SQLite at the failure: $(tail -1 "$k/kept-views/sqlite-check.txt" 2>/dev/null)"
	echo "status at the failure:"
	head -20 "$k/kept-views/status.txt" 2>/dev/null | sed 's/^/  /'
	echo "kept in $k (logs, kept-views/, disks)"
}

echo "${RS_SOAK_BUILD:-$(cd "$tree" && git rev-parse --short HEAD)}" >"$work/build"
(cd "$tree" && go build -o "$rs" ./cmd/rock-solid)
log "soak: build $(cat "$work/build"), seed $seed, $minutes min of nemesis, in $work"
netns
truncate -s 0 "$work/expected.log"
fallocate -l "${RS_SOAK_DISK_GB:-4}G" "$work/dev-2"
fallocate -l "${RS_SOAK_DISK_GB:-4}G" "$work/dev-3"
fallocate -l "${RS_SOAK_DISK_GB:-4}G" "$work/dev-4"
start ctl 1 "$rs" ctl -node 1 -admin "$(addr 1):$((port + 100))" -voters "$ctl" -disk "$work/ctl-disk" -format -disk-bytes $((512 << 20)) -max-replay-bytes $((64 << 20)) -recorder "$work/recorder-1"
# A restarted voter must not format again.
sed -i 's/ -format / /' "$work/cmd/ctl"
for n in 2 3 4; do
	start storage-$n $n "$rs" node -node $n -admin "$(addr $n):$((port + 100))" -ctl "$ctl" -listen "$(addr $n):$port" -peers "$storage" -device "$work/dev-$n" -recorder "$work/recorder-$n"
done
until hub "$rs" pool 1 -ctl "$ctl" -replicas 3 -min-live 2 -failure-domain disk -pg-count 8 -timeout 5s >>"$work/setup.log" 2>&1; do
	[ $SECONDS -lt 300 ] || { fail "the pool was never made"; exit 1; }
	sleep 1
done
hub "$rs" volume create -pool 1 -size $((64 << 30)) -ctl "$ctl" -peers "$storage" -timeout 90s >>"$work/setup.log" 2>&1
for n in 10 11; do
	mkdir "$work/mnt-$n"
	start holder-$n none "$rs" holder -socket "$work/holder-$n.sock"
	start client-$n $n "$rs" node -node $n -admin "$(addr $n):$((port + 100))" -role client -ctl "$ctl" -listen "$(addr $n):$port" -peers "$storage" \
		-mount "1:$work/mnt-$n" -holder "$work/holder-$n.sock" -recorder "$work/recorder-$n"
done
for n in 10 11; do
	for _ in $(seq 90); do mountpoint -q "$work/mnt-$n" && break; sleep 1; done
	mountpoint -q "$work/mnt-$n" || { fail "mount $n never came up"; exit 1; }
done
for _ in $(seq 60); do status >/dev/null 2>&1 && break; sleep 2; done
status >"$work/status-start.txt" 2>&1 || { fail "the new cluster is not healthy"; exit 1; }
sudo python3 "$sqlpy" init "$work/mnt-10/db" >>"$work/setup.log" 2>&1 || { fail "the SQLite database was never made"; exit 1; }
log "soak: cluster up, mounts at $work/mnt-10 and $work/mnt-11"

stopped() { [ -e "$work/stop" ] || [ -e "$base/stop" ]; }
# faulted $1 $2: a fault that may lose mount $1's buffered writes (any: either mount's) began after
# time $2 (s since epoch),
# less the longest a fault lasts:
# one on the client itself, or the control plane's voter stopped, which may fence its session.
faulted() {
	local n="^client-$1\$"
	[ "$1" != any ] || n="^client-"
	awk -v n="$n" -v t=$(($2 - 120)) '$4 == "fault" && $3 >= t && ($6 ~ n || $6 == "ctl") {f = 1} END {exit !f}' "$work/nemesis.log"
}
# run_wl runs workload $1's command as root, its PID saved so a stop can end it, output to $2.
run_wl() {
	local name=$1 out=$2
	shift 2
	sudo bash -c 'echo $$ >"$0" && exec "$@"' "$work/wl/$name.pid" "$@" >>"$out" 2>&1
}

# shrunk reports an fsx size error whose fstat and lseek agree on a size short of fsx's.
shrunk() {
	local e s k
	read -r e s k < <(sed -n 's/^Size error: expected \(0x[0-9a-f]*\) stat \(0x[0-9a-f]*\) seek \(0x[0-9a-f]*\)$/\1 \2 \3/p' "$1") || return 1
	[ "$s" = "$k" ] && ((s < e))
}

fsx_loop() {
	local m=$1 mnt=$work/mnt-$1 i=0 s t out rc
	sudo mkdir -p "$mnt/fsx-$m" "$work/fsxlog-$m"
	while ! stopped; do
		# Every operation is printed, as a signal such as a mapped read's SIGBUS ends fsx before its own log.
		i=$((i + 1)) s=$((seed + m * 100000 + i)) t=$(date +%s) out=$work/fsx-$m-r$i.out
		echo "== fsx run $i on mount $m, seed $s, at $(date -u '+%F %T')" >>"$work/fsx-$m.out"
		rc=0
		run_wl fsx-$m "$out" "$fsx" -d -y -e 1 -c 40 -N 20000 -S "$s" -P "$work/fsxlog-$m" "$mnt/fsx-$m/f$i" || rc=$?
		if [ $rc = 0 ]; then
			sudo rm -f "$mnt/fsx-$m/f$i" "$out" || faulted "$m" "$t" || { fail "removing fsx run $i's file on mount $m failed"; return; }
			continue
		fi
		stopped && return
		# A READ failed under a mapping is a SIGBUS (exit 128 + 7): the EIO a fence or a crash's loss
		# owes every read through the handle. fsx prints a failed lseek(SEEK_END), whose GETATTR
		# through the handle failed the same way, as a size error at seek -1, without its errno. A
		# write() the kernel sent as several WRITEs returns the bytes of those before the one that
		# failed, which fsx prints as a short write, and a read() whose later pages failed returns
		# the earlier ones, a short read. A crash loses the writes past the committed size that no
		# fsync followed (-y syncs a write, not a copy, mapped write, fallocate or truncate) and
		# reports them at the next fsync or close; until then fstat and lseek show the committed size.
		if { grep -q 'Input/output error\|^Size error: .* seek 0xffffffffffffffff$\|^short write: \|^short read: ' "$out" || shrunk "$out" || [ $rc = 135 ]; } && faulted "$m" "$t"; then
			echo "$(date -u '+%F %T') fsx run $i on mount $m (seed $s): EIO after a fault on its client$([ $rc = 135 ] && echo ', as SIGBUS')" >>"$work/expected.log"
			continue
		fi
		fail "fsx run $i on mount $m failed: seed $s, file $mnt/fsx-$m/f$i, output $out, logs $work/fsxlog-$m"
		return
	done
}

# tree prints a walk of directory $1 that two mounts of one volume must agree on.
tree() { sudo bash -c 'cd "$0" && find . -printf "%p %y %s %m %n %l\n" | sort && find . -type f -print0 | sort -z | xargs -0r md5sum' "$1"; }
fsstress_loop() {
	local m=$1 o=$((21 - $1)) i=0 s t d out=$work/fsstress-$1.out
	while ! stopped; do
		i=$((i + 1)) s=$((seed + m * 100000 + i)) t=$(date +%s) d=fsstress-$m/r$i
		echo "== fsstress run $i on mount $m, seed $s, at $(date -u '+%F %T')" >>"$out"
		if ! sudo mkdir -p "$work/mnt-$m/$d" >>"$out" 2>&1; then
			stopped && return
			faulted "$m" "$t" || { fail "making fsstress run $i's directory on mount $m failed: $out"; return; }
			echo "$(date -u '+%F %T') fsstress run $i on mount $m (seed $s): its mkdir failed after a fault on its client" >>"$work/expected.log"
			sleep 2
			continue
		fi
		if ! run_wl fsstress-$m "$out" "$fsstress" -d "$work/mnt-$m/$d" -n 500 -p 4 -s "$s" -f sync=0; then
			stopped && return
			fail "fsstress run $i on mount $m failed: seed $s, output $out"
			return
		fi
		local same=
		for _ in 1 2 3 4 5; do
			tree "$work/mnt-$m/$d" >"$work/tree-$m-on-$m" 2>&1 || true
			tree "$work/mnt-$o/$d" >"$work/tree-$m-on-$o" 2>&1 || true
			cmp -s "$work/tree-$m-on-$m" "$work/tree-$m-on-$o" && same=1 && break
			sleep 3
		done
		if [ -z "$same" ]; then
			cp "$work/tree-$m-on-$m" "$work/fsstress-$m-r$i.tree-$m" && cp "$work/tree-$m-on-$o" "$work/fsstress-$m-r$i.tree-$o"
			if faulted "$m" "$t"; then
				echo "$(date -u '+%F %T') fsstress run $i on mount $m (seed $s): mounts differ after a fault on its client: fsstress-$m-r$i.tree-*" >>"$work/expected.log"
			else
				fail "fsstress run $i on mount $m: the tree reads differently on mount $o: $work/fsstress-$m-r$i.tree-{$m,$o}"
				return
			fi
		fi
		if ! sudo rm -rf "${work:?}/mnt-$m/$d" >>"$out" 2>&1; then
			faulted "$m" "$t" || { fail "removing fsstress run $i's tree on mount $m failed: $out"; return; }
			echo "$(date -u '+%F %T') fsstress run $i on mount $m (seed $s): its removal failed after a fault on its client" >>"$work/expected.log"
		fi
		echo "   run $i done, the mounts agree: ${same:-no}" >>"$out"
	done
}

cat >"$work/append.py" <<'PY'
import fcntl, os, sys, time
data, lock, me, acked, stop = sys.argv[1:6]
log, i, last = open(acked, "a", buffering=1), 0, time.monotonic()
while not os.path.exists(stop):
    i += 1
    line = f"{me} {i}\n".encode()
    try:
        # The lock is taken before the open, so the open follows the last appender's close.
        with open(lock, "a") as lk:
            fcntl.flock(lk, fcntl.LOCK_EX)
            fd = os.open(data, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o644)
            try:
                os.write(fd, line)
                os.fsync(fd)
            finally:
                os.close(fd)
        log.write(line.decode())
        last = time.monotonic()
    except OSError as e:
        print(time.strftime("%F %T"), f"line {i}:", e, flush=True)
        if time.monotonic() - last > 300:
            sys.exit(f"no line acknowledged for 300 s")
        time.sleep(1)
    time.sleep(0.02)
PY
cat >"$work/check.py" <<'PY'
import collections, sys
data, logs = sys.argv[1], sys.argv[2:]
lines = open(data, "rb").read().split(b"\n")
if lines[-1] != b"":
    sys.exit(f"the shared file ends in a torn line {lines[-1][:80]!r}")
seen = collections.Counter(lines[:-1])
bad = [l for l in seen if len(l.split()) != 2]
twice = [l for l, c in seen.items() if c > 1]
missing = [l for f in logs for l in open(f, "rb").read().split(b"\n")[:-1] if l not in seen]
print(f"{len(lines) - 1} lines, {sum(1 for f in logs for _ in open(f))} acknowledged, {len(missing)} missing, {len(twice)} twice, {len(bad)} malformed")
if missing or twice or bad:
    sys.exit(f"missing {missing[:5]}, twice {twice[:5]}, malformed {bad[:5]}")
PY
append_loop() {
	local m=$1
	run_wl append-$m "$work/append-$m.out" python3 "$work/append.py" "$work/mnt-$m/shared" "$work/mnt-$m/shared.lock" "$m" "$work/acked-$m" "$work/stop" ||
		{ stopped || fail "the appender on mount $m stopped: $work/append-$m.out"; }
}
# check_appends reads the shared file under its lock, after copying what each appender saw acknowledged.
check_appends() {
	report_loss "$1" shared || return
	cp "$work/acked-10" "$work/acked-10.c" && cp "$work/acked-11" "$work/acked-11.c"
	sudo python3 -c 'import fcntl, shutil, sys
with open(sys.argv[1], "a") as lk:
    fcntl.flock(lk, fcntl.LOCK_EX)
    shutil.copyfile(sys.argv[2], sys.argv[3])' "$work/mnt-$1/shared.lock" "$work/mnt-$1/shared" "$work/shared.copy"
	python3 "$work/check.py" "$work/shared.copy" "$work/acked-10.c" "$work/acked-11.c"
}

# report_loss has the writes a fault on mount $1's client lost from the files after it reported, as status tells the operator
# to (mount_unreadable): until an fsync reports them every read of the file fails EIO, and the program that wrote it may be
# gone. What an fsync acknowledged is never lost so, and the checks count it after this.
report_loss() {
	local m=$1 f
	shift
	for f in "$@"; do
		f=$work/mnt-$m/$f
		[ -e "$f" ] && ! sudo sync -d "$f" 2>>"$work/sync-$m.out" && [ -e "$f" ] || continue
		faulted "$m" 0 || { fail "$f lost writes with no fault on mount $m's client: $(tail -1 "$work/sync-$m.out")"; return 1; }
		echo "$(date -u '+%F %T') sync-EIO $f: lost writes reported after a fault" >>"$work/expected.log"
	done
}

sql_loop() {
	local m=$1 i=0 rc t k out=$work/sql-$m.out
	while ! stopped; do
		i=$((i + 1)) rc=0
		run_wl sql-$m "$out" python3 "$sqlpy" write "$work/mnt-$m/db" "$m.$i" "$work/sqlacked-$m" "$work/stop" || rc=$?
		stopped && return
		# A failed transaction prints the time it began first. An I/O error (3) is expected after a fault
		# on the writer's own client or the voter; a busy one (4) after a fault on either client, as a
		# killed or stopped client's lock holds the other's writer too.
		t=$(tail -1 "$out" | cut -d' ' -f1)
		if { [ $rc = 3 ] && faulted "$m" "$t" && k=EIO; } || { [ $rc = 4 ] && faulted any "$t" && k=busy; }; then
			echo "$(date -u '+%F %T') SQLite-$k writer $m.$i: $(tail -1 "$out" | cut -d' ' -f2-) after a fault" >>"$work/expected.log"
			report_loss "$m" db db-journal || return
			sleep 2
			continue
		fi
		fail "the SQLite writer on mount $m failed: $(tail -1 "$out")"
		return
	done
}
# check_sql reads the database from mount $1, after copying what each writer saw committed.
check_sql() {
	report_loss "$1" db db-journal || return
	cp "$work/sqlacked-10" "$work/sqlacked-10.c$1" && cp "$work/sqlacked-11" "$work/sqlacked-11.c$1"
	sudo python3 "$sqlpy" check "$work/mnt-$1/db" "$work/sqlacked-10.c$1" "$work/sqlacked-11.c$1"
}

# wait_healthy waits for status to say healthy, up to $heal seconds, and once flap_window (600 s)
# more while a mark within flap_window keeps it degraded: a node marked down flap_count times rejoins
# only after a whole flap_window of normal heartbeats, and a disk marked stalled or slow stays failing
# for flap_window after the mark.
wait_healthy() {
	local end=$((SECONDS + heal)) damped=
	until status >"$work/status-last.txt" 2>&1; do
		if [ $SECONDS -ge $end ]; then
			[ -z "$damped" ] && grep -q -E 'flap damping holds|within flap_window' "$work/status-last.txt" || return 1
			damped=1 end=$((end + 600))
		fi
		sleep 5
	done
}
nemesis_loop() {
	RANDOM=$seed
	local end=$((SECONDS + minutes * 60)) kind n d faults
	read -ra faults <<<"${RS_SOAK_FAULTS:-kill-storage kill-client stop-storage stop-client stop-ctl partition-storage partition-client}"
	nlog() { echo "$(date -u '+%F %T') $(date +%s) $*" >>"$work/nemesis.log"; }
	nlog "seed $seed"
	while [ $SECONDS -lt $end ] && ! stopped; do
		sleep $((20 + RANDOM % 40))
		stopped && return
		kind=${faults[RANDOM % ${#faults[@]}]}
		case $kind in
		kill-storage) n=storage-$((2 + RANDOM % 3)) d=$((5 + RANDOM % 40)) ;;
		kill-client) n=client-$((10 + RANDOM % 2)) d=$((RANDOM % 10)) ;;
		stop-storage) n=storage-$((2 + RANDOM % 3)) d=$((15 + RANDOM % 30)) ;;
		stop-client) n=client-$((10 + RANDOM % 2)) d=$((15 + RANDOM % 30)) ;;
		stop-ctl) n=ctl d=$((15 + RANDOM % 30)) ;;
		partition-storage) n=storage-$((2 + RANDOM % 3)) d=$((10 + RANDOM % 50)) ;;
		partition-client) n=client-$((10 + RANDOM % 2)) d=$((10 + RANDOM % 50)) ;;
		*) fail "RS_SOAK_FAULTS names no fault $kind" && return ;;
		esac
		nlog fault $kind $n for $d s
		case $kind in
		kill-*)
			touch "$work/down/$n"
			sudo kill -9 "$(pid $n)"
			sleep "$d"
			local adopted
			adopted=$(grep -c 'adopted at' "$work/$n.log" || true)
			restart $n
			rm "$work/down/$n"
			if [ $kind = kill-client ]; then
				for _ in $(seq 90); do [ "$(grep -c 'adopted at' "$work/$n.log" || true)" -gt "$adopted" ] && break; sleep 1; done
				[ "$(grep -c 'adopted at' "$work/$n.log" || true)" -gt "$adopted" ] || { fail "$n's successor never adopted its mount"; return; }
			fi
			;;
		stop-*)
			sudo kill -STOP "$(pid $n)"
			sleep "$d"
			# sudo stops itself when its child stops and is not woken by the child's SIGCONT.
			sudo kill -CONT "$(pid $n)" "$(ps -o ppid= -p "$(pid $n)")"
			;;
		partition-*)
			sudo ip -n $ns-hub link set "p${n#*-}" down
			sleep "$d"
			sudo ip -n $ns-hub link set "p${n#*-}" up
			;;
		esac
		nlog healed $kind $n
		if wait_healthy; then
			nlog healthy after $kind $n
			for m in 10 11; do
				check_sql $m >"$work/sqlcheck-$m.txt" 2>&1 || { fail "SQLite read from mount $m after healing $kind $n: $(tail -1 "$work/sqlcheck-$m.txt")"; return; }
			done
		else
			cp "$work/status-last.txt" "$work/status-unhealed.txt"
			fail "not healthy $heal s after healing $kind $n: $work/status-unhealed.txt"
			return
		fi
	done
	nlog end
	touch "$work/stop"
}

for m in 10 11; do
	touch "$work/fsx-$m.out" "$work/fsstress-$m.out" "$work/acked-$m" "$work/sqlacked-$m"
	for w in fsx fsstress append sql; do
		${w}_loop $m &
		wls+=($!) wln[$!]=$w-$m
	done
done
nemesis_loop &
nemesis=$!
# The monitor: a failure, a daemon gone unasked, or a workload silent too long ends the run.
while :; do
	sleep 5
	[ ! -e "$work/failed" ] || exit 1
	for p in "$work"/pids/*; do
		n=${p##*/}
		[ -e "$work/down/$n" ] || alive "$n" || { fail "daemon $n exited unasked: $work/$n.log"; exit 1; }
	done
	kill -0 "$nemesis" 2>/dev/null || stopped || { fail "the nemesis exited: $work/nemesis.log"; exit 1; }
	# set -e ends a loop on a command it does not guard, which would otherwise read as a hang.
	for p in "${wls[@]}"; do
		kill -0 "$p" 2>/dev/null || stopped || [ -e "$work/failed" ] || { fail "the ${wln[$p]} loop exited unasked"; exit 1; }
	done
	# A passing fsx run's output is removed as the next begins, so a file gone counts as progress.
	for o in "$(ls -t "$work"/fsx-10*.out | head -1)" "$(ls -t "$work"/fsx-11*.out | head -1)" "$work"/fsstress-1?.out "$work"/acked-1? "$work"/sqlacked-1?; do
		[ $(($(date +%s) - $(stat -c %Y "$o" 2>/dev/null || date +%s))) -lt "$hang" ] || { fail "no progress in $o for $hang s"; exit 1; }
	done
	if stopped; then
		touch "$work/stop"
		break
	fi
done
touch "$work/stop"
log "soak: nemesis over, stopping the workloads"
# The nemesis stops after healing the fault in hand; killed, it would leave a daemon stopped or down.
wait "$nemesis" || true
for p in "$work"/wl/fsx-*.pid "$work"/wl/fsstress-*.pid; do [ ! -e "$p" ] || sudo kill "$(cat "$p")" 2>/dev/null || true; done
wait "${wls[@]}" || true
[ ! -e "$work/failed" ] || exit 1
check_appends 10 >"$work/check-10.txt" 2>&1 || { fail "appends read from mount 10: $(tail -1 "$work/check-10.txt")"; exit 1; }
check_appends 11 >"$work/check-11.txt" 2>&1 || { fail "appends read from mount 11: $(tail -1 "$work/check-11.txt")"; exit 1; }
check_sql 10 >"$work/sqlcheck-10.txt" 2>&1 || { fail "SQLite read from mount 10: $(tail -1 "$work/sqlcheck-10.txt")"; exit 1; }
check_sql 11 >"$work/sqlcheck-11.txt" 2>&1 || { fail "SQLite read from mount 11: $(tail -1 "$work/sqlcheck-11.txt")"; exit 1; }
wait_healthy || { fail "not healthy at the end"; exit 1; }
log "soak: passed: $(grep -c ' fault ' "$work/nemesis.log") faults ($(awk '$4 == "fault"' "$work/nemesis.log" | tally 5)), expected failures after a fault: $(tally 3 <"$work/expected.log"), appends $(head -1 "$work/check-10.txt"), SQLite $(head -1 "$work/sqlcheck-10.txt")"
