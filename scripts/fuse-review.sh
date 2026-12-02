#!/bin/bash
# fuse-review.sh: the FUSE mount's review on Linux, as root through sudo: the kernel tests of
# internal/frontend/fuse and cmd/rock-solid, then `rock-solid ctl` and one `rock-solid node` over a
# file-backed disk mounting volume 1, driven from the shell: create, write, read back from another
# process and another uid, ls, df showing the volume's size, a write past it refused, unlink; then a
# client node mounting the same volume, whose `flock -x` waits for node 2's to end, and SQLite in
# rollback-journal mode counting from processes on one node and then on both, no update lost.
# Everything lives in a fresh directory under
# $RS_FUSE_BASE (default $HOME/fuse); every mount under it is unmounted and it is removed on exit.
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
go test -c -o "$work/cmd.test" ./cmd/rock-solid
go build -o "$work/rock-solid" ./cmd/rock-solid
echo "== kernel tests"
(cd "$work" && sudo env RS_FUSE_DIR="$work" "$work/fuse.test" -test.run 'TestAMount|TestAHeldMount|TestTheHolder' -test.count=1 -test.v)
(cd "$work" && sudo env RS_FUSE_DIR="$work" RS_URING_DIR="$work" "$work/cmd.test" -test.run '^TestAMount(CreatesWritesReadsAndUnlinksThroughTheKernel|NobodyServesLeavesNothingMounted|OnEachOfTwoNodesKeepsCloseToOpenAcrossAPauseAndAKill|WhoseStateWriteFailsIsReleasedBeforeItsReplies)$' -test.count=1 -test.v -test.timeout 20m)

echo "== ctl and node from the shell"
rs="$work/rock-solid"
port=$((20000 + RANDOM % 20000))
ctl="1=127.0.0.1:$port"
mnt="$work/mnt"
mkdir "$mnt"
fallocate -l 1G "$work/dev"
sudo "$rs" ctl -node 1 -voters "$ctl" -disk "$work/ctl-disk" -format -disk-bytes $((512 << 20)) -max-replay-bytes $((64 << 20)) -recorder "$work/recorder-1" > "$work/ctl.log" 2>&1 &
pids+=($!)
sudo "$rs" node -node 2 -ctl "$ctl" -listen "127.0.0.1:$((port + 1))" -device "$work/dev" -mount "1:$mnt" -recorder "$work/recorder-2" > "$work/node.log" 2>&1 &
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
[ "$(df -B1 --output=size "$mnt" | tail -1 | tr -d ' ')" = $((1 << 30)) ]
if sudo dd if=/dev/zero of="$mnt/f" bs=1 count=1 seek=$((1 << 30)) conv=notrunc 2> "$work/dd.err"; then exit 1; fi
grep -q 'No space left' "$work/dd.err"
sudo rm "$mnt/f"
[ -z "$(sudo ls "$mnt")" ]
echo "== locks from two nodes"
mnt2="$work/mnt2"
mkdir "$mnt2"
sudo "$rs" node -node 3 -ctl "$ctl" -listen "127.0.0.1:$((port + 10))" -peers "2=127.0.0.1:$((port + 1))" -role client -mount "1:$mnt2" -recorder "$work/recorder-3" > "$work/node3.log" 2>&1 &
pids+=($!)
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
cat > "$work/count.py" <<'PY'
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], timeout=120, isolation_level=None)
for _ in range(int(sys.argv[2])):
    c.execute("BEGIN IMMEDIATE")
    n = c.execute("SELECT n FROM c").fetchone()[0]
    c.execute("UPDATE c SET n = ?", (n + 1,))
    c.execute("COMMIT")
PY
sudo python3 -c 'import sqlite3, sys; c = sqlite3.connect(sys.argv[1], isolation_level=None); c.execute("PRAGMA journal_mode=DELETE"); c.execute("CREATE TABLE c(n)"); c.execute("INSERT INTO c VALUES (0)")' "$mnt/db"
count() {
	local ps=()
	for m in "$@"; do
		sudo python3 "$work/count.py" "$m/db" 50 &
		ps+=($!)
	done
	for p in "${ps[@]}"; do wait "$p"; done
}
count "$mnt" "$mnt"
count "$mnt" "$mnt" "$mnt2" "$mnt2"
got=$(sudo python3 -c 'import sqlite3, sys; c = sqlite3.connect(sys.argv[1]); print(c.execute("SELECT n FROM c").fetchone()[0], c.execute("PRAGMA integrity_check").fetchone()[0])' "$mnt2/db")
echo "SQLite counted: $got"
[ "$got" = "300 ok" ]
echo "== review run passed"
