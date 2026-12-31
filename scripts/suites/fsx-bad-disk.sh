#!/bin/bash
# fsx, the file system exerciser, while one of the cluster's three disks fails: it checks every byte it reads against what
# it wrote, so a program goes on, and reads the right bytes, when a disk under its data does not.
#   scripts/suites/fsx-bad-disk.sh dead|corrupt [minutes]     30 minutes unless given
#     dead      after a minute every read, write and flush of the disk fails, until the end
#     corrupt   for 10 seconds in every minute, one read and one write in 50 gets a wrong byte, and the disk reports success
# Needs Linux 6.12 or later with FUSE, io_uring and dm-flakey, root through sudo, Go, and:
# autoconf automake curl dmsetup jq libtool-bin gcc make xfslibs-dev uuid-dev libattr1-dev libacl1-dev libaio-dev liburing-dev libcap-dev.
# It exits with the suite's own result. The cluster's disks and logs stay in /var/lib/rs-suite.
set -euo pipefail
case ${1:-} in
dead) fault="60 100000" ;;
corrupt) fault="50 10 4 random_read_corrupt 20000000 random_write_corrupt 20000000" ;;
*) echo "usage: $0 dead|corrupt [minutes]" >&2; exit 2 ;;
esac
seconds=$((${2:-30} * 60))
cd "$(dirname "$0")/../.."

# (a) rock-solid: a cluster on this machine, by the operator's own commands (docs/operator/getting-started.md).
# One control-plane voter, three storage nodes with a disk each, three copies of everything, and a mount on each of two clients.
scripts/build.sh ./cmd/rock-solid
sudo install -m 755 bin/rock-solid /usr/local/bin/rock-solid
sudo mkdir /var/lib/rs-suite # fails if an earlier run's cluster is still there: look at it, then remove it
sudo mkdir -p /mnt/rs1 /mnt/rs2
cd /var/lib/rs-suite
sudo chown "$(id -u)" .
truncate -s 8G disk1 disk2 disk3
# The first disk goes through the kernel's device mapper, healthy until the volume is mounted.
sudo modprobe dm-flakey
loop=$(sudo losetup -f --show disk1)
sectors=$(sudo blockdev --getsz "$loop")
sudo dmsetup create rs-bad-disk --table "0 $sectors linear $loop 0"

ctl=1=127.0.0.1:7000
peers=11=127.0.0.1:7110,12=127.0.0.1:7120,13=127.0.0.1:7130
trap '[ $? = 0 ] || tail -n 40 /var/lib/rs-suite/*.log; sudo umount -l /mnt/rs1 /mnt/rs2 || true; sudo kill $(jobs -p) || true; wait; sudo dmsetup remove rs-bad-disk || true; sudo losetup -d $loop || true' EXIT
sudo rock-solid ctl -node 1 -voters $ctl -disk ctl.disk -format -admin 127.0.0.1:9401 >ctl.log 2>&1 &
sudo rock-solid node -node 11 -ctl $ctl -peers $peers -listen 127.0.0.1:7110 -device /dev/mapper/rs-bad-disk -admin 127.0.0.1:9411 >node11.log 2>&1 &
# The first of three equal disks serves every read (issue #667), so the disk that fails has to join first.
timeout 60 bash -c "until curl -sf 127.0.0.1:9411/facts | jq -e '.disks[0].disk == 1' >disk1.txt; do sleep 1; done"
sudo rock-solid node -node 12 -ctl $ctl -peers $peers -listen 127.0.0.1:7120 -device disk2 -admin 127.0.0.1:9412 >node12.log 2>&1 &
sudo rock-solid node -node 13 -ctl $ctl -peers $peers -listen 127.0.0.1:7130 -device disk3 -admin 127.0.0.1:9413 >node13.log 2>&1 &
timeout 120 bash -c "until rock-solid pool 1 -ctl $ctl -preset rep3; do sleep 2; done"
rock-solid volume create -pool 1 -size 1099511627776 -ctl $ctl -peers $peers -timeout 60s
sudo rock-solid node -role client -node 21 -ctl $ctl -peers $peers -listen 127.0.0.1:7210 -admin 127.0.0.1:9421 -mount 1:/mnt/rs1 >client21.log 2>&1 &
sudo rock-solid node -role client -node 22 -ctl $ctl -peers $peers -listen 127.0.0.1:7220 -admin 127.0.0.1:9422 -mount 1:/mnt/rs2 >client22.log 2>&1 &
timeout 120 bash -c "until mountpoint -q /mnt/rs1 && mountpoint -q /mnt/rs2; do sleep 1; done"
rock-solid status --nodes 127.0.0.1:9401,127.0.0.1:9411,127.0.0.1:9412,127.0.0.1:9413,127.0.0.1:9421,127.0.0.1:9422 --kubectl none || true
df -hT /mnt/rs1 /mnt/rs2

# (b) fsx from xfstests at a pinned commit.
git init -q xfstests
cd xfstests
git fetch -q --depth 1 https://github.com/kdave/xfstests.git d07dca72d2455f4ba8c660ad4c008541ccccb707
git checkout -q FETCH_HEAD
make -s -j"$(nproc)" >../xfstests-build.log 2>&1 || { tail -40 ../xfstests-build.log; exit 1; }

# (c) From here on the first disk fails, in turns: dm-flakey takes good seconds, bad seconds, and what the bad ones do.
sudo dmsetup suspend rs-bad-disk
sudo dmsetup load rs-bad-disk --table "0 $sectors flakey $loop 0 $fault"
sudo dmsetup resume rs-bad-disk

# (d) Two fsx on each client, each on a file of its own of up to 64 MB. The first two read and write past the kernel's page
# cache (-Z), so that their reads reach the disks; -S is the seed. Left out: nothing.
direct="-Z -R -W -r 4096 -w 4096 -t 4096"
# shellcheck disable=SC2086 # the options are words
{
sudo ltp/fsx -q $direct -l 67108864 --duration=$seconds -S 1 -P .. /mnt/rs1/fsx1 & a=$!
sudo ltp/fsx -q $direct -l 67108864 --duration=$seconds -S 2 -P .. /mnt/rs2/fsx2 & b=$!
sudo ltp/fsx -q -e 1 -l 67108864 --duration=$seconds -S 3 -c 40 -P .. /mnt/rs1/fsx3 & c=$!
sudo ltp/fsx -q -e 1 -l 67108864 --duration=$seconds -S 4 -c 40 -P .. /mnt/rs2/fsx4 & d=$!
}
wait $a
wait $b
wait $c
wait $d
echo "all four fsx passed"

# The pass counts only if the disk did fail, by the cluster's own account,
rock-solid status --nodes 127.0.0.1:9401,127.0.0.1:9411,127.0.0.1:9412,127.0.0.1:9413,127.0.0.1:9421,127.0.0.1:9422 --kubectl none | tee status.txt || true
curl -sf 127.0.0.1:9411/facts >facts11.json
jq -c '.. | objects | select(has("checksum_errors")) | {io_errors, checksum_errors, repaired_blocks, unrepaired_blocks}' facts11.json
case $1 in
dead) grep "(node-11) is failing: its store stopped" status.txt ;;
corrupt) jq -e '[.. | objects | .checksum_errors? // empty] | add > 0' facts11.json ;;
esac

# and if every mount and every daemon started above lived through it.
mountpoint /mnt/rs1
mountpoint /mnt/rs2
sudo kill -0 $(jobs -p)
