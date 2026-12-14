#!/bin/bash
# WIP #213: nfsparity's posix.sh, one xfstests case, on a runner that has xfstests' packages; status/facts while it runs.
set -u
cd "$(dirname "$0")/.."
cp bug213/posix.sh scripts/posix.sh
cp bug213/posix-expected.txt scripts/posix-expected.txt
sudo touch /tmp/bug213.log && sudo truncate -s0 /tmp/bug213.log && sudo chmod 666 /tmp/bug213.log
(
	while sleep 20; do
		w=$(ls -d "$HOME"/posix/run.* 2>/dev/null | head -1)
		[ -x "$w/rock-solid" ] || continue
		c=$(pgrep -af "rock-solid node -node 2 " | grep -o -- '-ctl [^ ]*' | head -1)
		[ -n "$c" ] || continue
		echo "=== $(date +%T) status mounts"
		timeout 20 "$w/rock-solid" status mounts $c -group 1 2>&1 | head -30
		echo "=== $(date +%T) facts"
		timeout 20 "$w/rock-solid" facts $c -group 1 2>&1 | head -30
		echo "=== $(date +%T) mounts"; grep rock-solid /proc/self/mountinfo
	done
) >/tmp/bug213-cli.log 2>&1 &
loop=$!
RS_POSIX_MINUTES=${RS_POSIX_MINUTES:-30} XFSTESTS_ARGS="${XFSTESTS_ARGS:-generic/313}" scripts/posix.sh xfstests-quick 2>&1 | tail -40
kill $loop
echo "=== cli log"; head -c 20000 /tmp/bug213-cli.log
echo "=== debug log ($(wc -l </tmp/bug213.log) lines)"; head -100 /tmp/bug213.log; echo ...; tail -60 /tmp/bug213.log
