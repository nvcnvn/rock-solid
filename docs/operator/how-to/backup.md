# Back up and restore metadata

Copies on several nodes protect data and metadata from a failed disk or node, not from a bug that writes
wrong metadata to every copy alike. A metadata export is a copy outside the cluster's own storage code,
checked before it counts.

## Exports

**When:** always. The chart runs one daily (`metaExport.schedule`) to a PersistentVolumeClaim of its own,
`rs-meta-exports`, in the default class or `metaExport.storageClass`; a `WaitForFirstConsumer` class
(k3s's `local-path`, most cloud classes) binds it at the first export. Off Kubernetes, run it from cron.

```console
$ rock-solid meta export -to /var/backups/rock-solid -ctl $CTL -peers $PEERS
```

Each export is one file named by its UTC time. The command reads it back and checks it (every directory
entry names an inode, link counts and byte counts match), writes the verdict beside it as `.verified` or
`.failed`, and keeps the newest verified export of each of the last `-daily` days (7) and `-weekly` weeks
(4); a failed one never ages out a verified one. It exits 4 when the checks fail.

**Check:** `status` raises AT RISK when the newest export failed its checks, or when none was recorded for
twice `-every` (24 hours): exports that stopped are news. The data itself is not in an export, only the
metadata that names it.

## Restore

**When:** somebody deleted a volume or files that you want back, the metadata is damaged (an export fails its
checks, `status` reads SAFETY CHECK FAILED on a metadata rule), or a metadata group lost the majority of its
voters' disks.

It takes the metadata of the whole cluster back to the export ([what that loses](#what-a-restore-loses)). You decide
at step 4: until then nothing is changed, and starting everything again undoes steps 1 and 2.

**If something was deleted, do step 1 now and read on afterwards:** the disks free its data from the moment it is
deleted, until the last storage node stops.

1. Stop every storage node. On Kubernetes, delete their DaemonSets; `helm upgrade` makes them again in step 5:

    ```sh
    kubectl -n rock-solid delete ds -l app.kubernetes.io/name=rock-solid-storage
    ```

    Power off a node you cannot reach: left running, it goes on freeing data whose every copy is on such nodes.

2. Stop every workload that mounts a volume, then every mounter:

    ```sh
    kubectl scale ... --replicas=0
    kubectl -n rock-solid delete ds rs-mounter
    ```

    Do not wait for the pods: with the storage stopped, one with unwritten data may stay `Terminating` until step 5.
    Off Kubernetes, stop the applications and every client daemon.

3. Pick the newest `.rsx` file with a `.verified` beside it in the export directory, or, for something deleted, the
   newest one written before that.

4. On one host, with the control plane up:

    ```console
    $ rock-solid meta restore -from /var/backups/rock-solid/20261205T031700Z.rsx -ctl $CTL -peers $PEERS
    ```

    It says what the restore loses, names each volume it brings back whose data the disks were freeing, and asks you
    to confirm (`-yes` skips it). **Keep its output:** step 6 needs those names. It may then say that it waits, up to
    30 seconds, for the last clients and nodes to be counted as gone.

5. Once it says `start the storage nodes`, start them and the mounters (on Kubernetes, `helm upgrade` the release with
   the same file and chart version), within `-timeout` (10 minutes). Until it prints `the restore is done`, mounts and
   volume creates wait. Then wait until `kubectl get volumeattachment` lists none of the driver's, and start the
   workloads. A pod that still stays `Terminating` holds a [hung
   mount](troubleshoot.md#io-hangs-on-a-mount-after-its-mounter-restarted).

6. **Check:** `status` reads as before the failure, and `explain group` lists each metadata group led. Then compare
   with another copy, or by the application's own checks, the files of every volume deleted since the export,
   whether the command named it or not (it cannot name one already freed whole), and every file deleted since. Where data
   was freed, a file reads zeros, with no error, and nothing lists those files yet
   ([#400](https://github.com/nvcnvn/rock-solid/issues/400)).

**If the command stops before it is done**, `status` reads UNAVAILABLE and says `restore unfinished`. Nothing more
is lost: stop the storage nodes and mounters again and run step 4 again, from the same export. It starts over. The
second run cannot name the volumes again, so the names the first one printed still count.

### What a restore loses

- **Every metadata change since the export:** a file created after it is gone, and so is what applications had not
  yet synced when the storage stopped.
- **What the disks freed** of a deleted file or volume before the last storage node stopped. At most 16 more chunks a
  disk for each volume, whose freeing was already on its way, may go after that.

Restored files keep their inode numbers, so NFS handles and backup tools that track files by inode still
know them. New files and volumes get numbers never used before: the next volume's ID jumps by millions.

### Limits

- **Every node and control-plane voter must run the version of the `rock-solid` you restore with, or a newer
  one.** Finish an upgrade first: a storage node of an older version serves clients from the metadata while it
  is still empty. The command stops when it meets one.
- The control plane itself is not restored, and must be running.
- A cluster can be restored 63 times; the command refuses the 64th before it changes anything.

### List the chunks the export does not name

Between steps 3 and 4, on each host, this lists the chunks on its stopped disks that belong to no file of the export,
such as those of files created since. It changes nothing:

```console
$ rock-solid meta restore -from /var/backups/rock-solid/20261205T031700Z.rsx -disks /dev/disk/by-id/nvme-EXAMPLE
```
