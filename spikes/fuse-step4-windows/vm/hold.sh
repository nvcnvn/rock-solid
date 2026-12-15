#!/bin/bash
# Holds the ledger booking for VM study-ws4-build until the file "done" appears beside this script; then stops the VM.
d=$(cd "$(dirname "$0")" && pwd); vm=study-ws4-build
limactl list -q | grep -qx $vm || limactl create --tty=false --name $vm "$d/$vm.yaml" || exit 1
limactl start --tty=false $vm || exit 1
while [ ! -e "$d/done" ]; do sleep 30; done
limactl stop $vm
