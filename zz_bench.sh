#!/bin/bash
# before, after, after, before on one machine, so a drift of its disk falls on both. Each run has a directory of its own, which its test empties.
set -euo pipefail
df -h $HOME /dev/shm; nproc; free -g | head -2
go test -c -o /tmp/after ./cmd/rock-solid
git apply zz_before.patch
go test -c -o /tmp/before ./cmd/rock-solid
cd cmd/rock-solid
n=0
round() {
	for w in ${ORDER:-before after after before}; do
		n=$((n + 1))
		RS_URING_DIR=$2/roomfix-bench-$n SHARE_FLIGHT=$3 SHARE_GB=$4 /tmp/$w -test.v -test.timeout 9m -test.run '^TestShareThroughput$' > /tmp/$w.log 2>&1 || { echo "$1 $w failed"; grep -vE "facts \{|RESULT" /tmp/$w.log | cut -c1-600 | head -40; bad=1; }
		grep -E "RESULT|closes|^--- " /tmp/$w.log | sed "s/^/$1 $w /"
	done
}
round mem8 /dev/shm 8 1
round mem32 /dev/shm 32 1
ORDER=after round disk $HOME 32 3
exit ${bad:-0}
