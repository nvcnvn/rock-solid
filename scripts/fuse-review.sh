#!/bin/bash
# fuse-review.sh: the FUSE mount's review on Linux, as root through sudo: the kernel tests of
# internal/frontend/fuse, internal/fsclient and cmd/rock-solid, then `rock-solid ctl` and one `rock-solid node` over a
# file-backed disk mounting volume 1, driven from the shell: create, write, read back from another
# process and another uid, ls, df showing the volume's size, a write past it refused, fallocate
# and a punched hole, SEEK_HOLE and a sparse cp, copy_file_range served by the daemon, unlink; then a
# client node mounting the same volume, whose `flock -x` waits for node 2's to end and whose
# `lockf` holds beside it, an OFD lock freed at its open file's last close, two processes'
# widened F_SETLKWs in a cycle answered EDEADLK, SQLite in rollback-journal mode counting from
# processes on one node and then on both, no update lost, a write under a lock read on the other
# node once unlocked, and a flock that holds across a kill of node 3's daemon, whose successor
# adopts the mount from `rock-solid holder`.
# Everything lives in a fresh directory under
# $RS_FUSE_BASE (default $HOME/fuse); every mount under it is unmounted and it is removed on exit.
# `fuse-review.sh kernel` runs the kernel tests alone, as posix.yml does under CI=true, where a test
# that cannot mount fails rather than skips.
#   scripts/fuse-review.sh [kernel]
set -euo pipefail
cd "$(dirname "$0")/.."
base=${RS_FUSE_BASE:-$HOME/fuse}
mkdir -p "$base"
work=$(mktemp -d "$base/run.XXXXXX")
pids=()
cleanup() {
	for p in "${pids[@]}"; do sudo kill "$p" 2>/dev/null || true; done
	awk -v w="$work/" 'index($5, w) == 1 {print $5}' /proc/self/mountinfo | sort -r | while read -r m; do sudo umount -l "$m" || true; done
	sudo rm -rf "$work"
}
trap cleanup EXIT

go test -c -o "$work/fuse.test" ./internal/frontend/fuse
go test -c -o "$work/fsclient.test" ./internal/fsclient
go test -c -o "$work/cmd.test" ./cmd/rock-solid
go build -o "$work/rock-solid" ./cmd/rock-solid
echo "== kernel tests"
(cd "$work" && sudo env CI="${CI:-}" RS_FUSE_DIR="$work" "$work/fuse.test" -test.count=1 -test.v) | tee "$work/fuse.out"
! grep -- '--- SKIP' "$work/fuse.out" || { echo "fuse-review: internal/frontend/fuse skipped a test as root" >&2; exit 1; }
names=(TestAnRmdirOfAReplacedDirectoryLeavesTheMovedOneUsable TestARenameOfAReplacedDirectoryNamesTheOneItMoved
	TestARenameOverAReplacedDirectoryLeavesTheMovedOneUsable TestAStickyDirectorysFileOfAnotherUserStays TestAKilledRmOfANameReplacedAtEveryTryEnds)
(cd "$work" && sudo env CI="${CI:-}" RS_FUSE_DIR="$work" "$work/fsclient.test" -test.run "^($(IFS='|'; echo "${names[*]}"))\$" -test.count=1 -test.v -test.timeout 5m) | tee "$work/fsclient.out"
[ "$(grep -c '^--- PASS: ' "$work/fsclient.out")" = ${#names[@]} ] || { echo "fuse-review: internal/fsclient's root tests did not all run and pass" >&2; exit 1; }
tests=$(echo TestAMountCreatesWritesReadsAndUnlinksThroughTheKernel TestAMountNobodyServesLeavesNothingMounted \
	TestAMountOnEachOfTwoNodesKeepsCloseToOpenAcrossAPauseAndAKill TestWhatIsWrittenAfterAFilesLastFlushIsSeenOnTheOtherNodeOnceClosed \
	TestALargeDirectAppendUnderALockLandsWhole TestAppendsUnderALockOfTwoNodes TestAFailedDirectWriteCutsNothingOfTheOtherNodes TestAFailedDirectWriteLeavesTheOtherNodesUnsyncedPage \
	TestDirectGrowthCountsInTheVolumesSizeOnTheOtherNode TestWhatAPodWroteLastIsSeenAfterItsVolumeIsUnmounted TestAMountWhoseStateWriteFailsIsReleasedBeforeItsReplies \
	TestMkdirEndsBesideAClientFromBeforeARestore TestAHolderThatExitsMailsHolderLost \
	TestARestoredClusterServesEveryFileWrittenBeforeItsExport TestARestoreAfterMoreWritesListsTheNewerChunksNoRestoredInodeNames \
	TestARestoreGivesNoFileOrVolumeAnIDUsedBefore TestARestoreUnderAPausedClientAndVolumeCreatesHandsOutNoExportedID \
	TestARestoreEndsTheDeletionOfAVolumeAndNamesIt TestEveryFileThatLostDataIsListedByTheRestore \
	TestWhatARestoreLostIsFreedOnceTheOperatorSaysSo TestEachSyncedWriteSurvivesItsDaemonsKill \
	TestSyncedWritesInFlightSurviveADaemonsKill TestALossReportedToARingCutsNoOtherNodesBytes \
	TestAKilledDaemonsAnsweredWritesAreAllThere TestAKilledDaemonLosesNoChunkOnItsWay TestARollbackTellsOfTheKeptWritesAndTheNextUpgradeKeepsItsOwn \
	TestADaemonThatCannotWriteItsStateLeavesTheMountToItsSuccessor TestASecondDaemonLeavesALiveOneItsMount)
(cd "$work" && sudo env CI="${CI:-}" RS_FUSE_DIR="$work" RS_URING_DIR="$work" "$work/cmd.test" -test.run "^(${tests// /|})\$" -test.count=1 -test.v -test.timeout 20m) | tee "$work/cmd.out"
[ "$(grep -c '^--- PASS: ' "$work/cmd.out")" = "$(wc -w <<<"$tests" | tr -d ' ')" ] || { echo "fuse-review: cmd/rock-solid's root tests did not all run and pass" >&2; exit 1; }
[ "${1:-}" != kernel ] || exit 0

echo "== ctl and node from the shell"
rs="$work/rock-solid"
port=$((20000 + RANDOM % 20000))
ctl="1=127.0.0.1:$port"
mnt="$work/mnt"
mkdir "$mnt"
fallocate -l 1G "$work/dev"
sudo "$rs" ctl -node 1 -admin "127.0.0.1:$((port + 21))" -voters "$ctl" -disk "$work/ctl-disk" -format -disk-bytes $((512 << 20)) -max-replay-bytes $((64 << 20)) -recorder "$work/recorder-1" > "$work/ctl.log" 2>&1 &
pids+=($!)
sudo "$rs" node -node 2 -admin "127.0.0.1:$((port + 22))" -ctl "$ctl" -listen "127.0.0.1:$((port + 1))" -device "$work/dev" -mount "1:$mnt" -recorder "$work/recorder-2" > "$work/node.log" 2>&1 &
pids+=($!)
until "$rs" pool 1 -ctl "$ctl" -replicas 1 -min-live 1 -failure-domain disk -pg-count 8 -timeout 5s; do sleep 1; done
"$rs" volume create -pool 1 -size $((1 << 30)) -ctl "$ctl" -peers "2=127.0.0.1:$((port + 1))" -timeout 60s
for _ in $(seq 60); do mountpoint -q "$mnt" && break; sleep 1; done
mountpoint "$mnt" || { tail -50 "$work/node.log"; exit 1; }
head -c 300000 /dev/urandom > "$work/data"
sudo cp "$work/data" "$mnt/f"
sudo chmod 644 "$mnt/f"
cmp "$work/data" <(sudo cat "$mnt/f")
# uid 65534 reaches the mount by an fd, as it may not search the directories above it.
cmp "$work/data" <(sudo bash -c 'exec 3<"$1"; setpriv --reuid=65534 --regid=65534 --clear-groups cat /dev/fd/3/f' _ "$mnt")
sudo ls -l "$mnt"
[ "$(sudo ls "$mnt")" = f ]
df -B1 "$mnt"
"$rs" facts "127.0.0.1:$((port + 22))" -nodes "127.0.0.1:$((port + 21)),127.0.0.1:$((port + 22))" -kubectl none | jq -c '.mounts[]'
[ "$(df -B1 --output=size "$mnt" | tail -1 | tr -d ' ')" = $((1 << 30)) ]
if sudo dd if=/dev/zero of="$mnt/f" bs=1 count=1 seek=$((1 << 30)) conv=notrunc 2> "$work/dd.err"; then exit 1; fi
grep -q 'No space left' "$work/dd.err"
echo "== fallocate, a punched hole, SEEK_HOLE, a sparse cp and copy_file_range"
sudo fallocate -l 64M "$mnt/alloc"
sudo fallocate -n -l 128M "$mnt/alloc"
[ "$(sudo stat -c %s "$mnt/alloc")" = $((64 << 20)) ]
if sudo fallocate -l 2G "$mnt/big" 2> "$work/falloc.err"; then exit 1; fi
grep -q 'No space left' "$work/falloc.err"
sudo cp "$work/data" "$mnt/p"
sudo fallocate -p -o 4096 -l 8192 "$mnt/p"
sudo truncate -s 256M "$mnt/sparse"
sudo dd if="$work/data" of="$mnt/sparse" bs=4096 count=1 conv=notrunc status=none
sudo python3 - "$mnt" "$work/data" <<'PY'
import errno, os, sys
mnt, data = sys.argv[1], open(sys.argv[2], 'rb').read()
assert open(f'{mnt}/p', 'rb').read() == data[:4096] + bytes(8192) + data[12288:], 'the punched file reads wrong'
fd = os.open(f'{mnt}/sparse', os.O_RDONLY)
at, hole, st = os.lseek(fd, 0, os.SEEK_DATA), os.lseek(fd, 0, os.SEEK_HOLE), os.fstat(fd)
try:
    os.lseek(fd, hole, os.SEEK_DATA)
    sys.exit('data past the hole')
except OSError as e:
    assert e.errno == errno.ENXIO, e
print(f'sparse file of {st.st_size} bytes: data at {at}, a hole from {hole} to the end, {st.st_blocks} blocks')
assert at == 0 and hole == 4 << 20 and st.st_blocks == hole // 512
src, dst = os.open(f'{mnt}/f', os.O_RDONLY), os.open(f'{mnt}/f.copy', os.O_WRONLY | os.O_CREAT, 0o644)
first = n = os.copy_file_range(src, dst, 1 << 30)
while (k := os.copy_file_range(src, dst, 1 << 30)) > 0:
    n += k
os.close(dst)
assert open(f'{mnt}/f.copy', 'rb').read() == data, 'the copy reads wrong'
print(f'copy_file_range copied {n} bytes, {first} in its first call, served by the daemon')
assert first == 128 << 10
PY
sudo cp --sparse=always "$mnt/sparse" "$work/sparse.copy"
sudo cmp "$mnt/sparse" "$work/sparse.copy"
sudo du -B1 "$mnt/sparse" "$work/sparse.copy"
[ "$(sudo du -B1 "$work/sparse.copy" | cut -f1)" -le $((4 << 20)) ]
sudo rm "$mnt/f" "$mnt/f.copy" "$mnt/alloc" "$mnt/big" "$mnt/p" "$mnt/sparse" "$work/sparse.copy"
[ -z "$(sudo ls "$mnt")" ]
echo "== locks from two nodes"
mnt2="$work/mnt2"
mkdir "$mnt2"
sudo "$rs" holder -socket "$work/holder.sock" > "$work/holder.log" 2>&1 &
pids+=($!)
node3() {
	sudo "$rs" node -node 3 -admin "127.0.0.1:$((port + 23))" -ctl "$ctl" -listen "127.0.0.1:$((port + 10))" -peers "2=127.0.0.1:$((port + 1))" -role client -mount "1:$mnt2" -holder "$work/holder.sock" -recorder "$work/recorder-3" > "$work/$1" 2>&1 &
	n3=$!
	pids+=($n3)
}
node3 node3.log
for _ in $(seq 60); do mountpoint -q "$mnt2" && break; sleep 1; done
mountpoint "$mnt2" || { tail -50 "$work/node3.log"; exit 1; }
sudo touch "$mnt/lock"
sudo flock -x "$mnt/lock" sleep 3 &
holder=$!
sleep 1
if sudo flock -n -x "$mnt2/lock" true; then echo "node 3 took the lock node 2 holds"; exit 1; fi
start=$(date +%s%N)
sudo flock -x "$mnt2/lock" true
waited=$((($(date +%s%N) - start) / 1000000))
wait "$holder"
echo "node 3's flock -x waited ${waited} ms for node 2's to end"
[ "$waited" -ge 1000 ]
echo "== a flock and an fcntl lock of one file are apart, as on a local file system"
sudo flock -x "$mnt/lock" sleep 3 &
holder=$!
sleep 1
sudo python3 -c 'import fcntl, sys; fcntl.lockf(open(sys.argv[1], "r+"), fcntl.LOCK_EX | fcntl.LOCK_NB); print("node 3 took lockf beside node 2'"'"'s flock -x")' "$mnt2/lock"
if sudo flock -n -x "$mnt2/lock" true; then echo "node 3 took a flock node 2 holds"; exit 1; fi
wait "$holder"
echo "== an OFD lock goes at its open file's last close, alone or beside a flock of the open file"
cat > "$work/ofd.py" <<'PY'
import fcntl, os, struct, sys, time
F_OFD_SETLK = 37
def lock(fd):
    fcntl.fcntl(fd, F_OFD_SETLK, struct.pack("hhqqixxxx", fcntl.F_WRLCK, os.SEEK_SET, 0, 0, 0))
if sys.argv[1] == "hold":
    fd = os.open(sys.argv[2], os.O_RDWR)
    lock(fd)
    if sys.argv[3] == "flock":
        fcntl.flock(fd, fcntl.LOCK_SH)
    os.close(fd)
    sys.exit()
fd = os.open(sys.argv[2], os.O_RDWR)
start = time.monotonic()
while True:
    try:
        lock(fd)
        break
    except OSError:
        if time.monotonic() - start > 10:
            sys.exit(f"node 3's F_OFD_SETLK still refused 10 s after node 2 closed its OFD lock ({sys.argv[3]})")
        time.sleep(0.1)
print(f"node 3's F_OFD_SETLK granted {int((time.monotonic() - start) * 1000)} ms after node 2's OFD lock closed ({sys.argv[3]})")
PY
leaked=0
for with in alone flock; do
	sudo touch "$mnt/ofd-$with"
	sudo python3 "$work/ofd.py" hold "$mnt/ofd-$with" "$with"
	sudo python3 "$work/ofd.py" take "$mnt2/ofd-$with" "$with" || leaked=1
done
[ "$leaked" = 0 ]
echo "== widened read locks of two processes, each asking to write its range, answer one EDEADLK"
sudo python3 - "$mnt/lock" <<'PY'
import errno, fcntl, os, sys, time
f = open(sys.argv[1], "r+")
fcntl.lockf(f, fcntl.LOCK_SH, 10, 0)
child = os.fork()
if child == 0:
    fcntl.lockf(f, fcntl.LOCK_SH, 10, 10)
    time.sleep(2)
    try:
        fcntl.lockf(f, fcntl.LOCK_EX, 10, 10)
        os._exit(1)
    except OSError as e:
        print("the second process's F_SETLKW:", errno.errorcode[e.errno], flush=True)
        os._exit(0 if e.errno == errno.EDEADLK else 1)
time.sleep(0.5)
try:
    fcntl.lockf(f, fcntl.LOCK_EX, 10, 0)
except OSError as e:
    os.kill(child, 9)
    sys.exit(f"the first process's F_SETLKW got {errno.errorcode[e.errno]}: it reached the daemon after the second's, 1.5 s later, so the order swapped")
_, status = os.waitpid(child, 0)
print("the first process's F_SETLKW granted once the second exited")
assert status == 0, status
PY
sudo python3 scripts/sqlite.py init "$mnt/db"
# count runs 50 increments from a process on each mount given, all starting together, and prints
# the longest any waited for its first transaction, in ms.
count() {
	local ps=()
	for m in "$@"; do
		sudo python3 scripts/sqlite.py count "$m/db" 50 > "$work/first.${#ps[@]}" &
		ps+=($!)
	done
	for p in "${ps[@]}"; do wait "$p"; done
	cat "$work"/first.* | sort -n | tail -1
	rm "$work"/first.*
}
count "$mnt" "$mnt" > /dev/null
# Widened, each node's shared key refuses the other's reserved one, and connections starting
# together retry in step until the daemon's random wait before a refusal parts them.
runs=${RS_SQLITE_RUNS:-1}
worst=0
for _ in $(seq "$runs"); do
	w=$(count "$mnt" "$mnt" "$mnt2" "$mnt2")
	worst=$((w > worst ? w : worst))
done
got=$(sudo python3 scripts/sqlite.py check "$mnt2/db")
echo "SQLite counted: $got; across $runs runs of four connections on two nodes, the longest wait for a first transaction was $worst ms"
[ "${got%% *}" = "$((100 + 200 * runs))" ]
[ "$worst" -le 5000 ]
echo "== a write under a lock reads back on the other node once unlocked, with no fsync or close"
sudo python3 - "$mnt/under-lock" "$mnt2/under-lock" <<'PY'
import fcntl, os, sys, time
a = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT, 0o644)
time.sleep(1)
b = os.open(sys.argv[2], os.O_RDONLY)
assert os.pread(b, 100, 0) == b""
fcntl.lockf(a, fcntl.LOCK_EX)
os.write(a, b"written under a lock")
fcntl.lockf(a, fcntl.LOCK_UN)
fcntl.lockf(b, fcntl.LOCK_SH)
got = os.pread(b, 100, 0)
print("node 3 read under its lock:", got)
assert got == b"written under a lock", got
PY
echo "== a lock across node 3's daemon restart"
for _ in $(seq 30); do grep -q "held by" "$work/node3.log" && break; sleep 1; done
grep "held by" "$work/node3.log"
sudo touch "$mnt/rlock"
sudo flock -x "$mnt2/rlock" sleep 30 &
owner=$!
sleep 2
sudo kill -9 $(pgrep -P "$n3")
node3 node3b.log
for _ in $(seq 60); do grep -q "adopted at" "$work/node3b.log" && break; sleep 1; done
grep "adopted at" "$work/node3b.log" || { tail -50 "$work/node3b.log"; exit 1; }
if sudo flock -n -x "$mnt2/rlock" true; then echo "node 3's successor granted a lock its predecessor's owner holds"; exit 1; fi
if sudo flock -n -x "$mnt/rlock" true; then echo "node 2 took a lock the adopted owner holds"; exit 1; fi
start=$(date +%s%3N)
sudo flock -w 90 -x "$mnt/rlock" true
waited=$(( $(date +%s%3N) - start ))
wait "$owner"
echo "node 2's flock -x waited ${waited} ms for the owner node 3's successor adopted to close"
echo "== review run passed"
