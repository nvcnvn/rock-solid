# Upgrade to a new build

**When:** moving the cluster to a new release or build of `main`.

`rock-solid upgrade` restarts the nodes one at a time onto the new build while the workloads keep
running. Run it from a machine that has the new `rock-solid` binary and reaches the cluster, as for
`status`. Upgrade one release at a time: a new daemon takes over the mounts of the release before it,
not of older ones.

## On Kubernetes

1. Check that `rock-solid status` reads HEALTHY. The walk refuses to start otherwise.
2. Upgrade the chart:

    ```sh
    helm upgrade rs oci://ghcr.io/nvcnvn/charts/rock-solid --version <new> -n rock-solid -f rock-solid.yaml
    ```

    The CSI controller and the exporter restart on the new image at once. The daemon pods don't: they
    wait for the walk.

3. Walk the nodes:

    ```sh
    PEERS=11=10.0.0.1:7100,12=10.0.0.2:7100,13=10.0.0.3:7100   # every storage node, at its listen
    mkdir -p /var/backups/rock-solid
    rock-solid upgrade --export-to /var/backups/rock-solid -ctl $CTL -peers $PEERS
    ```

    The export needs `-peers` while a storage node runs a build that does not report where it listens: without it the walk
    stops before its first restart and names a node that `gives no address of its own`. The daemons get the same list from the chart.

    The directory must exist. The walk takes a metadata export into it and checks it, then for each node: checks it is safe to stop, marks it in
    maintenance, waits for it to hand the metadata groups it leads to other nodes (up to 30 seconds,
    printing where each went), deletes its pod, waits until the new pod answers, ends the mark, waits
    for HEALTHY, and waits until the node's copy of each metadata group it holds matches the other
    nodes' copies. Only then does it take the next node. A line `not compared, since a voter's build
    reports no hash` names groups that a node still on an older build holds a copy of: they can't be
    compared until that node is upgraded too. Expect it on the first upgrade to a build that compares. The control-plane leader goes last. Then, one Kubernetes node at a time, it deletes
    the `rs-mounter` pod and waits, then the `rs-csi-node` pod and waits. Each is ready only once the node's mounts
    are handed over; if one stays not ready, `kubectl -n rock-solid describe pod <pod>` names the mounts it waits for.
    `--dry-run` prints the order first.

    A mount keeps the PID namespace of the mounter that made it, and a chart from before the mounter
    ran with `hostPID` made mounts whose requests all carry PID 0, so the daemon refuses some opens a
    group member or root should get. Those mounts are adopted as they are. Once the walk ends, scale
    each workload that uses a volume to zero and back, so that no pod on a node uses the volume in
    between and kubelet mounts it again.

4. **Check:** `rock-solid status` reads HEALTHY and its `releases` line lists one build.
5. If the new build's release, the number on that `releases` line, is above the cluster's format level,
   run `rock-solid upgrade --finalize -ctl $CTL`. New record kinds are written only from then on, and an
   older build refuses to start, so there is no going back after it. Run no `pg give-up` before that, unless you
   need the data back at once: its record names the disks to wait for, which a build before this one cannot read. Daemons
   still on the old build then follow no later change of the cluster, and you cannot go back to it.

## Outside Kubernetes

The same walk, with the command that restarts one node's process on the new binary. `{node}` is the
node's name or host, `{id}` its ID. If your daemons run with `-peers`, leave it on their command lines, naming every storage
node, until the walk is done: without it the nodes restarted first can't reach each other, and storage stops.

```sh
PEERS=11=10.0.0.1:7100,12=10.0.0.2:7100,13=10.0.0.3:7100   # every storage node, at its -listen
mkdir -p /var/backups/rock-solid
rock-solid upgrade --restart 'ssh {node} sudo systemctl restart rock-solid@{id}' \
  --export-to /var/backups/rock-solid -ctl $CTL -peers $PEERS
```

Install the new binary on every host first. The command must restart that node alone, not every
`rock-solid` process on the host, and return once the new one runs. Then finalize as in step 5. Once every node runs the
new build, `-peers` can go from the units and from this command; each daemon drops it at its next restart.

## What to expect halfway

Until the walk ends, nodes of two builds run side by side. The control-plane leader goes last, so the old
build writes the control plane's record until every other voter runs the new one. If you restart nodes by
hand, keep that order: the voters that don't lead, then the leader.

If the leader fails partway, a voter already on the new build may take over and write the record in a form
the old build can't read. `status` then lists `voter_cannot_read` for each voter still on the old build,
for information only, and the walk goes on to them. Such a voter still votes and stores. If it wins the
lead it hands it to one that reads the record, which takes about as long as a failover, a few seconds.

A voter on a build from before this hand-over keeps the lead instead: `status` reads `no leader` and names
the voter that holds it. Restart that voter, on the new build if you can.

Data that programs wrote but have not synced is safe in the walk, on the way up and on the way back: a mount's daemon
stores it before it stops. A daemon that crashes leaves it to the next one, unless one of the two builds is from before
that was possible: then it is lost, and the program's next `fsync` or `close` fails
([Guarantees](../concepts/guarantees.md#what-does-not-yet)). Both builds read what the daemons hand each other about a
mount.

## If the walk stops

It stops at a node rather than go on past a problem, and says why: status not HEALTHY, a node not safe
to stop, a node that did not come back within `--wait` (30 minutes), or copies of a metadata group that
weren't compared within another `--wait`, naming the nodes it waits for. Exit code 1 means it stopped
at a node, 3 paused, 4 refused before restarting anything.

1. Fix what it names. If it stopped at a node that did not come back, that node is still in
   maintenance, so status can't read HEALTHY: the mark ends once the node is back.
   If it says that a node `did not answer`, that node may be down: `rock-solid explain node <id>` tells. Bring it back or, if only
   this machine can't reach it, walk from one that reaches every node's admin port. `--skip` doesn't change that: it keeps the walk
   from restarting a node, but the node must still answer before another one stops. The new machine knows nothing of the walk so
   far, so name the nodes already restarted with `--skip`, besides those you skipped before.
   If it says that two nodes' copies differ, don't resume: the new build changed the metadata wrongly on that node. See
   [Two copies differ](#two-copies-differ).
2. `rock-solid upgrade --resume` continues from that node. A plain run starts over and says what the
   earlier walk did.

If the walk's own process ended (a closed terminal, a lost SSH session, a reboot of the machine it ran on), the node it was at
restarts by itself but may stay in maintenance, and `status` reads DEGRADED. Run `rock-solid upgrade --resume` on the same machine, under the
same user, which kept the walk's progress: it ends that mark, waits for HEALTHY, and restarts that node again.

### Two copies differ

The cluster goes on serving from the other nodes' copies. The copy that differs is halted, `status` reads DEGRADED
(`halted_replica`), and it stays so on the old build too.

**On the first upgrade from a build that reports no hash**, the halted copy can be the good one. The copies are first compared once
a group's nodes all run the new build, and if that build changed the metadata wrongly, most copies are wrong by then and the last
good one is halted for being different. So if the walk printed `not compared, since a voter's build reports no hash` for the group
that differs, don't follow the steps below, which delete the halted copy: restart no node, collect a `rock-solid support-bundle`,
open an issue, and keep the export the walk took before its first node. It is from before the new build ran, and it is the copy to rely
on: for a numbered group, the control plane itself replaces the halted copy after 10 minutes if another metadata node is free.

Otherwise:

1. Collect a `rock-solid support-bundle`.
2. Upgrade the chart back to the old version (or put the old binary back) and restart that node alone:
   `kubectl -n rock-solid delete pod -l rock-solid.io/node=<id>`.
3. If `status` names the control-plane group, first check which voter halted: `rock-solid explain group control-plane` marks it
   `halted`, and `rock-solid node safe-to-stop <id>` must answer `safe to stop` for it. If it answers no, delete nothing: it is the
   wrong voter, or another one is down and comes back first. Then replace it: [Replace a control-plane
   voter](nodes.md#replace-a-control-plane-voter), with F the halted voter's ID. In place of its step 5's restarts by hand, put the new
   voter in `$CTL` and run `rock-solid upgrade` as above, which restarts every daemon one at a time. If it names a
   numbered group, the control plane makes a new copy 10 minutes later on a metadata node that holds none of the group: with three, add one
   ([Add or replace a storage node](nodes.md#add-or-replace-a-storage-node)).

`rock-solid upgrade --pause` from another terminal stops a running walk before its next node.

## Going back

Before `--finalize`, go back the same way: the chart's previous version (or the previous binary) and a
new walk. Off Kubernetes, if the older build's units had `-peers`, put it back first, in every unit. The older daemons
take over the mounts, except, rarely, one where:

- a process still holds a file it opened while lost writes to it were not yet reported
  ([Guarantees](../concepts/guarantees.md#what-does-not-yet));
- a process still holds a lock on a file whose lock once passed from a fenced client;
- the node lost its session, by being cut off or down for longer than its lease (10 s), and calls made
  before that are still waiting for an answer (a wait for a file lock doesn't count); or
- an append (`O_APPEND`) is not yet answered.

That mount's daemon exits and restarts, logging
`not adopted, left to the holder: fuse: the mount's state of write N is of version V, newer than this release reads`,
and the mount's calls wait. Either:

- put that node's mounts back on the newer build (on Kubernetes, the newer chart and a delete of
  that node's `rs-mounter` pod), which takes the mount over as it was; or
- adopt the older copy the daemon names: add `-adopt-older-state` to that daemon's command line (on
  Kubernetes, to the `rs-mounter` DaemonSet's args, then delete that node's `rs-mounter` pod), and
  remove it once the log reads `adopted under -adopt-older-state`. That copy may lack what the newer
  daemon recorded last: files opened just before the restart, which the older daemon doesn't know are
  open; attributes the kernel was to read again; and that a waiting call was first sent under a lost
  session, so the older daemon may do that call a second time: a create answers `File exists`, and a
  remove or rename can take away a file another node has since put under the name. Take the first
  way where you can ([why](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/file-frontend-ops.md#the-holder)).
  The older daemon's first write replaces the newer copy, so going back to the newer build afterwards
  doesn't bring it back. Once the newer daemon has recorded such a state twice, or once if a lock was
  taken or let go of in it, no older copy is left, and the flag changes nothing: the daemon
  refuses the mount again. An older build from 2026-12-28 on then adds `with no copy before it that this release may adopt`
  to its log line; one from before ends the line at `cut short by a crash`. Use the first way out.

A newer build from before 2026-12-28 can leave an older copy that lacks a lock taken just before the
restart. The program that holds it then goes on writing, and may overwrite what the lock's next
holder wrote: stop the programs that lock files on that node before you adopt such a copy.

A build from before 2026-12-21 doesn't refuse: it adopts the older copy without saying so.

A build from before 2026-12-23 can't take over a mount a newer build made, only one made before the
upgrade: the newer mount lets programs open files by handle, which the older build can't answer. That
mount's daemon exits and restarts, logging
`not adopted, left to the holder: fsclient: the mount's saved INIT parameters differ from this daemon's`,
and the mount's calls wait; `-adopt-older-state` doesn't help. Put the node back on the newer build, which
takes the mount over as it was. To go back for good, stop the pods using the volume on that node first
(`kubectl drain`, or unmount it on a host), then start them again on the older build.

Going back to a build from before 2026-12-18 on a node whose last restart listed `disk_lost_record`:
let the newer build run there a minute first. That build checkpoints the disk as it opens; the older one,
started before that checkpoint, can open the disk short of writes it acknowledged without saying so.

Going back to a build from before 2026-12-28 on a node with bad blocks, after a start of the newer build that was cut short
(a power cut or a kill before the node was up): start the newer build once more and let it come up first. A cut start leaves
its repairs half written; the newer build finishes them, and the older one can open the disk short of writes it acknowledged without saying so,
or refuse it.

The format of a disk changed in the last days of December 2026, in both directions. A build from before the change and one with it each refuse
the other's disks: the node's disks fail to open with `unsupported format version`, `status` adds `it held rock-solid data`, and nothing on
them is written. So the walk stops at its first node, as does going back from a cluster made on the newer build. Put that node back on
the build it came from, which opens its disks as they were. Don't restart the next node by hand: each one you
restart takes its disks out of service. There is no way to convert a disk: make a new cluster on the newer build and
copy the files over.

Going back to a build from before 2026-12-20, once a newer build has made any file, or a file lock has
changed hands after a fenced client or a restarted daemon: that build's export check reads the file's
birth time or lock floor as `key … does not decode`, so its walk refuses (exit 4), its scheduled metadata exports are marked `.failed` and
its `meta restore` refuses them. The metadata is fine. Run the walk, and a restore, with the newer
`rock-solid` binary, whose check skips keys of a kind it never writes.

Going back to a build from before 2026-12-30 on a node whose machine was paused through a metadata restore and resumed after it:
the newer build notes the pause in the log of the node's disks, and the older one can refuse to open them. If it does, put that node back on the newer build,
which opens them as they were.

If `status` lists `voter_cannot_read` once the first voter is back on the older build, that build can't
read the control plane's record. The walk stops at the next voter, as `safe-to-stop` refuses every voter
that reads the record while another can't. Put the first voter on the newer build again.

## Builds that change a wire

A node of one build and a node of the next talk only while the next build keeps the chunk store's,
the metadata's and the admin requests' messages as they were ([What does not work
yet](../concepts/guarantees.md#what-does-not-yet)). If it changes one, the first node never reads
HEALTHY again and the walk stops there. Every placement group with a disk of that node serves nothing
until the node is back on the previous build: on three nodes with three copies, that is all of them. Put it
back, then upgrade with everything stopped. The builds after 2026-12-28 changed the chunk store's, so
coming from an earlier one takes these steps:

1. Stop every workload that mounts a volume (`kubectl scale ... --replicas=0`), and wait until
   `kubectl get volumeattachment` lists none of the driver's.
2. Take a metadata export ([Back up and restore metadata](backup.md)) and check it verified.
3. Upgrade the chart, then delete every daemon pod: `kubectl -n rock-solid delete pod -l rock-solid.io/node`
   and the `rs-mounter-*` and `rs-csi-node-*` pods. On hosts, stop every `rock-solid` process, those that
   mount a volume before the control plane's, and start each on the new binary. A mount that stops with
   the control plane already down can't end its session, and the first open afterwards may wait about 20 s.
4. **Check:** `rock-solid status` reads as before, then start the workloads again, and finalize as above.
