#!/bin/bash
# k8s-lima.sh: the CSI driver's tests on two Lima VMs, rs-rdma1 and rs-rdma2 (2 cpu, 4 GiB each),
# from the Mac. Nothing is installed on the Mac: k3s, helm and csi-sanity live in the VMs, and the
# image is a docker-archive tar of the arm64 binary, imported into k3s's containerd.
#   up       reserve each VM's 1 cpu and 4 GB in the resource ledger and start it; returns at once
#   cluster  build the binary and start a storage cluster on rs-rdma1 outside Kubernetes: a
#            control-plane voter and one storage node over a file, pool 1 of one copy
#   sanity   csi-sanity on rs-rdma1 against the controller, node and mounter run as processes there,
#            less its check that publish refuses an unknown node: any node's daemon can mount any
#            volume, and the controller keeps no list of nodes
#   k3s      install k3s: the server on rs-rdma1, an agent on rs-rdma2
#   install  import the image into both nodes and helm-install the chart against the cluster
#   pull V   helm-install chart version V and its image as the release workflow published them to
#            GHCR, in place of an earlier install
#   incluster  helm-install the chart forming the cluster itself, a voter on rs-rdma1 and a storage
#            node on each VM over a loop device on a fresh file, pool 1 of two copies, with --wait;
#            upgrade it again, which changes nothing, restart the voter's pod, which comes back
#            leading, run pods against it, then uninstall it, which leaves the exports' claim
#   pods     two pods, one per node, write one PVC with an fsGroup; an SMB class's PVC keeps case_index
#   restart  a pod's fsynced appends go on, none lost and the volume not mounted again, across a
#            delete of its node's mounter pod
#   down     stop the cluster's processes and both VMs
# State lives in each VM under /root/csi; logs come back on failure.
set -euo pipefail
cd "$(dirname "$0")/.."
vms=(rs-rdma1 rs-rdma2)
image=ghcr.io/nvcnvn/rock-solid:csi-test
out=${RS_K8S_OUT:-${TMPDIR:-/tmp}/rs-k8s}
mkdir -p "$out"

on() { local vm=$1; shift; limactl shell --workdir / "$vm" sudo bash -euo pipefail -c "$*"; }
ip_of() { limactl shell --workdir / "$1" bash -c "ip -4 -o addr show scope global | awk '{print \$4}' | cut -d/ -f1 | head -1"; }

build() {
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o "$out/rock-solid" ./cmd/rock-solid
	for vm in "${vms[@]}"; do
		limactl copy "$out/rock-solid" "$vm:/tmp/rock-solid"
		on "$vm" 'mkdir -p /root/csi && install -m 755 /tmp/rock-solid /root/csi/rock-solid'
	done
}

# stop, run in a VM's /root/csi, kills the processes named by its arguments' pid files and waits
# until they are gone, so a new one finds its ports free.
stop='stop() { for f in "$@"; do [ -f $f.pid ] || continue; p=$(cat $f.pid); kill $p 2>/dev/null || true; while kill -0 $p 2>/dev/null; do sleep 0.2; done; rm $f.pid; done; }; stop'

# The cluster's addresses on rs-rdma1, which the CSI command lines name.
addrs() {
	ip1=$(ip_of rs-rdma1)
	ctl="1=$ip1:7000"
	peers="2=$ip1:7100"
	admin="$ip1:9400"
}

# helm_install installs the chart at $1 against the cluster, with the rest as helm's arguments.
helm_install() {
	on rs-rdma1 "export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
		helm upgrade --install rs $* --wait --timeout 5m --set monitoring.enabled=false --set exporter.nodes=$admin \
			--set cluster.ctl=$ctl --set cluster.peers=$peers --set cluster.admin=$admin"
}

# load_image imports the binary as the image into both nodes and copies the chart to rs-rdma1's /tmp/chart.
load_image() {
	dir=$(mktemp -d)
	mkdir "$dir/root"
	cp "$out/rock-solid" "$dir/root/rock-solid"
	tar -C "$dir/root" --uid 0 --gid 0 --numeric-owner -cf "$dir/layer.tar" rock-solid
	diff=$(shasum -a 256 "$dir/layer.tar" | cut -d' ' -f1)
	printf '{"architecture":"arm64","os":"linux","config":{"Entrypoint":["/rock-solid"]},"rootfs":{"type":"layers","diff_ids":["sha256:%s"]}}' "$diff" > "$dir/config.json"
	printf '[{"Config":"config.json","RepoTags":["%s"],"Layers":["layer.tar"]}]' "$image" > "$dir/manifest.json"
	tar -C "$dir" -cf "$out/image.tar" config.json manifest.json layer.tar
	rm -rf "$dir"
	for vm in "${vms[@]}"; do
		limactl copy "$out/image.tar" "$vm:/tmp/image.tar"
		on "$vm" 'k3s ctr images import /tmp/image.tar'
	done
	rm -rf "$out/chart"; cp -R charts/rock-solid "$out/chart"
	on rs-rdma1 'rm -rf /tmp/chart'
	limactl copy -r "$out/chart" rs-rdma1:/tmp/
}

case ${1:-} in
up)
	for vm in "${vms[@]}"; do
		nohup ~/.claude/bin/res run --cpu 1 --mem 4 --name "rock-solid csi: lima $vm" -- "$0" hold "$vm" > "$out/$vm.log" 2>&1 &
		echo "$vm: reservation pid $!, log $out/$vm.log"
	done ;;
hold)
	trap 'limactl stop "$2" >/dev/null 2>&1 || true' EXIT
	trap exit TERM INT HUP
	limactl start --tty=false "$2"
	echo "$2: up $(date)"
	while [ "$(limactl list --format '{{.Status}}' "$2")" = Running ]; do sleep 30; done ;;
cluster)
	build
	addrs
	on rs-rdma1 "
		cd /root/csi
		$stop ctl node controller csinode mounter
		rm -rf ctl-disk dev rec-1 rec-2; fallocate -l 2G dev
		nohup ./rock-solid ctl -node 1 -voters $ctl -disk ctl-disk -format -disk-bytes \$((512 << 20)) -max-replay-bytes \$((64 << 20)) -admin $admin -recorder rec-1 > ctl.log 2>&1 & echo \$! > ctl.pid
		nohup ./rock-solid node -node 2 -ctl $ctl -listen ${peers#2=} -device /root/csi/dev -recorder rec-2 > node.log 2>&1 & echo \$! > node.pid
		for i in \$(seq 60); do ./rock-solid pool 1 -ctl $ctl -replicas 1 -min-live 1 -failure-domain disk -pg-count 8 -timeout 5s && exit 0; sleep 1; done
		tail -30 ctl.log node.log; exit 1" ;;
sanity)
	addrs
	on rs-rdma1 "
		command -v csi-sanity >/dev/null || {
			command -v go >/dev/null || { curl -fsSL https://go.dev/dl/go1.27.5.linux-arm64.tar.gz | tar -C /usr/local -xz; ln -sf /usr/local/go/bin/go /usr/local/bin/go; }
			GOBIN=/usr/local/bin GOTOOLCHAIN=local go install github.com/kubernetes-csi/csi-test/v5/cmd/csi-sanity@${RS_CSI_TEST:-v5.6.0}
		}
		cd /root/csi; mkdir -p s
		$stop controller csinode mounter
		nohup ./rock-solid csi controller -endpoint unix:///root/csi/s/c.sock -ctl $ctl -peers $peers -admin $admin > controller.log 2>&1 & echo \$! > controller.pid
		nohup ./rock-solid csi mounter -socket /root/csi/s/m.sock -node-name rs-rdma1 -ctl $ctl -peers $peers > mounter.log 2>&1 & echo \$! > mounter.pid
		nohup ./rock-solid csi node -endpoint unix:///root/csi/s/n.sock -node-id rs-rdma1 -mounter /root/csi/s/m.sock > csinode.log 2>&1 & echo \$! > csinode.pid
		sleep 2
		printf 'pool: \"1\"\n' > params.yaml
		csi-sanity --csi.endpoint=/root/csi/s/n.sock --csi.controllerendpoint=/root/csi/s/c.sock \
			--csi.testvolumeparameters=params.yaml --csi.testvolumesize=\$((64 << 20)) \
			--csi.stagingdir=/root/csi/s/staging --csi.mountdir=/root/csi/s/target \
			--ginkgo.timeout=20m --ginkgo.skip='should fail when the node does not exist' ${RS_SANITY_ARGS:-} 2>&1 | tee sanity.log | tail -40
		test \${PIPESTATUS[0]} -eq 0" ;;
k3s)
	ip1=$(ip_of rs-rdma1)
	ip2=$(ip_of rs-rdma2)
	iface() { limactl shell --workdir / "$1" bash -c "ip -4 -o addr show scope global | awk '{print \$2}' | head -1"; }
	on rs-rdma1 "systemctl is-active -q k3s || curl -sfL https://get.k3s.io | INSTALL_K3S_EXEC='server --node-ip $ip1 --flannel-iface $(iface rs-rdma1) --disable traefik --disable metrics-server --write-kubeconfig-mode 644' sh -"
	token=$(on rs-rdma1 'cat /var/lib/rancher/k3s/server/node-token')
	on rs-rdma2 "systemctl is-active -q k3s-agent || curl -sfL https://get.k3s.io | K3S_URL=https://$ip1:6443 K3S_TOKEN=$token INSTALL_K3S_EXEC='agent --node-ip $ip2 --flannel-iface $(iface rs-rdma2)' sh -"
	on rs-rdma1 'command -v helm >/dev/null || curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash'
	on rs-rdma1 'for i in $(seq 60); do [ "$(k3s kubectl get nodes --no-headers 2>/dev/null | grep -c " Ready")" = 2 ] && exit 0; sleep 2; done; k3s kubectl get nodes; exit 1' ;;
install)
	build
	addrs
	load_image
	helm_install /tmp/chart --set image.repository=${image%:*} --set image.tag=${image##*:} --set image.pullPolicy=Never
	# The image keeps its tag, and the DaemonSets roll only when deleted: delete the driver's pods so
	# they run the new binary, and wait for their successors.
	on rs-rdma1 "export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
		for app in csi-controller csi-node mounter; do kubectl delete pod -l app.kubernetes.io/name=rock-solid-\$app --wait; done
		for app in csi-controller csi-node mounter; do
			for _ in \$(seq 60); do kubectl wait --for=condition=Ready pod -l app.kubernetes.io/name=rock-solid-\$app --timeout=5s 2>/dev/null && break; sleep 2; done
			kubectl wait --for=condition=Ready pod -l app.kubernetes.io/name=rock-solid-\$app --timeout=5s
		done" ;;
incluster)
	build
	load_image
	ip1=$(ip_of rs-rdma1)
	ip2=$(ip_of rs-rdma2)
	on rs-rdma1 "KUBECONFIG=/etc/rancher/k3s/k3s.yaml helm uninstall rs --wait 2>/dev/null || true; cd /root/csi && $stop ctl node controller csinode mounter"
	dev=()
	for vm in "${vms[@]}"; do
		dev[${#dev[@]}]=$(on "$vm" 'rm -rf /var/lib/rock-solid; cd /root/csi
			losetup -j /root/csi/disk | cut -d: -f1 | xargs -r -n1 losetup -d
			rm -f disk; fallocate -l 2G disk; losetup -f --show /root/csi/disk')
	done
	on rs-rdma1 "cat > /tmp/incluster.yaml <<YAML
mode: incluster
voters: [{name: lima-rs-rdma1, node: 1, address: \"$ip1:7000\"}]
storage:
  nodes:
    - {name: lima-rs-rdma1, node: 2, listen: \"$ip1:7100\", devices: [${dev[0]}]}
    - {name: lima-rs-rdma2, node: 3, listen: \"$ip2:7100\", devices: [${dev[1]}]}
pool: {id: 1, preset: rep2}
monitoring: {enabled: false}
image: {repository: ${image%:*}, tag: ${image##*:}, pullPolicy: Never}
YAML
		export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
		helm install rs /tmp/chart -f /tmp/incluster.yaml --wait --timeout 5m
		helm upgrade rs /tmp/chart -f /tmp/incluster.yaml --wait --timeout 2m
		kubectl delete pod -l app.kubernetes.io/name=rock-solid-voter --wait
		timeout 120 bash -c 'until /root/csi/rock-solid pool 1 -ctl 1=$ip1:7000 -preset rep2 -timeout 5s; do sleep 2; done'
		[ \$(kubectl get pod -l app.kubernetes.io/name=rock-solid-voter -o jsonpath='{.items[0].status.containerStatuses[0].restartCount}') = 0 ]"
	limactl copy scripts/k8s-pods.yaml rs-rdma1:/tmp/k8s-pods.yaml
	limactl copy scripts/k8s-pods-test.sh rs-rdma1:/tmp/k8s-pods-test.sh
	on rs-rdma1 "RS_CTL=1=$ip1:7000 RS_PEERS=2=$ip1:7100,3=$ip2:7100 bash -euo pipefail /tmp/k8s-pods-test.sh
		export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
		helm uninstall rs --wait
		kubectl delete pvc rs-meta-exports"
	for vm in "${vms[@]}"; do
		on "$vm" 'rm -rf /var/lib/rock-solid; losetup -j /root/csi/disk | cut -d: -f1 | xargs -r -n1 losetup -d; rm -f /root/csi/disk'
	done ;;
pull)
	addrs
	# The DaemonSets roll only when deleted, so an upgrade would keep the old image's pods.
	on rs-rdma1 'KUBECONFIG=/etc/rancher/k3s/k3s.yaml helm uninstall rs --wait 2>/dev/null || true'
	helm_install oci://ghcr.io/nvcnvn/charts/rock-solid --version "${2:?usage: $0 pull <chart version>}" ;;
pods)
	limactl copy scripts/k8s-pods.yaml rs-rdma1:/tmp/k8s-pods.yaml
	addrs
	limactl copy scripts/k8s-pods-test.sh rs-rdma1:/tmp/k8s-pods-test.sh
	on rs-rdma1 "RS_CTL=$ctl RS_PEERS=$peers bash -euo pipefail /tmp/k8s-pods-test.sh" ;;
restart)
	limactl copy scripts/k8s-restart-test.sh rs-rdma1:/tmp/k8s-restart-test.sh
	on rs-rdma1 'bash -euo pipefail /tmp/k8s-restart-test.sh' ;;
down)
	on rs-rdma1 "cd /root/csi 2>/dev/null && $stop ctl node controller csinode mounter" || true
	for vm in "${vms[@]}"; do limactl stop "$vm" || true; done ;;
*) sed -n '2,22p' "$0" >&2; exit 2 ;;
esac
