#!/bin/bash
# k8s-upgrade.sh <step...>: the rolling upgrade on a Kubernetes cluster of three nodes (kind, in containers), as
# docs/operator/how-to/upgrade.md gives it, under fsx and ledgers from a pod on every node.
#   scripts/k8s-upgrade.sh upgrade   steps 1 and 2 on a cluster of the previous build: build cluster:prev load forward back finalize end
#   scripts/k8s-upgrade.sh faults    steps 3 and 4 on a cluster of this checkout: build cluster:new load kills misapply end
#   scripts/k8s-upgrade.sh teeth     each check fails on the fault it is there for: build cluster:new load teeth
#   scripts/k8s-upgrade.sh podnet    another test on the same kind of cluster: storage on a network only some pods have (k8s-podnet.sh)
# These end with down. .github/workflows/k8s-upgrade.yml runs all four nightly. A step by itself needs those before it, whose cluster stays up until down:
#   build         the previous build (RS_PREV, a commit), this checkout's as the next release's (format level 2), the same
#                 under another name, and one that misapplies metadata entries; an image each, published nowhere
#   cluster:B     the Kubernetes cluster, a loop device a node, and the chart of build B, three voters and three storage nodes
#   load          a pod a node on one volume (k8s-upgrade.py load), which runs until end
#   forward       step 1: the chart's upgrade and the walk to the new build. No pod restarts, no mount is lost, no I/O fails,
#                 no byte is wrong, a node's mounter or plugin pod goes only while the other is ready, each node's replicas are compared
#   back          step 2: the walk back to the previous build before --finalize, with nothing lost
#   finalize      step 2: forward again and --finalize; then a storage node and a voter on the previous build refuse to
#                 start and say why, and come back on the new one
#   kills         step 4: in a walk between two builds of this checkout, a storage pod and a mounter pod deleted with no grace, and
#                 the walk's own process killed under a node's maintenance mark and again as a node plugin pod restarts, each followed by --resume
#   misapply      step 3: a walk to the build that misapplies stops at its first node with the cluster serving, and going back heals it
#   teeth         a walk that compares nothing, a build that misapplies nothing, a walk that forgets its mark, a node's two
#                 client pods deleted at once, and a byte changed in a ledger: each fails its check
#   end           the load stops, and every pod reads what each wrote
#   down          deletes the cluster, its devices, and the builds, images and exports it left
#   plants        the script's own checks, and that each fault it plants still finds its place in the source (lint runs it)
# It runs on Linux with Docker, kind, kubectl, helm, gcc, Go, python3 and sudo, /dev/fuse and io_uring, 4 cpus and 16 GB, about
# 20 minutes for upgrade; a GitHub hosted runner has them all. State is in RS_WORK (~/.cache/rock-solid/k8s-upgrade).
# What containers on one machine cannot show: SELinux, and a host that reboots.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
work=${RS_WORK:-$HOME/.cache/rock-solid/k8s-upgrade}
prev=${RS_PREV:-fc1d86817cf5df3066cade20281cc656f46dce37}
nodes=(rs-upgrade-control-plane rs-upgrade-worker rs-upgrade-worker2)
storage=(11 12 13)
KIND_IMAGE=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
# LOAD_BASE's registries, tried in turn: each limits what one address may pull, and hosted runners share theirs.
LOAD_BASE=(docker.io/library/python:3.13-alpine mirror.gcr.io/library/python:3.13-alpine public.ecr.aws/docker/library/python:3.13-alpine)
XFSTESTS=https://raw.githubusercontent.com/kdave/xfstests/d07dca72d2455f4ba8c660ad4c008541ccccb707
export KUBECONFIG=$work/kubeconfig XDG_CONFIG_HOME=$work/config
mkdir -p "$work/log"

say() { echo "== $(date -u +%T) $*"; }
die() { echo "k8s-upgrade.sh: $*" >&2; exit 1; }
run() { echo "+ $*"; "$@"; }
rs() { "$work/rs-new" "$@"; }
k() { kubectl -n rock-solid "$@"; }

# addresses sets the cluster's as install.md step 4 has the operator set them.
addresses() {
	local i ip voters=(1:7000 2:7000 3:7000)
	[ ! -e "$work/voters" ] || read -ra voters <"$work/voters"
	ctl='' peers='' ROCK_SOLID_NODES=''
	for i in 0 1 2; do
		ip=$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "${nodes[i]}")
		ctl+=${ctl:+,}${voters[i]%:*}=$ip:${voters[i]#*:} peers+=${peers:+,}${storage[i]}=$ip:7100 ROCK_SOLID_NODES+=${ROCK_SOLID_NODES:+,}$ip:9401,$ip:9400
	done
	export ROCK_SOLID_NODES
}

# overlay FILE OLD NEW: an overlay argument for go build under which FILE reads NEW for OLD.
overlay() {
	python3 - "$root/$1" "$2" "$3" "$work/overlay" <<'PY'
import hashlib, json, os, sys
path, old, new, dir = sys.argv[1:]
index = os.path.join(dir, "overlay.json")
os.makedirs(dir, exist_ok=True)
files = json.load(open(index))["Replace"] if os.path.exists(index) else {}
text = open(files.get(path, path)).read()
assert text.count(old) == 1, f"{path} holds {old!r} {text.count(old)} times: the script's plant needs a new place"
files[path] = os.path.join(dir, hashlib.sha256(path.encode()).hexdigest()[:12] + ".go")
open(files[path], "w").write(text.replace(old, new))
json.dump({"Replace": files}, open(index, "w"))
PY
}
compile() { # name, from the directory it runs in
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-X main.tag=$1" -o "$work/rs-$1" "${@:2}" ./cmd/rock-solid
}

pull() { # prints the first of the images that comes
	local i image
	for i in 1 2 3; do
		for image; do docker pull -q "$image" >/dev/null && echo "$image" && return; done
		sleep 10
	done
	die "no registry gave any of $*"
}

# The faults planted in this checkout's source. Lint runs step plants, so an edit that moves one's place fails there, not nightly.
plant_release() { overlay cmd/rock-solid/main.go $'\nconst release = 1\n' $'\nconst release = 2\n'; }
plant_misapply() {
	overlay internal/meta/state.go $'\t\t\ts.write(&t.Ops[i], r)\n\t\t}\n' $'\t\t\ts.write(&t.Ops[i], r)\n\t\t}\n\t\tmust(s.tree.Put([]byte{0xfe}, []byte("misapplied")))\n'
}
plant_careless() {
	overlay cmd/rock-solid/upgrade.go $'\treturn w.compared(n.Node)\n' $'\treturn nil\n' &&
		overlay cmd/rock-solid/upgrade.go 's.Marked, s.MarkedAt = node, at' 's.Marked, s.MarkedAt = 0, at'
}
step_plants() {
	local work rc=0
	work=$(mktemp -d)
	python3 scripts/k8s-upgrade.py selftest && plant_release && plant_misapply && plant_careless || rc=1
	rm -rf "$work"
	return $rc
}

step_build() {
	local at b
	say "building: the previous build is ${prev:0:9}, the new one $(git rev-parse --short HEAD), at the next format level"
	python3 scripts/k8s-upgrade.py selftest
	rm -rf "$work/overlay" "$work/prev" "$work/image"
	git rev-parse -q --verify "$prev^{commit}" >/dev/null || run git fetch -q --depth 1 origin "$prev"
	mkdir -p "$work/prev" "$work/image"
	git archive "$prev" | tar -x -C "$work/prev"
	(cd "$work/prev" && compile prev)
	at=(-overlay "$work/overlay/overlay.json")
	plant_release
	compile new "${at[@]}"
	compile same "${at[@]}"
	cp -R "$work/overlay" "$work/overlay.new"
	plant_misapply
	compile bad "${at[@]}"
	rm -rf "$work/overlay" && mv "$work/overlay.new" "$work/overlay"
	plant_careless
	compile careless "${at[@]}"
	for b in prev new same bad; do
		cp "$work/rs-$b" "$work/image/rock-solid"
		printf 'FROM scratch\nCOPY rock-solid /rock-solid\nENTRYPOINT ["/rock-solid"]\n' | docker build -q -t "rs-upgrade:$b" -f - "$work/image"
	done
	load_image
}

# load_image builds the load's image, rs-upgrade:load.
load_image() {
	local b
	mkdir -p "$work/fsx" "$work/image"
	for b in ltp/fsx.c src/global.h src/statx.h; do curl -fsSL --retry 3 -o "$work/fsx/${b##*/}" "$XFSTESTS/$b"; done
	: >"$work/fsx/config.h"
	# fsx empties the machine's page cache at a reopen, which a pod may not: it drops its own file's pages here.
	grep -q 'if (system("echo 3 > /proc/sys/vm/drop_caches"))' "$work/fsx/fsx.c" || die "fsx.c no longer drops the caches where the script changes it"
	sed -i 's|if (system("echo 3 > /proc/sys/vm/drop_caches"))|{ int d = open(fname, O_RDONLY); posix_fadvise(d, 0, 0, POSIX_FADV_DONTNEED); close(d); } if (0)|' "$work/fsx/fsx.c"
	local have=(SYS_TYPES_H SYS_STAT_H SYS_STATVFS_H SYS_TIME_H SYS_IOCTL_H SYS_WAIT_H MALLOC_H DIRENT_H STDLIB_H UNISTD_H ERRNO_H STRING_H
		SYS_FCNTL_H SYS_PARAM_H ASSERT_H STDINT_H INTTYPES_H ERR_H LINUX_FALLOC_H FALLOCATE COPY_FILE_RANGE)
	gcc -O2 -w -static -include getopt.h -D_GNU_SOURCE -D_FILE_OFFSET_BITS=64 -DSTDC_HEADERS "${have[@]/#/-DHAVE_}" -I "$work/fsx" -o "$work/image/fsx" "$work/fsx/fsx.c"
	cp scripts/k8s-upgrade.py "$work/image/load.py"
	b=$(pull "${LOAD_BASE[@]}")
	printf 'FROM %s\nCOPY fsx load.py /\nENTRYPOINT ["python3", "/load.py", "load"]\n' "$b" | docker build -q -t rs-upgrade:load -f - "$work/image"
}

# kubernetes IMAGE...: a Kubernetes cluster of the three nodes, with the images on each.
kubernetes() {
	say "a Kubernetes cluster of three nodes"
	kind create cluster --name rs-upgrade --image "$KIND_IMAGE" --wait 180s --config - <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes: [{role: control-plane}, {role: worker}, {role: worker}]
YAML
	kubectl taint nodes "${nodes[0]}" node-role.kubernetes.io/control-plane- || true
	kind load docker-image --name rs-upgrade "$@"
}

step_cluster() { # the build the chart installs
	local i dev=()
	[ -e /dev/fuse ] || sudo modprobe fuse
	[ "$(sysctl -n kernel.io_uring_disabled 2>/dev/null || echo 0)" = 0 ] || die "io_uring is disabled: sysctl kernel.io_uring_disabled=0"
	for i in 0 1 2; do
		truncate -s 6G "$work/disk-$i"
		dev[i]=$(sudo losetup -f --show "$work/disk-$i")
		echo "${dev[i]}" >>"$work/loops"
	done
	kubernetes rs-upgrade:{prev,new,same,bad,load}
	addresses
	{
		echo "mode: incluster"
		echo "voters:"
		for i in 0 1 2; do echo "  - {name: ${nodes[i]}, node: $((i + 1)), address: \"$(cut -d, -f$((i + 1)) <<<"$ctl" | cut -d= -f2)\"}"; done
		echo "storage:"
		echo "  nodes:"
		for i in 0 1 2; do echo "    - {name: ${nodes[i]}, node: ${storage[i]}, listen: \"$(cut -d, -f$((i + 1)) <<<"$peers" | cut -d= -f2)\", devices: [${dev[i]}]}"; done
		echo "pool: {id: 1, preset: rep3}"
		echo "monitoring: {enabled: false}"
		echo "image: {repository: rs-upgrade, pullPolicy: Never}"
	} | tee "$work/rock-solid.yaml"
	kubectl create namespace rock-solid
	say "installing build $1"
	run helm install rs "$(chart "$1")" --set image.tag="$1" -n rock-solid -f "$work/rock-solid.yaml" --wait --timeout 10m
	healthy 180
	run rs status
}
chart() { [ "$1" = prev ] && echo "$work/prev/charts/rock-solid" || echo "$root/charts/rock-solid"; }

healthy() { # waits up to N seconds for status to read HEALTHY
	local end=$((SECONDS + $1))
	until rs status >"$work/log/status" 2>&1; do
		((SECONDS < end)) || { cat "$work/log/status"; die "status did not read HEALTHY within $1 s"; }
		sleep 2
	done
}

step_load() {
	local i
	say "a pod a node, on one volume"
	kubectl delete pod load-0 load-1 load-2 --ignore-not-found --grace-period=1
	kubectl delete pvc load --ignore-not-found
	kubectl apply -f - <<'YAML'
{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": {"name": "load"},
 "spec": {"accessModes": ["ReadWriteMany"], "storageClassName": "rock-solid", "resources": {"requests": {"storage": "1Gi"}}}}
YAML
	for i in 0 1 2; do
		kubectl apply -f - <<YAML
{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "load-$i"},
 "spec": {"nodeName": "${nodes[i]}", "restartPolicy": "Never", "terminationGracePeriodSeconds": 1,
  "containers": [{"name": "c", "image": "rs-upgrade:load", "imagePullPolicy": "Never", "args": ["load-$i", "load-0", "load-1", "load-2"],
   "volumeMounts": [{"name": "v", "mountPath": "/data"}]}],
  "volumes": [{"name": "v", "persistentVolumeClaim": {"claimName": "load"}}]}}
YAML
	done
	kubectl wait --for=condition=Ready pod/load-0 pod/load-1 pod/load-2 --timeout=180s
	pods_now >"$work/load"
	sleep 5
	check_load
}
pods_now() { kubectl get pod load-0 load-1 load-2 -o jsonpath='{range .items[*]}{.metadata.name} {.metadata.uid} {.status.phase} restarts={.status.containerStatuses[0].restartCount}{"\n"}{end}'; }

# check_load: the load's pods are those that started, never restarted, wrote on since this began and saw no error.
check_load() {
	local i was=() now end=$((SECONDS + 60))
	diff "$work/load" <(pods_now) || die "a pod of the load restarted or ended"
	for i in 0 1 2; do was[i]=$(kubectl logs "load-$i" | grep -c ^progress || true); done
	for i in 0 1 2; do
		until now=$(kubectl logs "load-$i" | grep -c ^progress || true) && ((now > was[i])); do
			((SECONDS < end)) || { kubectl logs "load-$i" | tail -5; die "load-$i has not written for a minute"; }
			sleep 1
		done
		! kubectl logs "load-$i" | grep ^error || die "load-$i saw an error"
		echo "load-$i: $(kubectl logs "load-$i" | grep ^progress | tail -1)"
	done
}

# walk LOG HOOK BINARY [argument...]: runs the walk, printing what it prints with the time and, at each restart and return, the
# head of status; HOOK LINE runs at each line, with the walk's process in $pid. Its exit code is left in $rc.
walk() {
	local log=$work/log/$1 hook=$2 bin=$3 line
	shift 3
	mkdir -p "$work/exports"
	echo "+ rock-solid upgrade --export-to $work/exports -ctl $ctl -peers $peers --wait 8m $*"
	"$work/rs-$bin" upgrade --export-to "$work/exports" -ctl "$ctl" -peers "$peers" --wait 8m "$@" >"$log" 2>&1 &
	pid=$!
	tail -n +1 -s 0.2 -f --pid="$pid" "$log" | while IFS= read -r line; do
		echo "$(date -u +%T) | $line"
		"$hook" "$line"
		case $line in "restarting "* | *" is back "*) rs status 2>&1 | head -8 | sed 's/^/             /' || true ;; esac
	done
	rc=0
	wait "$pid" || rc=$?
	echo "the walk exits $rc"
}
nothing() { :; }

# watching starts recording every pod's events; watched checks them.
watching() {
	since=$(date +%s)
	kubectl get pods -A -w --output-watch-events -o json 2>/dev/null > >(python3 scripts/k8s-upgrade.py watch "$work/log/events") &
	watcher=$!
	sleep 3
}
watched() {
	sleep 1
	kill "$watcher"
	python3 scripts/k8s-upgrade.py together "$work/log/events" "$since" "$@" || die "the walk restarted pods together"
}

# upgraded LOG BUILD: the walk of LOG ended with every pod on BUILD and status naming that build alone.
upgraded() {
	local images
	grep -qx "every node restarted" "$work/log/$1" || die "the walk did not end"
	images=$(k get pods -o jsonpath='{range .items[*].spec.containers[*]}{.image}{"\n"}{end}' | grep '^rs-upgrade:' | sort | uniq -c)
	[ "$(wc -l <<<"$images")" = 1 ] && grep -q ":$2$" <<<"$images" || die "the pods run $images, not $2 alone"
	run rs status || die "status is not HEALTHY after the walk"
	grep -Eq "^releases  [0-9]+ \($2\) on [^;]*$" <<<"$(rs status)" || die "status names another build than $2"
}

# compared WHICH LOG...: in the walks of the logs, one after another, each of the six nodes' replicas were compared (all), or
# compared or named as not comparable since a build reports no hash, the last voter's and the last storage node's compared (mixed),
# or none comparable (none).
compared() {
	local which=$1
	shift
	(cd "$work/log" && cat "$@") | awk -v which="$which" '
		/^restarting node-/ { at = $2; seen[at] = ""; if (at ~ /^node-1[1-3]$/) storage = at; else voter = at }
		/^restarting rock-solid/ { at = "" }
		/^the replicas of each metadata group compared on / && at != "" { seen[at] = seen[at] "agree " }
		/^not compared, / && at != "" { seen[at] = seen[at] "not-compared " }
		END {
			for (n in seen) { c++; print "replicas on " n ": " seen[n]
				if (seen[n] == "" || which == "all" && seen[n] != "agree " || which == "none" && seen[n] ~ /agree/) bad = 1 }
			if (c != 6 || which == "mixed" && (seen[storage] !~ /agree/ || seen[voter] !~ /agree/)) bad = 1
			exit bad
		}' || die "the replica comparison was not done on each node"
}

to() { # upgrades the chart to BUILD, as the page's step 2
	say "the chart goes to build $1"
	run helm upgrade rs "$(chart "$1")" --set image.tag="$1" -n rock-solid -f "$work/rock-solid.yaml"
}

whole_walk() { # LOG BUILD COMPARED
	watching
	to "$2"
	walk "$1" nothing new
	[ "$rc" = 0 ] || die "the walk exits $rc"
	watched
	upgraded "$1" "$2"
	compared "$3" "$1"
	check_load
}

step_forward() {
	say "STEP 1: the upgrade from ${prev:0:9} to this checkout, node by node, under load"
	run rs upgrade --dry-run
	whole_walk forward new mixed
	say "STEP 1 PASSED: every node upgraded; no pod of the load restarted, no mount lost, no I/O error, no byte wrong; each client pod went only while the node's other one was ready"
}

step_back() {
	say "STEP 2: back to ${prev:0:9} before --finalize"
	whole_walk back prev none
	say "STEP 2a PASSED: every node is on the previous build again, with nothing lost"
}

step_finalize() {
	local slot name container
	say "STEP 2: forward again, and --finalize"
	whole_walk again new mixed
	run rs upgrade --finalize -ctl "$ctl" | tee "$work/log/finalize"
	grep -qx "format level 2 committed" "$work/log/finalize"
	rs status | grep "format level 2"
	for slot in storage-12:node voter-3:ctl; do
		name=rs-${slot%:*} container=${slot#*:}
		say "$name on the previous build"
		k set image "daemonset/$name" "$container=rs-upgrade:prev"
		refuses "$name" "${name##*-}"
		[ "$name" != rs-storage-12 ] || told
		k set image "daemonset/$name" "$container=rs-upgrade:new"
		k delete pod -l "rock-solid.io/node=${name##*-}"
		k rollout status "daemonset/$name" --timeout=120s >/dev/null 2>&1 || true
		healthy 180
		check_load
	done
	say "STEP 2b PASSED: finalized; the previous build refuses to start as a storage node and as a voter, and says why"
}
# refuses NAME ID: NAME's pod, restarted, ends with the format level as its reason, and status says it.
refuses() {
	local end=$((SECONDS + 120)) out=
	k delete pod -l "rock-solid.io/node=$2"
	until out=$(k logs -l "rock-solid.io/node=$2" --tail=5 2>/dev/null) && grep -q "format level" <<<"$out"; do
		((SECONDS < end)) || { k logs "daemonset/$1" --tail=20; k get pods; die "$1 on the previous build did not refuse to start"; }
		sleep 2
	done
	echo "$out"
	k get pods -l "rock-solid.io/node=$2"
	rs status || true
}
# told: once node-12 is marked down, status still says that it is refused for its release.
told() {
	local end=$((SECONDS + 60))
	until grep "node-12 is down in the cluster map; its last report ran release 1, below the cluster's format level 2" <<<"$(rs status)"; do
		((SECONDS < end)) || { rs status; die "status does not say why node-12 is down"; }
		sleep 2
	done
}

step_kills() {
	say "STEP 4: pods killed in the middle of a walk, and the walk itself"
	watching
	to same
	walk kills-1 kill_pods new
	[ "$rc" = 137 ] || die "the walk was to be killed at node-13, and exits $rc"
	rs status || true
	walk kills-2 kill_at_plugin new --resume
	[ "$rc" = 137 ] || die "the walk was to be killed at the first node plugin pod, and exits $rc"
	walk kills-3 nothing new --resume
	[ "$rc" = 0 ] || die "the resumed walk exits $rc"
	watched killed
	upgraded kills-3 same
	compared all kills-1 kills-2
	check_load
	say "STEP 4 PASSED: the walk went on past pods deleted with no grace and, with --resume, past its own death, with nothing lost and each node's replicas compared"
}
kill_pods() {
	case $1 in
	"restarting node-12") echo "deleting node-11's pod with no grace"; k delete pod -l rock-solid.io/node=11 --grace-period=0 --force ;;
	"node-12 is back"*) echo "deleting the mounter pod of ${nodes[1]} with no grace"
		k delete pod -l app.kubernetes.io/name=rock-solid-mounter --field-selector "spec.nodeName=${nodes[1]}" --grace-period=0 --force ;;
	"restarting node-13") echo "kill -9 of the walk"; kill -9 "$pid" ;;
	esac
}
kill_at_plugin() {
	case $1 in "restarting rock-solid-csi-node on "*) sleep 0.5; echo "kill -9 of the walk"; kill -9 "$pid" ;; esac
}

step_misapply() {
	local first end
	say "STEP 3: a build that misapplies metadata entries"
	to bad
	walk bad nothing "${RS_MISAPPLY_WALK:-new}"
	[ "$rc" = 1 ] && grep -q "differ at entry" "$work/log/bad" || die "the walk exits $rc and names no difference"
	[ "$(grep -c '^restarting ' "$work/log/bad")" = 1 ] || die "the walk restarted more than its first node"
	first=$(sed -n 's/^restarting node-//p' "$work/log/bad")
	run rs status || true
	check_load
	end=$((SECONDS + 90))
	until grep "voters halted by a replica comparison" <<<"$(rs status)"; do
		((SECONDS < end)) || die "the comparison did not halt node-$first's replica"
		sleep 2
	done
	run rs support-bundle -o "$work/bundle.tar.gz"
	say "going back: the last build's chart, and node-$first alone"
	to same
	k delete pod -l "rock-solid.io/node=$first"
	k wait --for=condition=Ready pod -l "rock-solid.io/node=$first" --timeout=120s
	replace "$first"
	healthy 180
	run rs status
	check_load
	say "STEP 3 PASSED: the walk stopped at its first node, node-$first; the cluster served throughout and is HEALTHY with that node back on its old build and its halted voter replaced"
}

# replace F: nodes.md's "Replace a control-plane voter" for voter F, halted, by one with ID 4 on the same host.
replace() {
	local f=$1 i=$(($1 - 1)) ip out end=$((SECONDS + 120))
	say "voter $f is halted: voter 4 takes its place, on the same host at port 7010"
	until out=$(rs explain group control-plane) && grep -q "^voter  *node-$f .*halted" <<<"$out" && run rs node safe-to-stop "$f"; do
		((SECONDS < end)) || { echo "$out"; die "explain group and safe-to-stop do not both name voter $f as the one to replace"; }
		sleep 2
	done
	echo "$out"
	run docker exec "${nodes[i]}" rm "/var/lib/rock-solid/ctl-$f.disk"
	k delete pod -l "rock-solid.io/node=$f"
	ip=$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "${nodes[i]}")
	until run rs meta replace-voter -node "$f" -with "4=$ip:7010" -ctl "$ctl"; do
		((SECONDS < end)) || die "meta replace-voter was refused for two minutes"
		sleep 3
	done
	sed -i "s/{name: ${nodes[i]}, node: $f, address: \"$ip:7000\"}/{name: ${nodes[i]}, node: 4, address: \"$ip:7010\", join: true}/" "$work/rock-solid.yaml"
	grep -q "node: 4," "$work/rock-solid.yaml"
	local v=(1:7000 2:7000 3:7000)
	v[i]=4:7010
	echo "${v[*]}" >"$work/voters"
	addresses
	to same
	end=$((SECONDS + 180))
	until out=$(rs explain group control-plane 2>&1 || true) && grep -q "^voter  *node-4 " <<<"$out" && ! grep -q "^voter  *node-$f " <<<"$out"; do
		((SECONDS < end)) || { echo "$out"; die "voter 4 did not take voter $f's place"; }
		sleep 3
	done
	echo "$out"
	healthy 180
	say "every daemon learns the new voter's address in a walk"
	walk replaced nothing new
	[ "$rc" = 0 ] || die "the walk after the voter's replacement exits $rc"
}

# red WHAT WANT COMMAND...: COMMAND, a step in a process of its own, fails, saying WANT.
red() {
	local what=$1 want=$2 rc=0
	shift 2
	say "TEETH: $what"
	"$@" >"$work/log/red" 2>&1 || rc=$?
	sed 's/^/    /' "$work/log/red"
	[ "$rc" != 0 ] && grep -Eq -- "$want" "$work/log/red" || die "with $what the check exits $rc without \"$want\""
}
step_teeth() {
	red "a walk that compares nothing" "comparison was not done" "$root/scripts/k8s-upgrade.sh" tooth_uncompared
	red "a build that misapplies nothing" "names no difference" "$root/scripts/k8s-upgrade.sh" tooth_applies
	red "a walk that forgets its mark" "resumed walk exits 4" "$root/scripts/k8s-upgrade.sh" tooth_forgets
	run rs node maintenance 13 -end -ctl "$ctl" -yes
	healthy 120
	red "a byte changed in a ledger" "reads .*Xoad-0" "$root/scripts/k8s-upgrade.sh" tooth_byte
	step_load
	red "a node's two client pods deleted at once" "neither its mounter pod" "$root/scripts/k8s-upgrade.sh" tooth_pods
	red "the same, read from the load" "saw an error|has not written|restarted or ended" "$root/scripts/k8s-upgrade.sh" check_load
	say "TEETH PASSED: each check fails on its fault"
}
step_tooth_uncompared() { to same; walk t1 nothing careless; compared all t1; }
step_tooth_applies() {
	to new
	walk bad nothing new
	[ "$rc" = 1 ] && grep -q "differ at entry" "$work/log/bad" || die "the walk exits $rc and names no difference"
}
step_tooth_forgets() {
	to same
	walk t2 kill_at_13 careless
	walk t3 nothing careless --resume
	[ "$rc" = 0 ] || die "the resumed walk exits $rc"
}
kill_at_13() { case $1 in "restarting node-13") kill -9 "$pid" ;; esac; }
step_tooth_byte() {
	kubectl exec load-1 -- python3 -c 'import os; f = os.open("/data/ledger-load-0", os.O_WRONLY); os.pwrite(f, b"X", 0)'
	sleep 6
	check_load
}
step_tooth_pods() {
	watching
	k delete pod --field-selector "spec.nodeName=${nodes[1]}" -l "app.kubernetes.io/name in (rock-solid-mounter,rock-solid-csi-node)"
	sleep 15
	watched killed
}
step_check_load() { check_load; }

step_end() {
	local i
	say "the load ends, and each pod reads what every pod wrote"
	check_load
	kubectl exec load-0 -- touch /data/stop
	for i in 0 1 2; do
		kubectl wait --for=jsonpath='{.status.phase}'=Succeeded "pod/load-$i" --timeout=300s || { kubectl logs "load-$i" | tail -20; die "load-$i failed its last check"; }
		echo "load-$i $(kubectl logs "load-$i" | tail -1)"
	done
	say "PASSED: every fsynced line and every fsx file reads the same on every node"
}

step_down() {
	local d
	kind delete cluster --name rs-upgrade
	if [ -f "$work/loops" ]; then while read -r d; do sudo losetup -d "$d" || true; done <"$work/loops"; fi
	rm -f "$work/loops" "$work/voters" "$work"/disk-*
	rm -rf "$work/config" "$work/log" "$work/exports" "$work/overlay" "$work/prev" "$work/image" "$work/fsx" "$work"/rs-*
	docker images -q 'rs-upgrade' | sort -u | xargs -r docker rmi -f >/dev/null || true
}

why() { # what a failed run leaves to read
	[ -e "$KUBECONFIG" ] || return 0
	say "the cluster as the failure left it"
	rs status 2>&1 | head -60 || true
	kubectl get pods -A -o wide || true
	for p in $(k get pods -o name); do
		echo "--- $p"
		k logs "$p" --all-containers --prefix --tail=25 2>&1 | cut -c1-400 || true
	done
	for p in load-0 load-1 load-2; do echo "--- $p"; kubectl logs "$p" --tail=8 2>&1 | cut -c1-1500; done
	sudo dmesg 2>/dev/null | tail -15 || true
}

# k8s-podnet.sh takes the functions above.
[ "${BASH_SOURCE[0]}" = "$0" ] || return 0

[ $# -gt 0 ] || { sed -n '2,32p' "$root/scripts/k8s-upgrade.sh" >&2; exit 2; }
[ "$*" != podnet ] || exec "$root/scripts/k8s-podnet.sh"
whole=
case "$*" in
upgrade) whole=upgrade && set -- build cluster:prev load forward back finalize end ;;
faults) whole=faults && set -- build cluster:new load kills misapply end ;;
teeth) whole=teeth && set -- build cluster:new load teeth ;;
esac
if [ -n "$whole" ]; then
	trap 'rc=$?; [ $rc = 0 ] || why; step_down || true; exit $rc' EXIT
	trap 'exit 124' TERM INT
fi
for s; do
	[ "$(type -t "step_${s%%:*}")" = function ] || { echo "k8s-upgrade.sh: no step $s" >&2; exit 2; }
	case $s in build | plants | cluster:* | down) ;; *) addresses ;; esac
	args=()
	[[ $s != *:* ]] || args=("${s#*:}")
	"step_${s%%:*}" ${args[@]+"${args[@]}"}
done
[ -z "$whole" ] || echo "k8s-upgrade.sh: $whole passed"
