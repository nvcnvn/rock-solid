# Upgrade to a new build

**When:** moving the cluster to a new release or build of `main`.

Daemons of different builds cannot talk to each other yet, so a new build means stopping every workload
and every daemon, then starting them all on the new one. A rolling upgrade, one node at a time with the
volumes mounted, is not supported yet. `rock-solid upgrade` already walks the nodes one at a time, the
control-plane leader last, restarting each with a command you give and waiting for `status` to read
HEALTHY before the next; it does not make a mix of builds work.

1. Stop every workload that mounts a volume (`kubectl scale ... --replicas=0`), and wait until
   `kubectl get volumeattachment` lists none of the driver's.
2. Take a metadata export ([Back up and restore metadata](backup.md)) and check it verified.
3. Upgrade the chart:

    ```sh
    helm upgrade rs oci://ghcr.io/nvcnvn/charts/rock-solid --version <new> -n rock-solid -f rock-solid.yaml
    ```

    The CSI controller and the exporter restart on the new image at once; nothing else does.

4. Delete every daemon pod: `kubectl -n rock-solid delete pod -l rock-solid.io/node` and the
   `rs-mounter-*` and `rs-csi-node-*` pods. On hosts, stop every `rock-solid` process and start each on
   the new binary.
5. **Check:** `rock-solid status` reads as before, then start the workloads again.

If the new build's release, the number `status` prints on its `releases` line, is above the cluster's
format level, run `rock-solid upgrade --finalize -ctl $CTL` once every node runs it. New record kinds are
written only from then on, and an older build refuses to start, so there is no going back after it.

Before `--finalize`, a node can go back to the build it came from, with one exception. When a disk's cleaner
frees a segment it had quarantined for a bad block, once read repair has moved the block out or a restart
finds it overwritten, the disk records that as an edit of its manifest, and the previous build refuses the
edit and fails the disk as corrupt. The disk opens again on the older build only after a full manifest
snapshot replaces its chain of edits, which it writes on its own after enough checkpoints and which nothing
forces. Do not go back on a node whose disks have freed a quarantined segment since the upgrade.
