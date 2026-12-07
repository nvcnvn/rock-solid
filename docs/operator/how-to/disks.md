# Disks

Recipes for drives. A disk is named by its ID in the cluster map, a number that `status`, `explain node`
and `explain pg` print as `disk <id>`. `$CTL` is set as in [Install on Kubernetes](install.md#5-check-health).

## Add a disk

**When:** more capacity on a storage node.

1. Zero the drive's first 64 MiB, so the storage node formats it; it never formats a drive that holds
   anything there. Check first that the by-id path is the drive you mean (`lsblk -o NAME,SIZE,MODEL,SERIAL`
   and `ls -l /dev/disk/by-id/`): this destroys what it holds.

    ```sh
    dd if=/dev/zero of=/dev/disk/by-id/nvme-EXAMPLE bs=1M count=64 oflag=direct
    ```

2. Add it to the node's `devices` and `helm upgrade` with the same file, then restart the node's pod:
   `kubectl -n rock-solid delete pod -l rock-solid.io/node=<id>`. Externally, add `-device` to the node's
   command line and restart it.
3. **Check:** `rock-solid explain node node-<id>` lists the new disk up. Placement moves PGs onto it over
   the next minutes; `explain pool 1` shows each disk's share.

## A drive a node would not open

**When:** the install's pool Job never finishes, or a node starts with a disk missing.

```console
$ rock-solid disk failed -ctl $CTL
```

It lists each device a node left failed at start, with its path and the reason. Zeroing a drive destroys
whatever it holds, so read the reason first: only the first one below can be a drive that never held this
cluster's data.

| Reason | Means | Do |
| --- | --- | --- |
| `disk holds no valid superblock but is not blank` | Something other than a rock-solid log where the superblocks go: a partition table or filesystem on a drive you just gave it, or a rock-solid disk whose superblocks were damaged | A drive new to the cluster whose old contents you don't need: zero its first 64 MiB and restart the node. A drive that held this cluster's data: a dead disk, below |
| `only the superblock copy is valid`, `log corrupt: ...` | A rock-solid disk whose log can't be opened | A dead disk, below |
| `unsupported format version` | A rock-solid disk written by a newer build | Start the node on a build at least as new; never zero it |
| `its node opened it, and the control-plane leader refused its log` | A rock-solid disk the cluster declared lost, or one from another cluster | Nothing of this cluster's is read from it again; zero it to reuse it only once `status` lists no unfound chunk |
| An error opening the path | The path is wrong, or the daemon can't open it | Fix the path or the permissions; the drive is untouched |

A dead disk that held this cluster's data may hold the last clean copy of some chunks. Don't zero it:
`rock-solid explain disk <id>` says what it holds and when its rebuild starts, and
[Replace a dead disk](#replace-a-dead-disk) says what to do. Zero it for reuse only after it is declared
lost and `status` lists no unfound chunk.

## Drain and remove a disk

**When:** retiring a working drive, or one `status` calls failing (SMART warnings, I/O or checksum errors)
that still answers. rock-solid never drains on its own: a drain copies the disk's whole share while it
serves, and with three nodes under `rep3` there is often nowhere to move it.

1. Move every copy off it:

    ```console
    $ rock-solid disk drain 4 -ctl $CTL
    ```

    It is refused when placement finds no other disk for some PG; `disk undrain 4` takes it back.

2. Wait until `explain disk 4` lists no PGs.
3. Remove it from the cluster map, then from the node's `devices` or `-device`:

    ```console
    $ rock-solid disk remove 4 -ctl $CTL
    ```

4. **Check:** `status` reads HEALTHY.

## Replace a dead disk

**When:** a drive died and will never be read again.

A down disk keeps its ID and its copies count as missing, not gone: the cluster rebuilds them on other
disks `refill_after` (10 minutes) after the down mark, and the dead disk stays as a source in case it
returns. That is usually all you need. Declare it lost only when you know it will never come back, so the
cluster stops waiting for it:

```console
$ rock-solid disk lost 4 -ctl $CTL
```

This is final: the cluster refuses that disk's log from then on, so it can't rejoin under its old ID.
What only it held stays unfound. Then add the new drive as in [Add a disk](#add-a-disk); it joins under a
new ID.

## Give up chunks no disk holds

**When:** `status` reads UNAVAILABLE with unfound chunks or a PG `Blocked`, and every disk that could hold
them is lost for good. This loses data: what the dropped chunks held is gone, and the files they belong
to must be restored from your own backups.

1. `rock-solid explain pg 1.3` names the chunks and the disks that might still hold them. Bring any of
   those disks back first if you can.
2. Give up what the lost disks alone held:

    ```console
    $ rock-solid pg give-up 1 3 -ctl $CTL
    ```

    It prints each chunk it dropped, by volume, inode and index, and says when more stay unfound: run it
    again for those.

3. **Check:** `explain pg 1.3` no longer lists unfound chunks, and `status` no longer reads UNAVAILABLE
   for it.
