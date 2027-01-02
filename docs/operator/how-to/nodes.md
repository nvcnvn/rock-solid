# Nodes

Recipes for taking nodes out and putting them back. The commands below use `$CTL` as set in
[Install on Kubernetes](install.md#4-check-health); `-ctl $CTL` tells a command where the control-plane
voters are. Steps marked "Externally" are for a cluster [run outside Kubernetes](external-cluster.md).

The chart's DaemonSets restart a pod only when you delete it, so a `helm upgrade` changes nothing on a
node until you delete its pod; `status` lists each pod behind its DaemonSet's spec (`older_spec`), with the
delete that applies it. Where a recipe says that nothing restarts, leave those pods: the next
[upgrade](upgrade.md) brings them up to date.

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

    If it says that another node `did not answer`, that node may be down too. Ask again in a few seconds. If it still
    doesn't answer, `rock-solid explain node <that node>` says whether it is down or this machine can't reach it: bring it
    back first, or run the command from a machine that reaches every node.

2. Mark it for as long as you expect to be away. The command prints the leader's preview, the PGs left on
   the fewest copies first, and asks you to confirm (`-yes` skips it, `-dry-run` only prints):

    ```console
    $ rock-solid node maintenance 6 -for 30m -ctl $CTL
    ```

    It refuses a node that `safe-to-stop` answers no for; `-force` overrides a last-copy no, never a group
    left without a majority. `status` reads DEGRADED and names the node until the mark ends.

3. Stop the node, do the work, start it again. On Kubernetes, `kubectl drain` comes after the mark: it
   moves the workloads but leaves the rock-solid pods running and tells rock-solid nothing;
   `kubectl uncordon` the node once it is back.
4. Do nothing more: the mark ends by itself when the node is back, and its disks copy the writes they
   missed. It also ends at the time you gave, back or not.
5. **Check:** `rock-solid status` reads as before.

If you plan several restarts, mark the node again before each one: the mark ends the first time the node is
back.

If `status` still reads DEGRADED for the maintenance once the node is back, end the mark yourself. That
happens when:

- **You did not stop the node after all**, or it was away for less than 5 seconds. Its PGs keep writing to
  fewer copies until the mark's time.
- **One of its drives did not come back.** That drive stays marked, and is not rebuilt, until the mark's
  time. Once you end the mark, the drive counts as down and its rebuild starts 10 minutes later.

```console
$ rock-solid node maintenance 6 -end -ctl $CTL
```

Under `rep2`, or with another member down, the PGs write to a single copy while the node is marked:
[Small or unusual setups](../concepts/guarantees.md#small-or-unusual-setups).

## A node is down

**When:** `status` lists a node down that you did not stop.

`explain disk <disk>` says since when and when its rebuild starts: `refill_after` (10 minutes) after the
down mark, 1 minute for a PG that stopped taking writes. Then:

- **It is coming back** but will take longer than that: hold the rebuild until then. The
  hold ends once the node is back.

    ```console
    $ rock-solid node hold 6 -for 2h -ctl $CTL
    ```

- **It is gone for good:** rebuild its copies on other disks now rather than waiting.

    ```console
    $ rock-solid node refill 6 -ctl $CTL
    ```

    The old copies stay as sources until the new ones are complete, so a node that comes back after all
    still helps.
    Right after a control-plane leader change the refill may answer `waiting` for a second or so, until
    the nodes report their disks' sizes to the new leader: run it again.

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

1. Add its entry to `storage.nodes` with a new node ID and zeroed drives, and upgrade the release with the
   same file and chart version (`helm upgrade rs oci://ghcr.io/nvcnvn/charts/rock-solid --version
   $(cat CHART_VERSION) -n rock-solid -f rock-solid.yaml`). Externally, start `rock-solid node` on the new
   host with the same `-ctl` as the others. Nothing else restarts: the node tells the control plane the
   address it listens on, and every daemon, mount and command learns it there within seconds. `status` lists the
   other pods as `older_spec`, since their command lines name every storage node: leave them.
2. Add the node's admin port to `ROCK_SOLID_NODES` where you run commands.
3. **Check:** `status` reads HEALTHY, and `explain pool 1` shows data moving onto the new node's disks
   over the next minutes. `explain node` of any node lists where it dials each of the others (`dials`).

When a node's machine gets a new address, change `listen` in its entry, `helm upgrade`, and delete its pod. Then
delete each other storage node's pod and each `rs-mounter-*` pod, one at a time, each once `status` shows the one before
back: in this release the chart still gives every daemon the old address. Externally, where no
daemon names the node in `-peers`, restart that node alone with its new `-listen`.

If the others must dial a node at another address than the one it listens on, name that address in `cluster.peers`
(`-peers` on every daemon off Kubernetes). That is so behind address translation, and for a node that listens on
`0.0.0.0` or `127.0.0.1`. The entry wins over what the node says itself. A change of it takes a restart of each daemon that has it.

With fewer than three storage nodes, replace a node differently: [Small or unusual
setups](../concepts/guarantees.md#small-or-unusual-setups).

## Replace a control-plane voter

**When:** a voter's disk is lost, or `status` says its copy of the control record is damaged or halted. Call its node ID F.

1. Check F before you delete anything. `rock-solid explain group control-plane` marks a halted voter `halted`, and
   `rock-solid node safe-to-stop F` must answer `safe to stop`. If it answers no, stop here: F is not the broken voter, or
   another voter is down too, and without F's disk the control plane would have no majority, which only a restore brings
   back. Bring the other voters back, or take the voter marked `halted` for F, and ask again.
   With every voter up, or for seconds after one stops, it answers yes for a good voter too. So if `status` said a voter
   halted, F is the one marked `halted`: while none is marked, delete nothing and look again.
2. Start F again on an empty disk: on Kubernetes remove `/var/lib/rock-solid/ctl-F.disk` on its host and delete its pod; or `rock-solid ctl -node F -voters $CTL -disk <an empty file>
   -format` on any host if F's machine is gone (point its entry's `name` at another Kubernetes node and
   `helm upgrade`). The group refuses it for good, since its lost log may have voted; `status` says it
   never starts under its node ID.
3. Pick a node ID X above every voter's ever used and no storage node's, and a host for it. Here F is 1
   and X is 4:

    ```console
    $ rock-solid meta replace-voter -node 1 -with 4=10.0.0.4:7000 -ctl $CTL
    ```

    It is refused until the group has fenced F, seconds after F's refused start: run it again. Run again
    after it was taken, it answers success. Replace one voter at a time.

4. Replace F's entry in `voters` with X's, `{name: <its Kubernetes node>, node: X, address:
   "10.0.0.4:7000", join: true}`, and `helm upgrade`. Externally, stop F and start X with
   `rock-solid ctl -node X -voters <the other voters and X> -disk <file> -format -join -admin <addr>`.
   The leader adds X as a learner and, once it has caught up, swaps it in for F.
5. Put X in place of F in the `$CTL` you run commands with and in `cluster.ctl`. No daemon needs a restart: the
   control plane tells each running one X's address, and one that starts with the old list finds X through the
   voters that stayed. On Kubernetes `status` lists each pod as `older_spec`, for the changed list: leave them.
   Replace the old list before the last voter it names is replaced too.
6. **Check:** `explain group` of the control plane lists X as a voter and F gone. If it is refused or
   never finishes, see [Troubleshoot](troubleshoot.md#meta-replace-voter-keeps-refusing) and
   [A voter swap never finishes](troubleshoot.md#a-voter-swap-never-finishes).
