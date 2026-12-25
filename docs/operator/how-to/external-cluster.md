# Run the cluster outside Kubernetes

**When:** you want the control-plane voters and storage nodes on hosts you manage yourself, under systemd
or another supervisor, and Kubernetes only mounting volumes from them. The chart then runs with
`mode: external`: the CSI driver, the mounters and the exporter, but no voter or storage node. For the
chart to run the whole cluster on your Kubernetes nodes instead, follow [Install on
Kubernetes](install.md).

## Requirements

- Everything in [Install on Kubernetes](install.md#requirements): Linux and whole drives on the hosts,
  `/dev/fuse` and privileged pods on the Kubernetes nodes that mount volumes.
- **The `rock-solid` binary** on each host, run as root ([step 1 of the
  install](install.md#1-pick-a-release-and-get-the-binary)).
- **Ports open** between every host and every Kubernetes node: the voters' and storage nodes' ports and
  admin ports. The client daemons on the Kubernetes nodes only dial out.
- **Space in `/var/lib/rock-solid`** on each host and Kubernetes node ([Sizing](../concepts/performance.md#sizing)).

## Steps

With hosts 10.0.0.1 to 10.0.0.3, voters 1 to 3 and storage nodes 11 to 13 (node IDs are yours to choose,
each used once, below 16,777,216):

1. On each host, zero the drive's first 64 MiB, so the storage node formats it, then start a voter and a
   storage node. Check first that the by-id path names the drive you mean (`lsblk -o
   NAME,SIZE,MODEL,SERIAL`, `ls -l /dev/disk/by-id/`): this destroys what the drive holds. A member of an old
   Linux RAID array may need [`wipefs -a` too](disks.md#which-drives-a-node-formats).

    ```sh
    CTL=1=10.0.0.1:7000,2=10.0.0.2:7000,3=10.0.0.3:7000
    PEERS=11=10.0.0.1:7100,12=10.0.0.2:7100,13=10.0.0.3:7100
    DEV=/dev/disk/by-id/nvme-EXAMPLE

    dd if=/dev/zero of=$DEV bs=1M count=64 oflag=direct
    mkdir -p /var/lib/rock-solid

    # on 10.0.0.1 (on the others, -node 2 or 3, 12 or 13, and that host's address)
    rock-solid ctl -node 1 -voters $CTL -disk /var/lib/rock-solid/ctl.disk -format -admin 10.0.0.1:9401
    rock-solid node -node 11 -ctl $CTL -peers $PEERS -listen 10.0.0.1:7100 -device $DEV -admin 10.0.0.1:9400
    ```

    The voter's first start formats its log, and a later start with `-format` opens it; `-format`
    refuses a file with anything else in its first 64 MiB. Run both under a supervisor that restarts them, such as
    `systemd-run --unit rs-ctl -p Restart=always -p RestartSec=5 <the command>` or a `.service` file.
    Add `-device` once per drive, and `-memory <MiB>` to bound a daemon's memory.

2. Once the storage nodes are up, create pool 1 with three copies, each on another node (`-preset rep2`
   for two, `-preset none` for one host). It fails until the voters have a leader and the drives have
   all joined, so retry, and read what it says if it goes on for minutes, as it names a drive that something else holds:

    ```sh
    until rock-solid pool 1 -ctl $CTL -preset rep3; do sleep 2; done
    ```

3. Install the chart with [the install's `helm install`](install.md#2-let-the-chart-form-the-cluster)
   and this values file, with `monitoring` and `csi` as there (`--set` would split the addresses at the
   commas):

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

4. **Check:** as in the install, [a volume shared by pods on two
   nodes](install.md#3-a-volume-shared-by-pods-on-two-nodes) and [Check health](install.md#4-check-health).

Later changes to the cluster follow [Nodes](nodes.md) and [Disks](disks.md), whose steps say what differs
outside Kubernetes ("Externally").

## Remove the cluster

Uninstall the chart as in [Uninstall and wipe the disks](install.md#uninstall-and-wipe-the-disks). Then
stop `rock-solid node` and `rock-solid ctl` on each host, zero each drive's first 64 MiB as in step 1, and
remove `/var/lib/rock-solid` (the voters' logs and the flight recorder's files).
