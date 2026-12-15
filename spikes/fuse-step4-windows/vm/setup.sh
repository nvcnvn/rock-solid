#!/bin/bash
# Fetches sources into ~/k: mainline v7.4-rc7, stable v6.12.122, libfuse 3.18.3, fstests; builds libfuse and fstests.
set -ex
mkdir -p ~/k && cd ~/k
command -v libdw-dev >/dev/null || sudo DEBIAN_FRONTEND=noninteractive apt-get install -y libdw-dev >/dev/null
[ -d mainline ] || git clone -q --depth 1 -b v7.4-rc7 https://git.kernel.org/pub/scm/linux/kernel/git/torvalds/linux.git mainline
[ -d 612 ] || git clone -q --depth 1 -b v6.12.122 https://git.kernel.org/pub/scm/linux/kernel/git/stable/linux.git 612
[ -d libfuse ] || git clone -q --depth 1 -b fuse-3.18.3 https://github.com/libfuse/libfuse.git libfuse
[ -d libfuse/build ] || (cd libfuse && meson setup build >/dev/null && ninja -C build >/dev/null)
[ -d fstests ] || git clone -q --depth 1 https://git.kernel.org/pub/scm/fs/xfs/xfstests-dev.git fstests
[ -x fstests/ltp/fsstress ] || (cd fstests && make -j8 >/dev/null 2>&1)
echo setup-ok
