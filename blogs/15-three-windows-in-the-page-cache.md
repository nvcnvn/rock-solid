# Three windows in the page cache

[Post 14b](14b-the-fuse-race-from-scratch.md) explained one race in Linux FUSE: a read that returns
old bytes after a write on the same machine has returned. Its fix, issue #185's, makes the kernel drop
a write's pages again once the daemon has the new bytes, if a page left the cache while the write was in
flight. This post covers three more windows of the same kind, which rock-solid's design leaves open
when several machines write one file. Two were shown on real Linux kernels with a small program and are
closed by two small kernel changes drafted for upstream; the third is rock-solid's own and stays open.
It assumes [post 09](09-rwx-filesystem-and-cache-coherence.md) (the FUSE client, cache modes) and no
kernel code.

> **In plain words.** When a second machine starts writing a file, rock-solid tells every machine
> to check the file's modification time before each read, so a machine notices the other one's
> writes and drops what it remembered. Linux skips that check when the same machine finishes a write
> at the same moment, or another reader on it checked first; and when it appends to the file, it
> remembers the appended bytes at the wrong place. A read on that machine can then return bytes the
> other machine had already replaced, or bytes the file never held at that place.

## Where the windows are

A file on rock-solid that several machines write is in the **WriteShared** mode
([post 09](09-rwx-filesystem-and-cache-coherence.md)): every new open is **direct**, meaning it bypasses
the kernel's cache, so each `read()` or `write()` on it goes to the daemon as a request of its own. A
process that opened the file *before* it became WriteShared keeps a **cached handle**: the kernel decides
at open time whether a handle uses its cache, and nothing later changes that. For those old handles the
daemon makes the kernel check before every read. The kernel asks for the file's **attributes** (what
`stat` shows: size, modification time and so on) with an **attribute request**, `GETATTR`; the daemon
answers each one with "don't keep this" (an attribute timeout of 0) and a new modification time
(`mtime`). The kernel sees the `mtime` changed and drops the cached pages, so the read fetches fresh
bytes ([step 4 of entering WriteShared](../docs/design/cache-coherence.md#entering-writeshared)).

That check is the only defence for old handles. The three windows are the ways around it:

- **W1, a discarded answer.** The kernel throws the daemon's answer away, unread, when something on the
  same machine may have overtaken it: a write to the file finishing during the request, a write past the
  end still running, or another reader's answer applied first. The read then serves the pages it holds.
- **W2, an append's copy.** An append through an old handle copies its bytes into the cache at the end
  the kernel *believes* the file has, while the daemon stores them at the real end, which another
  machine has moved.
- **W3, the daemon's hold.** rock-solid's daemon holds an old handle's attribute answer back while
  direct requests for the file are in flight on that machine, so a steady stream of them stalls the
  old handle's reads. This one is the daemon's choice, not the kernel's.

## How the kernel does it

### FUSE in one paragraph

A FUSE filesystem is an ordinary program, the **daemon**, that the kernel talks to through a device
file, `/dev/fuse`. When a process calls `read()` on a FUSE file and the kernel needs data it does not
have, it writes a `READ` request into `/dev/fuse`, a daemon thread reads it, does whatever it does (on
rock-solid, a network round trip to the machine holding the data), and writes the answer back. Other
requests used below: `WRITE`, `GETATTR` (attributes) and `LOOKUP` (find a name in a directory, which
also returns the attributes of what it found). Each request costs at least two **context switches**: the
CPU stops running the reading process and runs the daemon, then switches back, saving and restoring
each side's state. Since Linux 6.14 a daemon may take requests through shared rings with io_uring
instead of `read()`ing `/dev/fuse`, which saves system calls; the request still waits for a daemon
thread to answer it.

### The page cache

The kernel keeps file data in memory in **folios**, runs of 4 KiB pages, indexed by their offset in
the file. A page is **uptodate** when it holds the file's bytes and can serve a read without asking the
daemon. A cached read copies from uptodate pages and never reaches the daemon. A process can also
**map** a file (`mmap`): the pages then appear in its memory, and it reads them with plain loads, no
`read()` call at all. Here is a 16 KiB file with its first three pages cached:

| Page index | File offset | In the cache? | Contents |
| --- | --- | --- | --- |
| 0 | 0–4095 | yes, uptodate | the bytes as of the last read |
| 1 | 4096–8191 | yes, uptodate | the bytes as of the last read |
| 2 | 8192–12287 | yes, uptodate | the bytes as of the last read |
| 3 | 12288–16383 | no | read from the daemon on first use |

Why keep pages at all?

1. Because a FUSE read that misses the cache crosses into another process and back, where a hit is a
   copy from memory.
2. Why is the crossing slow? Because of the context switches above, and because the request and the
   data are copied through `/dev/fuse` rather than shared.
3. Why not let the daemon share memory with the kernel? Because the daemon is an ordinary, untrusted
   program; the kernel copies through a device so a buggy or hostile daemon cannot corrupt kernel
   memory. io_uring's rings shorten the path, not the trust boundary.
4. Why does that matter for a storage system? Because a read that waits for the daemon also waits for
   the daemon's own I/O, here a network round trip to the machine that holds the data.
5. Why is it worth the risk of staleness? Because most files are read far more often than they
   change, and a cache that is dropped at the right moment is correct; the work is all in finding that
   moment, which is what this post is about.

### Attributes and `auto_inval_data`

Each cached file also has attributes: its size (`i_size`), `mtime` and the rest, with a time until
which the kernel trusts them. With the `auto_inval_data` option, a cached `read()` first sends a
`GETATTR` when the attributes have expired or a local change has marked the size stale, and if the
answer's size or `mtime` differs from what the kernel holds, it drops every cached page of the file
(`fuse_change_attributes_i` in `fs/fuse/inode.c`). With a timeout of 0, the attributes are expired at
every read.

| Before the `GETATTR` | The daemon's answer | After |
| --- | --- | --- |
| `i_size` 16384, `mtime` 1000000000.000000041, pages 0–2 cached | size 16384, `mtime` 1000000000.000000042 | `mtime` …042, pages 0–2 dropped |

Why drop every page when only one changed?

1. Because the `mtime` says only *that* the file changed, not *where*.
2. Why doesn't the protocol say where? Because the check came late and small: FUSE entered Linux in
   2005, and `auto_inval_data` was added in 2012 (commit eed2179efe1a, "fuse: invalidate inode mapping
   if mtime changes") as an option that reuses the attributes the kernel already fetched.
3. Why is a whole-file drop affordable? Because pages are cheap to read back, and the option is meant
   for files that change rarely.
4. Why compare `mtime` and not ask the daemon "did it change"? Because the attributes come back anyway
   for the size check, so the `mtime` is free.
5. Why is that enough for rock-solid's old handles? Because rock-solid's daemon reports a new `mtime`
   at every answer for a WriteShared file, so every applied answer drops the pages; this post is about
   the answers the kernel does not apply.

### Two locks

Two locks appear below, and they are different things. The **inode lock** is a sleeping lock a writer
holds for its whole `write()` call, so two writes to one file run one after the other. **`fi->lock`** is
a spin lock, held for a few instructions while the kernel reads or changes the file's attributes; nothing
may sleep under it, so a page drop, which can wait, always runs after it is released.

### `attr_version`: why an answer is thrown away

The kernel keeps a counter per mount, `fc->attr_version`, and a copy per file, `fi->attr_version`,
set from the counter whenever the file's attributes may have changed locally. A `GETATTR` notes the
counter when it is sent; when its answer comes back, the kernel compares under `fi->lock` and discards the
answer, unread, if the file's copy has moved past that note. Many events move it; the two that matter
most here are a write to the file completing (`fuse_write_update_attr`) and any attribute answer for the
file being applied (`fuse_change_attributes_common`). Others are a short read that finds the file
shorter, an unlink, an open that truncates, and the daemon telling the kernel to forget the
attributes. A worked example, with one reader and one local writer:

| Step | Event | `fc->attr_version` | file's `fi->attr_version` | Effect |
| --- | --- | --- | --- | --- |
| 1 | the reader sends `GETATTR`, noting 41 | 41 | 37 | |
| 2 | another machine's write lands; the daemon will report `mtime` …042 | 41 | 37 | |
| 3 | a local write to page 3 completes | 42 | 42 | |
| 4 | the `GETATTR` answer arrives: size 16384, `mtime` …042 | 42 | 42 | 42 > 41: **discarded**, pages 0–2 kept |
| 5 | the reader copies page 1 from the cache | | | **stale**: the other machine's write is not there |

Why throw away the whole answer?

1. Because the answer may describe the file as it was *before* the local change. A size fetched
   before a local write past the end would shrink the file back if applied.
2. Why not compare the answer's size with the kernel's and keep the larger? Because a local truncate
   makes the file smaller on purpose; the kernel cannot tell an old answer from a new truncate by the
   numbers alone.
3. Why a counter rather than a timestamp? Because answers and local changes race on several CPUs at
   once, and one counter incremented atomically orders them without a lock held across the request.
4. Why one counter for the whole mount, not one per file? Because a `LOOKUP` notes the counter before
   it knows which file it will find (`fuse_lookup_name`); one counter for the mount gives it something
   to note that every file's copy can be compared with.
5. Why count an *applied answer* as a change? Because an answer applied after a newer one would put
   older values back; counting it makes every answer sent before it lose. Two readers fetching at once
   therefore discard each other's answers, a W1 trigger with no writer at all.

### `FUSE_I_SIZE_UNSTABLE`

Some operations change a file's size in several steps: a write past the end, a truncate (cutting
the file to a given length), an `fallocate` that reserves space past the end (without its
`KEEP_SIZE` flag), and a `copy_file_range` (a copy between two files done by the filesystem) that
extends its target. While one runs, the kernel sets a flag on the file, `FUSE_I_SIZE_UNSTABLE`, and
discards *every* attribute answer that arrives meanwhile, whenever it was sent.

| Step | Event | flag | `i_size` | Effect |
| --- | --- | --- | --- | --- |
| 1 | a 1 MiB write at offset 16384 starts, holding the inode lock | set | 16384 | |
| 2 | its first 128 KiB `WRITE` reaches the daemon | set | 16384 | the daemon's size is now 147456 |
| 3 | a reader's `GETATTR` answer arrives: size 147456, new `mtime` | set | 16384 | **discarded** |
| 4 | the reader copies page 1 from the cache | set | 16384 | stale if another machine changed page 1 |
| 5 | the last `WRITE` is answered | cleared | 1064960 | the writer sets the size itself |

1. Why? Because the daemon sees the size grow one request at a time: a 1 MiB write is several `WRITE`
   requests, and an answer between two of them reports a size in the middle.
2. Why not let the answer through and fix the size afterwards? Because a smaller size applied would cut
   the file below bytes the write just added and drop their pages (`truncate_pagecache`), so a read
   before the fix-up would return a short file.
3. Why not make the reader wait for the write instead? Because the answer is applied in the reader's
   own thread, which holds `fi->lock` but not the writer's inode lock; one bit test discards the answer
   without any waiting.
4. Why is the flag safe for the writer? Because the writer holds the inode lock throughout and sets
   the final size itself (`fuse_write_update_attr`).
5. Why does this matter here? Because a reader on another process gets no fresh attributes at all for
   as long as such writes keep coming.

### Direct I/O

A direct handle (opened with `O_DIRECT`, or one the daemon answered with `direct_io`) skips the cache:
each `read()` or `write()` becomes its own `READ` or `WRITE`. A completed **direct write** still moves
`attr_version` (`fuse_direct_write_iter` calls `fuse_write_update_attr`); a direct read does not.

| Step | Event | `fi->attr_version` | Effect on the old handle's answer |
| --- | --- | --- | --- |
| 1 | the old handle's reader sends `GETATTR`, noting 41 | 37 | |
| 2 | a direct `pread()` on the same machine completes | 37 | none |
| 3 | a direct `pwrite()` on the same machine completes | 42 | |
| 4 | the `GETATTR` answer arrives | 42 | 42 > 41: **discarded** |

1. Why does a direct write move it? Because the write changes the file's size and `mtime` on the
   daemon's side, so an answer composed before it can carry the old size.
2. Why would an old size hurt? Because applying a size below the new end makes the kernel cut
   `i_size` and drop the pages past it, and a read would stop short of bytes the write just returned.
3. Why does a direct read not move it? Because a read changes nothing the attributes describe, so an
   answer sent before it is as good as one sent after.
4. Why say so at all? Because for years an asynchronous direct read moved it anyway, and a mount with
   `auto_inval_data` and the writeback cache then discarded every answer and fetched attributes in a
   loop; a 2026 fix, "fuse: don't bump attr_version for async direct read completion", stopped it.
5. Why does this matter for rock-solid? Because every new open of a WriteShared file is direct, so on a
   machine that also has an old cached handle, each direct write by another process there can discard
   that handle's answer: W1 again.

### An append's copy

Without the writeback cache, FUSE runs in **write-through mode**: a cached `write()` copies the bytes
into the page cache *and* sends them to the daemon before returning, so the cache never holds bytes the
daemon lacks. An `O_APPEND` write in this mode takes its offset from the size the kernel holds
(`generic_write_checks`), copies the bytes into the pages at that offset, then sends the `WRITE` with
that offset (`fuse_perform_write`). After the answer it raises the size to the end of what it wrote.

1. Why the kernel's size? Because `O_APPEND` means "at the end", and the kernel's size is the end it
   knows without asking.
2. Why not ask the daemon first? Because a `GETATTR` per append doubles the round trips; with valid
   attributes the daemon has promised the size anyway.
3. Why copy into the cache before sending? Because the bytes then serve the next read at once, and the
   kernel needs them in pages to hand them to the daemon.
4. Why can the daemon store them elsewhere? Because the daemon knows the real end: on rock-solid,
   another machine may have appended since, and the daemon appends at the end it reads from the owner,
   ignoring the offset; libfuse's example `passthrough` daemon does the same, as it opens its **backing
   file** (the ordinary file on the daemon's own disk that holds the data) with the caller's `O_APPEND`.
5. Why does nobody notice? Because the write succeeds and returns its length; only the cache is wrong,
   and only on the writing machine.

| | Offset 4096–4159 holds |
| --- | --- |
| The file, after machine B appended 64 bytes and then this machine appended 64 | B's record |
| This machine's cache, whose size said 4096 | this machine's record |

## The windows, measured

The test program (`fuse-ws4.c` in [the spike](../spikes/fuse-step4-windows/README.md)) runs on libfuse's
example `passthrough` daemon, which answers with an attribute timeout of 0, changed in a few lines to
report a new `mtime` at every answer, as rock-solid's daemon does. A thread writes the backing file
directly, standing in for another machine. Readers read through a cached handle opened at the start; a
read is stale if it returns bytes older than a write that finished before the read began. One 30-second
run per case on Linux 7.4-rc7, in an 8-CPU arm64 VM:

| Case | Window | Stale reads, stock kernel | With the fixes |
| --- | --- | --- | --- |
| one reader, no local writer (control) | | 0 of 477k | 0 of 457k |
| four readers on one handle, no local writer | W1 | 12k of 1.25M | 0 of 691k |
| a local cached write to other pages | W1 | 108k of 507k | 0 of 378k |
| a local write past the end, truncated back now and then | W1 | 766k of 861k | 0 of 373k |
| a local direct-write stream | W1 | 103k of 504k | 0 of 380k |
| a local direct-read stream | (control) | 0 of 397k | 0 of 429k |
| appends from both, reads through a mapping | W2 | 6.85M of 12.6M | 0 of 292k |

Linux 6.12 gives the same picture, and the #185 fix alone leaves every row but the two controls stale.
On 6.12 the daemon's new `mtime` per answer is not optional: `passthrough`'s own `mtime` comes from the
backing file, which 6.12 stamps with a coarse clock, so even the control reads stale there. The stale
appended bytes were this machine's records at offsets where the file held the other machine's. W3 does
not appear: `passthrough` answers at once, so there is no hold to measure.

## The fixes

Each fix is one **hunk**, a single block of changed lines in a patch, and both sit beside the #185
fix, written to be sent after it as two more patches for the FUSE maintainers.

**W1: a discarded answer still drops the pages.** When the kernel discards an answer that carries no
attribute timeout, it still compares the size and `mtime` with its own and drops the pages if they
differ; it still applies none of the values (`fuse_change_attributes_i`).

1. Why compare an answer it doesn't trust? Because a size or `mtime` other than the kernel's shows the
   daemon's file is not what the cache holds, whichever of the two is older. The worst case is a
   needless drop.
2. Why only with a timeout of 0? Because the drop has a price. On a filesystem that keeps attributes
   for a second, with one writer and four readers on a file, the unlimited form dropped the cache about
   four times as often and served 36% fewer reads (the spike's `fio` runs; `fio` is the standard Linux
   I/O load generator). A daemon that gives a timeout of 0 has asked for a check at every read; with it
   the fix costs about a third of the reads under that load, the drops `auto_inval_data` promised and the
   stock kernel skipped by discarding answers.
3. Why does it need the #185 fix first? Because the new drop can land while a write-through write has
   its pages unlocked and its `WRITE` in flight, which is exactly #185's window: without that fix a read
   could cache old bytes in their place.
4. Why not let the daemon drop the pages itself, with the notification FUSE has for that? Because the
   daemon sends it through `/dev/fuse`, and the drop waits for every locked page, while the kernel keeps
   pages locked across `READ`s and `WRITE`s that the same daemon must answer: a daemon that answers from
   one loop waits on itself. rock-solid's did, once ([issue #21](https://github.com/nvcnvn/rock-solid/issues/21)).
5. Why does it close the four-reader case too? Because no two of rock-solid's answers carry the same
   `mtime`, so a discarded answer always differs from what another reader applied.

**W2: an append drops what it copied.** After an append's `WRITE` is answered, if the kernel's
attributes had expired, the kernel drops the range it copied, as the #185 fix drops a range whose page
left the cache.

1. Why can readers not see those pages before the drop? Because the kernel raises the size only after
   the last `WRITE`, so the range lies past the end while it is cached.
2. Why only with expired attributes? Because a drop at every append cost 27% of small appends; within
   the timeout the daemon vouches for the size, and appends cost the same as before (medians 2.7% fewer
   appends and 10% fewer reads than stock, within stock's own run-to-run spread).
3. Why expiry and not the kernel's "size is stale" mark? Because every local write sets that mark, so
   it would drop every append's range: the 27% again.
4. Why not fetch the size before each append? Because it costs a round trip per append, and another
   machine can still append in between.
5. Why not send appends direct? Because a direct write drops the cache before and after it, every time.

The quick group of **fstests**, the filesystem test suite kernel developers run, gives the same 22
failures of 652 with and without the fixes, on libfuse's `passthrough_ll` daemon. The spike's
[README](../spikes/fuse-step4-windows/README.md) has every number and the rejected alternatives.

## What is left

- **W3, the daemon's hold.** rock-solid's daemon holds an old handle's attribute answer back while
  direct requests for the file keep arriving, so a stream of them makes an old handle's `read()` wait.
  The kernel discards answers only for direct writes, never direct reads, and with the W1 fix a discarded
  answer still drops the pages; whether the daemon can answer without waiting once kernels carry the fix
  is an [open question](../docs/design/roadmap.md#roadmap-and-open-questions).
- **Two readers at once, with a daemon that repeats an `mtime`.** With `passthrough`'s own `mtime`,
  about 300 reads in 830k stay stale with the fixes. Our reading of the code, not measured: a reader
  that applies a new `mtime` drops the pages only after it releases `fi->lock`, and a second reader
  whose answer carries the same `mtime` and is discarded meanwhile finds nothing to drop and reads the
  old page. rock-solid's answers never repeat one.
- **A discarded size.** The W1 fix drops pages but applies no size, so a read in that window stops at
  the size the machine held and misses an extension the other machine made. From reading the code,
  not measured.
- **An append's answer that renews the attributes.** The W2 fix looks at expiry after the `WRITE`.
  Once the write sets `FUSE_I_SIZE_UNSTABLE`, answers are discarded, so only one applied between the
  moment the append took its offset and the moment the flag went up (another reader's, or the one
  that clears a setuid bit) can make the attributes look fresh and skip the drop. That matters only
  with a non-zero timeout, never on rock-solid's old handles.
- **The patches themselves.** Tested on arm64 only, without lockdep (the kernel's lock-order checker),
  and fstests ran at `passthrough_ll`'s default one-second timeout, where the W1 fix's new branch never
  runs. Until the oldest kernel rock-solid supports carries both fixes, W1 and W2 stay documented limits
  of handles opened before a file became WriteShared.
