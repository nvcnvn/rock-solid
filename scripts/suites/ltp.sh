#!/bin/bash
# The Linux Test Project's tests of files, on a rock-solid mount.
#   scripts/suites/ltp.sh [LIST...] [KIRK OPTION...]     its lists (runtest/ in LTP), those of files and locks unless named;
#                                                       ltp.sh syscalls --run-pattern "^fcntl11$" runs one test
# Needs Linux 6.12 or later with FUSE and io_uring, root through sudo, Go, and: acl attr autoconf automake bc bison flex gcc jq
# libacl1-dev libaio-dev libattr1-dev libcap-dev m4 make pkg-config python3 quota xfsprogs.
# It exits with failure if LTP's report counts a failed or broken test. The cluster's disks and logs stay in /var/lib/rs-suite.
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

# (b) LTP at the commit of its release 20260930, with kirk, its runner, at the commit LTP names.
git init -q ltp-source
cd ltp-source
git fetch -q --depth 1 https://github.com/linux-test-project/ltp.git 2279d708c817db657611a30c427c7d06c4360049
git checkout -q FETCH_HEAD
git submodule -q update --init --depth 1 tools/kirk/kirk-src
{ make autotools && ./configure --prefix=/var/lib/rs-suite/ltp && make -j"$(nproc)" && make install; } >../ltp-build.log 2>&1 || { tail -40 ../ltp-build.log; exit 1; }

# (c) Left out: the tests below, each with its reason.
cat >../left-out <<'END'
# they read every file of /dev, /proc and /sys, none of which is on the mount
^read_all_(dev|proc|sys)$
^proc01$
# it runs files of LTP's own directory, which is not on the mount
^binfmt_misc02$
# F_GETLK names the wrong lock, or process 0, after the holder changes part of its locks: issue 658
^fcntl(11|19|20|21)(_64)?$
# stat shows a write's time only once the file is synced or closed: issue 660
^copy_file_range03$
# renameat2's flags are refused: issue 657
^renameat20[12]$
# expects epoll to refuse a regular file, which Linux does not do on any FUSE mount
^epoll_ctl06$
# it looks up the block device under a file of the mount, which a network file system does not have, and stops there
^ioctl_loop05$
# it sets a file's immutable flag, which our mounts do not offer
^setxattr03$
END
# Not in the lists below: ltp-aiodio.part1, whose 140 tests all look up the block device as ioctl_loop05 does.
[ $# -gt 0 ] || set -- fs fs_bind fs_perms_simple dio ltp-aiodio.part2 ltp-aiodio.part3 ltp-aiodio.part4 fcntl-locktests
cd ../ltp
sudo mkdir -m 777 /mnt/rs/ltp
# Some tests format a small disk of their own, once for every file system Linux has; ext4 alone will do, as they test Linux's.
sudo env LTPROOT="$PWD" TMPDIR=/mnt/rs/ltp LTP_SINGLE_FS_TYPE=ext4 ./kirk --no-colors --suite-timeout 18000 --skip-file ../left-out --json-report ../report.json --run-suite "$@"

# kirk exits with success whatever the tests said, so its report decides.
jq .stats ../report.json
jq -r '.results[] | select(.status == "fail" or .status == "brok") | "== FAILED \(.test_fqn)\n\(.test.log)"' ../report.json
jq -e '.stats.passed > 0 and all(.results[]; .status != "fail" and .status != "brok")' ../report.json

# The pass counts only if every mount and every daemon started above lived through it.
mountpoint /mnt/rs
sudo kill -0 $(jobs -p)
