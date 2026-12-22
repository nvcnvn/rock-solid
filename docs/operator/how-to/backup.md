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

**When:** the metadata is damaged (an export fails its checks, `status` reads SAFETY CHECK FAILED on a
metadata rule), a metadata group lost the majority of its voters' disks, or somebody deleted a volume or
files that you want back.

A restore loses every metadata change since the export: a file created after it is gone, and a file
deleted after it may have lost its bytes. The control plane itself is not restored, and must be running.

**Before you start:**

- **To get back a deleted volume or file, stop every storage node now, before anything else.** The disks free
  its data from the moment it is deleted, and what they freed is gone. What is left when the last storage
  node stops comes back: the restore ends the deletion.
- **Every node and control-plane voter must run the version of the `rock-solid` you restore with, or a newer
  one.** Finish an upgrade first: a storage node of an older version serves clients from the metadata while it
  is still empty. The command stops when it meets one.

Restored files keep their inode numbers, so NFS handles and backup tools that track files by inode still
know them. New files and volumes get numbers never used before: the next volume's ID jumps by millions. A cluster
can be restored 63 times; the command refuses the 64th before it changes anything.

1. Stop every workload that mounts a volume (`kubectl scale ... --replicas=0`, then wait until
   `kubectl get volumeattachment` lists none of the driver's), then every mounter and every storage
   node. On Kubernetes, delete their DaemonSets; `helm upgrade` makes them again in step 4:

    ```sh
    kubectl -n rock-solid delete ds rs-mounter
    kubectl -n rock-solid delete ds -l app.kubernetes.io/name=rock-solid-storage
    ```

2. Pick the newest `.rsx` file in the export directory with a `.verified` beside it. On each host, list
   the chunks on its stopped disks that the export names no file for, to look at before anything frees
   them:

    ```console
    $ rock-solid meta restore -from /var/backups/rock-solid/20261205T031700Z.rsx -disks /dev/disk/by-id/nvme-EXAMPLE
    ```

3. On one host, with the control plane up:

    ```console
    $ rock-solid meta restore -from /var/backups/rock-solid/20261205T031700Z.rsx -ctl $CTL -peers $PEERS
    ```

    It says what the restore loses, from the time the export was written, names each volume of the export
    whose data the disks are freeing now, and asks you to confirm (`-yes` skips it). It waits up to 20
    seconds for the last clients to be counted as gone, then replaces every metadata group with an empty
    one, waits (up to `-timeout`, 10 minutes) for you to start the storage
    nodes again, and loads the groups from the export (up to `-timeout` again). Until it prints
    `the restore is done`, the metadata answers no client: mounts and volume creates wait.

4. Start the storage nodes and the mounters (on Kubernetes, `helm upgrade` the release with the same file
   and chart version), and the workloads once the command of step 3 has printed `the restore is done`.
5. **Check:** `status` reads as before the failure, and `explain group` lists each metadata group led.
   A restored file reads zeros where its data was freed, with no error, and nothing lists those files yet
   ([#400](https://github.com/nvcnvn/rock-solid/issues/400)): compare the files of a volume the command
   named, and any file deleted since the export, with another copy or by the application's own checks.

**If the command stops before it is done**, `status` reads UNAVAILABLE and says `restore unfinished`. Nothing
is lost: stop the storage nodes and mounters again and run step 3 again, from the same export. It starts over.
