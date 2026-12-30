#!/bin/bash
# The yardstick for xfstests.sh: the same cases, xfstests commit and tools on the Linux kernel's own NFS server, exporting
# ext4 to this machine over NFSv4.2.
#   scripts/suites/xfstests-nfs.sh [k/n | generic/NNN...]     all of them, the k-th of n equal parts, or the cases named
# Needs what xfstests.sh needs but Go, and nfs-kernel-server. It exits with the suite's own result; only a case that
# hangs is left out, so NFS's own failures make it red. Its files stay in /var/lib/nfs-suite.
set -euo pipefail
[ $# -gt 0 ] || set -- 1/1

# (a) Two ext4 file systems, exported by this machine's NFS server.
sudo mkdir /var/lib/nfs-suite # fails if an earlier run's files are still there: look at them, then remove them
sudo mkdir -p /mnt/test /mnt/scratch /srv/test /srv/scratch
cd /var/lib/nfs-suite
sudo chown "$(id -u)" .
truncate -s 16G test.img scratch.img
mkfs.ext4 -q test.img
mkfs.ext4 -q scratch.img
trap 'sudo umount -l /mnt/test /mnt/scratch || true; sudo exportfs -u 127.0.0.1:/srv/test 127.0.0.1:/srv/scratch || true; sudo umount /srv/test /srv/scratch || true' EXIT
sudo mount -o loop test.img /srv/test
sudo mount -o loop scratch.img /srv/scratch
sudo systemctl start nfs-server
sudo exportfs -o rw,sync,no_subtree_check,no_root_squash,fsid=1 127.0.0.1:/srv/test
sudo exportfs -o rw,sync,no_subtree_check,no_root_squash,fsid=2 127.0.0.1:/srv/scratch

# (b) xfstests at the commit xfstests.sh runs.
git init -q xfstests
cd xfstests
git fetch -q --depth 1 https://github.com/kdave/xfstests.git d07dca72d2455f4ba8c660ad4c008541ccccb707
git checkout -q FETCH_HEAD
make -s -j"$(nproc)" >../xfstests-build.log 2>&1 || { tail -40 ../xfstests-build.log; exit 1; }
cat >local.config <<EOF
export FSTYP=nfs
export NFS_MOUNT_OPTIONS="-o vers=4.2"
export TEST_DEV=127.0.0.1:/srv/test
export TEST_DIR=/mnt/test
export SCRATCH_DEV=127.0.0.1:/srv/scratch
export SCRATCH_MNT=/mnt/scratch
EOF

# (c) Left out: a case that never ended in two of three full runs, seen for up to five hours.
echo generic/795 >left-out
if [[ $1 != generic/* ]]; then
	# shellcheck disable=SC2046 # one word a case
	set -- $(cd tests && ls generic/[0-9][0-9][0-9] | awk "NR % ${1#*/} == ${1%/*} % ${1#*/}")
fi
sudo ./check -E left-out "$@"
