# File behavior in detail

For people who write or run programs on a mount: what each promise covers to the letter, and what each limit means for a program. The short list
is [Guarantees and limits](../operator/concepts/guarantees.md); start there.

## Promises

### What `fsync` promises

**`fsync`, `fdatasync` and a write through `O_SYNC` or `O_DSYNC`, or with `RWF_SYNC` or `RWF_DSYNC`, promise
two things once they return:** the bytes are on every up copy, and other nodes see them. A machine that dies
right after loses nothing they covered, and whoever then opens the file or takes its lock on another node
reads it, so a database can be started again on any node. A program there that had the file open all along
reads it within a second. NFS promises the same: the server stores the data at the call, and clients check for
a change at an open, a lock, or when their cached attributes run out (after 3 to 60 s by default, against 1 s
here). A `copy_file_range` into a file opened with either flag is the exception: call `fsync` after it.
([Modification time](file-frontend.md#modification-time))

### A node cut off from the control plane

**A node cut off from the control plane stops writing** before the cluster hands its work elsewhere: its
session lease runs out first, counted on two clocks. A mount whose session was fenced fails every call on
files opened before the fence with `EIO`, and the application must reopen them. A call in hand at that
moment, such as creating a file, also answers `EIO` and may or may not have happened: check before you
repeat it. `git` repeats a failed create without a word, so a clone may stop with "File exists"; clone again
into a fresh folder.
([Sessions and fencing](sessions.md#sessions-and-fencing))

### When a write fails for space

**A write fails with `ENOSPC` only when the volume or its pool is full.** Just after the control plane changed
its leader, a write to a pool with little room waits instead: a few seconds as a rule, up to 35 s if a mount
died at the same time. It waits longer only if the leader changes again, or loses its lease for a moment, as when
its disk hangs, its machine pauses or its hardware clock changes speed, which starts the 35 s over, or while a
storage node that is up does not confirm that the dead mount is shut out. `rock-solid status` says meanwhile that the pool has room and for how
many mounts its writes wait.

### Modification times of an open file

**A file a program keeps open and writes to does not look idle,** though it never calls `fsync` or `close`. On the
node that writes, `stat` shows the time of the last write, at most two seconds behind. On other nodes `stat`
shows the new time, and the new size, about 30 seconds after a write that made the file longer, and about
5 minutes after a write inside it; `fsync`, `close` or an unlock shows them at once. A file whose time is later than
the writing node's clock, set by a program or by a node whose clock is ahead, keeps that time until then on every
node. The time never goes back unless a program sets it. It can still move once, by a second or less, when the file
is closed. Each new time makes the writing node read the
file's cached data again, so checking or opening a large file every second while it is being written slows its
readers there.
([Modification time](file-frontend.md#modification-time))

### What an unmount writes back

**What a pod wrote last is there once its volume is unmounted,** files it had mapped included. If the
cluster does not answer within 8 seconds, the daemon stops all the same and its log names the files.
On kernels before 6.16 this does not cover writes through a shared mapping (`mmap`) that the program
did not `msync` before it exited.

## Limits

### A file kept open

**A file kept open does not see another node's writes at once:** a read through a handle opened before
another node's write may return the bytes its node cached, for up to the attribute timeout (1 s), until
the file is opened again by path. A lock refreshes only the file it locks, so a program that locks one
file to guard others, such as SQLite's multiplex VFS, can read stale data on a second node.
When several processes of a node read the file at once, one can get the old bytes a moment longer than that.
([What is not free](file-frontend-ops.md#what-is-not-free))

### Several processes of one node on one file

**On one node, a read can return bytes older than a write that already returned,** when several processes
there read and write one file at the same time without locking all of it: programs that lock parts of a
file (`fcntl` ranges), SQLite in WAL mode, or programs that use no lock. The program that made the write can get them too. The stored bytes are right and a
later read returns them, but a program that changes what it read and writes it back can lose an update.
It is rare: about 4 in a million reads in a test where four processes write one file without a pause, each
locking only its own part. To rule it out today, have every program lock the whole file around
its reads and writes (`flock`, or SQLite's default rollback journal). An `fsync` does not rule it out while another process
writes the file. Checking the file often (`stat`, `ls -l`) while it is being written gives it more
chances to happen. Reads on other nodes are not affected. An NFS mount does not do this. The cause
is in the Linux kernel's FUSE code, and a fix is under discussion there ([thread](https://lore.kernel.org/all/Eq05cu9EzQ3dZTBObjuspshYMltxDEZU6M9Q@devguards.com/T/)).
([The fill window](fill-window.md#what-tier-1-leaves-open))

### `sync` and `syncfs`

**`sync` and `syncfs` make nothing durable on a mount:** Linux does not pass them to a FUSE filesystem, so
bytes a node still buffers are lost if it dies. Use `fsync` or `fdatasync` on each file.
([Client design](file-frontend.md#client-design))

### Writes that were not synced

**Writes that were not synced can be lost, and the next `fsync` says so.** A full pool or a node cut off from
the cluster can lose writes a program made but had not synced. The program is told at its
next `fsync` or `close` (`EIO`, or `ENOSPC` for space). Check the result of both, as on any filesystem.
- **How much a node's crash takes of a file nobody synced:** of one that grows, up to the last 64 MiB, as its stored size
    follows in steps of up to that; of one overwritten in place, up to 12 MiB, and not always the newest: it
    may hold a later write and not an earlier one. Sync between two writes whose order matters; no setting
    brings back the older, smaller loss.
- **A daemon crash alone loses none:** the next daemon takes the mount over with them. They are lost if none
    does before the mount's session ends, about 10 seconds after the crash, if the next daemon is of a
    build that keeps them in another form, newer or older, or for the files past 8,192 with such writes
    at once.
- **An upgrade or rollback of a running mount loses none** if the daemon it stops could store them, which
    it tries for 8 seconds.
- **The first `fsync` of the file on that node fails,** whichever program calls it, or the first write
    through `O_SYNC` or `O_DSYNC`, whose own bytes are then stored all the same. So a database whose
    checkpoint syncs files other processes wrote, such as PostgreSQL, learns of the loss.
    A write through `O_SYNC` or `O_DSYNC` can also return fewer bytes than it was given, with no error: the
    next one, or the next `fsync`, then fails. Write the rest, as after any short write, and check that call too.
- **Until then every read of the file on that node fails with `EIO`,** and so does `lseek` to its end: the
    stored bytes are older than a write the program was told had worked. Cutting the file to 0 bytes ends it too.
- **A program that reads its file before it syncs it does not start until you run one command.** SQLite in
    WAL mode is one, and restarting it does not help. A log file nobody syncs stays unreadable the same way.
    [What to run, and what databases need](../operator/how-to/troubleshoot.md#a-files-reads-fail-with-eio-after-lost-writes).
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

([Lost writes](lost-writes.md#lost-writes))

### Appends from several nodes

**Appending to one file from several nodes needs the file's lock** around each append (`flock` or
`fcntl`), as on NFS; without it two nodes' records can land over each other. Under the lock each record
lands whole after the previous holder's. That holds for a program that also writes the file through a shared
mapping (`mmap`) under the lock, if it calls `msync` before it lets go. It needs the mount's descriptor holder, of this release and able
to ask the kernel ([what to set up](../operator/how-to/troubleshoot.md#the-log-says-that-a-lock-can-leave-an-old-size)); without it, a record can
be lost where a program mixes appends and mapped writes, and the file offset the append leaves (`lseek(fd, 0, SEEK_CUR)`) can fall
short of where the record went.
A node whose processes keep passing the lock among themselves can keep another node's waiter waiting.
([Locks](cache-coherence.md#locks))

### A direct write that fails

**After an `O_DIRECT` write that fails, any part of it may be in the file, at its place.** This includes one
with `O_DSYNC`, whose part can also make the file longer and follow zeros where the rest was to go, or, where
a node that crashed had written to that place and not synced it, those bytes. What was acknowledged before it
stays, on every node.
([Failed direct writes](failed-direct-writes.md#failed-direct-writes))

### A large direct append cut by a restart

**A large `O_DIRECT` append cut by a daemon restart can land in the wrong place,** when the call is so
large that Linux had not sent all of it yet (about 8 MiB). The next `fsync` fails with `EIO`; write the
record again.

### `ftruncate` on a direct file

**On an `O_DIRECT` file, some programs' `ftruncate` can fail with `EIO`:** those that call it through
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

### A write in flight at a daemon crash

**A write or hole punch in flight when the daemon crashes is carried out again by the next one,** so it can
land over what another node wrote in between.

### What a lock costs

**Taking a file's lock empties the node's cache of that file,** unless another process of the node holds the
lock already ([what that costs](../operator/concepts/performance.md#file-locks)).

**While a process takes a file's lock, a `stat` or a read of that file by any process of the node can wait for it:**
less than 1 ms in a test. It waits longer where the lock does, which is for reads and writes of the file already
in hand: beside storage that does not answer, or answers slowly, up to 10 s, rarely 20 s. Then it goes on, whatever the lock
does, and a `stat` that waited can show the file as it was when it began.
`rock-solid explain mount` lists a request that waits so, with its time; the log has no line for it.
([Why](lock-page-drop.md#the-size))

### An append under a lock beside processes without it

**In very rare cases a record appended under the file's lock can be stored as zeros,** when other processes of the node read,
change or link the file without the lock at that moment: a `chmod`, `chown`, `truncate` or `ln` that began before another node
changed the file ([#736](https://github.com/nvcnvn/rock-solid/issues/736)), or a reader that the system keeps off its CPU for as
long as the lock takes to come over ([#741](https://github.com/nvcnvn/rock-solid/issues/741)). Storage that takes over 10 s to
answer a read of the file makes the second more likely. It is less rare where the log says that [a lock can leave an old
size](../operator/how-to/troubleshoot.md#the-log-says-that-a-lock-can-leave-an-old-size). Have every process take the lock, the readers
too. ([Why](lock-page-drop.md#what-it-leaves-open))

### A lock nobody holds

**In a rare case a file stays locked though no process holds the lock.** A second copy of a lock request,
delayed for seconds by a lost connection and a change of the metadata leader, can take the lock again
after the program let it go. No data is lost, but other nodes' requests for that lock wait, or fail with
`EAGAIN`, for as long as the mount lives. It ends when any process on the first node locks or unlocks the
file again, or when that node's pod with the volume is deleted and its mount ends.
([Daemon restart](file-frontend-ops.md#daemon-restart-and-upgrade))

### Reads under a lock beside writers without one

**A read under a lock can stop short of what an earlier holder added while another process on the reader's
node writes the same file without the lock:** the node's kernel then throws away the file's new size. Bytes
inside the old size are right. Have every process that writes the file hold a write lock of the whole
file while it writes, of the same kind the readers take (`flock` and `fcntl` locks never conflict); that
includes `truncate`, `fallocate`, `copy_file_range` and opening with
`O_TRUNC`. No mount option turns it off. ([Locks](cache-coherence.md#locks))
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

### `sendfile`, `splice` and `mmap`

**`sendfile`, `splice` and `mmap` can give old bytes of a file another node changed,** when the
program opened the file before that change and holds no lock of it. The Linux kernel hands them the pages the node
has in memory, and does not check first whether the file changed, as it does before a `read`. If the file
grew, `sendfile` also stops at its old end. It matters to programs that keep files open and send or map
them, such as nginx with both `sendfile` and `open_file_cache` on; one that opens the file by path each time
gets the current bytes. To avoid it, take the lock: a `sendfile` after that, and a mapping of the file, new
or old, show the current bytes. Where the log says that [a lock can leave an old
size](../operator/how-to/troubleshoot.md#the-log-says-that-a-lock-can-leave-an-old-size), also read one byte with `pread`, or ask for the
file's size with `fstat`. While a process on the node holds the file's lock, `stat` and `fstat` there can
show a modification time up to about 1 ms late. Opening the file again after taking the lock works too, for
what is sent or mapped through the new open. But when another process on the node runs `chmod`, `chown`,
`touch` or `truncate` on the file at the moment of that open, the new open can show the old size as well,
until the one-byte `pread`. Or turn `sendfile` off, so the program copies with plain reads.
([`sendfile` and `splice`](fill-window.md#sendfile-and-splice))

### A read while its node sleeps

**A `read` in progress while its node sleeps can fail with `EIO`:** a laptop's suspend or a VM paused for a
second or more, when another program on that node opens or looks at the same file at that moment. Nothing is
lost: read again. Without this the read could return what the file held before the pause. An `lseek` to the
file's end can fail the same way, and so can an `ftruncate` of a set-user-ID or set-group-ID file. A `write` or an
`fsync` does not, unless the pause outlasted the node's session.

### A failed change that still appears

**After a node lost its session, a change that failed with `EIO` there can still appear** a moment later,
as on an NFS soft mount, where a call that timed out can still run on the server. A program that takes the
file's lock never sees that: once it holds the lock and has looked at the file, nothing the earlier holder
sent can land. It matters only to programs that tell each other of the error some other way, without a lock.
([How a session ends](sessions.md#how-a-session-ends))

### Access control lists

**Access control lists (ACLs) are refused:** `setfacl` fails with "Operation not supported", as on an NFS 4.2
mount. Share files through `chmod` and groups instead, or a pod's `fsGroup`.
- **Copying a file that has an ACL** with `cp -p`, `cp -a` or `rsync -A` copies its bytes and mode, then fails
    with the same words; `tar --acls` only warns, for every file it unpacks. Check the copy's mode: its group bits
    are what the ACL gave the users it named, so `chmod g=` a file its group must not read.
- **ACLs set under a build from before 2026-12-31** were never enforced and are no longer shown. The upgrade
    changes nobody's access, but check the modes of files you meant to close that way.

### Access times

**Reading a file does not move its access time** (`atime`), as each read would cost a metadata write. It shows
when the file was made, or the time a program last set, as `touch -a` and `cp -p` do. So `tmpreaper` and
`find -atime` take a file that is read every day for an unused one: go by the modification time instead.

### `fallocate`

**`fallocate` reserves no space.** It sets a file's size, punches holes and zeroes ranges, but a later write
to the file can still fail with `ENOSPC` when the pool is full.
