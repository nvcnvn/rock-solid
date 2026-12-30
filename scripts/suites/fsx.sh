#!/bin/bash
# fsx, the file system exerciser, for 30 minutes (or the minutes given) on two rock-solid clients of one volume: random
# reads, writes, mapped reads and writes, truncates and hole punches, every byte read checked against what fsx wrote.
#   scripts/suites/fsx.sh [minutes]
# Needs Linux 6.12 or later with FUSE and io_uring, root through sudo, Go, and: autoconf automake libtool-bin gcc make xfslibs-dev uuid-dev libattr1-dev libacl1-dev libaio-dev liburing-dev libcap-dev.
# It exits with the suite's own result. The cluster's disks and logs stay in /var/lib/rs-suite.
set -euo pipefail
seconds=$((${1:-30} * 60))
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

ctl=1=127.0.0.1:7000
peers=11=127.0.0.1:7110,12=127.0.0.1:7120,13=127.0.0.1:7130
trap '[ $? = 0 ] || tail -n 40 /var/lib/rs-suite/*.log; sudo umount -l /mnt/rs1 /mnt/rs2 || true; sudo kill $(jobs -p) || true; wait' EXIT
sudo rock-solid ctl -node 1 -voters $ctl -disk ctl.disk -format -admin 127.0.0.1:9401 >ctl.log 2>&1 &
sudo rock-solid node -node 11 -ctl $ctl -peers $peers -listen 127.0.0.1:7110 -device disk1 -admin 127.0.0.1:9411 >node11.log 2>&1 &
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

# (c) Two fsx on each client, each on a file of its own. -e 1 also writes past the end of the file through mappings; -c 40
# closes and opens the file again one operation in 40; -S is the seed. Left out: nothing.
sudo ltp/fsx -q -e 1 --duration=$seconds -S 1 -P .. /mnt/rs1/fsx1 & a=$!
sudo ltp/fsx -q -e 1 --duration=$seconds -S 2 -P .. /mnt/rs2/fsx2 & b=$!
sudo ltp/fsx -q -e 1 --duration=$seconds -S 3 -c 40 -P .. /mnt/rs1/fsx3 & c=$!
sudo ltp/fsx -q -e 1 --duration=$seconds -S 4 -c 40 -P .. /mnt/rs2/fsx4 & d=$!
wait $a
wait $b
wait $c
wait $d
echo "all four fsx passed"

# The pass counts only if every mount and every daemon started above lived through it.
mountpoint /mnt/rs1
mountpoint /mnt/rs2
sudo kill -0 $(jobs -p)
