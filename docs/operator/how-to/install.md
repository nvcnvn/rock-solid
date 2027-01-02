# Install on Kubernetes

rock-solid gives a Kubernetes cluster ReadWriteMany filesystem volumes: a CSI driver mounts each volume
through FUSE on every node whose pods use it, and storage nodes on your hosts keep the data. This guide
assumes you know Kubernetes, Helm and CSI.

**It is early:** run it only on a test cluster, with data you can lose. [Guarantees and
limits](../concepts/guarantees.md#what-does-not-yet) lists what does not work yet, such as rolling
upgrades between builds that change a wire, and the [build checklist](../../checklist/README.md) what is still to come.

## Two ways to install

The chart always runs the CSI controller, a node plugin and a mounter on every node that mounts
volumes, an exporter, two StorageClasses (`rock-solid`, and `rock-solid-smb` for case-insensitive
names), and optionally a ServiceMonitor and alert rules. The cluster itself, its control-plane voters
and storage nodes, runs either:

- **on your Kubernetes nodes** (`mode: incluster`): the chart runs the voters and a storage node on the
  nodes and drives you name, and creates pool 1, so `helm install` is the whole install. This page
  follows that path.
- **on hosts you run yourself, outside Kubernetes** (`mode: external`): you start the voters and storage
  nodes, and the chart connects to them. See [Run the cluster outside Kubernetes](external-cluster.md).

## Requirements

- **Linux 6.12 or later** (6.9 at the oldest), amd64 or arm64, with io_uring enabled (`sysctl
  kernel.io_uring_disabled` is 0), and `/dev/fuse` on every node that mounts volumes (`modprobe fuse`).
- **Whole drives**, named by `/dev/disk/by-id/...` and zeroed in their first 64 MiB
  ([which drives a node formats](disks.md#which-drives-a-node-formats)). Give each at least 16 GiB, better
  64: below 16, large files are written much more slowly, and at most 40% of the drive is usable by default.
- **Three nodes** for failover, each running a voter and a storage node ([Sizing](../concepts/performance.md#sizing):
  one or two for a trial, and the local disk space each node needs).
- **Ports open** between the nodes: a voter's port (7000 below) and admin port (9401), a storage node's
  first port and one more per drive (7100 and 7101 for one drive) and its admin port (9400).
- **The storage's addresses answer from the machines and from pods.** Every Kubernetes node that mounts
  volumes connects to every voter and storage node, and so do ordinary pods of the chart, such as the CSI
  controller, which makes the volumes. [Test it](external-cluster.md#test-that-kubernetes-reaches-the-storage);
  storage on a network that only some pods have needs [settings of its own](external-cluster.md#storage-on-a-network-only-some-pods-have).
- **Privileged pods** with `hostNetwork`, `hostPID` (the CSI mounter,
  [why](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/kubernetes.md#kubernetes-integration-for-rwx)) and Bidirectional mount
  propagation (label the namespace `pod-security.kubernetes.io/enforce=privileged` if Pod Security
  is enforced), kubelet's directory at `/var/lib/kubelet` (else set `csi.kubeletDir`), and Helm
  3.8 or later.

## 1. Pick a release and get the binary

Each [release](https://github.com/nvcnvn/rock-solid/releases) `v<version>` publishes the image
`ghcr.io/nvcnvn/rock-solid:<version>`, the chart `oci://ghcr.io/nvcnvn/charts/rock-solid` version
`<version>`, and the static `rock-solid` binary for linux amd64 and arm64 that the image holds. Install
the binary, checked against its `SHA256SUMS`, where you will run `rock-solid status`, and keep the
release's `CHART_VERSION` for step 2:

```sh
V=v0.0.0-edge A=amd64   # or arm64
U=https://github.com/nvcnvn/rock-solid/releases/download/$V
curl -fL -O $U/rock-solid-linux-$A -O $U/SHA256SUMS -O $U/CHART_VERSION
sha256sum -c --ignore-missing SHA256SUMS && install -m 755 rock-solid-linux-$A /usr/local/bin/rock-solid
```

Use `V=v0.0.0-edge` until a release is tagged: a development build of `main`, replaced on every push to
it, with no compatibility promise between two of them. Its `CHART_VERSION`, `0.0.0-main-<commit>`, names
the chart built from the same commit as the binary, which a later push does not move.

## 2. Let the chart form the cluster

The example has Kubernetes nodes `worker-1` to `worker-3` at 10.0.0.1 to 10.0.0.3 (each `name` is the
node's `kubernetes.io/hostname` label: `kubectl get nodes -L kubernetes.io/hostname`), voters 1 to 3 and
storage nodes 11 to 13 (node IDs are yours to choose, each used once, below 16,777,216).

First, on each node, zero each drive's first 64 MiB, so its storage node formats it. This destroys what
the drive holds: check the by-id path first (`lsblk -o NAME,SIZE,MODEL,SERIAL`, `ls -l /dev/disk/by-id/`):

```sh
dd if=/dev/zero of=/dev/disk/by-id/nvme-EXAMPLE bs=1M count=64 oflag=direct
```

That is enough for any drive but a member of an old Linux RAID array, which may need [`wipefs -a`
too](disks.md#which-drives-a-node-formats).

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
helm install rs oci://ghcr.io/nvcnvn/charts/rock-solid --version $(cat CHART_VERSION) \
  --namespace rock-solid --create-namespace -f rock-solid.yaml
```

The install ends once pool 1 exists: a Job creates it, retried until the voters have a leader and
the drives have joined and are all formatted; `--wait` also waits for every pod to run. A node discards a
whole drive as it formats it, which takes minutes on some large drives, and the Job may notice up to 5
minutes later. Helm gives up after 5 minutes unless told otherwise, with or without `--wait`, so for such drives add
`--timeout 30m`, and leave out `--atomic` (`--rollback-on-failure` in Helm 4), which would remove the cluster again. Helm prints notes only for a value
still missing, so a complete install prints none. If the install fails, see [The install's pool Job never
finishes](troubleshoot.md#the-installs-pool-job-never-finishes).

## 3. A volume shared by pods on two nodes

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

The claim's size caps the sum of its files' sizes. To grow it, raise its request:

```console
$ kubectl patch pvc shared -p '{"spec": {"resources": {"requests": {"storage": "2Gi"}}}}'
```

The claim reads 2Gi within seconds. A node's mount takes the new size when it next mounts the volume,
once every pod there using it has stopped; until then `df` and the cap there keep the old size. A claim
never shrinks: Kubernetes refuses a smaller request. Outside Kubernetes, `rock-solid volume resize
<volume> -size <bytes>` grows a volume.

## 4. Check health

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

`status mounts` lists each pod's mount on its Kubernetes node. A CSI mount's daemon has no admin port,
so its mount reads `not read` while its session is live; a pod waiting on a mount no daemon on its node
has started reads `no session`. `status` raises it as an item (`mount_no_session`) once a pending pod
has waited 5 minutes since it was scheduled, and at once for a running pod, whose mount lost its session. `rock-solid explain mount <namespace/pod>` (or the claim) and `explain
volume <PV name>` show one. [Health
states](../reference/health.md) says what each state means, and [Troubleshoot](troubleshoot.md) how to
follow one.

## Uninstall and wipe the disks

Copy the metadata exports out of the claim `rs-meta-exports` if you want them: deleting the namespace
deletes it. Then delete the workloads and their PVCs, while the provisioner still runs to delete their PVs:

```sh
kubectl delete deploy/rwx-demo pvc/shared
kubectl get pv -o jsonpath='{range .items[?(@.spec.csi.driver=="csi.rock-solid.io")]}{.metadata.name}{"\n"}{end}'   # until empty
helm uninstall rs --namespace rock-solid
kubectl delete namespace rock-solid
```

PVs that stay `Released`: [Troubleshoot](troubleshoot.md#pvs-stay-released-after-uninstall).

Then, on each Kubernetes node, zero each drive's first 64 MiB as in step 2, and remove
`/var/lib/rock-solid` (the voters' logs, the mounter's state and the flight recorder's files). Remove
`~/.config/rock-solid` where you ran `status`. An external cluster's hosts are wiped as in [Run the
cluster outside Kubernetes](external-cluster.md#remove-the-cluster).
