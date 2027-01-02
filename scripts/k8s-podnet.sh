#!/bin/bash
# k8s-podnet.sh [step...]: the chart against storage that listens on a second network, which neither the Kubernetes nodes nor an
# ordinary pod reaches: only a pod whose annotation asks Multus for a macvlan interface on it. Every mounter pod so has a
# network of its own, and a new address at each start. Without steps it runs all, then down:
#   build     this checkout's image under two tags, and the load's (k8s-upgrade.sh)
#   cluster   kind, three nodes, each with a port on the second network and no address there; Multus; and a voter and two storage
#             nodes in containers on that network alone
#   refused   install.md's reachability test and a volume say which address they cannot reach, with the chart's defaults and with
#             only the controller on the second network
#   attached  the mounters take the second network, and a pod a node writes and reads one volume (k8s-upgrade.py load)
#   restarts  under that load a node's mounter pod is deleted, deleted with no grace, killed with its interface down, so that the
#             storage hears no end of its connections, and replaced by another image; its node plugin pod is deleted; its
#             interface goes down and comes back. Each new mounter has another address and adopts the mount; no pod of the load
#             sees an error, and at the end each reads what all wrote
#   gap       a mounter pod is deleted and for 35 s, past the session's lease, none can have the network: every line
#             acknowledged by fsync is there once one has, and a call that failed said so
#   teeth     a node's mounter and node plugin pods deleted at once lose the mount, which the load reports
#   down      deletes it all
# What it needs is k8s-upgrade.sh's, on amd64.
set -euo pipefail
. "$(dirname "$0")/k8s-upgrade.sh"
work=${RS_WORK:-$HOME/.cache/rock-solid/k8s-podnet}
export KUBECONFIG=$work/kubeconfig XDG_CONFIG_HOME=$work/config ROCK_SOLID_NODES=10.77.0.11:9401,10.77.0.12:9400,10.77.0.13:9400
mkdir -p "$work/log"
MULTUS=v4.3.2 MULTUS_COMMIT=1d81062afcb32eb7290fa28bcbc482c3d0c5cae9
CNI=v1.10.0
ctl=1=10.77.0.11:7000
peers=11=10.77.0.12:7100,12=10.77.0.13:7100
addresses=(10.77.0.11:7000 10.77.0.11:9401 10.77.0.12:7100 10.77.0.12:7101 10.77.0.13:7100 10.77.0.13:7101)
# shellcheck disable=SC2154 # k8s-upgrade.sh sets it.
victim=${nodes[1]}

step_build() {
	local b
	say "building $(git rev-parse --short HEAD)"
	mkdir -p "$work/image"
	compile new
	cp "$work/rs-new" "$work/image/rock-solid"
	for b in new same; do
		printf 'FROM scratch\nCOPY rock-solid /rock-solid\nENTRYPOINT ["/rock-solid"]\nLABEL tag=%s\n' "$b" | docker build -q -t "rs-upgrade:$b" -f - "$work/image"
	done
	load_image
}

storage() { # name, address, argument...
	local name=$1 ip=$2
	shift 2
	docker run -d --name "$name" --restart unless-stopped --privileged --network rs-podnet --ip "$ip" -v "$work/$name:/var/lib/rock-solid" rs-upgrade:new "$@" >/dev/null
}

step_cluster() {
	local i n dev
	[ -e /dev/fuse ] || sudo modprobe fuse
	sudo modprobe macvlan
	[ "$(sysctl -n kernel.io_uring_disabled 2>/dev/null || echo 0)" = 0 ] || die "io_uring is disabled: sysctl kernel.io_uring_disabled=0"
	say "the storage, on a second network"
	docker network create --internal --subnet 10.77.0.0/24 --ip-range 10.77.0.64/28 rs-podnet >/dev/null
	mkdir -p "$work"/rs-podnet-{ctl,11,12}
	for i in 11 12; do truncate -s 4G "$work/rs-podnet-$i/disk"; done
	storage rs-podnet-ctl 10.77.0.11 ctl -node 1 -voters "$ctl" -disk /var/lib/rock-solid/ctl.disk -format -disk-bytes $((512 << 20)) -max-replay-bytes $((64 << 20)) -admin 10.77.0.11:9401
	storage rs-podnet-11 10.77.0.12 node -node 11 -ctl "$ctl" -peers "$peers" -listen 10.77.0.12:7100 -device /var/lib/rock-solid/disk -admin 10.77.0.12:9400
	storage rs-podnet-12 10.77.0.13 node -node 12 -ctl "$ctl" -peers "$peers" -listen 10.77.0.13:7100 -device /var/lib/rock-solid/disk -admin 10.77.0.13:9400
	timeout 180 bash -c "until '$work/rs-new' pool 1 -ctl $ctl -preset rep2 -timeout 5s; do sleep 2; done"
	kubernetes rs-upgrade:{new,same,load}
	curl -fsSL --retry 3 -o "$work/cni.tgz" "https://github.com/containernetworking/plugins/releases/download/$CNI/cni-plugins-linux-amd64-$CNI.tgz"
	echo "ce8603d6a1bd448efba5bd6dc44f38dce349f821aa57e1bb354b52628ebf1853  $work/cni.tgz" | sha256sum -c
	i=0
	for n in "${nodes[@]}"; do
		docker network connect rs-podnet "$n"
		dev=$(docker exec "$n" ip -o -4 addr show | awk '/ 10\.77\.0\./ { print $2 }')
		docker exec "$n" ip addr flush dev "$dev"
		docker exec -i "$n" tar -C /opt/cni/bin -xz ./macvlan ./host-local <"$work/cni.tgz"
		docker exec "$n" mkdir -p /etc/cni/multus/net.d
		# A range a node, since host-local counts on each node alone; it gives a new pod the next address, not the last one's.
		docker exec -i "$n" tee /etc/cni/multus/net.d/storage.conf <<JSON
{"cniVersion": "0.3.1", "name": "storage", "type": "macvlan", "master": "$dev", "mode": "bridge",
 "ipam": {"type": "host-local", "ranges": [[{"subnet": "10.77.0.0/24", "rangeStart": "10.77.0.$((100 + 40 * i))", "rangeEnd": "10.77.0.$((139 + 40 * i))"}]]}}
JSON
		i=$((i + 1))
	done
	curl -fsSL --retry 3 "https://raw.githubusercontent.com/k8snetworkplumbingwg/multus-cni/$MULTUS_COMMIT/deployments/multus-daemonset.yml" |
		sed "s|multus-cni:snapshot|multus-cni:$MULTUS|; s|memory: \"50Mi\"|memory: \"200Mi\"|" | kubectl apply -f -
	kubectl -n kube-system rollout status daemonset/kube-multus-ds --timeout=300s
	kubectl create namespace rock-solid
	kubectl wait --for=condition=Established crd/network-attachment-definitions.k8s.cni.cncf.io --timeout=60s
	k apply -f - <<'JSON'
{"apiVersion": "k8s.cni.cncf.io/v1", "kind": "NetworkAttachmentDefinition", "metadata": {"name": "storage"}}
JSON
	run rs status || true
}

# reach WHO: install.md's reachability test from WHO, a node's name or "" for an ordinary pod, with the arguments of kubectl run after it.
reach() {
	local h=$1
	shift
	kubectl run reach --rm -i -q --restart=Never --image=rs-upgrade:load --image-pull-policy=Never "$@" \
		--overrides='{"spec":{"hostNetwork":'"$([ -n "$h" ] && echo true || echo false)"',"nodeName":"'"$h"'"}}' --command -- \
		sh -c 'sleep 2; for a; do nc -z -w 3 ${a%:*} ${a##*:} && echo "reaches $a" || echo "CANNOT reach $a"; done' reach "${addresses[@]}"
}

values() { # the chart's values, with those of $1 behind them
	cat <<YAML
mode: external
cluster: {ctl: "$ctl", peers: "$peers", admin: "10.77.0.11:9401"}
exporter: {nodes: "$ROCK_SOLID_NODES"}
monitoring: {enabled: false}
image: {repository: rs-upgrade, pullPolicy: Never}
YAML
	case $1 in
	defaults) ;;
	controller) printf 'csi:\n  controller: {annotations: {k8s.v1.cni.cncf.io/networks: storage}}\n' ;;
	both) printf 'csi:\n  controller: {annotations: {k8s.v1.cni.cncf.io/networks: storage}}\n  mounter: {hostNetwork: false, annotations: {k8s.v1.cni.cncf.io/networks: storage}}\n' ;;
	esac
}
chart() { # values, image tag
	values "$1" >"$work/values.yaml"
	run helm upgrade --install rs "$root/charts/rock-solid" --set image.tag="$2" -n rock-solid -f "$work/values.yaml"
}

says() { # seconds, text, command...: waits until the command prints the text
	local end=$((SECONDS + $1)) want=$2 out
	shift 2
	until out=$("$@" 2>&1) && grep -Eq -- "$want" <<<"$out"; do
		((SECONDS < end)) || { echo "$out"; die "no \"$want\" from: $*"; }
		sleep 2
	done
	grep -E -- "$want" <<<"$out" | tail -2
}

claim() { # name
	kubectl apply -f - <<JSON
{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": {"name": "$1"},
 "spec": {"accessModes": ["ReadWriteMany"], "storageClassName": "rock-solid", "resources": {"requests": {"storage": "64Mi"}}}}
JSON
}
pod() { # name, node, claim, Python
	kubectl apply -f - <<JSON
{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "$1"},
 "spec": {"nodeName": "$2", "restartPolicy": "Never", "terminationGracePeriodSeconds": 1,
  "containers": [{"name": "c", "image": "rs-upgrade:load", "imagePullPolicy": "Never", "command": ["python3", "-uc", $(python3 -c 'import json, sys; print(json.dumps(sys.argv[1]))' "$4")],
   "volumeMounts": [{"name": "v", "mountPath": "/data"}]}],
  "volumes": [{"name": "v", "persistentVolumeClaim": {"claimName": "$3"}}]}}
JSON
}

step_refused() {
	local a out
	say "what an operator sees while the storage cannot be reached"
	for a in "$victim" ""; do
		out=$(reach "$a")
		echo "from ${a:-an ordinary pod}: $out"
		[ "$(grep -c "^CANNOT reach" <<<"$out")" = ${#addresses[@]} ] || die "${a:-an ordinary pod} reaches the second network, so this cluster shows nothing"
	done
	out=$(reach "" --annotations k8s.v1.cni.cncf.io/networks=rock-solid/storage)
	echo "from a pod that asks for the network: $out"
	[ "$(grep -c "^reaches" <<<"$out")" = ${#addresses[@]} ] || die "a pod that asks for the second network does not reach it"
	chart defaults new
	k rollout status deployment/rs-csi-controller --timeout=180s
	claim refused
	says 180 "10\.77\.0\.11:7000" kubectl describe pvc refused
	chart controller new
	k rollout status deployment/rs-csi-controller --timeout=180s
	kubectl wait --for=jsonpath='{.status.phase}'=Bound pvc/refused --timeout=180s
	pod refused "$victim" refused 'print("mounted")'
	says 240 "cannot reach .*10\.77\.0\.11:7000" kubectl describe pod refused
	say "REFUSED PASSED: a claim and a mount each name the address they cannot reach"
}

mounter() { k get pod -l app.kubernetes.io/name=rock-solid-mounter --field-selector "spec.nodeName=$victim" -o "${1:-name}"; }
address() { mounter 'jsonpath={.items[0].metadata.annotations.k8s\.v1\.cni\.cncf\.io/network-status}' | python3 -c 'import json, sys; print([n["ips"][0] for n in json.load(sys.stdin) if n["name"].endswith("storage")][0])'; }
ready() { # app, seconds: every pod of app is there and ready
	local end=$((SECONDS + $2))
	until [ "$(k get pod -l "app.kubernetes.io/name=rock-solid-$1" --no-headers 2>/dev/null | grep -c ' 1/1 \| 3/3 ')" = 3 ]; do
		((SECONDS < end)) || { k get pods -o wide; k describe pod -l "app.kubernetes.io/name=rock-solid-$1" | tail -30; die "the $1 pods are not ready"; }
		sleep 1
	done
}

step_attached() {
	say "the mounters take the second network"
	chart both new
	k delete pod -l app.kubernetes.io/name=rock-solid-mounter --wait
	ready mounter 180
	echo "the mounter of $victim has $(address)"
	kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/refused --timeout=180s
	kubectl delete pod refused
	kubectl delete pvc refused
	step_load
}

# in_mounter COMMAND...: runs in the network namespace of the victim's mounter, with the node's tools.
in_mounter() { docker exec "$victim" sh -c 'exec nsenter -n -t "$(pgrep -f "^/rock-solid csi mounter" | head -1)" "$@"' sh "$@"; }

replaced() { # what, the address before, seconds: the victim's new mounter is ready, elsewhere, and adopted the mount
	local now
	ready mounter "${3:-120}"
	now=$(address)
	[ "$now" != "$2" ] || die "the new mounter has the old one's address $now, so this shows nothing"
	says 30 "adopted at" k logs "$(mounter)"
	sleep 5
	check_load
	# Its wait so far; each restart's own sign is the adoption above.
	kubectl logs load-1 | tail -1 | awk '{ for (i = 1; i < NF; i++) if ($i == "wait") exit !($(i + 1) >= 0.5) }' || die "no call of load-1 waited, so the mount never lost its daemon"
	say "RESTART PASSED: $1: the mounter went from $2 to $now"
}

step_restarts() {
	local was
	say "a mounter deleted"
	was=$(address)
	k delete "$(mounter)" --wait
	replaced "deleted" "$was"

	say "a mounter deleted with no grace"
	was=$(address)
	k delete "$(mounter)" --grace-period=0 --force
	replaced "deleted with no grace" "$was"

	say "a mounter killed with its interface down: the storage hears no end of its connections"
	was=$(address)
	in_mounter ip link set net1 down
	k delete "$(mounter)" --grace-period=0 --force
	replaced "killed unheard" "$was"

	say "another image, the mounter first and then the node plugin, as upgrade.md has it"
	was=$(address)
	chart both same
	k delete "$(mounter)" --wait
	replaced "upgraded" "$was"
	k delete pod -l app.kubernetes.io/name=rock-solid-csi-node --field-selector "spec.nodeName=$victim" --wait
	ready csi-node 120
	check_load

	say "a mounter deleted after its node plugin was"
	was=$(address)
	k delete "$(mounter)" --wait
	replaced "deleted after the holder restarted" "$was"

	say "the interface down for 5 s and up again under the same mounter"
	was=$(address)
	in_mounter ip link set net1 down
	sleep 5
	in_mounter ip link set net1 up
	sleep 5
	check_load
	[ "$(address)" = "$was" ] || die "the mounter restarted"
	step_end
	kubectl delete pod load-0 load-1 load-2
}

step_gap() {
	local was n
	say "no mounter can have the network for 35 s"
	claim gap
	pod gap "$victim" gap '
import os, time
fd, i = os.open("/data/log", os.O_WRONLY | os.O_CREAT | os.O_APPEND), 0
at = time.monotonic()
while not os.path.exists("/data/stop"):
    i += 1
    try:
        os.write(fd, b"%d\n" % i)
        os.fsync(fd)
        print("acked", i, "after %.1f s" % (time.monotonic() - at))
    except OSError as e:
        print("failed", i, e, "after %.1f s" % (time.monotonic() - at))
        try: os.close(fd)
        except OSError as e: print("close:", e)
        fd = os.open("/data/log", os.O_WRONLY | os.O_CREAT | os.O_APPEND)
    time.sleep(0.05)
    at = time.monotonic()
'
	says 120 "^acked 50 " kubectl logs gap
	was=$(address)
	docker exec "$victim" mv /etc/cni/multus/net.d/storage.conf /root/
	k delete "$(mounter)" --wait
	sleep 35
	k describe "$(mounter)" | tail -4
	docker exec "$victim" mv /root/storage.conf /etc/cni/multus/net.d/
	n=$(kubectl logs gap | grep -c '^acked')
	ready mounter 240
	echo "the mounter went from $was to $(address)"
	says 120 "^acked $((n + 50)) " kubectl logs gap
	pod reader "${nodes[2]}" gap '
import time
open("/data/stop", "w").close()
time.sleep(5)
print(open("/data/log").read(), end="")'
	kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/gap pod/reader --timeout=180s
	kubectl logs gap >"$work/log/gap"
	kubectl logs reader >"$work/log/reader"
	python3 - "$work/log/gap" "$work/log/reader" <<'PY'
import collections, sys
said, have = open(sys.argv[1]).read().splitlines(), collections.Counter(open(sys.argv[2]).read().split())
acked = [l.split()[1] for l in said if l.startswith("acked ")]
slow = [l for l in said if not l.startswith("acked ") or float(l.split()[3]) > 5]
print(f"{len(acked)} lines acknowledged, {sum(have.values())} in the file; the slow or failed calls: {slow}")
lost, twice = [a for a in acked if not have[a]], [a for a, n in have.items() if n > 1]
assert not lost, f"acknowledged lines missing: {lost[:10]}"
assert not twice, f"lines written twice: {twice[:10]}"
assert any(float(l.split()[-2]) > 20 for l in slow if l.endswith(" s")), "no call waited 20 s, so there was no gap"
PY
	kubectl delete pod gap reader
	kubectl delete pvc gap
	say "GAP PASSED"
}

step_teeth() {
	step_load
	say "TEETH: a node's mounter and node plugin pods deleted at once"
	k delete pod --field-selector "spec.nodeName=$victim" -l "app.kubernetes.io/name in (rock-solid-mounter,rock-solid-csi-node)" --grace-period=0 --force
	sleep 15
	red "the mount lost" "saw an error|has not written|restarted or ended" "$root/scripts/k8s-podnet.sh" check_load
	say "TEETH PASSED"
}
step_check_load() { check_load; }

step_down() {
	kind delete cluster --name rs-upgrade || true
	docker rm -f rs-podnet-ctl rs-podnet-11 rs-podnet-12 || true
	docker network rm rs-podnet || true
	docker images -q rs-upgrade | sort -u | xargs -r docker rmi -f >/dev/null || true
	sudo rm -rf "$work"
}

why_storage() {
	why
	for p in rs-podnet-ctl rs-podnet-11 rs-podnet-12; do echo "--- $p"; docker logs --tail 25 "$p" 2>&1 | cut -c1-400 || true; done
	kubectl get events -A --sort-by=.lastTimestamp 2>/dev/null | tail -30 | cut -c1-400 || true
}

whole=
if [ $# = 0 ]; then
	whole=1
	set -- build cluster refused attached restarts gap teeth
	trap 'rc=$?; [ $rc = 0 ] || why_storage; step_down || true; exit $rc' EXIT
	trap 'exit 124' TERM INT
fi
for s; do
	[ "$(type -t "step_$s")" = function ] || { echo "k8s-podnet.sh: no step $s" >&2; exit 2; }
	"step_$s"
done
[ -z "$whole" ] || echo "k8s-podnet.sh passed in $((SECONDS / 60)) minutes"
