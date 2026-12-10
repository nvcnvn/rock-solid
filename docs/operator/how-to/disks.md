# Disks

Recipes for drives. A disk is named by its ID in the cluster map, a number that `status`, `explain node`
and `explain pg` print as `disk <id>`. `$CTL` is set as in [Install on Kubernetes](install.md#4-check-health).

## Which drives a node formats

Give rock-solid whole drives, named by `/dev/disk/by-id/...`, never a `/dev/sdX` name, which can change
across reboots. A storage node formats a drive only if its first 4 KiB and the place of its superblock
copy (the last 4 KiB of its first segment, at most 64 MiB in) read as zeros, and no rock-solid superblock
sits where a drive of another size keeps its copy. A drive with a partition table or a filesystem fails
that check and is reported failed ([below](#a-drive-a-node-would-not-open)), never written. Data elsewhere
on the drive is not looked for, so name only drives you mean to give it, and zero their first 64 MiB. For
a trial, a loop device over a file will do (`fallocate -l 4G disk.img && losetup -f --show disk.img`).

Never shrink a partition or logical volume that holds a rock-solid disk. One case is not caught: a device
shrunk below the place of its superblock copy whose first 4 KiB is also zeroed reads as blank, and its
node formats it, destroying the log that growing the device back would have restored
([Superblock repair](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/log-cleaning.md#superblock-repair)).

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

It lists each device a node left failed at start, with its path, the reason, and whether the drive ever
held rock-solid data. Zeroing a drive destroys whatever it holds, so go by that last clause:

| Line ends | Means | Do |
| --- | --- | --- |
| `it never held rock-solid data` | The node found the drive blank and its format failed: the drive is too small, or a write failed | Fix the cause or take the drive off the node's devices; zeroing it loses nothing |
| `it may have held rock-solid data` | The node found something other than a rock-solid superblock where the superblocks go (`disk holds no valid superblock but is not blank`), or could not open or read it: a partition table or filesystem on a drive you just gave it, a rock-solid disk whose superblocks were damaged past recognition, or a wrong path | A drive new to the cluster whose old contents you don't need: zero its first 64 MiB and restart the node. A wrong path: fix it. Any other: a dead disk, below |
| `it held rock-solid data`, after `unsupported format version` | A rock-solid disk of another format version: written by a newer build, or by an older one this build no longer reads | Start the node on a build that reads it; never zero a drive the cluster still needs. To retire it, zero its first 64 MiB once `status` lists no unfound chunk |
| `it held rock-solid data`, after `the device shrank since its format` | A rock-solid disk on a partition, logical volume or LUN made smaller since its format | Grow the device back to its size at format and restart the node; never zero it |
| `it held rock-solid data`, after `which recovery never chooses between` | More than one superblock where the copy can sit, with block 0 unusable: a damaged copy beside a valid one, or a disk formatted again after a resize, which keeps the old format's copy | Put the device back to the size of its last format if you know it; no command picks between the copies yet, so otherwise a dead disk, below. Never zero it |
| `it held rock-solid data` | A rock-solid disk whose log can't be opened (`log corrupt`, block 0 damaged beside a valid copy, or superblocks that hold rock-solid's mark but are damaged), or one the control-plane leader refused (`its node opened it, and the control-plane leader refused its log`): declared lost, or from another cluster | A dead disk, below |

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

It says what it gives up and asks you to confirm (`-yes` skips it, for a script). This is final: the
cluster refuses that disk's log from then on, so it can't rejoin under its old ID. What only it held stays
unfound. Then add the new drive as in [Add a disk](#add-a-disk); it joins under a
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

    It names the PG's interval and how many chunks its primary reports unfound, and asks you to confirm
    (`-yes` skips it). It prints each chunk it dropped, by volume, inode and index, and says when more stay unfound: run it
    again for those.

3. **Check:** `explain pg 1.3` no longer lists unfound chunks, and `status` no longer reads UNAVAILABLE
   for it.
