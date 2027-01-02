# Lost writes

What the file frontend does with an acknowledged write it then loses: who is told, what reads return, and which size the file shows. Its write-back cache is in [Client design](file-frontend.md#client-design). A daemon's crash alone is no such loss, as [its successor has the buffers](kept-buffers.md#what-a-crash-keeps); the rules here are for what that does not cover.

A write is lost when its flush is refused for space, when the node's session is fenced, or when the daemon crashes with it in the buffer and its successor can't take it over: the session ended meanwhile, the file was past the index's bound, or one of the two releases keeps no buffers ([Daemon restart and upgrade](file-frontend-ops.md#daemon-restart-and-upgrade)). The program goes on running, where on a local filesystem it would have died with the kernel. The daemon drops the data, which a recall would otherwise wait on for ever, as CephFS's client does when a pool fills. A [block volume](block-and-snapshots.md#block-frontend) holds its writes instead.

The rules, for the node that lost the writes:

1. The first `fsync` of the file, or write that syncs, fails, whichever program calls it.
2. Until then reads of the file fail with `EIO`, and so does its size where a program asks through a handle.
3. That `fsync` ends it for its own handle and for handles opened later. Each other handle that was open fails until its own `fsync` has.

`ENOSPC` stands for `EIO` where space was the cause. No other system tells programs that outlived the loss this way ([lost unflushed writes study](../../studies/lost-unflushed-writes/README.md#what-carries-over)).

## Who is told

- **Each handle open at the loss** fails once, at its next `fsync` or `close` (the kernel's `FUSE_FLUSH`). One told at `fsync` is not told again at `close`: `errseq_t`'s rule for local filesystems, extended to `close` as NFS does. A handle holds one error, the latest: one that owes a crash's `EIO` reports `ENOSPC` once a flush of the file is refused for space. A successor that adopts a handle with lost writes reports `EIO`, whatever was pending.
- **A `close` does not count as the report.** Programs ignore its error, and every copy of a descriptor sends a `FUSE_FLUSH` when it closes, one a forked child's exit closes too. So the handle fails its next `fsync` as well, and its reads until then; `nfs_file_flush` leaves the error unseen in the same way.
- **The loss belongs to the file until an `fsync` fails with it.** The program that syncs a file need not be the one that wrote it: PostgreSQL's checkpointer opens a table's file anew, calls `fsync`, and once that returns 0 recycles the log that could repair the page (issue #494). So a handle opened after the loss, read-only or not, fails its next `fsync` too. That is Linux's rule for an error nobody has seen (`errseq_sample`).
- **A later handle's `close` does not fail,** as on ext4 and unlike NFS: a `cp` run again after a failed one succeeds.
- **Writes to a file freed under the daemon count as lost** (issue #504). A file with no name left is freed once its last opener's session is fenced, which the daemon may learn first from a commit that finds the file gone: each open handle then hears `EIO`, or nothing if every write was committed. After a restart that names the loss anew only if writes the handles have not been told of went with it. Rejected: `ESTALE`, which the Linux NFS client gives here (`nfs_error_is_fatal`, `nfs_mapping_set_error`), since fsync(2) does not list it and a program would see two errors for one fence.
- **A write through `O_SYNC` or `O_DSYNC` is told by the `FSYNC` the kernel ends it with,** or, where none follows, by the `WRITE` itself: through a direct handle, or by asynchronous `O_DIRECT` ([Modification time](file-frontend.md#modification-time)). That `WRITE` stores and commits its bytes and then fails with the loss, once, as ext4 reports it to such a write (`iomap_dio_complete`), so a program that never calls `fsync` hears too. Its own bytes are never buffered, so what it loses itself fails it and is owed to no later call.
- **Through a direct handle such a `WRITE` may fail twice.** The kernel sends the `WRITE`s of a call one by one there, and drops the error of one that follows others: the call returns the bytes before it (`fuse_direct_io`). So for a loss that came while the handle was open, a first `WRITE`'s error counts as a `close`'s does, not as the report, and the next sync through the handle fails too. A loss from before the open meets the first `WRITE` of the handle, whose error the program always gets.

### What keeps a loss, and what ends it

A crash, a new session and the kernel's forgetting the inode keep a loss. The unmount ends it, as do:

- **A cut of the file to 0 bytes on the node,** an `O_TRUNC` open of an empty file too: the lost bytes are in the file no more, so reads go on through every handle, and one still to be told fails once, at its next `fsync` or `close`. One that may be the kernel's own, after a [failed direct write](failed-direct-writes.md#a-caller-that-cant-be-told), ends nothing: its caller can't be told, and its handle is `O_DIRECT`, opened for direct I/O, or from before a restart, which forgets the flag.
- **The removal of its last name there,** once the last handle open on it is closed and no open is under way; such a handle can still read the file. A call that found another file under the name and went again ends the loss of the file it removed, not of the first. Whether the name was the last is read from the attributes the transaction checked, as the node's own can be from before another node's link. A removal answered from its replay record does not say which file it took, so the daemon then reads the attributes of each file with a loss.
- **The removal of its last name on another node,** once the daemon finds out. It reads the attributes of the files `status` names for a loss every 30 s, and stops naming one that has no name left, as nobody can sync it. A file nobody reads is not looked at.

A write does not end it, even one over the lost range: after a crash nobody knows which range that was.

The handoff state carries the losses past the part an older release reads, so a rollback adopts the mount and forgets them. It names the handles still to be told, and the files whose loss every handle heard of or is to hear of, so a restart fails those handles alone and counts no loss again, however many restarts follow. A rollback forgets the second too, and can report one loss twice.

The node keeps the losses of 65,536 files, as one of a file removed on another node that nobody reads here waits for ever. Past that it lets go of the oldest, which no `fsync` then reports; the daemon logs how many, and `explain mount` counts them.

## What reads return

Every read of the file on the node fails until the report, through a handle opened since too, and a copy's from it. The stored bytes are from before an acknowledged write, and a program that changes them and writes them back makes the loss permanent. PostgreSQL would: a backend loads the old page and logs it whole at its next change (`full_page_writes`), and a recovery that replays that log drops the committed row, though a checkpoint's `fsync` failed in between. With the first rule alone, 6 of 10 PostgreSQL rounds under daemon kills lost committed rows with no error. Linux serves such bytes too, but only once it evicts the page whose writeback failed; here a daemon's death takes every buffered page at once.

An `fsync` under way as the session ends fails and counts as the report.

**The report ends it for its own handle and later ones only.** PostgreSQL's checkpointer panics at the error, and until that has stopped the other backends one of them could still read the old page and log it. A backend that first opens the file in those milliseconds still can: closing that would need a delay after every report, which recovery, reading right after its own `fsync` of every file, would pay too.

**This holds on every mount, with no setting.** A silent loss is worse than an error one command ends. A buffer that outlives the daemon ([What a crash keeps](kept-buffers.md#what-a-crash-keeps)) leaves them little to do beyond a session's end and a refused flush.

### What programs get

| Program | After a loss that caught its file unsynced |
| --- | --- |
| PostgreSQL | Transactions on the file fail; its next checkpoint's `fsync`, or a restart, reports the loss and it recovers from its log. The checkpoint sizes a table's first 1 GiB segment before it syncs a later one, so where the first lost writes it fails before any `fsync`, with `could not seek to end of file` in the log, and only a restart ends it; an idle server makes no checkpoint at all |
| SQLite, still running | The `fsync` that covers the lost writes fails once: that of a commit, or in WAL mode with `synchronous=NORMAL` that of a later checkpoint, which SQLite may start by itself and ignore the error of. The next one succeeds, so a program that goes on can find older rows in the database |
| SQLite in WAL mode, started again | Shut: it reads its log before it would sync it. With `synchronous=NORMAL`, whose commits do not sync the log, this is the usual outcome of a crash of daemon and program together; with `FULL` it takes a crash between a write and its `fsync`. Its `-shm` file is never synced at all, so a loss there keeps the database shut in the same way |
| `cp`, `tar` | The `close` fails; run again they succeed |
| A log nobody syncs | Its writer goes on; readers get `EIO` for as long as nobody syncs it |
| A log that processes of one node append to under its lock | A record that died in the buffer leaves zeros when the next process's append was already placed behind it: the kernel sends that append again, and the next daemon stores it at the same offset. The lost record's writer hears `EIO`; a reader on another node sees the zeros with no error, as on NFS. A log whose readers must not meet that syncs each record before it lets go of the lock |
| A file its program repaired on another node | Reads `EIO` on this node, though every byte is good |

A SQLite that starts again would be safe with the old bytes of its log, as it checks each frame by a checksum, but the daemon cannot tell its files from PostgreSQL's.

So the operator is told what ends it. The daemon logs the file at the first read that fails, and `status` (`mount_unreadable`) and `explain mount` name it for 10 minutes after the last one, each with the command: `sync -d` on the file. That opens it read-only and fails with the loss, which is the report. Without `-d` the `sync` of Ubuntu 26.04 (uutils 0.10) syncs no single file and prints nothing. While a mount has such a file, `status`'s headline does not say that data is safe.

## What size the file shows

**After a crash or a new session, the size fails where a program asks through a handle:** `lseek` to the end, to data or to a hole, and a `read` past the end the kernel holds. A crash can take the writes that extended the file, and the size from before them has no mark on it. PostgreSQL asks `lseek(SEEK_END)` where to add a block, starts it over the one that held committed rows, and logs it as new, so recovery empties it. For such a file every attribute answer has a cache time of 0, as the kernel would else take the size from it unasked.

- **`fstat` and `stat` still give the older size, with no error.** The kernel sends their `GETATTR` with no handle (`fuse_getattr`, 6.18), the same request as an open's permission check (`fuse_perm_getattr`), which must succeed for an `fsync` to report the loss. So `ls -l` and `sync -d` work, and a program that sizes a file by `fstat` and adds to it, as SQLite does, is not protected. A crash whose bytes and size [outlive the daemon](kept-buffers.md#what-a-crash-keeps) has no such file. An `mmap` past that size gets `SIGBUS`; `copy_file_range` and `splice` stop at it with no error.
- **It fails also where only bytes inside the committed size were lost,** as the handoff state does not tell the two apart. Open: one bit, set when a file first holds a write past that size, would, and PostgreSQL would then pass a full 1 GiB segment and recover by itself. The bit wrongly unset loses rows with no error, where today's error ends with a restart.
- **A program that extends the file goes on.** At an offset it knew from before the crash, its write leaves the lost range as a hole, which reads as zeros once the loss is reported. An `O_APPEND` write asks for no size: once any `open`, `stat` or `fstat` of the file, by any program, brought the kernel the older one, the next append lands on the lost range, through a handle from before the loss too ([size rule runs](../../spikes/kept-buffers/README.md)). Failing the `WRITE` instead would stop every logger that never syncs.

**Once reported, the size is the one the daemon still knows:**

- **After a refused flush,** the end of the writes that landed or are still on their way, as XFS shows it, whether or not a handle is left to tell. Another node hears of no loss, so it must not read zeros where the lost bytes would be, and the next holder of a lock appends behind stored bytes. A later write past the lost range leaves it as a hole. The `mtime` moves all the same. A successor whose flush is refused shows the committed size, as [its state does not say what landed](kept-buffers.md#the-memory).
- **After a crash, a new session, or a lock release whose commit failed,** the committed size, as the Linux NFS client takes the server's once a write fails. The successor never had the other one, the old handles fail every call, and once the lock let go the next holder may append at the committed size ([Locks](cache-coherence.md#locks)). Until the kernel's next attribute fetch it serves the lost bytes it still holds in its pages.

## What the rules leave open

The [loss model](../../models/loss/loss.tla) checks the rules together: no `fsync` answers 0 after a loss nobody was told of, and no read, nor a size asked for through a handle, from before it is served (`FsyncHonest`, `NoStaleRead`, `NoStaleSize`). They keep a program from building on the loss (`NeverBuiltOnLoss`) that stops once its `fsync` failed, even if its other processes run on for a while, as the handles they have go on failing (`ci-stopping`). Three gaps remain:

- **A process that first opens the file after the report,** while the others stop ([above](#what-reads-return)), reads the old page (`neg-told-goes-on`). Holding the reads until nobody has the file open would not close it, as the process that was told can exit first (`neg-told-holds-until-idle`).
- **Another node is told nothing.** Where programs on two nodes hand a file over by a lock and call no `fsync`, the unlock after a crash succeeds with the write gone, and the next holder builds on the page from before it (`neg-other-node-builds`).
- **A size taken by `fstat` or by an append,** as [above](#what-size-the-file-shows).

## The kernel's page cache

The cache belongs to the inode, not the handle. A `READ` answered through one handle fills the lost range with committed bytes, which an untold handle then reads with no `READ` the daemon could fail (issue #193). So while a handle of the file on the node is untold, or is one of a session the mount left whose writes it dropped:

- **A new `OPEN` is answered with `FOPEN_DIRECT_IO`:** it reads around the cache, the committed bytes once an `fsync` reported the loss. The handoff state marks such handles, so a successor keeps them reading. A `WRITE` through one shows a new `mtime`, since a kernel before 6.6 keeps the pages it wrote past (`fuse_direct_io`), which the next cached read's attribute fetch then drops.
- **A `READ` through a cached handle fails `EIO`,** a told one's too, while a cached handle is untold. The writer that keeps the file open is the usual last. An untold direct handle holds nobody up, as it takes no page, nor does one the program has closed, whose commit may still be under way.
- **A `READ` through an untold handle fails** with its error, without taking it, a copy's included: the kernel drops its pages for every range a `copy_file_range` wrote (`__fuse_copy_file_range`).

Known gaps: the kernel refuses a shared `mmap` of a direct handle (`ENODEV`) for the whole window, and lets a private one through to the page cache (`fuse_file_mmap`), whose faults can fill the lost range again.

Two reads end short with no error, both answered by the kernel alone. One that copied cached pages before a `READ` failed returns those bytes (`filemap_read`), and the next one gets the error. After a crash or a new session, once an `fsync` through another handle reported the loss, a cached read past the committed size stops there, as NFS's does.

## What is no loss

- **The bytes of a failed `O_DIRECT` write,** which nobody was told are stored. The kernel's own truncate after one lowers the node's own size and reaches no other node ([Failed direct writes](failed-direct-writes.md#failed-direct-writes)). What another call wrote and the node lost stays lost: this truncate reports nothing and ends no loss, even one to 0 bytes. A daemon that crashes before that truncate came leaves a state that can't tell those bytes from acknowledged ones: a false error, which one `fsync` ends.
- **A want of pool memory:** a flush the chunk client cannot copy keeps its bytes in the buffer and goes again on its loop's next pass, delaying the `fsync` that waits for it.
- **A failed `write()`:** the error is not given there, as the kernel's split of a `write()` that got part way would lose it, and a program that needs its data on disk calls `fsync` or checks `close` anyway.

## Rejected

- **A write that syncs answering for its own bytes alone,** the loss left to the next `fsync`: a program that only ever writes so hears at `close`, or, through a handle opened after the loss, never.
- **Serving the stored bytes until the report,** to every handle or to those opened after the loss: a program takes them as data.
- **Failing reads of the lost range only.** After a refused flush or a session's end the node knows it, but after a crash the handoff state says only that a file had unflushed bytes.
- **Failing every read until each handle is told, past an `fsync` that reported the loss:** a writer that keeps the file open and never syncs would hold up everyone.
- **A successor that counts every adopted handle as cached:** a reader opened in the window would fail on every read after a restart until the writer is told.
- **Keeping the buffer across a crash by writing it into the handoff state:** a state write on every buffered write. An [index entry](kept-buffers.md#the-memory) beside buffers in shared memory costs 23 ns.
- **After a refused flush, keeping the size the acknowledged writes reached,** as ext4 in its default mode and the CephFS kernel client do: the writer is told, but every other node, and the next holder of the file's lock, reads zeros with no error.
- **After a crash** (issue #30), each turning the early end of file into an error or zeros:
  - Keeping the acknowledged size in the handoff state. It moves with every extending `WRITE`, so every sequential writer would pay a state write per `write()`. Nor would the read fail on today's kernels, which keep the pages a write-through `WRITE` filled and serve them within that size; only a page drop the loop cannot write (`inval_inode` with pages, [issue #21](cache-coherence.md#the-kernel-rules)) or an attribute answer the kernel may discard ([Old handles](old-handles.md#what-step-4-leaves-open)) would end them.
  - Failing every attribute request for such a file: no open would pass its permission check, so nothing could report the loss.
  - Keeping the acknowledged size until the file's last close and reading the lost range as zeros, as JuiceFS does: the cost of the first, for handles that will be told anyway.
