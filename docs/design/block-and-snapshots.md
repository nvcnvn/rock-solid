# Block frontend, snapshots and S3

None of the block, snapshot or S3 operations is built yet (the freeze entries snapshots rely on are, in the chunk store): the block frontend is phase 8 of the [roadmap](roadmap.md#roadmap-and-open-questions), erasure coding phase 10, snapshots, clones and pool moves phase 11, and S3 phase 12. It is the design those phases build.

## Block frontend

Block volumes use the same ChunkStore path as files and never touch the MetaStore on the hot path.

**A 4K write.**

```
pod write() → kernel block layer → userspace block device (ublk) in node daemon
  → chunk_id = (volume_id, 0, offset / CHUNK_SIZE) // computed
  → pg = (pool, top bits of xxh3_64(chunk_id))     // computed
  → placement_table[pg] → primary, interval        // in-memory, per-PG interval
  → primary: log append ‖ send to the other replicas → acks → done
```

**Attach.** An RWO volume takes a single-writer attach record in the MetaStore at attach, which keeps two nodes from mounting one volume and corrupting it. An RWX block volume (Tier 0, below) takes a multi-writer one. Remote clients use NVMe over Fabrics over TCP (NVMe-oF/TCP) instead of ublk.

**Promises.**

- A full pool pauses a ublk volume's new writes and never fails them: a held write completes, with no loss, once the pool has room again, unless the operator fails it with `rock-solid volume fail-held`. A remote NVMe-oF host fails the write once its retries run out: after about 9 hours on a stock host, about 19 days at `nvme_core.max_retries` 255 ([Remote clients](#block-frontend)).
- A daemon restart is invisible to the volume's consumer: requests in flight are reissued.
- Space a pod's filesystem frees on a `volumeMode: Filesystem` volume returns to the pool at once, as [punches](freeing-space.md#freeing-space).

**Failure classes.** No spec or test checks these yet: the block frontend is phase 8.

| Failure | Mechanism |
| --- | --- |
| The pool reaches `write_limit` | Writes that need new space are held until it has room; the operator has three ways out (below) |
| A hold outlasts the kernel's hung-task timer | The daemon warns at start when `kernel.hung_task_panic` is set |
| A remote host's command timer | The target answers Capacity Exceeded with a retry delay after 20 s |
| The daemon restarts with requests in flight | ublk user recovery and reissue, fenced by incarnation |
| A second node attaches an RWO volume | The single-writer attach record |

**Logical block size.** A block volume exposes 4 KiB logical and physical blocks, `io_min` 4 KiB and `io_opt` the chunk size, so the kernel never sends a write smaller than a block and the block path never merges. Vitastor exposes its 4 KiB `bitmap_granularity` as the sector size the same way, while krbd keeps 512 bytes and BlueStore merges each 512-byte write on every replica. KubeVirt guests that see 512-byte sectors are padded by QEMU's own read-modify-write. The StorageClass parameter `block_size: 512` exposes 512-byte logical blocks for guests and tools that need them; the primary [merges](chunkstore.md#data-layer-chunkstore) them like a file's partial blocks, at the cost of a base read and a 4 KiB block per write. The size is fixed when the volume is created and inherited by its clones and restores, since XFS refuses a device whose logical block is larger than the sector size it was formatted with.

**RWX block (Tier 0).** Several nodes attach one raw device; the homelab user is KubeVirt live migration. The changes are a multi-writer attach record and no caching in the daemon, so every I/O goes to the chunk primary. The kernel's own cache for the block device is the application's choice: KubeVirt opens shared disks with `cache=none` (direct I/O), which is what makes live migration safe.

**A full pool pauses a volume's new writes; it never fails them.** A write the pool refuses at [`write_limit`](capacity.md#volume-size-and-capacity) because it needs new space is held until the pool has room again: the daemon retries it whenever the control plane reports that the pool's available figure has grown, with no time limit. Reads, discards and overwrites of live unshared blocks pass `write_limit` and carry on, but held writes keep their ublk tags and ext4's journal commit waits for them, so a volume that keeps writing soon stops altogether, as a Ceph RBD image pauses while its cluster is full, and its pod cannot be killed until the writes complete.

That is the trade: a hang that ends without loss once space appears, instead of an outage that needs the same space and a remount, and loses data. The [block ENOSPC spike](spikes.md#appendix-block-enospc-spike) decided it: a hold that ended when the pool grew completed every held write and left ext4 and XFS clean, while failing the writes lost their data, metadata among it, stopped both filesystems, and left a log whose replay needs the same new blocks. dm-thin's default, a 60 s hold that then fails, does the same a minute later, and ublk never times a request out for a privileged device.

While writes are held, the node plugin posts a Warning event on the PVC naming the pool, the pool's condition is `Full`, and a metric counts held writes per volume. There are three ways out, in this order:

1. Free space outside the volume: delete snapshots, which are what make overwrites need new space, delete other volumes, or add a disk. The writes resume by themselves.
2. Raise the pool's `write_limit` into the room above it. The writes resume at once, and space grants and recovery have less room.
3. `rock-solid volume fail-held <volume>` completes the held writes with `ENOSPC`, for when the pod must go. Their data is lost; ext4 then refuses every write and XFS shuts down at unmount, and the filesystem is consistent again once it is mounted with room in the pool, which replays its log.

**A hold must not take the node with it.** Nothing else on the node may wait with the pod: the node plugin answers `NodeGetVolumeStats` for a block volume from the daemon's figures, never from the filesystem on the device, and the daemon warns at start when `kernel.hung_task_panic` is set, since the kernel then panics the node once a write is held past `hung_task_timeout_secs` (120 s by default). Whether kubelet keeps the node Ready while a pod's processes sleep on held writes for hours is for a real cluster to show ([Testing strategy](testing.md#testing-strategy)).

**Remote clients.** An NVMe over Fabrics host cannot be held forever: Linux times a command out after 30 s (`nvme_core.io_timeout`) and retries a status without Do Not Retry at most 5 times (`nvme_core.max_retries`, [`drivers/nvme/host/core.c`](https://github.com/torvalds/linux/blob/v6.18/drivers/nvme/host/core.c#L399)). So the target holds a write at most 20 s, then answers Capacity Exceeded without Do Not Retry and with a Command Retry Delay naming the longest delay its controller advertises, 6,553.5 s, the most the field holds. A stock host so pauses about 9 hours before it fails the write, after which its filesystem stops as above; a client that must never fail raises `nvme_core.max_retries`, up to 255, about 19 days.

**Discard is on, and restart is invisible.** The device advertises discard, and the CSI node plugin formats a `volumeMode: Filesystem` block volume (ext4, or the StorageClass's `fsType`) and mounts it with `discard`, so files the pod deletes return their space to the pool at once. In the [block ENOSPC spike](spikes.md#appendix-block-enospc-spike), without discard a write after deleting a file still failed, because the freed space never reached the device. A scheduled `fstrim` would leave a full pool full until its next run, and a punch costs one log entry, so online discard is cheap here. A raw block volume's consumer sends its own discards. Devices are created with ublk's user recovery and reissue, so they survive a [daemon restart](file-frontend-ops.md#daemon-restart-and-upgrade) with requests in flight.

## Snapshots and clones

Volume snapshots are an optional CSI capability. Once the driver has it, backup tools such as Velero and Kasten work with no further integration: Velero's data mover creates a temporary PVC from the snapshot, mounts it and uploads it with Kopia. Without snapshots, Velero falls back to file-system backup from the live mount, which is not point-in-time.

**Taking a snapshot.** The cut is taken at the writers, with the same fan-out and fencing as a [Tier 2 recall](cache-coherence.md#cache-coherence-tiers):

```
snapshot(volume):
  E = next snapshot epoch of the volume
  to every node with the volume attached or mounted, in parallel:
    pause new writes and namespace operations on the volume
    wait until in-flight ones are acknowledged, then ack    // or its session expires and is fenced
  txn: put volume/{id}/snap/{E}, plus a marker key in each shard holding fs/{volume}/   // one shard until phase 13
  resume every node; its writes now carry snapshot epoch E
```

Then, with no further pause: the first write carrying E to each chunk freezes the chunk's version before it applies, and each shard copies the volume's metadata as of its marker into `fs/{snapshot}/` in the background.

**Restoring or cloning.** A restore makes a new volume with a parent pointer to `(source volume, E)`, copies the snapshot's metadata into it, and reads through to the source for every block it has not written. A clone from a PVC is a snapshot followed by a restore.

**Promises.**

- **A snapshot is a crash-consistent cut.** It holds what the volume would hold had every node using it crashed at one instant: every write acknowledged before the cut and none issued after. Each chunk has its own primary, so no single chunk can define that instant, which is why the cut is taken at the writers.
- **A restored volume keeps its inode numbers**, so `st_ino` survives a restore.
- **A backup loads no primary**: it reads the snapshot from any PG member holding the version.

**Failure classes.** The phase 11 model of the cut will check these; until it exists, none is checked.

| Failure | Mechanism |
| --- | --- |
| A paused node's session expires | It is fenced, as for a recall, which ends the wait for it |
| The coordinator crashes with nodes paused | A paused node resumes only once it knows the cut's outcome (below) |
| A node attaches or mounts the volume during the cut | Open: for the phase 11 model to settle |

**A paused node resumes only once it knows the cut's outcome.** The cut is a two-phase commit: pausing prepares it and `volume/{id}/snap/{E}` commits it. A node whose coordinator crashed cannot resume on a timeout alone: if E committed and the node resumed on the old epoch, its next writes would not freeze, and the snapshot would hold a post-cut write. So it asks the MetaStore whether E exists. How the coordinator's commit is made conditional, so that a cut a node gave up on can never commit later, and how a node that attaches or mounts the volume during the cut is paused, are for the phase 11 model of the cut to settle.

**Pause, not tags.** Writes pause for about one round trip to every node using the volume. Tagging writes without the pause would be cheaper but wrong: a node still on the old snapshot epoch could write data derived from a post-cut write it read from another node, and the snapshot would hold an effect without its cause. A block RWO volume has one node to pause; a volume nobody is using needs no pause.

**The write-back buffer is not flushed by default.** Unflushed data in the daemon's [write-back buffer](file-frontend.md#client-design) is what a crash would lose too, and closed files are always included because `close` flushes. The `VolumeSnapshotClass` parameter `flush: true` makes each node flush its buffer for the volume before it acks. Application consistency (a database's own flush, `fsfreeze`) comes from backup-tool hooks.

**Data: copy-on-write per block.** A write carrying snapshot epoch E to a chunk last written before E freezes the chunk's current version for the snapshot with a `freeze` entry in the [log](on-disk-format.md#on-disk-format), or version 0, the absent chunk, if it has never been written, then applies. The frozen and live versions share every 4K block the write does not touch, so the first write after a snapshot writes only the blocks it touches, not a 4 MiB chunk copy; the [on-disk format](on-disk-format.md#on-disk-format) shares them without reference counts. A backup reads the snapshot with `read(at_ver)`, which [any PG member](chunkstore.md#data-layer-chunkstore) holding the version can serve.

**Frozen versions in an erasure-coded pool** keep the form their chunk has: copies while the chunk is held as copies, and when the chunk has been idle for `seal_after`, the [seal](pools.md#when-chunks-are-encoded) encodes every version, live and frozen, each into shards of its own, since it reads the whole chunk anyway. Encoding a frozen version as soon as it froze would read and write the whole chunk on the first 4 KiB write after a snapshot, the cost per-block copy-on-write exists to avoid. Encoded versions share nothing, so each frozen version of a sealed chunk costs a full encoded chunk, 1.5× in `ec4-2`, where as copies it cost 3× only the blocks that differ. A write to an encoded chunk after a snapshot [returns](pools.md#when-chunks-are-encoded) only the live version to copies.

**Metadata.** On each shard, the marker key's Raft log index is the cut. When the shard applies the marker, it opens a point-in-time view of its LSM tree, the same kind of view a Raft snapshot is built from, and copies the `fs/{volume}/` range out of it into `fs/{snapshot}/` in the background. The view is closed once the copy is done, so it never holds back space reclamation for the life of the snapshot.

**Restore and clone.** A restored volume gets a new `volume_id` and a parent pointer to `(source volume, E)`:

- **Metadata** is copied from `fs/{snapshot}/` into the new volume's range: one pass over its inodes and directory entries, no data. Orphaned inodes are dropped, since nothing has them open.
- **Data** is read through: a read of a block that chunk `(new, inode, k)` has not written falls through to `(source, inode, k)` as it was at snapshot epoch E, at the cost of an extra hop. Writes land in the new volume, block by block.
- **Clone from a PVC** (`CLONE_VOLUME`) is a snapshot followed by a restore.
- **Flatten.** With the StorageClass setting `flatten: true` (off by default), a background task copies every chunk the new volume has not written yet, then drops the parent pointer. Off saves space and suits Velero's temporary PVC, which is read once and deleted; a long-lived restored volume can turn it on. A restore into a different pool always flattens. To change a volume's pool without a new PVC, [move it](pools.md#moving-a-volume-to-another-pool).

**Deletion.** Deleting a snapshot removes its record at once. A sweep over the volume's PGs then drops each frozen version that no remaining snapshot and no unflattened clone needs. A deleted volume that still has snapshots or clones is hidden from Kubernetes and keeps those chunks until they are gone. Snapshot space counts toward the pool (see [Volume size and capacity](capacity.md#volume-size-and-capacity)).

**CSI side.**

- Advertise the `CREATE_DELETE_SNAPSHOT` controller capability (`CreateSnapshot`, `DeleteSnapshot`, `ListSnapshots`) and `CLONE_VOLUME`, and support `CreateVolume` from a snapshot. Backup needs restore too, since the data mover reads through a restored PVC.
- Ship the `csi-snapshotter` sidecar in the controller pod and a `VolumeSnapshotClass`. The snapshot CRDs and `snapshot-controller` are installed once per cluster and are missing from many distributions, so the Helm chart installs them optionally.
- `csi-sanity` already has snapshot tests.

## S3 frontend (later)

**A `PUT` and a `LIST`.**

```
stream body → fresh chunk ids → ChunkStore.write (once each; encoded on write in an erasure-coded pool) → seal
  → MetaStore.txn([put "bucket/key" → chunk list, if-not-exists or version check])
LIST → MetaStore.scan(prefix)
```

**Promises**

- An object becomes visible whole, in that one transaction, or not at all.
- Once its `PUT` is answered, a pod on any node that mounts the bucket opens it as a file and reads the same bytes, with no copy made.
- An object never changes under a reader: a `PUT` over a key makes a new object, and a file opened before it goes on reading the old one.

**An object is readable as a file, and written through S3 only.** A bucket is a volume, and its mount is read-only: the daemon answers `lookup` and `readdir` from the S3 index, taking `/` in a key as a directory, and reads the object's chunks as it reads a file's. This is what sets the frontend apart from an S3 server beside a shared filesystem, or one that runs on a mount and stores objects in a format of its own: models and datasets arrive through S3 tools, programs read them as files, and nobody keeps two copies or a job that syncs them. Writing through the mount is left out, because S3 replaces whole objects while a program changes 4 KiB inside a file: every such write would have to settle what a concurrent `GET` returns, what the ETag is and when the change becomes an object. The files of an RWX volume are not served as objects, for the same reason. A program that changes an object writes a new one.

**The gateway does not go through the file frontend.** S3 is HTTP, so the gateway talks to ChunkStore and MetaStore directly. Storing each object as a file would make a `PUT` a temporary file, an `fsync` and a `rename`, all metadata round trips, where here it is one transaction. A `LIST` would walk directories instead of scanning one sorted prefix, and every byte would pass through FUSE as well. The gateway keeps no data of its own, so any node can run one and losing one loses only its open requests.

**Request handling is ordinary Go**: `net/http` and `crypto/tls`, with a goroutine per connection, not the event loops' rules ([Runtime in Go](modularity.md#runtime-in-go)). Those rules are written for 4 KiB requests, where fixed per-request cost sets CPU and latency: a goroutine per connection costs 1.5 to 1.7× Rust's CPU per replicated 4K write ([tuned Go spike](spikes.md#appendix-tuned-go-spike)), against 1.07× for a tuned loop ([codegen spike](spikes.md#appendix-go-and-rust-codegen-spike)). An object request spreads that cost over a body of up to several MiB, and the S3 frontend's hot cost is throughput and listing ([Frontend comparison](#frontend-comparison)). Under the loops' rules the gateway would need its own HTTP/1.1 parser and TLS driven by hand inside a loop, giving up Go's mature HTTP and TLS stack, the main reason Go suits this frontend. A handler reads the body straight into slab buffers and passes each chunk write, and the `PUT`'s commit, to the owning loop's inbox: one inbox hop per chunk, not per 4 KiB. ChunkStore, MetaStore and the loops behind them keep the data-path rules. Small objects carry the most HTTP cost per byte, but each `PUT` also commits a MetaStore transaction, which is expected to cost more; neither cost has been measured.

## Frontend comparison

|  | File (RWX) | Block | Object (S3) |
| --- | --- | --- | --- |
| Write pattern | Byte-range writes, appends | 4K overwrites in place | Whole object, written once |
| Writers | Many, coordinated per file by cache mode | One (RWO), or many with app coordination (RWX block) | Many, atomic per key |
| Metadata | Heavy: directories, rename, stat, opens | Almost none | Sorted key index |
| MetaStore on hot path | Open, close, fsync, namespace operations; extending writes while write-shared | Never (attach only) | Once per PUT commit, and on LIST |
| Redundancy, in an erasure-coded pool | Encoded as written; copies while shared or edited, encoded once idle | Copies; chunks idle for a day encoded | Encoded as written |
| Snapshot cut | Pause every node with the volume mounted | Pause the attached node (or nodes, for RWX block) | None |
| Hot cost | Metadata round trips | Latency at queue depth 1 | Throughput, listing |

## Map

| What | Where |
| --- | --- |
| Block frontend: ublk, attach records, held writes, NVMe-oF target | Phase 8; no package yet |
| Freeze entries and frozen maps, which snapshots will use | `internal/chunkstore` (`index.go`), `internal/disklog` (`EntryFreeze`); [Log space and cleaning](log-cleaning.md#log-space-and-cleaning) |
| Snapshot cut, restore, flatten, CSI snapshots | Phase 11; its TLA+ model of the cut comes before the cut's code |
| S3 gateway, and a bucket's read-only mount | Phase 12; checked with Ceph `s3-tests` |
| Held writes and `write_limit` | [Volume size and capacity](capacity.md#volume-size-and-capacity) |
| Decisions in brief | [Alternatives considered](alternatives.md#alternatives-considered) |
