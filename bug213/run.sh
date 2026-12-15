#!/bin/bash
# WIP #213 repro on a hosted runner: nfsparity's posix.sh, one xfstests case, status/facts while it runs.
set -u
cd "$(dirname "$0")/.."
sudo apt-get update -q >/dev/null
sudo apt-get install -yq autoconf automake libtool-bin make gcc xfsprogs xfslibs-dev uuid-dev \
	libattr1-dev libacl1-dev libaio-dev liburing-dev libcap-dev attr acl bc \
	nfs-kernel-server libtirpc-dev pkg-config time groff-base fio >/dev/null
for u in fsgqa fsgqa2 123456-fsgqa; do sudo useradd -m "$u"; done
cp bug213/posix.sh scripts/posix.sh
cp bug213/posix-expected.txt scripts/posix-expected.txt
sudo touch /tmp/bug213.log && sudo chmod 666 /tmp/bug213.log
(
	while sleep 20; do
		w=$(ls -d /tmp/posix/run.* 2>/dev/null | head -1)
		[ -x "$w/rock-solid" ] || continue
		c=$(pgrep -af "rock-solid node -node 2 " | grep -o -- '-ctl [^ ]*' | head -1)
		[ -n "$c" ] || continue
		echo "=== $(date +%T) status mounts"
		timeout 20 "$w/rock-solid" status mounts $c -group 1 2>&1 | head -30
		echo "=== $(date +%T) facts"
		timeout 20 "$w/rock-solid" facts $c -group 1 2>&1 | head -30
	done
) >/tmp/bug213-cli.log 2>&1 &
loop=$!
RS_POSIX_BASE=/tmp/posix RS_POSIX_SRC=/tmp/posix-src RS_POSIX_MINUTES=${RS_POSIX_MINUTES:-35} XFSTESTS_ARGS="${XFSTESTS_ARGS:-generic/286 generic/287 generic/288 generic/289 generic/290 generic/291 generic/292 generic/293 generic/294 generic/295 generic/296 generic/301 generic/302 generic/303 generic/304 generic/305 generic/306 generic/307 generic/308 generic/309 generic/312 generic/313 generic/314}" XFSTESTS_CASES=generic/313 scripts/posix.sh xfstests-quick 2>&1 | grep -v "gap with NFS" | tail -150
kill $loop
echo "=== cli log"; tail -c 30000 /tmp/bug213-cli.log
echo "=== debug log ($(wc -l </tmp/bug213.log) lines)"; grep -v "machine purge read" /tmp/bug213.log | head -150; echo ...; grep -v "machine purge read\|drainAsks\|mount drain recv" /tmp/bug213.log | tail -300
exit 1
