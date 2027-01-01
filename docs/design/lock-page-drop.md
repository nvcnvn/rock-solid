# The page drop of a lock's grant

A process granted a file's lock reads what every earlier holder wrote under it ([Locks](cache-coherence.md#locks)). For that the kernel drops its attributes and its pages of the file after the session took the lock's key and before the grant is answered. The first grant under a key waits for the drop; a lock of the file asked meanwhile waits behind it, and a later one under the same key needs none.

## Why the attributes alone are not enough

Dropping the attributes leaves the pages to the next read, whose attribute answer shows the new `mtime`. Linux stores that `mtime` under a lock, lets go of the lock, and only then drops the pages (`fuse_change_attributes_i`, `fs/fuse/inode.c`, 6.18). A second process that reads in between finds the attributes current, or has its own answer discarded as overtaken, and gets the old page. SQLite met it (issue #676): with a second process of the node reading the database, a writer read the change counter from before the other node's commit, trusted its own cache, and wrote over that commit. The kernel test `TestAKernelPageDropLeavesNoOldBytesToReadersAtOnce` shows the gap without our daemon's logic, and logs how often its kernel has it.

With the pages gone before any process relies on the lock, the order in which the kernel stores and drops no longer matters: a page read after the drop comes from a `READ` the daemon serves under the key.

## Who makes the drop

`inval_inode` from offset 0 waits, in the thread that writes it, for each page a `READ` or `WRITE` in hand holds locked. That rules out two writers:

- **The daemon's loop,** which has to answer those requests (issue #21).
- **A thread of the daemon,** while its mount can be adopted. The wait takes no signal, so a daemon killed in it does not finish exiting. Its supervisor starts no successor while it is there, nobody answers the `READ`, and the mount hangs for good.

So [the holder](file-frontend-ops.md#the-holder) makes the drop, on its copy of the mount's descriptor: a daemon killed meanwhile exits, its successor answers the `READ`, and the holder's wait ends (`TestADaemonKilledDuringADropExits`). The state machine asks for a drop and is told its end (`Drop`, `DropDone`); the loop serves requests meanwhile, and at most 64 drops of a mount are in the kernel at once. The daemon keeps a copy of the device for its own drops from the attach on: once the connection is gone its first descriptor is closed, and the number may be another file's.

The daemon uses a thread of its own only while no holder has the mount: it runs without one, the holder is restarting, or it is of a release that does not know the request. A daemon killed in such a drop, beside a `READ` or `WRITE` of the file in hand, can hang as above.

## What a crash leaves

A session can find a key it did not know it holds: a predecessor's, or one of its own whose request landed with the answer lost. The next grant under a found key waits for a drop, also when the state lists an owner. A listed owner was answered after a drop, but its unlock may have landed since with that answer lost, and another node written before the key was taken again; neither the list nor the key tells. An owner that does hold the lock loses pages and nothing else.

A drop asleep in the kernel keeps the mount's device open. When the daemon and the holder die together in one, or the holder had released the mount, the kernel does not end the connection: the drop waits for a `READ` nobody answers, and the `READ` for the connection's end. The mount then hangs instead of ending, until `1` is written to the connection's `abort` file under `/sys/fs/fuse/connections` ([#682](https://github.com/nvcnvn/rock-solid/issues/682)).

## An open in the gap

An open after another node's close reads that close's bytes, for programs that take no lock too. An open answered without `keep_cache` drops the pages in the opener's own call, before `open` returns (`fuse_open`, `fs/fuse/file.c`), so it needs nothing of the above. One answered with it relies on an earlier open's drop, which the daemon does not see end: another process opens in between, finds its attributes equal to that open's, and reads the page (issue #681).

So an open keeps the cache only when its attributes are those of an earlier open and a request has come through a handle opened at them, which says that `open` returned. A `RELEASE` says nothing: for `lsattr` and `file_getattr` the kernel opens and releases a handle of its own (`fs/fuse/ioctl.c`) and drops no page, where a `close` sends a `FLUSH` first. Nor does a `WRITE` of a mapped page, whose handle the kernel picks. Until then each open drops the pages itself. Opens in turn cost nothing more, as each close sends a `FLUSH`. Opens at once after a change may each drop the pages. After a daemon restart the first open drops them, as it did.

Rejected: asking the holder for a drop at such an open, as a grant does. It makes the open wait on another process's `READ`, needs the rules for a daemon that dies in it, and gives nothing the opener's own drop does not.

## An append the daemon moved

The drop leaves the kernel's size, and the kernel fetches none for a write. So an `O_APPEND` write under the lock can fill a page at a size from before another node moved the end, while the daemon [stores it at the true one](cache-coherence.md#locks). If a process without the lock read that page back after the grant, the append now lies over another node's record in it. The new `mtime` drops the page, but in the thread of whichever process's answer brought it: the lock's holder, reading meanwhile, got the page (issue #714).

So the first `GETATTR` or `STATX` after such an append waits until the kernel dropped the page, by the same way as a grant's drop. Three things go with it ([`models/appendpage`](../../models/appendpage/appendpage.tla), one negative configuration each):

- **The size goes first.** The kernel discards the answer to a request it sent before the drop, and the read would stop at the kernel's own size, short of the append. A byte stored at the stored end (`FUSE_NOTIFY_STORE`) raises it. The byte is a zero, as it lies past the size the kernel held, in a page about to go. Where the kernel's size reaches as far already nothing is stored, as the byte could fall on a program's own.
- **Every attribute request of the file waits,** not the first alone: another process's answer would bring the `mtime` and leave the page to its late thread.
- **Other answers carry no timeout until then** (a `LOOKUP`, a `SETATTR`), so that no read takes the page without asking.

`READ`s and `WRITE`s are served meanwhile, as the drop waits for the pages they hold, and none of them waits for an attribute request. The append itself waits for nothing. An append that lands where the kernel put it, as all but the first after a lock came from another node do, asks for no drop.

Rejected: making the drop before the append is answered, as the kernel can hold the append's last page locked until that answer; the size brought up at each grant instead, which costs every grant a read of the attributes and can't lower a size another node's truncate cut; and leaving the rule out as a limit, as the promise is to programs that do take the lock.

## What it costs

A lock handed between nodes costs one round trip to the holder, and the file's pages, which the other node's writes would have dropped anyway. A node that takes a file's lock again and again with no other node writing also loses its pages each time, and reads them again from the storage nodes. Comparing the stored attributes at the grant with those at the last release would keep them, at one MetaStore read per grant.

## What it leaves open

- **A mount without daemon and holder** can hang ([above](#what-a-crash-leaves)).
- **The size.** The drop leaves the kernel's size until something fetches the attributes. When a write outside the lock makes the kernel discard that answer, a read stops at the old size ([Locks](cache-coherence.md#locks)), and so does a [`sendfile`](fill-window.md#sendfile-and-splice).
- **Reads under no lock in a handle already open.** A read that overlaps another read of its node can return old bytes until the kernel dropped them: microseconds, or as long as the other reader's thread is not run. It can so miss another node's write for that much longer than the second a [file kept open](limits.md#a-file-kept-open) may, and a write of its own node, its own process's too, whose page another process [read back old during the write](fill-window.md#what-tier-1-leaves-open). The daemon cannot help it: dropping the pages before it answers the `GETATTR` would have the kernel discard that answer, and the read end at the old size. The simulated kernel has the gap in every seeded run, and a read in it (`History.BesideDrop`) is held to closes before its handle's open, not to those since. The own-writes check leaves it out only for a page whose `READ` was out during the write, or, after a direct write on a kernel that leaves the range's pages (before 6.6, older than any supported), sent before it (`History.ReadBack`).
- **The other drops of attributes alone:** at a [fence](sessions.md#sessions-and-fencing), a drain, a resume and an adopted key with owners. Two readers race there too. None carries a lock's promise: each lowers a size or ends the kernel's trust in attributes that may be out of date.

- **A daemon restart between an append the daemon moved and the next attribute request.** The successor does not know of the append. It shows a new `mtime`, which drops the page with the gap above.
- **A mapping or a `sendfile`** after such an append has the page until something asks for the attributes.

## Rejected

- **Waiting until no `READ` or `WRITE` of the file is in hand, then writing from the loop:** the kernel may have locked a page and not yet queued its `READ`.
- **`posix_fadvise(POSIX_FADV_DONTNEED)`,** which waits for nothing, and so leaves locked and mapped pages.
- **A different `mtime` in each answer,** so that each reader drops the pages itself: a reader whose answer is discarded drops none.
- **Direct I/O for files that take locks:** a handle opened before the lock keeps the page cache.
