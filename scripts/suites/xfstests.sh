#!/bin/bash
# xfstests, the suite Linux's own file systems are tested with: every generic case, on rock-solid mounts.
#   scripts/suites/xfstests.sh [k/n | generic/NNN...]     all of them, the k-th of n equal parts, or the cases named
# Needs Linux 6.12 or later with FUSE and io_uring, root through sudo, Go, and: acl attr autoconf automake bc dbench fio gawk gcc
# libacl1-dev libaio-dev libattr1-dev libcap-dev libgdbm-dev libtool-bin liburing-dev make psmisc quota uuid-dev uuid-runtime
# xfslibs-dev xfsprogs, the users fsgqa, fsgqa2 and 123456-fsgqa, and
# GNU's coreutils as the default ones, whose messages the cases compare (Ubuntu 26.04: coreutils-from-gnu).
# It exits with the suite's own result. The cluster's disks and logs stay in /var/lib/rs-suite.
set -euo pipefail
cd "$(dirname "$0")/../.."
[ $# -gt 0 ] || set -- 1/1

# (a) rock-solid: a cluster on this machine, by the operator's own commands (docs/operator/getting-started.md).
# One control-plane voter, three storage nodes with a disk each, three copies of everything, and a client
# that mount(8) starts for each mount of volume 1 or 2, as xfstests mounts and unmounts them hundreds of times.
scripts/build.sh ./cmd/rock-solid
sudo install -m 755 bin/rock-solid /usr/local/bin/rock-solid
sudo mkdir /var/lib/rs-suite # fails if an earlier run's cluster is still there: look at it, then remove it
sudo mkdir -p /mnt/test /mnt/scratch
cd /var/lib/rs-suite
sudo chown "$(id -u)" .
truncate -s 16G disk1 disk2 disk3

ctl=1=127.0.0.1:7000
peers=11=127.0.0.1:7110,12=127.0.0.1:7120,13=127.0.0.1:7130
trap '[ $? = 0 ] || { tail -n 40 /var/lib/rs-suite/*.log; journalctl -n 200 -u "rs-client-*"; }; sudo umount -l /mnt/test /mnt/scratch || true; sudo systemctl stop "rs-client-*" || true; sudo kill $(jobs -p) || true; wait' EXIT
sudo rock-solid ctl -node 1 -voters $ctl -disk ctl.disk -format -admin 127.0.0.1:9401 >ctl.log 2>&1 &
sudo rock-solid node -node 11 -ctl $ctl -peers $peers -listen 127.0.0.1:7110 -device disk1 -admin 127.0.0.1:9411 >node11.log 2>&1 &
sudo rock-solid node -node 12 -ctl $ctl -peers $peers -listen 127.0.0.1:7120 -device disk2 -admin 127.0.0.1:9412 >node12.log 2>&1 &
sudo rock-solid node -node 13 -ctl $ctl -peers $peers -listen 127.0.0.1:7130 -device disk3 -admin 127.0.0.1:9413 >node13.log 2>&1 &
timeout 120 bash -c "until rock-solid pool 1 -ctl $ctl -preset rep3; do sleep 2; done"
# 8 PiB, far over the disks: a volume's size caps the length of its files, holes included, and the suite makes some
# files of nearly 1 PiB that hold almost nothing.
rock-solid volume create -pool 1 -size 9007199254740992 -ctl $ctl -peers $peers -timeout 60s
rock-solid volume create -pool 1 -size 9007199254740992 -ctl $ctl -peers $peers -timeout 60s
sudo tee /sbin/mount.fuse.rock-solid >/dev/null <<EOF
#!/bin/bash
# mount.fuse.rock-solid rock-solid:<volume> <dir> [-o options]: called by mount(8) for -t fuse.rock-solid
case "\$*" in *remount*) exec mount -i -o "\$4" "\$2" ;; esac
echo \$((\$(cat /var/lib/rs-suite/clients 2>/dev/null || echo 100) + 1)) >/var/lib/rs-suite/clients
n=\$(cat /var/lib/rs-suite/clients)
unit=rs-client-\$(systemd-escape "\$2")
systemctl stop "\$unit" 2>/dev/null
systemd-run -q --collect --unit "\$unit" rock-solid node -role client -node \$n -ctl $ctl -peers $peers \\
	-listen 127.0.0.1:\$((10000 + 2 * n)) -admin 127.0.0.1:\$((10001 + 2 * n)) -mount "\${1#rock-solid:}:\$2"
for i in \$(seq 60); do mountpoint -q "\$2" && break; sleep 1; done
# rock-solid mounts with nosuid and nodev, the safer choice; mount(8)'s own default, which the cases expect, is neither.
# After that come the options a case asks for.
flags=suid,dev
for o in \${4//,/ }; do case \$o in nosuid | nodev | noexec | ro | noatime | nodiratime) flags+=,\$o ;; esac; done
exec mount -i -o remount,bind,\$flags "\$2"
EOF
sudo chmod 755 /sbin/mount.fuse.rock-solid
rock-solid status --nodes 127.0.0.1:9401,127.0.0.1:9411,127.0.0.1:9412,127.0.0.1:9413 --kubectl none || true

# (b) xfstests at a pinned commit.
git init -q xfstests
cd xfstests
git fetch -q --depth 1 https://github.com/kdave/xfstests.git d07dca72d2455f4ba8c660ad4c008541ccccb707
git checkout -q FETCH_HEAD
# xfstests knows the mount type fuse, and df says fuse.rock-solid.
sed -i 's|s/fuse.ceph-fuse/ceph-fuse/|s/fuse.rock-solid/fuse/|' common/rc && grep -q 's/fuse.rock-solid/fuse/' common/rc
make -s -j"$(nproc)" >../xfstests-build.log 2>&1 || { tail -40 ../xfstests-build.log; exit 1; }
cat >local.config <<EOF
export FSTYP=fuse
export FUSE_SUBTYP=.rock-solid
export TEST_DEV=rock-solid:1
export TEST_DIR=/mnt/test
export SCRATCH_DEV=rock-solid:2
export SCRATCH_MNT=/mnt/scratch
EOF

# (c) Left out: the cases below, each with its reason. A case xfstests itself skips, as one that needs a block device,
# it lists as "Not run" with its own reason.
cat >left-out <<EOF
generic/003 # reads do not update a file's access time: issue 654
generic/192 # the same
generic/099 # setfacl is accepted and its ACLs are not applied: issue 655
generic/319 # the same
generic/375 # the same
generic/444 # the same
generic/697 # the same
generic/213 # fallocate reserves no space: issue 208
generic/701 # the same
generic/504 # /proc/locks does not list a lock the daemon keeps: issue 656
generic/631 # overlayfs needs a rename we refuse for its upper layer: issue 657
generic/798 # expects unsynced writes in the kernel's page cache; ours wait in the daemon: docs/design/alternatives.md
EOF
if [[ $1 != generic/* ]]; then
	# shellcheck disable=SC2046 # one word a case
	set -- $(cd tests && ls generic/[0-9][0-9][0-9] | awk "NR % ${1#*/} == ${1%/*} % ${1#*/}")
fi
sudo ./check -E left-out "$@"

# The pass counts only if every daemon started above lived through it.
sudo kill -0 $(jobs -p)
