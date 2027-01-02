# Disks

Recipes for drives. A disk is named by its ID in the cluster map, a number that `status`, `explain node`
and `explain pg` print as `disk <id>`. `$CTL` is set as in [Install on Kubernetes](install.md#4-check-health).

## Which drives a node formats

Give rock-solid whole drives, named by `/dev/disk/by-id/...`, never a `/dev/sdX` name, which can change
across reboots. A storage node formats a drive only if its first 64 MiB, or all of a smaller one, read as
zeros. A drive that holds anything there, such as a partition table or a filesystem, is [reported
failed](troubleshoot.md#a-drive-a-node-would-not-open), never written, and `status` names the first byte
that is not zero. To give such a drive to rock-solid, zero its first 64 MiB as [below](#add-a-disk).

- **Past the first 64 MiB** the node looks only for the superblock of an old Linux RAID array (`mdadm`
  metadata 0.90 or 1.0, near the drive's end), which `dd` over the start leaves: clear it with `wipefs -a
  <drive>`, with the node stopped, as a running one holds the drive open. Nothing else there is looked for, so name only drives you mean to give it.
- **These need no `dd`:** a new cloud volume or a new drive that reads as zeros, a sparse file, and a drive
  whose first start was cut short, by a crash or a power cut, while it was formatted.
- **After `blkdiscard` (TRIM)** many SSDs read as zeros, but Linux doesn't say which do
  (`discard_zeroes_data` is 0 for all). One that doesn't is refused: use the `dd`.
- **A new logical volume** can still hold what its space held before. It is refused until zeroed.

Loop devices and partitions: [Small or unusual setups](../concepts/guarantees.md#small-or-unusual-setups).

## Add a disk

**When:** more capacity on a storage node.

1. Zero the drive's first 64 MiB, so the storage node formats it. This destroys what the drive holds:
   check the by-id path first (`lsblk -o NAME,SIZE,MODEL,SERIAL`, `ls -l /dev/disk/by-id/`).

    ```sh
    dd if=/dev/zero of=/dev/disk/by-id/nvme-EXAMPLE bs=1M count=64 oflag=direct
    ```

2. Add it to the node's `devices` and `helm upgrade` with the same file, then restart the node's pod:
   `kubectl -n rock-solid delete pod -l rock-solid.io/node=<id>`. Externally, add `-device` to the node's
   command line and restart it.
3. **Check:** `rock-solid explain node node-<id>` lists the new disk up. Placement moves PGs onto it over
   the next minutes; `explain pool 1` shows each disk's share, and how many PGs it
   leads, which is its share of the reads.

## Drain and remove a disk

**When:** retiring a working drive, or one `status` calls failing (SMART warnings, I/O or checksum errors)
that still answers. rock-solid never drains on its own: a drain copies the disk's whole share while it
serves, and with three nodes under `rep3` there is often nowhere to move it.

1. Move every copy off it:

    ```console
    $ rock-solid disk drain 4 -ctl $CTL
    ```

    It is refused when placement finds no other disk for some PG; `disk undrain 4` takes it back. Right
    after a control-plane leader change it may answer `waiting` for a second or so, until the nodes report
    their disks' sizes to the new leader: run it again.

2. Wait until `explain disk 4` lists no PGs.
3. Remove it from the cluster map, then from the node's `devices` or `-device`:

    ```console
    $ rock-solid disk remove 4 -ctl $CTL
    ```

    If it is refused with `PGs still name it`, those PGs left the disk but have not finished recovering, and it
    may hold the last copy of something. Leave the drive in, do not wipe it, and run the command again once
    `status` shows no recovery.

4. **Check:** `status` reads HEALTHY.

## A disk that keeps flickering

**When:** `status` says a disk flickered several times, or that it is out of use. A flicker is a moment when
the drive stalls, fails or turns slow: rock-solid takes it out for a while and takes it back once it behaves,
and each time the writes that need it wait a second or more. A reboot or a network cut is not counted, nor is
a disk that is slow only to other nodes: if `status` says every disk of a node is slow, check the node's
network link before you replace a drive.

1. See how it stands. From the third flicker in a day `status` names the disk and its count; at the tenth it is
   taken out of use:

    ```console
    $ rock-solid explain disk 4
    ```

2. **Replace the drive** ([below](#replace-a-dead-disk)), or fix what makes it stall: a cable, a controller, a
   worn-out SSD. Its data is kept, and is copied to other disks where there is room.
3. If the cause is gone and the drive is good, take it back; its count starts again:

    ```console
    $ rock-solid disk undrain 4 -ctl $CTL
    disk 4: taken back into use, flicker count reset from 10 to 0
    ```

    If you fixed the cause before the limit, say you replaced a cable at 7 of 10, run the same command: the disk
    stays in use and its count goes back to 0. `-dry-run` only prints what the command would do.

4. **Check:** `explain disk 4` says it is up, and `status` reads HEALTHY once recovery ends.

With `rep3` on three nodes there is no other disk to copy to: the data has 2 copies until the disk is
replaced or taken back, so do not leave it.

To let a pool's disks flicker more or less often, set `flicker_limit` and `flicker_window`; it takes effect at a
disk's next flicker. 0 never takes a disk out and only warns:

```console
$ rock-solid pool 1 -ctl $CTL -flicker-limit 20 -flicker-window 24h
```

rock-solid keeps a disk in use past its limit while some data could not be written without it, or while more
than half of the pool's disks flicker, which points at something they share.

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
unfound. Then take the dead drive off the node's `devices` (or `-device`), or the node reports it
failed and `status` stays DEGRADED, and add the new drive as in [Add a disk](#add-a-disk); it joins
under a new ID.

## A disk ID with no drive behind it

**When:** the disk IDs skip a number, or a new drive came up under a higher ID than you expected. A node
killed while it formatted a new drive could leave this before that was fixed: the drive was formatted again at the
next start and joined under the next ID. The skipped one never held data.

```console
$ rock-solid explain disk 3
disk 3  retired, was on node-2
retired  its drive was formatted again and reports as disk 4: rock-solid explain disk 4
```

A retired disk needs nothing from you: no copy is placed on it, `status` leaves it out, and it cannot be removed
from the record, as an ID is never used again. If `explain disk` says the disk is down instead, its drive never came back on
that node: declare it lost, as [above](#replace-a-dead-disk).

## Give up chunks no disk holds

**When:** `status` names a PG with unfound chunks (UNAVAILABLE, or DEGRADED while the PG peers again) or a PG
`Blocked`, and every disk that could hold them is lost for good, or `explain pg` says that no disk left can say
what the PG keeps. Rarely, a chunk stays unfound with every disk up: the only copy of a write that no application was
told had been saved is damaged, and the PG can't tell whether one read it. Then no disk is left to wait for either.
If the chunk is unfound again after that, see [below](#a-chunk-stays-unfound-after-each-give-up).

A give-up can lose data: each chunk goes back to the newest version a disk left holds,
so the writes after it are gone, and a chunk no disk holds reads as zeros. Restore the files they
belong to from your own backups if those writes matter.

1. `rock-solid explain pg 1.3` names the chunks and the disks that might still hold them. Bring any of
   those disks back first if you can: the chunk is readable again once one brings the write it waits for, or
   shows that no application was ever told it was saved.
2. Give up what the lost disks alone held:

    ```console
    $ rock-solid pg give-up 1 3 -ctl $CTL
    ```

    It says what you may lose, how many chunks the PG's primary reports unfound and which disk's copy is kept,
    and asks you to confirm (`-yes` skips it). It prints each chunk it reverted, by volume, inode and index, and says when more stay unfound: run it
    again for those.

3. **Check:** `explain pg 1.3` no longer lists unfound chunks, and `status` no longer reads UNAVAILABLE
   for it. After a give-up of a `Blocked` PG, chunks may still be unfound: see below.

**If a `Blocked` PG keeps peering after the give-up:** it waits until every disk not declared lost has
answered, because any of them may hold the only copy of a write; `status` and `explain pg` name the ones still
silent. Bring them back, or [declare one lost](#replace-a-dead-disk) if it is off and will never return and run `pg give-up` again.

**If the PG waits since a metadata restore**, for a disk that can say whether a purge was carried out: a storage machine was paused
through the restore rather than stopped. Bring the disk back if you can. A give-up without it can free data the restore brought back, which
then reads as zeros.

**Check all files of a `Blocked` PG after its give-up.** A chunk may read old data with no error. This happens
when a disk that is left found a record of its log lost (`disk_lost_record`): it cannot say which chunk the
record was about. If it was the chunk's last write, the chunk reads as it was before that write, or as zeros
if it had no earlier one, and nothing lists it. A write that failed or was never
confirmed to the application, and that the cluster had dropped, may also show again.

**If a `Blocked` PG comes back with unfound chunks:** the disks left hold them but cannot prove that they are
complete. Their reads fail rather than return data that may be wrong. Run the same `pg give-up` a second time
to take them as they are.

- One disk's copy of each such chunk is kept, and the other members' copies are replaced by it. It is the copy
  of the PG's primary, which the command names, or of another member where the primary does not hold the
  chunk's newest version.
- If the disk with that copy dies or loses a log record before the others are replaced, the chunk is unfound
  again. Bring the disk back, or if it is gone for good, declare it lost and run `pg give-up` once more.
- That copy may mix new blocks with old ones, and its reads then show no error. Check the files the chunks
  belong to, or restore them.
- The PG's disks may hold different copies, and only one is kept. To keep another member's, make that disk the
  primary first with [`pg edit`](../reference/cli.md#pg-give-up-pg-edit-pg-pin-pg-unpin).

### A chunk stays unfound after each give-up

**When:** `explain pg` lists the same chunk as unfound again after you gave it up twice, with every other disk up or declared
lost. The one copy left is damaged, and a give-up does not see that: it keeps the copy, and nothing can be read from it
([known problem](https://github.com/nvcnvn/rock-solid/issues/608)). The chunk's data is gone. Its reads and writes fail; the
other chunks are not affected, so you can also leave it.

No command drops a single copy yet. What ends it is to give up the disk that holds the copy, after everything else has left it:

1. [Drain the disk](#drain-and-remove-a-disk), and wait until only the PGs with such a chunk still need it. `disk lost` gives up
   whatever is left on the disk, so don't go on while `explain pg` lists any other unfound or missing copies for those PGs.
2. Stop the node's use of the drive, and run `rock-solid disk lost` for it, as in [Replace a dead disk](#replace-a-dead-disk).
3. Run `pg give-up` once more. No disk holds the chunk now, so it reads as zeros and takes writes again. Restore the file it
   belongs to.

The drive, if it is sound, can join again [as a new disk](#add-a-disk).
