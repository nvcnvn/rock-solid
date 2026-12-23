#!/bin/bash
# after, before, before, after on one machine, so a drift of its disk falls on both. The test's own temporary directory holds its disks.
set -euo pipefail
export RS_URING_DIR=$HOME/roomfix-bench-disks
df -h $HOME | tail -1; nproc
go test -c -o /tmp/after ./cmd/rock-solid
git apply zz_before.patch
go test -c -o /tmp/before ./cmd/rock-solid
cd cmd/rock-solid
for w in ${ORDER:-after before before after}; do
	/tmp/$w -test.v -test.timeout 9m -test.run '^TestShareThroughput$' > /tmp/$w.log 2>&1 || { echo "$w failed"; tail -40 /tmp/$w.log; exit 1; }
	grep -E "RESULT|disks map|^--- " /tmp/$w.log | sed "s/^/$w /"
done
