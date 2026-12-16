#!/bin/bash
# WIP xfsfix1 review, to drop: readdir/stat xfstests cases on rock-solid at the reviewed tip.
set -u
cd "$(dirname "$0")/.."
sudo apt-get update -q >/dev/null
sudo apt-get install -yq autoconf automake libtool-bin make gcc xfsprogs xfslibs-dev uuid-dev \
	libattr1-dev libacl1-dev libaio-dev liburing-dev libcap-dev attr acl bc \
	nfs-kernel-server libtirpc-dev pkg-config time groff-base fio >/dev/null
for u in fsgqa fsgqa2 123456-fsgqa; do sudo useradd -m "$u"; done
cases="generic/035 generic/676 generic/308 generic/257 generic/285 generic/490 generic/637 generic/736 generic/001 generic/006 generic/007 generic/011 generic/013 generic/014 generic/129 generic/130 generic/240 generic/471 generic/634"
echo "=== rock-solid $(date +%T)"
RS_POSIX_BASE=/tmp/posix RS_POSIX_SRC=/tmp/posix-src RS_POSIX_MINUTES=50 XFSTESTS_ARGS="$cases" \
	scripts/posix.sh xfstests-quick > /tmp/xfs.log 2>&1
echo "posix.sh exit $?"
grep -E '^generic/|^== |FAILED|done at|^Ran:|^Failures|^Not run|xfstests:|^[+-]' /tmp/xfs.log | grep -v 'gap with NFS' | tail -90
echo "=== end $(date +%T)"
exit 1
