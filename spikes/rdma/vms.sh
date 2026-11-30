#!/bin/bash
# Two Ubuntu 24.04 arm64 Lima VMs (vz) on Lima's user-v2 network (vzNAT isolates VMs from each other), each with Soft-RoCE on it.
#   ./vms.sh create   once: create both VMs
#   ./vms.sh hold     start both and hold them until both stop; run it under the Mac's ledger:
#                     ~/.claude/bin/res run --cpu 1 --mem 8 --name "rock-solid rdma: VMs" -- ./vms.sh hold
#                     and reserve CPU for each run inside them: res run --cpu 4 --mem 1 -- limactl shell ...
#   ./vms.sh setup    in both: packages, rdma_rxe on the vzNAT interface, Go
#   ./vms.sh stop     stop both (they keep their disks)
set -euo pipefail
cd "$(dirname "$0")"
VMS=(rs-rdma1 rs-rdma2)
GO=1.27.4
REPO=$(git rev-parse --show-toplevel)

case ${1:?create|hold|setup|stop} in
create)
	for vm in "${VMS[@]}"; do
		limactl create -y --name "$vm" --vm-type vz --cpus 2 --memory 4 --disk 20 \
			--network lima:user-v2 --mount-only "$REPO" template:ubuntu-24.04
	done ;;
hold)
	for vm in "${VMS[@]}"; do limactl start -y "$vm"; done
	while [[ $(limactl list --format '{{.Status}}' "${VMS[@]}") == *Running* ]]; do sleep 60; done ;;
setup)
	for vm in "${VMS[@]}"; do
		limactl shell "$vm" sudo bash -euo pipefail -c "
			export DEBIAN_FRONTEND=noninteractive
			apt-get update -qq
			apt-get install -y -qq rdma-core ibverbs-utils perftest libibverbs-dev gcc linux-modules-extra-\$(uname -r) >/dev/null
			modprobe rdma_rxe
			rdma link show rxe0/1 >/dev/null 2>&1 || rdma link add rxe0 type rxe netdev eth0 # the user-v2 interface
			[ -x /usr/local/go/bin/go ] || curl -fsSL https://go.dev/dl/go$GO.linux-arm64.tar.gz | tar -C /usr/local -xz
			echo \"\$(hostname): \$(rdma link show rxe0/1)\"
		"
	done ;;
stop)
	for vm in "${VMS[@]}"; do limactl stop "$vm" || true; done ;;
esac
