#!/bin/bash
# Q2 and Q3 in rs-rdma1: builds cmd/vbench without and with cgo, then runs both, and the purego
# one again without the library and without a device. Run on the Mac with the VMs up:
#   ~/.claude/bin/res run --cpu 4 --mem 1 --minutes 10 -- ./vbench.sh > results-vbench.txt
set -uo pipefail
cd "$(dirname "$0")"
limactl shell rs-rdma1 bash -c '
	set -u
	cd go && export PATH=$PATH:/usr/local/go/bin GOFLAGS=-buildvcs=false
	CGO_ENABLED=0 go build -o /tmp/vbench-purego ./cmd/vbench && CGO_ENABLED=1 go build -o /tmp/vbench-cgo ./cmd/vbench || exit 1
	echo "# $(uname -r), rdma-core $(dpkg-query -W -f "\${Version}" rdma-core), $(go version | cut -d" " -f3), Lima vz VM (2 vCPU) on an M4 Pro, $(date -u +%F)"
	echo "== binaries"; file /tmp/vbench-purego | cut -d, -f1-5; ldd /tmp/vbench-purego
	echo "== RLIMIT_MEMLOCK $(ulimit -l) KiB"
	echo "== purego, CGO_ENABLED=0"; /tmp/vbench-purego
	echo "== cgo build (poll via both)"; /tmp/vbench-cgo
	echo "== no libibverbs"; sudo unshare -m sh -c "mount --bind /dev/null /usr/lib/aarch64-linux-gnu/libibverbs.so.1 && /tmp/vbench-purego"
	echo "== no device"; sudo rdma link delete rxe0; /tmp/vbench-purego; sudo rdma link add rxe0 type rxe netdev eth0
	echo "== memlock 1 MiB, no CAP_IPC_LOCK"; bash -c "ulimit -l 1024; /tmp/vbench-purego -n 100"
'
