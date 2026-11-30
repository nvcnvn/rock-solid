#!/bin/bash
# Q1: ibv_devinfo, then perftest's SEND latency and bandwidth from rs-rdma1 to rs-rdma2 over
# Soft-RoCE, and ping's round trip on the same network for scale. Run on the Mac with the VMs up:
#   ~/.claude/bin/res run --cpu 4 --mem 1 --minutes 10 -- ./perftest.sh > results-perftest.txt
set -uo pipefail
cd "$(dirname "$0")"
server=$(limactl shell rs-rdma2 ip -o -4 addr show eth0 | awk '{split($4,a,"/"); print a[1]}')
echo "# $(limactl shell rs-rdma1 uname -r), $(limactl shell rs-rdma1 dpkg-query -W -f '${Version}' rdma-core) rdma-core, perftest $(limactl shell rs-rdma1 dpkg-query -W -f '${Version}' perftest), two Lima vz VMs (2 vCPU) on an M4 Pro, Lima user-v2 network, $(date -u +%F)"
limactl shell rs-rdma1 ibv_devinfo -v | grep -E 'hca_id|transport|fw_ver|node_guid|max_qp:|max_cqe|max_mr_size|state|active_mtu|GID\['
echo "== ping"
limactl shell rs-rdma1 ping -c 20 -i 0.2 -q "$server" | tail -1
run() {
	echo "== $1 (rdma2 serves, rdma1 sends)"
	limactl shell rs-rdma2 timeout 120 $1 -d rxe0 -x 1 -F > /tmp/perftest-server.out 2>&1 &
	sleep 2
	limactl shell rs-rdma1 timeout 120 $1 -d rxe0 -x 1 -F "$server" 2>&1 | grep -E '^ *[0-9#]'
	wait
}
for s in 64 4096 65536 1048576; do run "ib_send_lat -s $s -n 500"; done
run "ib_send_bw -a -n 1000"
