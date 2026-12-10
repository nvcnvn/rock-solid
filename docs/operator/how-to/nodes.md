# Nodes

Recipes for taking nodes out and putting them back. The commands below use `$CTL` and `$PEERS` as set in
[Install on Kubernetes](install.md#4-check-health); `-ctl $CTL` tells a command where the control-plane
voters are. Steps marked "Externally" are for a cluster [run outside Kubernetes](external-cluster.md).

Nothing here is automatic yet ([Automation and overrides](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/automation.md)).
The chart's DaemonSets restart a pod only when you delete it, so a `helm upgrade` that changes a node's
drives, the storage nodes or the image changes nothing until you do; `status` lists each pod behind its
DaemonSet's spec, with the delete that applies it.

## The rules every operation keeps

- **Never stop the node that holds a chunk's last clean copy.** `rock-solid node safe-to-stop <node>`
  answers from what the nodes report, with or without a control-plane leader.
- **Never leave a metadata group, the control plane included, without a majority of its voters.** With
  three nodes that hold metadata, at most one may be down at a time.
- **Mark a planned stop first.** `node maintenance` keeps the node's copies from being rebuilt elsewhere
  while it is away, and lets its PGs keep taking writes on the copies left, even a single one.
- **One node at a time,** each only once `status` reads as it did before.

Why these, and what the cluster does meanwhile: [Metadata exports and safe operations](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/safe-operations.md#safe-operations).

## Stop a node for maintenance

**When:** a reboot, a kernel update, moving a cable.

1. Check that `rock-solid status` reads HEALTHY, then that the node may stop:

    <!-- run: healthy -->
    ```console
    $ rock-solid node safe-to-stop 6
    node-6: safe to stop
    ```

2. Mark it for as long as you expect to be away. The command prints the leader's preview, the PGs left on
   the fewest copies first, and asks you to confirm (`-yes` skips it, `-dry-run` only prints):

    ```console
    $ rock-solid node maintenance 6 -for 30m -ctl $CTL
    ```

    It refuses a node that `safe-to-stop` answers no for; `-force` overrides a last-copy no, never a group
    left without a majority.

3. Stop the node, do the work, start it again.
4. **Check:** `rock-solid status` reads as before. End the mark early with
   `rock-solid node maintenance 6 -end -ctl $CTL`; otherwise it ends at its deadline.

While the node is marked, its copies still count toward `min_live`, so its PGs keep taking writes on the
copies left, however few: two under `rep3` with every other node up, but one under `rep2`, or under `rep3`
with another member already down. A write acknowledged then lives on that one copy until the node returns
and catches up, and losing that copy's disk meanwhile loses it. That is the exposure the mark chooses until
it ends. Once the node is back, a write to a chunk it missed waits until recovery, which takes that chunk
first, has copied it there. So before you start, check that `status` reads HEALTHY, with no other member down; keep the mark
as short as the work; and under `rep2`, expect single-copy writes for its whole length.

## A node is down

**When:** `status` lists a node down that you did not stop.

`explain disk <disk>` says since when and when its rebuild starts: `refill_after` (10 minutes) after the
down mark, 1 minute for a PG that stopped taking writes. Then:

- **It is coming back** but will take longer than that: hold the rebuild until then.

    ```console
    $ rock-solid node hold 6 -for 2h -ctl $CTL
    ```

- **It is gone for good:** rebuild its copies on other disks now rather than waiting.

    ```console
    $ rock-solid node refill 6 -ctl $CTL
    ```

    The old copies stay as sources until the new ones are complete, so a node that comes back after all
    still helps.

- **Its pods must move** (Kubernetes keeps a StatefulSet's pods on a NotReady node): once the node is off
  and every disk of it is down, let Kubernetes move them:

    ```console
    $ rock-solid node out-of-service 6 -ctl $CTL
    ```

    It fences the node's sessions before it taints the node, so the old pods can't write beside their
    replacements. End it with `-end` once the node is back and Ready.

**Check:** `status` shows the PGs `recovering`, then all copies.

## Add or replace a storage node

**When:** more capacity, or a machine that died for good.

1. Add its entry to `storage.nodes` with a new node ID and zeroed drives, and `helm upgrade` with the same
   file. Externally, start `rock-solid node` on the new host with every storage node in `-peers`.
2. Delete each other storage node's pod, the CSI controller's and each mounter's, one at a time, each once
   `status` reads as before. Every daemon reaches only the storage nodes its `-peers` named at its start,
   and until it restarts, PGs with a member on the new node stop (`explain pg` says "has no address for
   node-<id>"). Externally, add the node to `-peers` in every command line and `cluster.peers`, and
   restart each daemon the same way.
3. **Check:** `status` reads HEALTHY, and `explain pool 1` shows data moving onto the new node's disks
   over the next minutes.

Do it with no I/O stuck on the node's mounts: a mounter restarted while requests wait can leave them hung,
until the mount's connection is aborted (`echo 1 > /sys/fs/fuse/connections/<n>/abort` on the node) and
its pods restarted.

With fewer than three storage nodes, a metadata group has a voter on each, so it needs both logs: replace
a node by starting the new ID on the old node's drives as they are, never zeroed, or the groups with a
voter there are lost and only [`meta restore`](backup.md) brings them back.

## Replace a control-plane voter

**When:** a voter's disk is lost. Call its node ID F.

1. Start F again on an empty disk: its pod, or `rock-solid ctl -node F -voters $CTL -disk <an empty file>
   -format` on any host if F's machine is gone (point its entry's `name` at another Kubernetes node and
   `helm upgrade`). The group refuses it for good, since its lost log may have voted; `status` says it
   never starts under its node ID.
2. Pick a node ID X above every voter's ever used and no storage node's, and a host for it. Here F is 1
   and X is 4:

    ```console
    $ rock-solid meta replace-voter -node 1 -with 4=10.0.0.4:7000 -ctl $CTL
    ```

    It is refused until the group has fenced F (seconds after F's refused start: run it again), while the
    group's configuration is changing, and while a voter removed earlier awaits its deletion: replace one
    voter at a time, and `status` names what each waits on. A removed voter that went down for good before
    its deletion holds that last refusal until the leader changes: restart the leading voter, and run the
    command again. Run again after it was taken, it answers success.

3. Replace F's entry in `voters` with X's, `{name: <its Kubernetes node>, node: X, address:
   "10.0.0.4:7000", join: true}`, and `helm upgrade`. Externally, stop F and start X with
   `rock-solid ctl -node X -voters <the other voters and X> -disk <file> -format -join -admin <addr>`.
   The leader adds X as a learner and, once it has caught up, swaps it in for F.
4. Every other daemon reaches the control plane only at its `-ctl`: put X in place of F in `$CTL` and
   `cluster.ctl`, and restart each storage node, the CSI controller and each mounter as for a new storage
   node.
5. **Check:** `explain group` of the control plane lists X as a voter and F gone.

If the address you gave X is wrong, or X moves later, the swap waits. Correct it without a restart:

```console
$ rock-solid meta voter-addr -voter 4=10.0.0.5:7000 -ctl $CTL
```

With one voter, losing its disk loses the cluster; with three, losing two at once does.
