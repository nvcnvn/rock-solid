#!/bin/bash
# Jepsen's own test of a file system, jepsen-io/local-fs, on a rock-solid mount: it draws file operations, runs them one after another
# with the shell's tools, and compares every answer with its model of a file system.
#   scripts/suites/jepsen-local-fs.sh [SECONDS]     600 unless given
# Needs Linux 6.12 or later with FUSE and io_uring, root through sudo, Go, a JDK 11 or later, and: gnuplot graphviz leiningen xxd, and
# GNU's coreutils as the default ones, whose messages it reads (Ubuntu 26.04: coreutils-from-gnu).
# It exits with the suite's own result. The cluster's disks and logs stay in /var/lib/rs-suite.
set -euo pipefail
cd "$(dirname "$0")/../.."

# (a) rock-solid: a cluster on this machine, by the operator's own commands (docs/operator/getting-started.md).
# One control-plane voter, three storage nodes with a disk each, three copies of everything, and a mount.
scripts/build.sh ./cmd/rock-solid
sudo install -m 755 bin/rock-solid /usr/local/bin/rock-solid
sudo mkdir /var/lib/rs-suite # fails if an earlier run's cluster is still there: look at it, then remove it
sudo mkdir -p /mnt/rs
cd /var/lib/rs-suite
sudo chown "$(id -u)" .
truncate -s 8G disk1 disk2 disk3

ctl=1=127.0.0.1:7000
peers=11=127.0.0.1:7110,12=127.0.0.1:7120,13=127.0.0.1:7130
trap '[ $? = 0 ] || tail -n 40 /var/lib/rs-suite/*.log; sudo umount -l /mnt/rs || true; sudo kill $(jobs -p) || true; wait' EXIT
sudo rock-solid ctl -node 1 -voters $ctl -disk ctl.disk -format -admin 127.0.0.1:9401 >ctl.log 2>&1 &
sudo rock-solid node -node 11 -ctl $ctl -peers $peers -listen 127.0.0.1:7110 -device disk1 -admin 127.0.0.1:9411 >node11.log 2>&1 &
sudo rock-solid node -node 12 -ctl $ctl -peers $peers -listen 127.0.0.1:7120 -device disk2 -admin 127.0.0.1:9412 >node12.log 2>&1 &
sudo rock-solid node -node 13 -ctl $ctl -peers $peers -listen 127.0.0.1:7130 -device disk3 -admin 127.0.0.1:9413 >node13.log 2>&1 &
timeout 120 bash -c "until rock-solid pool 1 -ctl $ctl -preset rep3; do sleep 2; done"
rock-solid volume create -pool 1 -size 1099511627776 -ctl $ctl -peers $peers -timeout 60s
sudo rock-solid node -role client -node 21 -ctl $ctl -peers $peers -listen 127.0.0.1:7210 -admin 127.0.0.1:9421 -mount 1:/mnt/rs >client21.log 2>&1 &
timeout 120 bash -c "until mountpoint -q /mnt/rs; do sleep 1; done"
rock-solid status --nodes 127.0.0.1:9401,127.0.0.1:9411,127.0.0.1:9412,127.0.0.1:9413,127.0.0.1:9421 --kubectl none || true
df -hT /mnt/rs

# (b) local-fs at a pinned commit.
git init -q local-fs
cd local-fs
git fetch -q --depth 1 https://github.com/jepsen-io/local-fs.git 0921306efc27d89a72b9041daaf9f854c57ac980
git checkout -q FETCH_HEAD

# (c) Left out: its operation that loses writes not yet synced, which only its own file system, LazyFS, can do.
sudo mkdir -m 777 /mnt/rs/jepsen
lein run test --dir /mnt/rs/jepsen --dont lose-unfsynced-writes --concurrency 1 --time-limit "${1:-600}"

# The pass counts only if every mount and every daemon started above lived through it.
mountpoint /mnt/rs
sudo kill -0 $(jobs -p)
