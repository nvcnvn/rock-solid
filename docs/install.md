# Installing rock-solid on Kubernetes

rock-solid gives a Kubernetes cluster ReadWriteMany filesystem volumes: a CSI driver mounts each volume
through FUSE on every node whose pods use it, and storage nodes on your hosts keep the data. This guide
assumes you know Kubernetes, Helm and CSI.

**It is early.** Run it only on a test cluster, with data you can lose:

- No upgrades: no `rock-solid upgrade` yet, and daemons of different builds cannot talk to each other,
  so a new build means stopping the workloads and every daemon.
- No metadata export or restore, and a control-plane voter whose disk is lost is never replaced:
  losing most voters' disks loses the cluster, and with one voter, losing its disk does.
- A deleted PVC's space is never freed, a PVC's size is not enforced, and `flock` is not supported.
- Use pool 1 for every StorageClass: a mount writes in pool 1 whatever its class says.
- No port authenticates: the cluster network must be trusted.
- A mount survives a restart of its node's mounter pod, but deleting a node's `rs-csi-node` pod drops
  the descriptors it keeps, so after that a daemon crash or a mounter restart ends the node's mounts.

The [build checklist](checklist/README.md) lists what is still to come.

## What you run and what the chart runs

You run the cluster itself on your hosts, outside Kubernetes: the control-plane voters
(`rock-solid ctl`) and a storage node per host with disks (`rock-solid node`). The chart runs the CSI
controller, a node plugin and a mounter on every node that mounts volumes, an exporter, two
StorageClasses (`rock-solid`, and `rock-solid-smb` for case-insensitive names), and optionally a
ServiceMonitor and alert rules. Leave the chart's `storage.nodes` empty: the daemons it starts get the
whole `cluster.peers` list, which names themselves, and `rock-solid node` refuses that.

## Requirements

- **Linux** on every host and node, amd64 or arm64: 6.12 or later is what it is built for; 6.9 is
  the oldest on which a mount outlives its daemon. io_uring enabled (`sysctl kernel.io_uring_disabled`
  is 0), and `/dev/fuse` on every node that mounts (`modprobe fuse`).
- **Disks:** whole drives named by `/dev/disk/by-id/...`, never a `/dev/sdX` name, which can change
  across reboots. A storage node formats a drive only if its first 64 MiB are zeros; any other drive
  it reports failed and never writes. For a trial, a loop device over a file of a few GiB will do
  (`losetup -f --show disk.img`).
- **Space in `/var/lib/rock-solid`** on each host and node: 1 GiB for a voter's log, and up to 2 GiB of
  flight-recorder files per daemon, each mount's daemon included (`-recorder-bytes`).
- **Hosts:** three, each running a voter and one storage node: a pool's copies go to different storage
  nodes, so one per host puts them on different hosts. One host works for a trial, with no failover.
- **Ports,** open between all hosts and every Kubernetes node: a voter's port (7000 below) and admin
  port (9401); a storage node's first port and one more per drive (7100 and 7101 for one drive) and its
  admin port (9400). Client daemons on the nodes only dial out.
- **Kubernetes:** privileged pods with `hostNetwork` and Bidirectional mount propagation (label the
  namespace `pod-security.kubernetes.io/enforce=privileged` if Pod Security is enforced), kubelet's
  directory at `/var/lib/kubelet` (else set `csi.kubeletDir`), and Helm 3.8 or later.

## 1. Pick a build and get the binary

Builds of `main` are published as the image `ghcr.io/nvcnvn/rock-solid:sha-<commit>` and the chart
`oci://ghcr.io/nvcnvn/charts/rock-solid` version `0.0.0-main-<commit>`, `<commit>` being the first 8
characters of the commit; a `v*` tag publishes both under its version. The hosts run the same
commit's binary:

```sh
git clone https://github.com/nvcnvn/rock-solid && cd rock-solid   # then check out the commit you want
C=$(git rev-parse HEAD | cut -c1-8)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o rock-solid ./cmd/rock-solid   # or GOARCH=arm64
```

`go` fetches the toolchain `go.mod` names. Copy the static binary to `/usr/local/bin` on every host;
the commands below run as root.

## 2. Start the cluster on the hosts

With hosts 10.0.0.1, 10.0.0.2 and 10.0.0.3, voters 1 to 3 and storage nodes 11 to 13 (node IDs are
yours to choose, each used once, below 16,777,216):

```sh
CTL=1=10.0.0.1:7000,2=10.0.0.2:7000,3=10.0.0.3:7000
DEV=/dev/disk/by-id/nvme-EXAMPLE

# on each host, once: zero the drive's first 64 MiB so the storage node formats it
dd if=/dev/zero of=$DEV bs=1M count=64 oflag=direct
mkdir -p /var/lib/rock-solid

# on 10.0.0.1 (on the others, -node 2 or 3 and that host's address)
rock-solid ctl -node 1 -voters $CTL -disk /var/lib/rock-solid/ctl.disk -format -admin 10.0.0.1:9401
# on 10.0.0.1: -peers names the other storage nodes, never this one
rock-solid node -node 11 -ctl $CTL -listen 10.0.0.1:7100 -device $DEV -admin 10.0.0.1:9400 \
  -peers 12=10.0.0.2:7100,13=10.0.0.3:7100
```

Run both under a supervisor that restarts them, such as `systemd-run --unit rs-ctl -p Restart=always
rock-solid ctl ...` (or a `.service` file); `-format` only formats a file that was never formatted,
so it stays in the command line. Add `-device` once per drive, and `-memory <MiB>` to bound a
daemon's memory.

Once the storage nodes are up, create pool 1 with three copies, each on another node (`-preset rep2`
for two, `-preset none` for one host). It fails until the voters have a leader and the drives have
joined, so retry:

```sh
until rock-solid pool 1 -ctl $CTL -preset rep3; do sleep 2; done
```

## 3. Install the chart

Write the addresses into a values file (`--set` would split them at the commas):

```yaml
# rock-solid.yaml
cluster:
  ctl: "1=10.0.0.1:7000,2=10.0.0.2:7000,3=10.0.0.3:7000"
  peers: "11=10.0.0.1:7100,12=10.0.0.2:7100,13=10.0.0.3:7100"   # every storage node
  admin: "10.0.0.1:9401,10.0.0.2:9401,10.0.0.3:9401"            # the voters' admin ports
exporter:
  nodes: "10.0.0.1:9401,10.0.0.2:9401,10.0.0.3:9401,10.0.0.1:9400,10.0.0.2:9400,10.0.0.3:9400"
monitoring:
  enabled: false   # true needs the Prometheus Operator's CRDs and monitoring.labels
csi:
  nodeSelector: {} # the nodes whose pods mount volumes; each needs /dev/fuse
```

```sh
C=<the commit from step 1, 8 characters>
helm install rs oci://ghcr.io/nvcnvn/charts/rock-solid --version 0.0.0-main-$C \
  --namespace rock-solid --create-namespace -f rock-solid.yaml --wait
```

Helm prints notes only for a value still missing, so a complete install prints none.

## 4. A volume shared by pods on two nodes

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: shared}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: rock-solid
  resources: {requests: {storage: 1Gi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: rwx-demo}
spec:
  replicas: 2
  selector: {matchLabels: {app: rwx-demo}}
  template:
    metadata: {labels: {app: rwx-demo}}
    spec:
      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - {topologyKey: kubernetes.io/hostname, labelSelector: {matchLabels: {app: rwx-demo}}}
      containers:
        - name: c
          image: busybox:1.36
          command: [sh, -c, 'hostname > /data/$(hostname); sleep infinity']
          volumeMounts: [{name: v, mountPath: /data}]
      volumes: [{name: v, persistentVolumeClaim: {claimName: shared}}]
```

Once both pods run, `kubectl exec deploy/rwx-demo -- ls /data` lists both pods' files. A pod's
`fsGroup` becomes the group of the volume's root, and nothing below the root is changed.

## 5. Check health

`rock-solid status` reads every daemon's admin port directly and sets what each reports beside the
control plane's record and what `kubectl` shows; run it from any machine that reaches the admin ports.
Give it every admin address once (it saves the list after a full read):

```sh
export ROCK_SOLID_NODES=10.0.0.1:9401,10.0.0.2:9401,10.0.0.3:9401,10.0.0.1:9400,10.0.0.2:9400,10.0.0.3:9400
CTL=1=10.0.0.1:7000,2=10.0.0.2:7000,3=10.0.0.3:7000
PEERS=11=10.0.0.1:7100,12=10.0.0.2:7100,13=10.0.0.3:7100
rock-solid status                      # health, worst first; -o json, --watch; explain pg|node|disk|group <name>
rock-solid volume show <PV name> -ctl $CTL -peers $PEERS   # a volume's record and the nodes mounting it
rock-solid disk failed -ctl $CTL       # drives a node would not open or format
```

Each mount is served by a daemon on its Kubernetes node, which has no admin port, so `status` lists it
as a node it can't reach (`node-<id>`, with a "next" step), and `status mounts` as `can't reach node-<id>
session <n>`, while the cluster reads healthy; `explain volume` finds nothing to explain. `volume show`
names the Kubernetes node behind each of those IDs. [Operating the cluster](design/operating.md) says
what each state means.

## Uninstall and wipe the disks

Delete the workloads and their PVCs first, while the provisioner still runs to delete their PVs:

```sh
kubectl delete deploy/rwx-demo pvc/shared
kubectl get pv -o jsonpath='{range .items[?(@.spec.csi.driver=="csi.rock-solid.io")]}{.metadata.name}{"\n"}{end}'   # until empty
helm uninstall rs --namespace rock-solid
kubectl delete namespace rock-solid
```

Then on each host stop `rock-solid node` and `rock-solid ctl`, zero each drive's first 64 MiB as in
step 2, and remove `/var/lib/rock-solid` (the voters' logs and the flight recorder's files). On each
Kubernetes node remove `/var/lib/rock-solid` too (the mounter's state and recorder files).
