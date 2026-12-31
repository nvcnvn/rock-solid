# Guarantees and limits

What holds today, what does not yet, and what changes on a small or unusual setup. The design behind each
line is linked; this page says what to expect.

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
- **`fsync`, `fdatasync` and a write through `O_SYNC` or `O_DSYNC`, or with `RWF_SYNC` or `RWF_DSYNC`, promise
  two things once they return:** the bytes are on every up copy, and other nodes see them. A machine that dies
  right after loses nothing they covered, and whoever then opens the file or takes its lock on another node
  reads it, so a database can be started again on any node. A program there that had the file open all along
  reads it within a second. NFS promises the same: the server stores the data at the call, and clients check for
  a change at an open, a lock, or when their cached attributes run out (after 3 to 60 s by default, against 1 s
  here). A `copy_file_range` into a file opened with either flag is the exception: call `fsync` after it.
  ([Modification time](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/file-frontend.md#modification-time))
- **`flock` and `fcntl` locks hold across nodes,** and a process that takes a file's lock reads what
  every earlier holder, on any node, wrote under it (with `read`, `pread` or `mmap`; if the file grew, `sendfile` and `mmap`
  need one step more to reach its new end, [below](#what-does-not-yet)).
  ([Locks](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/cache-coherence.md#locks))
- **A node cut off from the control plane stops writing** before the cluster hands its work elsewhere: its
  session lease runs out first, counted on two clocks. A mount whose session was fenced fails every call on
  files opened before the fence with `EIO`, and the application must reopen them. A call in hand at that
  moment, such as creating a file, also answers `EIO` and may or may not have happened: check before you
  repeat it. `git` repeats a failed create without a word, so a clone may stop with "File exists"; clone again
  into a fresh folder.
  ([Sessions and fencing](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/sessions.md#sessions-and-fencing))
- **A PVC's size is a quota** on the sum of its files' sizes: a write past it fails with `ENOSPC`, and `df`
  shows it as the volume's size.
- **A write fails with `ENOSPC` only when the volume or its pool is full.** Just after the control plane changed
  its leader, a write to a pool with little room waits instead: a few seconds as a rule, up to 35 s if a mount
  died at the same time. It waits longer only if the leader changes again, or loses its lease for a moment, as when
  its disk hangs, its machine pauses or its hardware clock changes speed, which starts the 35 s over, or while a
  storage node that is up does not confirm that the dead mount is shut out. `rock-solid status` says meanwhile that the pool has room and for how
  many mounts its writes wait.
- **A file a program keeps open and writes to does not look idle,** though it never calls `fsync` or `close`. On the
  node that writes, `stat` shows the time of the last write, at most two seconds behind. On other nodes `stat`
  shows the new time, and the new size, about 30 seconds after a write that made the file longer, and about
  5 minutes after a write inside it; `fsync`, `close` or an unlock shows them at once. A file whose time is later than
  the writing node's clock, set by a program or by a node whose clock is ahead, keeps that time until then on every
  node. The time never goes back unless a program sets it. It can still move once, by a second or less, when the file
  is closed. Each new time makes the writing node read the
  file's cached data again, so checking or opening a large file every second while it is being written slows its
  readers there.
  ([Modification time](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/file-frontend.md#modification-time))
- **`stat` shows when a file was made** (its birth time), except for files made by a build from before
  2026-12-23, which show none.
- **A mount survives its daemon's restart,** through the descriptor holder in the CSI node plugin pod.
- **What a pod wrote last is there once its volume is unmounted,** files it had mapped included. If the
  cluster does not answer within 8 seconds, the daemon stops all the same and its log names the files.
  On kernels before 6.16 this does not cover writes through a shared mapping (`mmap`) that the program
  did not `msync` before it exited.
- **A planned stop can't lose data by itself:** `node maintenance` and `node safe-to-stop` refuse a stop
  that would take a chunk's last clean copy or a metadata group's majority.

## What does not, yet

- **A file kept open does not see another node's writes at once:** a read through a handle opened before
  another node's write may return the bytes its node cached, for up to the attribute timeout (1 s), until
  the file is opened again by path. A lock refreshes only the file it locks, so a program that locks one
  file to guard others, such as SQLite's multiplex VFS, can read stale data on a second node.
  ([What is not free](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/file-frontend-ops.md#what-is-not-free))
- **On one node, a read can return bytes older than a write that already returned,** when several processes
  there read and write one file at the same time without locking all of it: programs that lock parts of a
  file (`fcntl` ranges), SQLite in WAL mode, or programs that use no lock. The stored bytes are right and a
  later read returns them, but a program that changes what it read and writes it back can lose an update.
  It is rare: about 4 in a million reads in a test where four processes write one file without a pause, each
  locking only its own part. To rule it out today, have every program lock the whole file around
  its reads and writes (`flock`, or SQLite's default rollback journal). An `fsync` does not rule it out while another process
  writes the file. Checking the file often (`stat`, `ls -l`) while it is being written gives it more
  chances to happen. Reads on other nodes are not affected. An NFS mount does not do this. The cause
  is in the Linux kernel's FUSE code, and a fix is under discussion there ([thread](https://lore.kernel.org/all/Eq05cu9EzQ3dZTBObjuspshYMltxDEZU6M9Q@devguards.com/T/)).
  ([The fill window](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/fill-window.md#what-tier-1-leaves-open))
- **`sync` and `syncfs` make nothing durable on a mount:** Linux does not pass them to a FUSE filesystem, so
  bytes a node still buffers are lost if it dies. Use `fsync` or `fdatasync` on each file.
  ([Client design](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/file-frontend.md#client-design))
- **Writes that were not synced can be lost, and the next `fsync` says so.** A full pool or a node cut off from
  the cluster can lose writes a program made but had not synced. The program is told at its
  next `fsync` or `close` (`EIO`, or `ENOSPC` for space). Check the result of both, as on any filesystem.
    - **A daemon crash alone loses none:** the next daemon takes the mount over with them. They are lost if none
      does before the mount's session ends, about 10 seconds after the crash, if you went back to a
      build from before this, or for the files past 8,192 with such writes at once.
    - **The first `fsync` of the file on that node fails,** whichever program calls it, or the first write
      through `O_SYNC` or `O_DSYNC`, whose own bytes are then stored all the same. So a database whose
      checkpoint syncs files other processes wrote, such as PostgreSQL, learns of the loss.
      A write through `O_SYNC` or `O_DSYNC` can also return fewer bytes than it was given, with no error: the
      next one, or the next `fsync`, then fails. Write the rest, as after any short write, and check that call too.
    - **Until then every read of the file on that node fails with `EIO`,** and so does `lseek` to its end: the
      stored bytes are older than a write the program was told had worked. Cutting the file to 0 bytes ends it too.
    - **A program that reads its file before it syncs it does not start until you run one command.** SQLite in
      WAL mode is one, and restarting it does not help. A log file nobody syncs stays unreadable the same way.
      [What to run, and what databases need](../how-to/troubleshoot.md#a-files-reads-fail-with-eio-after-lost-writes).
    - **After that `fsync`,** programs that open the file read what reached the disks. One that had it open
      before gets `EIO` until its own `fsync` has failed or it opens the file again.
    - **Rarely, all of this happens though nothing was lost.** A change of the metadata leader or a broken
      connection took the answer of a call that made the file longer or filled a hole in it (a write, `truncate`,
      `fallocate`, `copy_file_range`); another node changed the file during that call and then truncated it; and the
      daemon here restarted before it had heard of that truncate. It then counts as lost what the truncate cut off.
      The file is right, and no synced write is missing. The error looks the same as for a real loss, so treat it
      as one: the steps linked above end it.
    - **Lost bytes past the file's end can turn up later.** They may have reached the disks though the file's new
      size did not, and can be read once a program makes the file longer. Only cutting the file below its last
      synced size is sure to remove them. After any other `truncate`, or an open with `O_TRUNC` of a file with
      no synced bytes, they can come back if a program on another node had written further along the file before
      they were written. They show when that program syncs or closes the file, however much later that is.
    - **Known gaps.** `stat` and `fstat` may show the older, smaller size with no error, and a program that adds
      at that size, as SQLite does, or appends after such a `stat`, writes over the place of the lost bytes. A
      read can end short with no error just before the failure. After a full pool the file keeps its size, and the lost bytes read as zeros once
      reported. While a program is still to be told, `mmap` of the newly opened file fails (`ENODEV`) if shared,
      and can show old bytes if private. A node remembers 65,536 such files; past that it forgets the oldest,
      and its log says how many.

  ([Lost writes](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/lost-writes.md#lost-writes))
- **Appending to one file from several nodes needs the file's lock** around each append (`flock` or
  `fcntl`), as on NFS; without it two nodes' records can land over each other. Under the lock each record
  lands whole after the previous holder's, but the file offset the append leaves (`lseek(fd, 0, SEEK_CUR)`)
  can fall short of where the record went.
  A node whose processes keep passing the lock among themselves can keep another node's waiter waiting.
  ([Locks](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/cache-coherence.md#locks))
- **After an `O_DIRECT` write that fails, any part of it may be in the file, at its place.** This includes one
  with `O_DSYNC`, whose part can also make the file longer and follow zeros where the rest was to go, or, where
  a node that crashed had written to that place and not synced it, those bytes. What was acknowledged before it
  stays, on every node.
  ([Failed direct writes](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/failed-direct-writes.md#failed-direct-writes))
- **A large `O_DIRECT` append cut by a daemon restart can land in the wrong place,** when the call is so
  large that Linux had not sent all of it yet (about 8 MiB). The next `fsync` fails with `EIO`; write the
  record again.
- **On an `O_DIRECT` file, some programs' `ftruncate` can fail with `EIO`:** those that call it through
  io_uring, and every program on a node where `kernel.yama.ptrace_scope` is 3. The same holds without
  `O_DIRECT` through a descriptor opened after a daemon's crash or a full pool lost writes to the file and before an
  `fsync` reported it. After a failed write Linux
  sends a truncate of its own that looks the same, and there the daemon can't tell the two apart. Read the file's size (`fstat`), then call it again. Once the system has refused the daemon that
  look at a program, the mount's log and its `callers` fact (`rock-solid facts <node>`) say so.
  In those same cases, and for 32-bit programs, one very rare loss is left. All of this must happen: the file
  is open with `O_DIRECT`; another node adds to it; a write past the old end then fails on this node;
  and either Linux had thrown away the new size it was just told (another write on the node ended at the same
  moment) and fails the write by itself, as for a bad buffer, or the daemon restarts between the failure and
  Linux's truncate. The other node's bytes past the old end are then cut off.
- **A write or hole punch in flight when the daemon crashes is carried out again by the next one,** so it can
  land over what another node wrote in between.
- **Taking a file's lock empties the node's cache of that file,** unless another process of the node holds the
  lock already ([what that costs](performance.md#file-locks)).
- **A byte-range `fcntl` lock locks the whole file.**
- **In a rare case a file stays locked though no process holds the lock.** A second copy of a lock request,
  delayed for seconds by a lost connection and a change of the metadata leader, can take the lock again
  after the program let it go. No data is lost, but other nodes' requests for that lock wait, or fail with
  `EAGAIN`, for as long as the mount lives. It ends when any process on the first node locks or unlocks the
  file again, or when that node's pod with the volume is deleted and its mount ends.
  ([Daemon restart](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/file-frontend-ops.md#daemon-restart-and-upgrade))
- **A read under a lock can stop short of what an earlier holder added while another process on the reader's
  node writes the same file without the lock:** the node's kernel then throws away the file's new size. Bytes
  inside the old size are right. Have every process that writes the file hold a write lock of the whole
  file while it writes, of the same kind the readers take (`flock` and `fcntl` locks never conflict); that
  includes `truncate`, `fallocate`, `copy_file_range` and opening with
  `O_TRUNC`. No mount option turns it off. ([Locks](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/cache-coherence.md#locks))
  A write made on another node without the lock can be missed too, by reads under the lock through a file
  already open, for up to 1 s (the attribute timeout), even after that write's `fsync` or `close` returned.
  So the lock protects only what every writer writes under it.
  Without a lock, any change of the file by another process on the reader's node (a write, `truncate`,
  `fallocate`, `copy_file_range`, `chmod`, `chown`, `touch`), and more rarely an `ln` or a `stat` of it, can
  hide another node's close from one `read` made at that moment through a file already open; the next `read`
  sees it. One rare case also reaches a new open: another node renames a file and writes it while the program
  that created it here still waits for that call. An open here by the new name, begun in that same moment, can
  show the file shorter than the other node left it, for up to 1 s, and an append without a lock then writes over
  the end of it.
- **`sendfile`, `splice` and `mmap` can give old bytes of a file another node changed,** when the
  program opened the file before that change and holds no lock of it. The Linux kernel hands them the pages the node
  has in memory, and does not check first whether the file changed, as it does before a `read`. If the file
  grew, `sendfile` also stops at its old end, under the file's lock too. It matters to programs that keep files open and send or map
  them, such as nginx with both `sendfile` and `open_file_cache` on; one that opens the file by path each time
  gets the current bytes. To avoid it, take the lock and then read one byte with `pread`, or ask for the
  file's size with `fstat`, as Python's `mmap` does: a `sendfile` after that, and a mapping of the file, new
  or old, show the current bytes. While a process on the node holds the file's lock, `stat` and `fstat` there can
  show a modification time up to about 1 ms late. Opening the file again after taking the lock works too, for
  what is sent or mapped through the new open. But when another process on the node runs `chmod`, `chown`,
  `touch` or `truncate` on the file at the moment of that open, the new open can show the old size as well,
  until the one-byte `pread`. Or turn `sendfile` off, so the program copies with plain reads.
  ([`sendfile` and `splice`](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/fill-window.md#sendfile-and-splice))
- **A `read` in progress while its node sleeps can fail with `EIO`:** a laptop's suspend or a VM paused for a
  second or more, when another program on that node opens or looks at the same file at that moment. Nothing is
  lost: read again. Without this the read could return what the file held before the pause. An `lseek` to the
  file's end can fail the same way, and so can an `ftruncate` of a set-user-ID or set-group-ID file. A `write` or an
  `fsync` does not, unless the pause outlasted the node's session.
- **After a node lost its session, a change that failed with `EIO` there can still appear** a moment later,
  as on an NFS soft mount, where a call that timed out can still run on the server. A program that takes the
  file's lock never sees that: once it holds the lock and has looked at the file, nothing the earlier holder
  sent can land. It matters only to programs that tell each other of the error some other way, without a lock.
  ([How a session ends](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/sessions.md#how-a-session-ends))
- **Access control lists (ACLs) are refused:** `setfacl` fails with "Operation not supported", as on an NFS 4.2
  mount. Share files through `chmod` and groups instead, or a pod's `fsGroup`.
    - **Copying a file that has an ACL** with `cp -p`, `cp -a` or `rsync -A` copies its bytes and mode, then fails
      with the same words; `tar --acls` only warns, for every file it unpacks. Check the copy's mode: its group bits
      are what the ACL gave the users it named, so `chmod g=` a file its group must not read.
    - **ACLs set under a build from before 2026-12-31** were never enforced and are no longer shown. The upgrade
      changes nobody's access, but check the modes of files you meant to close that way.
- **Reading a file does not move its access time** (`atime`), as each read would cost a metadata write. It shows
  when the file was made, or the time a program last set, as `touch -a` and `cp -p` do. So `tmpreaper` and
  `find -atime` take a file that is read every day for an unused one: go by the modification time instead.
- **`fallocate` reserves no space.** It sets a file's size, punches holes and zeroes ranges, but a later write
  to the file can still fail with `ENOSPC` when the pool is full.
- **Quotas are checked against a sum up to 5 s old** on each node, so writers on several nodes can
  overshoot a PVC's size by a few seconds' writes.
- **Rolling upgrades only between builds that keep the wire:** daemons of two builds talk only while
  the newer keeps the chunk store's, the metadata's and the admin requests' messages as they were; one
  that changes them needs everything stopped ([Builds that change a
  wire](../how-to/upgrade.md#builds-that-change-a-wire)). `rock-solid upgrade` stops at the first node
  when they differ.
- **No authentication or encryption** between daemons or on the admin port: anyone who reaches a port can
  read and write any volume ([Security](security.md)).
- **Adding or replacing a storage node restarts every other daemon,** which learns the storage nodes from
  its command line ([Add or replace a storage node](../how-to/nodes.md#add-or-replace-a-storage-node)).
- **Deleting a node's `rs-csi-node` pod** drops what the descriptor holder keeps, so after that a daemon
  crash or a mounter restart ends the node's mounts. One that a program was just taking a file's lock on can hang
  instead ([what to do](../how-to/troubleshoot.md#io-hangs-on-a-mount-after-its-mounter-restarted)).
- **Metadata restore is offline** and loses every change since the export
  ([Back up and restore metadata](../how-to/backup.md)); the control plane itself is not restored. A voter
  whose disk is lost is replaced, one at a time
  ([Replace a control-plane voter](../how-to/nodes.md#replace-a-control-plane-voter)), but with one voter,
  losing its disk loses the cluster; with three, losing two at once does.
- **A deleted PVC's space returns** only once every disk is up or declared lost and a lost disk's PGs
  have refilled on the others; a pool with no disk to refill them on keeps it.
- **Every StorageClass writes to pool 1,** whatever its pool says.
- **A grown PVC's new size reaches a node's mount when the node next mounts it,** once every pod there
  using it has stopped; a running mount keeps the old size. A PVC never shrinks.
- **Not built:** block volumes, per-file cache modes for files written from several nodes at once, erasure
  coding, snapshots, S3. Shared-writable `mmap` across nodes and hard links across directories are not
  planned for the first release. ([Roadmap](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/roadmap.md#roadmap-and-open-questions))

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
