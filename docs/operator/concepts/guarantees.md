# Guarantees and limits

What you can rely on today, and what you can't yet. Each row links to the details.

## What holds

| Promise | In short |
| --- | --- |
| **A write that was answered is on every copy that is up** | With three copies, data survives the loss of any two disks or machines, and writing goes on with one down. With too few copies left, reads and writes stop instead of risking data ([pools](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/pools.md#pools-and-redundancy)) |
| **Close, then open: you see it** | A file closed on one node and opened on another shows every write made before the close ([how](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/cache-coherence.md#cache-coherence-tiers)) |
| **`fsync` means stored and visible** | The bytes are on every copy that is up, and other nodes see them, so a database can start again on any node ([detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#what-fsync-promises)) |
| **Locks hold across nodes** | Who takes a file's lock (`flock`, `fcntl`) reads what earlier holders wrote under it ([how](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/cache-coherence.md#locks)) |
| **A cut-off node stops writing** | It stops before others take over its work. Files open there fail with `EIO` and must be opened again ([detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#a-node-cut-off-from-the-control-plane)) |
| **A PVC's size is its limit** | A write past it fails with `ENOSPC`; `df` shows it. A write fails for space only when the volume or the pool is full ([detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#when-a-write-fails-for-space)) |
| **A mount survives its daemon's restart** | And a daemon crash alone loses no write, if the next daemon takes over within about 10 seconds ([detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#writes-that-were-not-synced)) |
| **An unmount writes everything back** | If the cluster does not answer within 8 seconds, the daemon stops and its log names the files ([detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#what-an-unmount-writes-back)) |
| **A planned stop can't lose data by itself** | `node maintenance` and `node safe-to-stop` refuse a stop that would take the last good copy |

`stat` shows when a file was made, and a file being written shows a new modification time, with a delay on other nodes
([detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#modification-times-of-an-open-file)).

## What does not, yet

### Can lose data or show old data

| Limit | What to do | More |
| --- | --- | --- |
| Rare failures can hit known bugs, some of which lose data | Keep a copy elsewhere | [open bugs](https://github.com/nvcnvn/rock-solid/issues?q=is%3Aopen+label%3Arare-fault) |
| Writes not yet synced can be lost when a node is cut off or the pool is full. The next `fsync` or `close` fails, and until an `fsync` has, reads of the file there fail with `EIO` | Call `fsync` and check its result. SQLite in WAL mode then needs [one command](../how-to/troubleshoot.md#a-files-reads-fail-with-eio-after-lost-writes) | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#writes-that-were-not-synced) |
| `sync` and `syncfs` store nothing | `fsync` each file | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#sync-and-syncfs) |
| Several processes on one node that share a file can read old data, and lose an update if they write it back | Lock the whole file (`flock`). In SQLite, use the default journal, not WAL | [#223](https://github.com/nvcnvn/rock-solid/issues/223), [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#several-processes-of-one-node-on-one-file) |
| A file kept open shows another node's writes up to 1 second late | Open it again, or take its lock | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#a-file-kept-open) |
| `sendfile`, `splice` and `mmap` can give old bytes of a file another node changed | Open the file again, or turn `sendfile` off | [#380](https://github.com/nvcnvn/rock-solid/issues/380), [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#sendfile-splice-and-mmap) |
| Appends from several nodes can land over each other | Take the file's lock for each append | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#appends-from-several-nodes) |
| An append under a lock can rarely be lost while programs without the lock use the same file on that node | Have every program lock the file, readers too | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#an-append-under-a-lock-beside-processes-without-it) |
| A lock protects only what every writer writes under it | Have every program that writes the file lock all of it | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#reads-under-a-lock-beside-writers-without-one) |
| A write in flight when a daemon crashes is done again, maybe over another node's newer one | Lock files that several nodes write | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#a-write-in-flight-at-a-daemon-crash) |
| A large `O_DIRECT` append cut by a daemon restart can land in the wrong place; the next `fsync` fails | Write the record again | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#a-large-direct-append-cut-by-a-restart) |
| A failed `O_DIRECT` write may be there in part | Write it again | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#a-direct-write-that-fails) |

### Behaves differently from a local disk

| Limit | More |
| --- | --- |
| A `fcntl` lock of a part of a file locks all of it | |
| Taking a lock empties the node's cache of the file, so the next reads are slower | [cost](performance.md#file-locks) |
| Rarely, a file stays locked though nobody holds the lock | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#a-lock-nobody-holds) |
| `lslocks` shows no locks of a mount | [#656](https://github.com/nvcnvn/rock-solid/issues/656) |
| A call can fail with `EIO` and still have happened: look before you repeat it | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#a-failed-change-that-still-appears) |
| A read can fail with `EIO` when its laptop or VM was asleep: read again | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#a-read-while-its-node-sleeps) |
| `ftruncate` can fail with `EIO` on a file open with `O_DIRECT`, and in a very rare case cut off another node's bytes | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#ftruncate-on-a-direct-file) |
| ACLs are refused: use `chmod`, groups or `fsGroup` | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#access-control-lists) |
| Reading a file does not change its access time, so clean-up tools must go by the modification time | [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#access-times) |
| `fallocate` reserves no space | [#208](https://github.com/nvcnvn/rock-solid/issues/208), [detail](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/limits.md#fallocate) |
| `du` shows sparse files at their full size | [#209](https://github.com/nvcnvn/rock-solid/issues/209) |
| Programs on several nodes can pass a PVC's size by a few seconds' writes | |

### Running the cluster

| Limit | More |
| --- | --- |
| No login and no encryption: whoever reaches a port can read and write every volume | [Security](security.md) |
| Some upgrades need everything stopped; `rock-solid upgrade` stops at the first node and says so | [Upgrade](../how-to/upgrade.md#builds-that-change-a-wire) |
| Tested with a handful of machines only. Nothing fixes an upper number, but how a large cluster behaves is not known | [what is tested](https://github.com/nvcnvn/rock-solid/blob/main/docs/suites.md) |
| More machines add room and speed for data, but not for creating, renaming and deleting files: one group of three machines keeps the metadata of all volumes | [roadmap](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/roadmap.md#phases), phase 13 |
| With disks down, some calls can hang | [#503](https://github.com/nvcnvn/rock-solid/issues/503), [#496](https://github.com/nvcnvn/rock-solid/issues/496) |
| Adding or replacing a storage node restarts every other daemon | [Nodes](../how-to/nodes.md#add-or-replace-a-storage-node) |
| After you delete a node's `rs-csi-node` pod, a daemon crash there ends the node's mounts, or hangs one | [#682](https://github.com/nvcnvn/rock-solid/issues/682), [what to do](../how-to/troubleshoot.md#io-hangs-on-a-mount-after-its-mounter-restarted) |
| Restoring metadata needs a stop and loses every change since the export; the control plane itself is not restored | [Backup](../how-to/backup.md) |
| With one voter, losing its disk loses the cluster; with three, losing two at once does | [Replace a voter](../how-to/nodes.md#replace-a-control-plane-voter) |
| The space of a deleted PVC comes back only once every disk is up, or declared lost and its data copied again | |
| Every StorageClass writes to pool 1 | |
| A grown PVC shows its new size on a node only after its pods there stopped and it is mounted again. A PVC never shrinks | |

### Not built

Block volumes, snapshots, erasure coding and S3, and caching for files written from several nodes at once ([roadmap](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/roadmap.md#roadmap-and-open-questions)).
Writable shared `mmap` across nodes and hard links across directories are not planned for the first release.

## Small or unusual setups

The guides assume three hosts, each with a voter and a storage node on whole drives, and pool 1 under
`rep3`. Elsewhere:

- **One or two hosts** work for a trial, with no failover. `status` reads DEGRADED, as a metadata group
  wants three nodes that hold metadata. For two hosts: one voter, a storage node on each, preset `rep2`,
  and a third, small machine running a storage node with `role: meta`, which holds metadata on its drive
  and never data. Without it each metadata group keeps two voters, one per host, and losing either host's
  drive loses them. Writes stop while either data node is down. To replace a storage node there, start the
  new node ID on the old node's drives as they are, never zeroed, or the metadata groups with a voter on
  them are lost and only [`meta restore`](../how-to/backup.md) brings them back.
- **`rep2`, or a node in maintenance while another member is down:** a node marked with `node maintenance`
  still counts toward `min_live`, so its PGs keep taking writes on the copies left, however few. Under
  `rep2`, or `rep3` with another member already down, that is one copy: a write acknowledged then lives
  only there until the node returns and catches up, and losing that disk meanwhile loses it. Keep the mark
  as short as the work. Once the node is back, a write to a chunk it missed waits until recovery, which
  takes that chunk first, has copied it there.
- **A drive must keep every write it acknowledged.** A write counts as safe once the drive answers its
  flush. A drive or virtual disk that answers a flush before its data is safe (a hypervisor cache set to
  ignore flushes, firmware that lies), or a disk put back from an older image or snapshot, can return from
  a power cut missing acknowledged writes with nothing on it showing the loss, and a metadata or
  control-plane replica on it may then help elect a leader missing committed changes: metadata is lost.
  Use drives with power-loss protection, or turn the drive's write cache off
  (`nvme set-feature <dev> -f 6 -v 0`, `hdparm -W0`); give a VM disk a cache mode that passes flushes through; replace a drive rather
  than restore its image. A loss the disk can show is handled: a record it cannot read keeps the replicas
  on the disk from starting, and a wiped drive's replicas are replaced under new IDs. Known limit: a
  sector holding the drive's newest record that goes bad before the next write lands reads at restart as a
  write torn by the crash, and the replica comes back without it, with no error; a quiet control-plane
  drive can stay exposed for long. A fix is planned.
  ([A log that lost acknowledged writes](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/metastore-raft.md#replica-placement-and-replacement))
- **A loop device over a file** will do as a drive for a trial (`fallocate -l 4G disk.img && losetup -f
  --show disk.img`).
- **Never shrink a partition, logical volume or LUN that holds a rock-solid disk.** A node formats a device
  only if its first 64 MiB, or all of a smaller one, read as zeros. A shrunk device normally fails to open
  with `the device shrank since its format`; grow it back. One case is not caught: a device shrunk below
  the place of its superblock copy whose first 4 KiB is also zeroed reads as blank, and its node formats
  it, destroying the log that growing it back would have restored ([Superblock
  repair](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/log-cleaning.md#superblock-repair)).
