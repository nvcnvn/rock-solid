# Back up and restore metadata

Copies on several nodes protect data and metadata from a failed disk or node, not from a bug that writes
wrong metadata to every copy alike. A metadata export is a copy outside the cluster's own storage code,
checked before it counts.

## Exports

**When:** always. The chart runs one daily (`metaExport.schedule`) to a PersistentVolumeClaim of its own,
`rs-meta-exports`, in the default class or `metaExport.storageClass`; a `WaitForFirstConsumer` class
(k3s's `local-path`, most cloud classes) binds it at the first export. Off Kubernetes, run it from cron.

```console
$ mkdir -p /var/backups/rock-solid
$ rock-solid meta export -to /var/backups/rock-solid -ctl $CTL -peers $PEERS
```

Each export is one file named by its UTC time. The command reads it back and checks it (every directory
entry names an inode, link counts and byte counts match) and writes the verdict beside it as `.verified` or
`.failed`. It exits 4 when the checks fail.

Then it removes old exports, by the UTC times in their names, and prints the names of those it removed. Of the
verified ones it keeps:

- all of the last 2 days, counted back from the newest one: an export you make after an accident does not remove the
  last one from before it;
- the first and the last of each of the last 7 days that have one (`-daily`);
- the last of each of the last 4 weeks that have one (`-weekly`).

So one export a night leaves at most 10 verified ones, and any other schedule those of the last 2 days and 15 more. A
failed export never removes a verified one, and stays as long as an older verified one does.

If a restore has to wait, copy the export you need to another directory within a day of the accident. If the clock of
the machine that makes the exports was wrong, copy them all there before the next one runs.

**Check:** `status` raises AT RISK when the newest export failed its checks, or when none was recorded for
twice `-every` (24 hours): exports that stopped are news. The data itself is not in an export, only the
metadata that names it.

## Restore

**When:** somebody deleted a volume or files that you want back, the metadata is damaged (an export fails its
checks, `status` reads SAFETY CHECK FAILED on a metadata rule), or a metadata group lost the majority of its
voters' disks.

It takes the metadata of the whole cluster back to the export ([what that loses](#what-a-restore-loses)). You decide
at step 5: until then nothing is changed, and starting everything again undoes steps 1 and 2.

**If something was deleted, do step 1 now and read on afterwards:** the disks free its data from the moment it is
deleted, until the last storage node stops.

1. Stop every storage node. On Kubernetes, delete their DaemonSets; `helm upgrade` makes them again in step 6:

    ```sh
    kubectl -n rock-solid delete ds -l app.kubernetes.io/name=rock-solid-storage
    ```

    Power off a node you cannot reach: left running, it goes on freeing data whose every copy is on such nodes.
    A paused or suspended virtual machine is not stopped: power it off, and start it fresh in step 6 rather than resume it.
    Resumed after the restore, it may free data of the restored files, which then reads zeros.

2. Stop every workload that mounts a volume, then every mounter:

    ```sh
    kubectl scale ... --replicas=0
    kubectl -n rock-solid delete ds rs-mounter
    ```

    Do not wait for the pods: with the storage stopped, one with unwritten data may stay `Terminating` until step 6.
    Off Kubernetes, stop the applications and every client daemon.

3. Pick an `.rsx` file with a `.verified` beside it in the export directory. File names are UTC times. For something
   deleted, take the newest one from before the deletion: an export made since does not hold it. Otherwise take the
   newest.

4. If something was deleted, list the files that may have lost data. Copy the `rock-solid` binary and the `.rsx` file to
   each storage host, and there, as root, name all its stopped disks:

    ```console
    # ./rock-solid meta restore -from 20261205T031700Z.rsx -disks /dev/disk/by-id/nvme-A,/dev/disk/by-id/nvme-B > lost-$(hostname).txt
    # grep -v 'unnamed chunk:' lost-$(hostname).txt
    export 20261205T031700Z.rsx: 48210 keys, verified
    disk /dev/disk/by-id/nvme-A: 5120 chunks, 12 of them named by no inode of the export
    disk /dev/disk/by-id/nvme-B: 4987 chunks, 9 of them named by no inode of the export
    1 file of the export may have lost data, reading zeros there once restored:
      may have lost data: volume 5 (pvc-1) /db/wal-07: 2 of its 3 chunks of 4 MiB, the first at byte 4194304
    not read here, so list them too: disk 3 of node 2, disk 4 of node 2, and any disk added since the export
    no list shows a file that was cut shorter, emptied and written again, or had a hole punched within 4 MiB since the export: it may read zeros or newer bytes
    ```

    It changes nothing. `grep` leaves out the lines for data written since the export, which can be many. **Keep every host's
    output:** a file any of them lists is to be checked in step 7
    ([what the list can get wrong](#what-the-list-of-lost-files-can-get-wrong)).

5. On one host, with the control plane up:

    ```console
    $ rock-solid meta restore -from /var/backups/rock-solid/20261205T031700Z.rsx -ctl $CTL -peers $PEERS
    ```

    It says what the restore loses, names each volume it brings back whose data the disks were freeing, and asks you
    to confirm (`-yes` skips it). **Keep its output:** step 7 needs those names. It may then say that it waits, up to
    30 seconds, for the last clients and nodes to be counted as gone.

6. Once it says `start the storage nodes`, start them and the mounters (on Kubernetes, `helm upgrade` the release with
   the same file and chart version; off Kubernetes, every storage node on one build, as a mix may free data of the
   restored files), within `-timeout` (10 minutes). Until it prints `the restore is done`, mounts and
   volume creates wait. Then wait until `kubectl get volumeattachment` lists none of the driver's, and start the
   workloads. A pod that still stays `Terminating` holds a [hung
   mount](troubleshoot.md#io-hangs-on-a-mount-after-its-mounter-restarted).

   If a storage node's machine was resumed from a pause after all, stop or restart no storage node until `status` shows
   every one up and reads as before the failure: a restart before that can lose data that the resumed node was about to free.
   If `status` says that a PG waits since a machine was paused through the restore, bring back the disk it names.
   Data it already freed is gone, and step 4 listed the lost files before that. So in step 7 compare every file of the
   volumes and directories deleted since the export, not only the listed ones.

7. **Check:** `status` reads as before the failure, and `explain group` lists each metadata group led. Then compare
   the files step 4 listed with another copy, or by the application's own checks. If you skipped step 4, or a machine was
   resumed from a pause, compare every file of the volumes and directories deleted since the export: where data was freed,
   a file reads zeros, with no error.

**If the command stops before it is done**, `status` reads UNAVAILABLE and says `restore unfinished`. Nothing more
is lost: stop the storage nodes and mounters again and run step 5 again, from the same export. It starts over. The
second run cannot name the volumes again, so the names the first one printed still count.

### Free the space of what a restore lost

**When:** a restore is done, you checked its files (step 7), and you want nothing newer than its export back. The data of
files and volumes made after the export is still on the disks, and stays there until you free it. After that no newer
export brings it back.

1. Copy the lists of step 4, one per storage host, to one host. If you skipped that step, stop the storage nodes and
   clients once more and run it then, with the export you restored.

2. Start with a dry run. With every storage node up, run this and answer `n`, which changes nothing:

    ```console
    $ rock-solid meta free-lost -lists lost-host-a.txt,lost-host-b.txt -ctl $CTL -peers $PEERS
    volume 5: 12 lost files to free, 1 files it has and keeps
    volume 9: lost whole, so every chunk of it is freed, listed or not
    this frees the data of 12 files and 1 volumes for good: no other export brings them back after it. To keep some, answer no and delete from every host's list the lines of the file, or for a volume lost whole all lines of the volume
    run it? [y/N]
    ```

    A lost file has no name any more, only the volume and inode number in its lines. Each host with a copy of it lists
    it, so delete its lines from every list. A volume lost whole is kept only once no list has a line of it.

    Look up what a volume lost whole was before you answer `y`. On Kubernetes its PersistentVolume is still there, with
    the volume's number as its handle:

    ```console
    $ kubectl get pv -o custom-columns=VOLUME:.spec.csi.volumeHandle,NAMESPACE:.spec.claimRef.namespace,CLAIM:.spec.claimRef.name
    ```

3. When it frees what you expect and no more, run the same command and answer `y`. If it stops midway, run it again.

**Check:** the pool's used space in `status` falls over the next minutes, and nothing else in `status` changes.

**What it never touches**, whatever the lists say:

- Files and volumes the cluster has, those made since the restore too.
- Data past the end of a restored file that had grown after the export. It goes as the file grows over it, or if you run the
  command again after deleting the file.
- Anything at all, if a list names a disk that no node reports now. Bring the node or disk back and run it again. If the
  disk is gone for good, delete the lines with its `log` number, which the message names. Another cluster's list is refused
  the same way: leave it out.

### What a restore loses

- **Every metadata change since the export:** a file created after it is gone, and so is what applications had not
  yet synced when the storage stopped.
- **What the disks freed** of a deleted file or volume before the last storage node stopped. At most 16 chunks a
  disk for each deleted file or volume may still go after that. If some placement groups had stopped answering before you stopped
  the nodes, 16 more for each of them, again for each disk and each deleted file or volume.
- **The holes of a sparse file**, such as a disk image, in `du` alone: a restored one shows its whole size as used, though
  its holes take no space. It reads as before.

Restored files keep their inode numbers, so NFS handles and backup tools that track files by inode still
know them. New files and volumes get numbers never used before: the next volume's ID jumps by millions.

### Limits

- **Every node and control-plane voter must run the version of the `rock-solid` you restore with, or a newer
  one.** Finish an upgrade first: a storage node of an older version serves clients from the metadata while it
  is still empty, and if its machine was paused rather than stopped, it may free data of the restored files when it
  resumes. The command stops when it meets one.
- The control plane itself is not restored, and must be running.
- A cluster can be restored 63 times; the command refuses the 64th before it changes anything.

### What the list of lost files can get wrong

The list of step 4 comes from the marks the disks keep of what they freed, and says itself what it could not see:

- `not read here`: disks of other hosts, whose lists you need too, and of a host or disk that is gone, whose marks are lost.
- `was not read`: a disk you named that does not open. The command goes on with the others and exits 1.
- `cannot tell`: a file whose newest data or mark this host's disks missed, as after an outage. It is fine if there are
  other hosts, their lists are all there and none names it; otherwise check it in step 7.

It can also miss:

- a file cut shorter since the export, or with a hole punched in it, where less than a whole 4 MiB chunk was freed;
- a file written over since the export, which reads its newer bytes. One emptied and written again shorter reads its newer
  bytes, then zeros up to its old size;
- chunks whose freeing was on its way when the node stopped. At most 16 chunks a disk for each deleted file or volume may still go
  after that. If some placement groups had stopped answering before you stopped the nodes, 16 more for each of them, again
  for each disk and each deleted file or volume.

It can name a file that lost nothing: one an application punched a hole in, or cut and grew again, before the export; or
one a disk that was away for a while last knew as deleted.

It also lists each chunk that belongs to no file of the export (`unnamed chunk`), such as those of files created since,
which you can [free later](#free-the-space-of-what-a-restore-lost). It does not look in a pool that no volume of the export
uses.
