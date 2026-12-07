# Installing rock-solid on Kubernetes

rock-solid gives a Kubernetes cluster ReadWriteMany filesystem volumes: a CSI driver mounts each volume
through FUSE on every node whose pods use it, and storage nodes on your hosts keep the data. This guide
assumes you know Kubernetes, Helm and CSI.

**It is early.** Run it only on a test cluster, with data you can lose:

- No upgrades across builds: daemons of different builds cannot talk to each other, so a new build
  means stopping the workloads and every daemon ([Changing the cluster](#changing-the-cluster)).
  `rock-solid upgrade` only restarts nodes one at a time.
- Every daemon learns the storage nodes from its command line, so adding or replacing a storage node
  means restarting every other daemon ([Changing the cluster](#changing-the-cluster)).
- Metadata restore is offline: `rock-solid meta export` (daily from the chart) writes a verified copy of
  the metadata, and `rock-solid meta restore -from <export>` loads it into new metadata groups with
  every storage node and client stopped and the control plane running, losing every change since the
  export. The control plane itself is not restored: a control-plane voter whose disk is lost is replaced
  ([Changing the cluster](#changing-the-cluster)), one at a time, but losing most voters' disks at
  once loses the cluster, and with one voter, losing its disk does.
- A deleted PVC's space returns once every disk of the cluster is up or declared lost and a lost
  disk's PGs have refilled on the others; a pool with no disk to refill them on keeps it.
- A PVC's size is a quota on the sum of its files' sizes: a write past it fails with `ENOSPC`, and `df`
  shows it as the volume's size. Each node checks against a sum up to 5 s old, so writers on several
  nodes can overshoot it by a few seconds' writes.
- `flock` and `fcntl` locks hold across nodes, but a byte-range `fcntl` lock locks the whole file.
- Use pool 1 for every StorageClass: a mount writes in pool 1 whatever its class says.
- No port authenticates: the cluster network must be trusted.
- A mount survives a restart of its node's mounter pod, but deleting a node's `rs-csi-node` pod drops
  the descriptors it keeps, so after that a daemon crash or a mounter restart ends the node's mounts.

The [build checklist](checklist/README.md) lists what is still to come.

## Two ways to install

The chart always runs the CSI controller, a node plugin and a mounter on every node that mounts
volumes, an exporter, two StorageClasses (`rock-solid`, and `rock-solid-smb` for case-insensitive
names), and optionally a ServiceMonitor and alert rules. Then pick one:

- **Let the chart form the cluster** (`mode: incluster`, [step 2](#2-let-the-chart-form-the-cluster)):
  it also runs the control-plane voters and a storage node on the Kubernetes nodes and drives you
  name, and creates pool 1. `helm install` is the whole install.
- **Create a cluster yourself first** (`mode: external`, [step 3](#3-or-create-a-cluster-yourself-first)):
  you run the voters (`rock-solid ctl`) and storage nodes (`rock-solid node`) on hosts, outside
  Kubernetes, and the chart connects to them.

## Requirements

- **Linux** on every host and node, amd64 or arm64: 6.12 or later is what it is built for; 6.9 is
  the oldest on which a mount outlives its daemon. io_uring enabled (`sysctl kernel.io_uring_disabled`
  is 0), and `/dev/fuse` on every node that mounts (`modprobe fuse`).
- **Disks:** whole drives named by `/dev/disk/by-id/...`, never a `/dev/sdX` name, which can change
  across reboots. A storage node formats a drive only if the first 4 KiB and the 4 KiB below 64 MiB,
  where its superblocks go, read as zeros. A drive with a partition table or a filesystem fails that
  check and is reported failed, never written. Data elsewhere on the drive is not looked for, so name
  only drives you mean to give it, and zero their first 64 MiB. For a trial, a loop device over a
  file will do (`fallocate -l 4G disk.img && losetup -f --show disk.img`).
- **Space in `/var/lib/rock-solid`** on each host and node: 1 GiB for a voter's log, and up to 2 GiB of
  flight-recorder files per daemon, each mount's daemon included (`-recorder-bytes`).
- **Hosts** (Kubernetes nodes, in-cluster): three, each running a voter and one storage node: a pool's
  copies go to different storage nodes, so one per host puts them on different hosts. One or two
  hosts work for a trial, with no failover; `status` then reads DEGRADED, as the first metadata group
  needs three storage nodes. With two hosts: one voter, a storage node on each, preset `rep2`, and a
  third, small machine running a storage node with `role: meta`, which holds metadata on its drive and
  never data. Metadata groups are always three voters, so without it each keeps two, one per host,
  and losing either host's drive loses them. Writes stop while either data node is down.
- **Ports,** open between all hosts and every Kubernetes node: a voter's port (7000 below) and admin
  port (9401); a storage node's first port and one more per drive (7100 and 7101 for one drive) and its
  admin port (9400). Client daemons on the nodes only dial out.
- **Kubernetes:** privileged pods with `hostNetwork` and Bidirectional mount propagation (label the
  namespace `pod-security.kubernetes.io/enforce=privileged` if Pod Security is enforced), kubelet's
  directory at `/var/lib/kubelet` (else set `csi.kubeletDir`), and Helm 3.8 or later.

## 1. Pick a release and get the binary

Each [release](https://github.com/nvcnvn/rock-solid/releases) `v<version>` publishes the image
`ghcr.io/nvcnvn/rock-solid:<version>`, the chart `oci://ghcr.io/nvcnvn/charts/rock-solid` version
`<version>`, and the static `rock-solid` binary for linux amd64 and arm64 that the image holds. The
`rock-solid` command, and an external cluster's hosts, run the release's binary, checked against its
`SHA256SUMS`:

```sh
V=<the release, such as v0.1.0> A=amd64   # or arm64
U=https://github.com/nvcnvn/rock-solid/releases/download/$V
curl -fL -O $U/rock-solid-linux-$A -O $U/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS && install -m 755 rock-solid-linux-$A /usr/local/bin/rock-solid
```

On hosts, the commands below run as root. Each build of `main` also publishes the image
`ghcr.io/nvcnvn/rock-solid:sha-<commit>` and the chart version `0.0.0-main-<commit>`, `<commit>` being
the first 8 characters of the commit, but no binary: build it from a clone at that commit with
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o rock-solid ./cmd/rock-solid` (`go install`
cannot, as `go.mod` replaces etcd-raft with `third_party/raft`), and install the chart with
`--version 0.0.0-main-<commit>` in step 2.

## 2. Let the chart form the cluster

With Kubernetes nodes `worker-1` to `worker-3` at 10.0.0.1 to 10.0.0.3 (each `name` is the node's
`kubernetes.io/hostname` label: `kubectl get nodes -L kubernetes.io/hostname`), voters 1 to 3 and
storage nodes 11 to 13 (node IDs are yours to choose, each used once, below 16,777,216), first zero
each drive's first 64 MiB on its node, so its storage node formats it; the chart never does:

```sh
dd if=/dev/zero of=/dev/disk/by-id/nvme-EXAMPLE bs=1M count=64 oflag=direct
```

```yaml
# rock-solid.yaml
mode: incluster
voters:            # 1 or 3, each on its own node
  - {name: worker-1, node: 1, address: "10.0.0.1:7000"}
  - {name: worker-2, node: 2, address: "10.0.0.2:7000"}
  - {name: worker-3, node: 3, address: "10.0.0.3:7000"}
storage:
  nodes:           # add more devices to a list, one per drive
    - {name: worker-1, node: 11, listen: "10.0.0.1:7100", devices: [/dev/disk/by-id/nvme-EXAMPLE]}
    - {name: worker-2, node: 12, listen: "10.0.0.2:7100", devices: [/dev/disk/by-id/nvme-EXAMPLE]}
    - {name: worker-3, node: 13, listen: "10.0.0.3:7100", devices: [/dev/disk/by-id/nvme-EXAMPLE]}
pool: {id: 1, preset: rep3}   # rep3: three copies on three storage nodes; rep2 two; none one
monitoring:
  enabled: false   # true needs the Prometheus Operator's CRDs and monitoring.labels
csi:
  nodeSelector: {} # the nodes whose pods mount volumes; each needs /dev/fuse
```

```sh
V=<the release from step 1>
helm install rs oci://ghcr.io/nvcnvn/charts/rock-solid --version ${V#v} \
  --namespace rock-solid --create-namespace -f rock-solid.yaml
```

The install ends once pool 1 exists: a Job creates it, retried until the voters have a leader and
the drives have joined; `--wait` also waits for every pod to run. The daily export's
PersistentVolumeClaim is made in the default class, or `metaExport.storageClass`; a
`WaitForFirstConsumer` class (k3s's `local-path`, most cloud classes) binds it at the first export.
A voter keeps its log in `/var/lib/rock-solid` on its node, and a storage node's admin port is
9400, a voter's 9401. Helm prints notes only for a value still missing, so a complete install
prints none. Add `tolerations` to run voters and storage nodes on tainted nodes.

If the install fails in its post-install hook, `kubectl -n rock-solid logs job/rs-pool-1` says why,
and `rock-solid disk failed -ctl $CTL` (`CTL` as in step 5) lists a drive a node would not format.
Zero that drive, delete its storage pod (`kubectl -n rock-solid delete pod -l
rock-solid.io/node=<id>`), and run `helm upgrade` with the same file.

## 3. Or: create a cluster yourself first

With hosts 10.0.0.1 to 10.0.0.3 and the node IDs of step 2:

```sh
CTL=1=10.0.0.1:7000,2=10.0.0.2:7000,3=10.0.0.3:7000
PEERS=11=10.0.0.1:7100,12=10.0.0.2:7100,13=10.0.0.3:7100
DEV=/dev/disk/by-id/nvme-EXAMPLE

# on each host, once: zero the drive's first 64 MiB so the storage node formats it
dd if=/dev/zero of=$DEV bs=1M count=64 oflag=direct
mkdir -p /var/lib/rock-solid

# on 10.0.0.1 (on the others, -node 2 or 3, 12 or 13, and that host's address)
rock-solid ctl -node 1 -voters $CTL -disk /var/lib/rock-solid/ctl.disk -format -admin 10.0.0.1:9401
rock-solid node -node 11 -ctl $CTL -peers $PEERS -listen 10.0.0.1:7100 -device $DEV -admin 10.0.0.1:9400
```

The voter's first start formats its log, and a later start with `-format` opens it; `-format`
refuses a file holding anything else. Run both under a supervisor that restarts them, such as
`systemd-run --unit rs-ctl -p Restart=always -p RestartSec=5 <the command>` or a `.service` file.
Add `-device` once per drive, and `-memory <MiB>` to bound a daemon's memory.

Once the storage nodes are up, create pool 1 with three copies, each on another node (`-preset rep2`
for two, `-preset none` for one host). It fails until the voters have a leader and the drives have
joined, so retry:

```sh
until rock-solid pool 1 -ctl $CTL -preset rep3; do sleep 2; done
```

Then install the chart with step 2's `helm install` and this values file, with `monitoring` and
`csi` as there (`--set` would split the addresses at the commas):

```yaml
# rock-solid.yaml
mode: external
cluster:
  ctl: "1=10.0.0.1:7000,2=10.0.0.2:7000,3=10.0.0.3:7000"
  peers: "11=10.0.0.1:7100,12=10.0.0.2:7100,13=10.0.0.3:7100"   # every storage node
  admin: "10.0.0.1:9401,10.0.0.2:9401,10.0.0.3:9401"            # the voters' admin ports
exporter:
  nodes: "10.0.0.1:9401,10.0.0.2:9401,10.0.0.3:9401,10.0.0.1:9400,10.0.0.2:9400,10.0.0.3:9400"
```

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
Set every admin address in each shell you run it from:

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
session <n>`, while its PGs read healthy; `explain volume` finds nothing to explain. `volume show`
names the Kubernetes node behind each of those IDs. [Operating the cluster](design/operating.md) says
what each state means.

## Changing the cluster

Nothing below is automatic yet ([Automation and overrides](design/automation.md)). The chart's
DaemonSets restart a pod only when you delete it, so a `helm upgrade` that changes a node's drives,
the storage nodes or the image changes nothing until you do; `status` lists each pod behind its
DaemonSet's spec, with the delete that applies it. `rock-solid node safe-to-stop <node>` says whether a
stop would lose a chunk's last clean copy or a group's majority. Before stopping a node, `rock-solid node maintenance <node> -for 30m -ctl $CTL` keeps its
members from being refilled while it is away; its preview names what the stop leaves short, and it
refuses a stop that leaves a metadata group without a majority. A storage node's PGs stop taking
writes while it is down if that leaves them below `min_live` (2 in `rep2` and `rep3`).

**Add a drive** to a storage node: zero its first 64 MiB, add it to the node's `devices`, `helm
upgrade` with the same file, then `kubectl -n rock-solid delete pod -l rock-solid.io/node=<id>`.
Placement moves PGs onto it over the next minutes. Externally, add `-device` and restart the node.

**Add or replace a storage node:** add its entry with a new node ID and zeroed drives, `helm
upgrade`, then delete each other storage node's pod, the CSI controller's and each mounter's, one at
a time, each once `status` reads as before: every daemon reaches only the storage nodes its `-peers`
named at its start, and until it restarts the PGs with a member on the new node stop (`explain pg`
says "has no address for node-<id>"). Do it with no I/O stuck on the node's mounts: a mounter
restarted while requests wait can leave them hung, until the mount's connection is aborted (`echo 1
> /sys/fs/fuse/connections/<n>/abort` on the node) and its pods restarted. A node that is gone for
good: `rock-solid node refill <node> -ctl $CTL` rebuilds its members now rather than after
`refill_after`. With fewer than three storage nodes, a metadata group has a voter on each, so it needs both
logs: replace a node by starting the new ID on the old node's drives as they are, never zeroed, or
the groups with a voter there are lost and only `meta restore` from an export brings them back. Externally, add the node to `-peers` in every command line and `cluster.peers`, then
restart each daemon the same way.

**Replace a control-plane voter** whose disk is lost (call its node ID F): its pod or `rock-solid ctl
-format` starts it again on an empty disk under F, where it is refused for good, as its lost log may
have voted (`status` says it never starts under its node ID). If F's machine is gone, its pod, pinned
to that machine, cannot start: point its entry's `name` at another Kubernetes node and `helm upgrade`,
or run `rock-solid ctl -node F -voters $CTL -disk <an empty file> -format` on any host. Pick a node ID
X above every voter's ever used and no storage node's, and a host for it, then:

```sh
rock-solid meta replace-voter -node F -with X=10.0.0.4:7000 -ctl $CTL
```

It is refused until the group has fenced F (seconds after F's refused start; run it again), while the
group's configuration is changing, and while a voter that a configuration change removed while it
ran awaits its deletion: replace one voter at a time; `rock-solid status` names what each waits on.
A removed voter that went down for good before its deletion holds that last refusal until the
leader changes: restart the leading voter's pod or process, and run the command again. Run again once it was taken, it answers success. Once taken, replace F's entry in `voters` with X's, `{name:
<its Kubernetes node>, node: X, address: "10.0.0.4:7000", join: true}`, and `helm upgrade`: F's
pod goes, and X's makes its log with no configuration (`-join`), the leader adds it as a learner and,
once it has caught up, swaps it in for F. Externally, stop F and start X with `rock-solid ctl -node X
-voters <the other voters and X> -disk <file> -format -join -admin <addr>`. The voters reach X at the
address the command gave, which the group keeps in its state. If that address is wrong, or X moves
later, the learner is never reached and the swap waits: correct it with
`rock-solid meta voter-addr -voter X=<host:port> -ctl $CTL`: each voter dials X at that address and
at its `-voters` one in turn, so the correction needs no restart; fix `voters` in the chart at the
next upgrade. Every other daemon reaches the control
plane only at its `-ctl`, so put X in place of F in `$CTL` and `cluster.ctl`, and restart each storage
node, the CSI controller and each mounter as for a new storage node above.

### A new build

1. Stop every workload that mounts a volume (`kubectl scale ... --replicas=0`), and wait until
   `kubectl get volumeattachment` lists none of the driver's.
2. `helm upgrade rs oci://ghcr.io/nvcnvn/charts/rock-solid --version <new> -n rock-solid -f rock-solid.yaml`.
   The CSI controller and the exporter restart on the new image at once; nothing else does.
3. Delete every daemon pod: `kubectl -n rock-solid delete pod -l rock-solid.io/node` and the
   `rs-mounter-*` and `rs-csi-node-*` pods. On hosts, stop every `rock-solid` and start each on the new
   binary.
4. Once `rock-solid status` reads as before, start the workloads again.

## Uninstall and wipe the disks

Delete the workloads and their PVCs first, while the provisioner still runs to delete their PVs:

```sh
kubectl delete deploy/rwx-demo pvc/shared
kubectl get pv -o jsonpath='{range .items[?(@.spec.csi.driver=="csi.rock-solid.io")]}{.metadata.name}{"\n"}{end}'   # until empty
helm uninstall rs --namespace rock-solid
kubectl delete namespace rock-solid
```

The uninstall keeps the metadata exports' PersistentVolumeClaim, `rs-meta-exports`, but deleting the
namespace deletes it: copy the exports out first if you want them. On a cluster that no longer serves
its metadata (`status` names a metadata group with no leader), the PVs stay `Released` and their
VolumeAttachments are never detached: remove their finalizers (`kubectl patch volumeattachment <name>
--type=merge -p '{"metadata":{"finalizers":null}}'`, the same for each PV), delete the PVs, then
uninstall.

Then, for an external cluster, stop `rock-solid node` and `rock-solid ctl` on each host. On each host
and Kubernetes node, zero each drive's first 64 MiB as in step 2, and remove `/var/lib/rock-solid`
(the voters' logs, the mounter's state and the flight recorder's files). Remove `~/.config/rock-solid`
where you ran `status`.
