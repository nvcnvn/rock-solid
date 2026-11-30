#!/bin/bash
# Q4 in rs-rdma1: the shared network suite (internal/loop/nettest) on the spike's driver over
# Soft-RoCE, built without cgo. Run on the Mac with the VMs up:
#   ~/.claude/bin/res run --cpu 4 --mem 1 --minutes 10 -- ./suite.sh > results-suite.txt
cd "$(dirname "$0")"
limactl shell rs-rdma1 bash -c '
	cd go && export PATH=$PATH:/usr/local/go/bin GOFLAGS=-buildvcs=false CGO_ENABLED=0 GOMEMLIMIT=2GiB
	echo "# $(uname -r), rdma-core $(dpkg-query -W -f "\${Version}" rdma-core), $(go version | cut -d" " -f3), Lima vz VM (2 vCPU) on an M4 Pro, $(date -u +%F)"
	timeout 300 go test -count=1 -v -run TestTheNetworkSuiteOnSoftRoCE ./rdmanet 2>&1
'
