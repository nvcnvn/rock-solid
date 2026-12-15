# Acknowledged, then lost

A program calls `write()`, the call returns, and the bytes are gone a moment later: the machine
crashed, the disk filled before they reached it, or the client lost its right to write. This post is
about what happens next. What size does the file have now? What does a `read()` of the lost bytes
return? Who is told, and when? It is the newcomer's version of the
[lost unflushed writes study](../studies/lost-unflushed-writes/README.md), which read how Linux's
local filesystems, NFS, CephFS, Lustre, GlusterFS, JuiceFS and SMB answer, and of the decision
rock-solid took from it ([Errors after acknowledgment](../docs/design/file-frontend.md#errors-after-acknowledgment),
issue #30). It assumes [post 09](09-rwx-filesystem-and-cache-coherence.md) (the FUSE client) and no
kernel code; [post 15](15-three-windows-in-the-page-cache.md) explains the page cache in more depth.

> **In plain words.** `write()` returning does not mean the bytes are safe; it means someone is
> holding them for you. If that someone loses them, no file system on earth keeps the promise
> that a read returns what you wrote. They differ in how they break it: some keep showing the
> new bytes for a while, some shrink the file back at once, some fill the gap with zeros, some
> make reads fail. All of them tell the program at `fsync`, most at `close` too. rock-solid keeps
> the size it still knows: after a full disk the file keeps its size and the lost bytes read as
> zeros, as on ext4; after a daemon crash it shows the size storage holds, as NFS does. It fails the
> reads that reach it, and tells every open file at its next `fsync` or `close`.

## What "acknowledged then lost" means

A `write()` is **acknowledged** when the call returns success. On almost every file system that
moment comes long before the bytes are on a disk. They sit in a cache: the kernel's **page cache**
for a local disk or NFS, the client's memory for CephFS or JuiceFS, the daemon's **write-back
buffer** for rock-solid. Writing them to storage later is called **writeback**. `fsync()` is the call
that says "make everything I wrote durable now, and tell me if you can't".

Here is a concrete case, with numbers adapted from one of rock-solid's simulated runs. A file holds
4,096 bytes on storage. A process appends 7,776 bytes:

| Moment | What the process did | What the kernel shows | What storage holds |
| --- | --- | --- | --- |
| t0 | opened the file | size 4,096 | 4,096 bytes |
| t1 | `write()` 7,776 bytes at 4,096, returned 7,776 | size 11,872 | 4,096 bytes; the rest in a cache |
| t2 | (writeback fails: disk full, crash, lease lost) | ? | 4,096 bytes |
| t3 | `read()` 7,480 bytes at 4,024 | ? | 4,096 bytes |
| t4 | `fsync()` or `close()` | ? | 4,096 bytes |

Every question in this post is a "?" in that table.

Why not make `write()` wait for the disk, so there is nothing to lose?

1. Because a disk write costs tens of microseconds on fast flash and milliseconds on a disk or across
   a network, where copying into memory costs well under one.
2. Why does that matter if programs write rarely? They don't: a log line, a compiler's object file
   or a database page is a small write, and most programs make thousands of them.
3. Why not batch them in the program? Many do (`stdio` buffers, databases group commits), but
   the kernel can batch across every program and pick the order the disk likes, which no one program
   can.
4. Why is it safe to answer early? Because POSIX makes `fsync` the only promise of durability;
   a program that needs its bytes on disk asks for it, and pays for it then.
5. Why don't all programs ask? Because most data can be rebuilt (a build output, a cache, a
   temporary file), and paying a disk round trip for each would make everything slow to protect
   what nobody misses.

So the gap between "acknowledged" and "durable" is deliberate, and every system has to decide what
the file looks like when something falls into it.

## How Linux tells a program

### Writeback marks the page clean first

The page cache keeps a file's data in 4 KiB pages. Each page carries flags; two matter here:
**uptodate** (the page holds the file's bytes and can serve a read) and **dirty** (the page holds
bytes not yet on disk). After the write at t1 the cache of our file looks like this:

| Page | Offsets | Uptodate | Dirty |
| --- | --- | --- | --- |
| 0 | 0–4,095 | yes | no |
| 1 | 4,096–8,191 | yes | yes |
| 2 | 8,192–11,871 | yes | yes |

Writeback picks the dirty pages, **clears the dirty bit**, and sends them to the disk. If the disk
answers with an error, ext4, XFS and Btrfs do **not** set the bit back. ext4 and XFS only record the
error on the file (`mapping_set_error`). The page stays uptodate and is now clean, so a read keeps
returning the new bytes from memory, until memory pressure evicts the page; after that a read goes to
the disk and gets the old bytes, or zeros. Rebello et al. measured this on all three ("all three file
systems mark pages clean after fsync fails") and found the reason in the code: the filesystems clear
the dirty bit before submitting "and do not set the dirty bit in case of failure in order to avoid
memory leaks". ext4's own reason is "users removing USB sticks while still in use": a page that can
never be written must still be droppable.

Btrfs goes the other way: it puts the old contents back at once, so a read never sees the failed write
"as a temporary state". It does not put back the file offset, though, so the next append leaves a hole.

### `errseq_t`: one counter, a mark per open file

The kernel has to tell someone. It does not know which program dirtied which page, only which file
the page belongs to. Since Linux 4.13 each file keeps an **`errseq_t`**: one 32-bit word holding the
last error, a counter, and a "seen" flag. A new error stores its errno, and moves the counter on only
if someone has seen the word since the last error, so errors nobody has looked at yet cost nothing.
Every **open file description** (what `open()` creates; `dup()` and `fork()` share it) takes a sample
of that word when it is opened. At `fsync`, the kernel compares the description's sample with the
file's word: if the word changed (a new errno or a moved counter), there is an error this description
has not been told, `fsync` returns it, the word is marked seen, and the description's sample becomes
the word, so the same error is reported to it only once.

| Event | File's `errseq_t` | A's sample | B's sample | `fsync` returns |
| --- | --- | --- | --- | --- |
| A and B open the file | counter 0, no error | counter 0, no error | counter 0, no error | |
| writeback fails with `EIO` | counter 0, `EIO`, unseen | counter 0, no error | counter 0, no error | |
| A calls `fsync` | counter 0, `EIO`, seen | counter 0, `EIO`, seen | counter 0, no error | A gets `EIO` |
| A calls `fsync` again | unchanged | unchanged | counter 0, no error | A gets 0 |
| B calls `fsync` | unchanged | counter 0, `EIO`, seen | counter 0, `EIO`, seen | B gets `EIO` |
| writeback fails again | counter 1, `EIO`, unseen | counter 0, `EIO`, seen | counter 0, `EIO`, seen | |
| C opens the file now | counter 1, `EIO`, unseen | | | C's sample is "no error", so C's `fsync` reports it too |

The kernel documentation says it plainly: errors go "to fsync on all file descriptions that were open
at the time that the error occurred ... even if there were no writes on that file descriptor at all".
A description opened after the error still sees it if nobody has seen it yet. Why report to
descriptions that never wrote?

1. Because the kernel cannot tell which description dirtied a page: pages belong to the file, not to
   whoever wrote them.
2. Why not record the writer on each page? Because that is memory on every cached page of every file,
   for an event that almost never happens.
3. Why not report only to the first who asks, which is simpler? Lustre does, and then a second
   writer's `fsync` succeeds over data that was lost.
4. Why is a false alarm acceptable? Because a database often writes through one descriptor and calls
   `fsync` through another; missing the real writer would lose data silently, while telling an extra
   reader costs at most a retry.
5. Why once per description, not forever? Because a program that handled the error must be able to
   carry on: a description that keeps failing could never be used again.

### fsyncgate

In March 2018 Craig Ringer reported to PostgreSQL's developers that their recovery plan rested on a
wrong assumption ([LWN, "PostgreSQL's fsync() surprise"](https://lwn.net/Articles/752063/)): after a
failed `fsync`, PostgreSQL called `fsync` again at its next checkpoint, expecting the kernel to retry
the write. On Linux the second call returned success. The pages had been marked clean when writeback
failed, so there was nothing left to write and no error left to report, and the data was simply gone.
The episode became known as *fsyncgate*; Rebello et al.'s paper, *Can Applications Recover from fsync
Failures?*, later measured the behaviour across ext4, XFS and Btrfs and the applications on top. The
kernel side, `errseq_t`, had come in 2017; the lesson applications took is the one above: the error is
reported once per open file, and after it the program must assume the data since its last successful
`fsync` is lost and rewrite it from its own copy. PostgreSQL now stops with a `PANIC` on a failed
`fsync` and recovers from its write-ahead log at restart, a change made for PostgreSQL 12 and
backpatched to 9.4 through 11 ([PostgreSQL wiki, Fsync Errors](https://wiki.postgresql.org/wiki/Fsync_Errors);
the [`data_sync_retry`](https://www.postgresql.org/docs/current/runtime-config-error-handling.html) setting).

### `close()`

`close()` reports a late error only if the file system has a `->flush` hook that does. ext4 and XFS have
none, so on a local disk `close()` never reports a writeback error. NFS, `ceph-fuse`, Lustre, GlusterFS,
JuiceFS and the Linux SMB client do, and so does FUSE: every `close()` sends `FUSE_FLUSH` to the daemon
and returns its answer. A program that exits without checking `close()` loses that report.

## Why the size goes back, or stays with zeros

A file has two sizes once writes are cached: the size the writes reached, which `stat` shows, and the
size storage holds. On ext4 they are `i_size` (in memory) and `i_disksize` (journaled); while the file
is in memory neither ext4 nor XFS ever lowers `i_size`, so `stat` keeps showing 11,872 in our example and
the pages serve the new bytes. They part ways on the size they put on disk:

- **XFS** raises its on-disk size only when a write completed without error. After a crash, or once
  memory drops the inode, `stat` shows 4,096: the size goes back.
- **ext4**, in its default mode, picks blocks for the new bytes and marks them *unwritten* (allocated,
  but read as zeros until the data lands), raises `i_disksize` as it submits the write, and converts the
  blocks to written only when the write completes. A failed write leaves them unwritten. So the size
  on disk is 11,872, and the lost range reads as zeros: the size stays.
- **The CephFS kernel client** reports its size to the metadata server with each *cap flush* (the
  message that hands back cached permissions and their state), whatever happened to the data, so it
  ends the same way as ext4: the size stays and the lost range reads as zeros.

Network file systems where the server owns the size go the XFS way. The Linux NFS client takes the
server's size on every attribute reply unless its own writes are still in flight (`nfs_update_inode`:
take the new size only `if (!nfs_have_writebacks(inode) || new_isize > cur_isize)`). A failed `WRITE`
or `COMMIT` drops the cached pages and marks the size stale, so the next access fetches 4,096 and reads
stop there: a short read, no error.

Why do systems accept either a size that goes back or zeros, but never keep the writer's bytes?

1. Because the writer's bytes are gone: they were only in a cache that failed, crashed or was dropped,
   so what is left to show is what storage holds, either cut at its end or with a gap in it.
2. Why not keep the bytes in memory until they can be written? NFS does retry while its client lives,
   and GlusterFS can; but a disk that is full or gone may never take them, and memory holding them can
   never be freed ("users removing USB sticks").
3. Why is a short file acceptable? Because it is not wrong data: the file really does end at 4,096 on
   storage, as every other machine sees it.
4. Why are zeros acceptable? Because the size is the one the writer reached, so appends and offsets
   stay where the writer put them, and the gap is a hole, which a file may have anyway; the writer is
   told at `fsync` or `close` that its bytes did not make it.
5. Why is neither a silent loss? Because in both the program that asked for durability, at `fsync` or
   `close`, gets the error, which is where POSIX says it should look; a program that never asks has
   promised itself nothing.

## What other systems do

The study's summary is that no system keeps POSIX's read-after-write promise after a loss, and they
fall into a few camps:

| System | Size afterwards, on the writing machine | A read of the lost range | Who is told, and when |
| --- | --- | --- | --- |
| ext4, XFS | Stays at the writer's size while the file is in memory; on disk ext4 keeps it, XFS goes back | The new bytes until the page is evicted, then zeros (ext4) or nothing past the old end (XFS) | Every open description, once, at `fsync`; not at `close` |
| Linux NFS client | The server's, at the next attribute fetch | What the server holds: short or old bytes, no error | Open descriptions, at `fsync` and at `close` |
| CephFS kernel client | Never lowered except by a truncate; after an eviction the MDS's, found by probing the data objects | After a reconnect, `EBADF` on every handle opened for writing before it | `fsync` only (no `close` hook) |
| GlusterFS write-behind | `stat` waits behind earlier writes, so it shows what the bricks hold | A read or `stat` overlapping a failed write fails with its error | The next `close` or `fsync` |
| JuiceFS | The larger of the committed and the writer's length, until the last close on that client | The lost range reads as zeros | Every later `write`, `close`, `fsync`, until the last close |

A few details worth knowing:

- **NFS** never loses a write to a server crash: the client keeps unstable writes until a `COMMIT`
  returns the same *write verifier*, and a changed verifier means the server restarted, so the client
  sends them again. What it loses is a write the server refused, or anything held by a client that
  crashed. Its only data promise is close-to-open: what one client wrote before `close` is what the
  next `open` elsewhere sees.
- **CephFS** clients write data straight to the storage daemons and report the size to the metadata
  server. When a client is evicted with buffered data, "any un-flushed data will be lost", and the
  metadata server rebuilds the size by probing the file's objects for the highest byte written.
- **GlusterFS** calls the writes it acknowledged before the servers did its "liability", and makes a
  read that overlaps one wait for it; if it failed, the read fails too.
- **JuiceFS** keeps the error on the file's writer and returns it from every later call until the last
  handle closes, so a program that keeps the file open cannot get back to a working state without
  closing it.

## What rock-solid's kernel side can do

rock-solid is a FUSE file system: the kernel's page cache sits in front of a daemon, and the daemon's
write-back buffer holds acknowledged writes. Two facts shape what it can promise.

**The kernel cuts reads at the size it holds.** A cached `read()` copies from uptodate pages and stops
at the file's size in the kernel (`filemap_read`); a read past that size never becomes a `READ`
request, so the daemon cannot fail it or fill it. The kernel takes that size from each attribute answer
the daemon gives (rock-solid never turns on FUSE's `writeback_cache`, which would let the kernel keep
its own). So the size the daemon answers decides where every read on that machine ends.

**A read that copied some pages hides the error.** If a `read()` copies page 0 from the cache and then
needs a `READ` for page 1, and that `READ` fails, the call returns the bytes it already copied with no
error, as on every Linux filesystem whose cached reads go through `filemap_read`; the next `read()` from
there sends the `READ` again and gets the error. In our example, with page 1 evicted from the cache: a
read of 7,480 bytes at 4,024 returns 72 bytes (4,024 to 4,096) and success.
rock-solid's simulated kernel models exactly this, and its seeded runs hit it.

**And unlike every system above, the programs survive a crash.** When a kernel NFS or CephFS client
crashes, the machine and its programs go with it; when `ceph-fuse` or JuiceFS crashes, the mount fails
every call. When rock-solid's daemon crashes, a successor takes over the same mount and the same open
files ([post 09](09-rwx-filesystem-and-cache-coherence.md)), so the programs that wrote are still there,
reading.

## What rock-solid promises now

- **The size is the one the daemon still knows.** After the disk refused a flush, the daemon still
  knows how far the acknowledged writes reached; it keeps showing that size, and the file's next
  `fsync` or `close` commits it, the lost bytes reading as zeros on every machine, as on ext4 and
  CephFS. After a crash the successor never knew that size, and after a new session the old open files
  fail every call, so the machine shows the size storage holds, as NFS does.
- **A `READ` through an open file not yet told fails** with the loss's error (`ENOSPC` for space, `EIO`
  otherwise), so the daemon never hands back the bytes from before an acknowledged write as if they
  were current.
- **Two reads can end short with no error before the report**: one that copied cached pages before a
  `READ` failed (the next read reports), and, after a crash or a new session, one that reaches past the
  committed size.
- **Every open file is told once**, at its next `fsync` or `close`, `errseq_t`'s rule extended to
  `close` as NFS does, including every open file that survived a crash.

The options turned down, in plain words:

- **Remember the writer's size across a crash**, in the state the successor takes over, so reads past
  the committed size reach the daemon and fail. That state is rewritten before each reply it guards,
  and this size moves with every write that extends a file, so every program appending to a log would
  pay one more state write per `write()`, to improve a case that needs a crash, unflushed appends and a
  reader before the next `fsync` or `close`. Worse, the kernel would keep its pages of the lost bytes
  and serve them (bytes no storage holds), as ext4 does, until something dropped them, which the
  daemon cannot force reliably today. Showing the committed size makes the kernel drop them at its next
  check of the file's attributes.
- **Fail `stat` for a file with an unreported loss.** Every process on that machine that only reads
  the file would fail too, until the last writer closes, which a long-running logger may never do.
- **Keep the writer's size across a crash until the last close and read the gap as zeros**, as
  JuiceFS does: it needs the same per-write state, to keep a size for files that will be told anyway.
- **After a full disk, raise the size only for the bytes that landed**, as XFS does, so the lost range
  is past the end instead of zeros: a change to the code for an outcome no more correct, since the
  writer is told either way and a reader then finds the file ending where the writer put bytes.

After a crash, why is an early end of file better than an error?

1. Because the error needs the daemon to see the read, and after a crash the kernel would only send
   it if the daemon claimed a size it no longer knows.
2. Why can't the successor learn the size? The lost bytes never reached storage, and no request the
   kernel sends carries the size it holds; only the dead daemon's memory had it.
3. Why not save it before every reply? That is the per-write cost above, on the path every program
   uses, for an event that needs a crash at the wrong moment.
4. Why is the cost not worth it? Because what it buys is turning a short read into an error a few
   moments before the same program gets that error from `fsync` or `close` anyway, and every other
   system tells crashed writers nothing at all.
5. Why trust programs to check `fsync` or `close`? Because that is POSIX's contract, and the programs
   whose data matters (databases, package managers, anything that renames a finished file into place)
   already do; the ones that don't would lose the same bytes on a local disk after a power cut.

## What is left

rock-solid's seeded runs check every read against the bytes written. Today their check excuses any
short read through an open file whose flush was refused since it opened, which hides the exact cases
above behind a broad excuse. The checklist item **A short read before a loss is reported is one the
kernel cut** narrows it to the reads the simulated kernel cut at a failed `READ`, which is what every
short read in 400 seeds of the takeover run turned out to be. Anything else short is a bug.
