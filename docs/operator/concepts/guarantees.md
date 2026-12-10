# Guarantees and limits

What holds today, and what does not. The design behind each line is linked; this page says what to expect.

## What holds

- **An acknowledged write is on every up copy of its PG.** A write returns once every live member holds
  it, and a PG with fewer than `min_live` live members refuses writes, and reads, rather than accept them
  onto too few copies. Under `rep3` (`min_live` 2) data survives the loss of any two disks or nodes, and
  keeps taking writes with one down. ([Writes and min_live](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/pools.md#pools-and-redundancy))
- **Reads see only acknowledged writes,** and every chunk has one order of writes, applied once.
  ([Data layer](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/chunkstore.md#data-layer-chunkstore))
- **Close-to-open consistency across nodes:** a file closed on one node and opened on another shows every
  write made before the close, and an open by path finds the file a create or rename committed before it.
  ([Cache coherence](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/cache-coherence.md#cache-coherence-tiers))
- **`flock` and `fcntl` locks hold across nodes.** A byte-range `fcntl` lock locks the whole file.
- **A node cut off from the control plane stops writing** before the cluster hands its work elsewhere: its
  session lease runs out first, counted on two clocks. A mount whose session was fenced fails every call on
  files opened before the fence with `EIO`, and the application must reopen them.
  ([Sessions and fencing](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/sessions.md#sessions-and-fencing))
- **A PVC's size is a quota** on the sum of its files' sizes: a write past it fails with `ENOSPC`, and `df`
  shows it as the volume's size. Each node checks against a sum up to 5 s old, so writers on several nodes can overshoot by a few seconds'
  writes.
- **A mount survives its daemon's restart,** through the descriptor holder in the CSI node plugin pod.
  Deleting a node's `rs-csi-node` pod drops what the holder keeps, so after that a daemon crash or a
  mounter restart ends the node's mounts.
- **A planned stop can't lose data by itself:** `node maintenance` and `node safe-to-stop` refuse a stop
  that would take a chunk's last clean copy or a metadata group's majority.

## What does not, yet

- **A file kept open does not see another node's writes at once:** a read through a handle opened before
  another node's write may return the bytes its node cached, for up to the attribute timeout (1 s), until
  the file is opened again by path. A lock refreshes only the file it locks, so a program that locks one
  file to guard others, such as SQLite's multiplex VFS, can read stale data on a second node.
  ([What is not free](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/file-frontend-ops.md#what-is-not-free))
- **No upgrades across builds:** daemons of different builds can't talk to each other; a new build means
  stopping everything ([Upgrade](../how-to/upgrade.md)).
- **No authentication or encryption** between daemons or on the admin port: anyone who reaches a port can
  read and write any volume ([Security](security.md)).
- **Adding or replacing a storage node restarts every other daemon,** which learns the storage nodes from
  its command line ([Add or replace a storage node](../how-to/nodes.md#add-or-replace-a-storage-node)).
- **Metadata restore is offline** and loses every change since the export
  ([Back up and restore metadata](../how-to/backup.md)); the control plane itself is not restored. A voter
  whose disk is lost is replaced, one at a time
  ([Replace a control-plane voter](../how-to/nodes.md#replace-a-control-plane-voter)), but with one voter,
  losing its disk loses the cluster; with three, losing two at once does.
- **A deleted PVC's space returns** only once every disk is up or declared lost and a lost disk's PGs
  have refilled on the others; a pool with no disk to refill them on keeps it.
- **Every StorageClass writes to pool 1,** whatever its pool says.
- **Not built:** block volumes, per-file cache modes for files written from several nodes at once, erasure
  coding, snapshots, S3. Shared-writable `mmap` across nodes and hard links across directories are not
  planned for the first release. ([Roadmap](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/roadmap.md#roadmap-and-open-questions))
