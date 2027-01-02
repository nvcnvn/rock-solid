# The page drop of a lock's grant

A process granted a file's lock reads what every earlier holder wrote under it ([Locks](cache-coherence.md#locks)). For that the kernel drops its attributes and its pages of the file, and then learns the file's stored size, after the session took the lock's key and before the grant is answered. The first grant under a key waits for the drop; a lock of the file asked meanwhile waits behind it, and a later one under the same key needs none.

## Why the attributes alone are not enough

Dropping the attributes leaves the pages to the next read, whose attribute answer shows the new `mtime`. Linux stores that `mtime` under a lock, lets go of the lock, and only then drops the pages (`fuse_change_attributes_i`, `fs/fuse/inode.c`, 6.18). A second process that reads in between finds the attributes current, or has its own answer discarded as overtaken, and gets the old page. SQLite met it (issue #676): with a second process of the node reading the database, a writer read the change counter from before the other node's commit, trusted its own cache, and wrote over that commit. The kernel test `TestAKernelPageDropLeavesNoOldBytesToReadersAtOnce` shows the gap without our daemon's logic, and logs how often its kernel has it.

With the pages gone before any process relies on the lock, the order in which the kernel stores and drops no longer matters: a page read after the drop comes from a `READ` the daemon serves under the key.

## The size

The drop leaves the kernel's size as it was, and nothing that follows need change it: the kernel fetches no attributes for a write, nor for a mapping or a `sendfile`. So an `O_APPEND` write under the lock went into the page at the old size, over the record another node had put there, while the daemon [stored it at the true end](cache-coherence.md#locks). Where the program also writes that page through a shared mapping, the kernel writes the whole page back, and the other node's acknowledged record is lost from the storage nodes (issue #714).

So the grant waits until the kernel holds the stored size. The kernel takes a size that may go down as well as up only from an answer to a request of its own. The holder makes it ask: `statx` with `AT_STATX_FORCE_SYNC` on the inode, opened by `open_by_handle_at`. The daemon answers that `GETATTR` while the grant waits, from attributes it fetches under the key.

- **The kernel may discard the answer,** when a write of the file by a process without the lock ended since the request left, or runs past the size. The holder compares the size answered with the one the kernel then holds, and asks again while they differ. Beside a process that writes at the end without pause they may never be equal. The kernel's size then passes each one answered from below, which is as good. The holder asks for as long as the session could live unheard (10 s), then the daemon raises the size itself (below). A slow daemon does not use that time up: an answer that is taken ends the wait however late it comes.
- **Nobody else gets the file's attributes meanwhile.** The kernel stores a size that an answer changed, lets go of the lock, and only then zeroes the page past that size (`truncate_pagecache`). A process without the lock can take the other node's size from its own `stat` or read, and its thread sleep between the two. An append puts its record in the page and then sends its `WRITE`, without the page's lock in between, so the thread that wakes there zeroes it, and zeros are stored in the record's place. So from the key on the daemon answers only the holder's `GETATTR`, whose zeroing is done when `statx` returns. Others wait for the grant's end, its failure, or 10 s, counted from the drop's start and again from when the holder asks or the daemon raises the size. After the grant their answers zero nothing: the kernel discards them, as the holder's moved the attribute version, or finds the size it has. A `truncate` is answered: the kernel takes no other answer before it, and zeroes under the inode's lock, which an append waits for. So is a `CREATE` that cuts the file: the file's `READ`s and `WRITE`s wait for it, and the drop for them.
- **The daemon knows the holder by its PID,** which every FUSE request carries. Before the `statx` its thread reads the attribute `user.rock-solid.grant.<inode>.<drop>` of the mount's root. It names the one grant it asks for, by a number no other start of the daemon gives, so a thread left from before the daemon's restart is refused and takes no other's place. Requests carry the PID as the PID namespace that made the mount sees it, and 0 for a thread outside that and its children. Such a request is then refused, and the grant goes on as where the holder can't ask.
- **A second grant under the same key asks nothing.** The size was right at the first, and while the session holds the key only this node changes it, which the kernel sees.
- [`models/appendpage`](../../models/appendpage/appendpage.tla) has the rule, with the lock passing between nodes, truncates, a mapped page and processes without the lock.

### Where the holder can't ask

A lock that worked before must not fail for it. What happens instead:

| Mount | The grant | What it does not cover |
| --- | --- | --- |
| No holder, or one that is not root with `CAP_DAC_READ_SEARCH`, in the PID namespace that made the mount or one inside it, and with its path in view | The kernel drops the pages, the daemon reads the file's last byte, `FUSE_NOTIFY_STORE` puts that byte in place, which raises the size, and the kernel drops the pages again | A file another node cut, or whose last byte can't be read: its size stays. A file this node read, without the lock, between that node's change and the grant |
| A holder of a release before this | The pages are dropped, the size stays | Everything above |

Where the size stays, the kernel drops its attributes once more just before the grant, so that it takes no answer to a request sent earlier. That makes a loss rarer and does not rule it out ([below](#what-it-leaves-open)).

The byte stored is the real one, and it is stored only where the file is longer than the size the daemon last knew, or the daemon knows none, as at the first grant after its restart, and no other process of the mount holds a lock on the file through it: that one may change the last byte meanwhile, and under its lock the kernel's size is right. Only if its unlock had landed with the answer lost can the size be old there, as in a grant that brings none. A process without the lock can read the page between the two drops and change it through a mapping, and the kernel then writes all of it back: a zero would go over the end of the other node's record, and a byte inside the kernel's size could undo that process's write. With an older holder the daemon stores nothing, as the store waits for a locked page, and a daemon killed in that wait can hang its mount ([below](#who-makes-the-drop)).

The daemon's log says once which of these a mount is in, and why.

## Who makes the drop

`inval_inode` from offset 0 waits, in the thread that writes it, for each page a `READ` or `WRITE` in hand holds locked. That rules out two writers:

- **The daemon's loop,** which has to answer those requests (issue #21).
- **A thread of the daemon,** while its mount can be adopted. The wait takes no signal, so a daemon killed in it does not finish exiting. Its supervisor starts no successor while it is there, nobody answers the `READ`, and the mount hangs for good.

So [the holder](file-frontend-ops.md#the-holder) makes the drop, on its copy of the mount's descriptor: a daemon killed meanwhile exits, its successor answers the `READ`, and the holder's wait ends (`TestADaemonKilledDuringADropExits`). The state machine asks for a drop and is told its end (`Drop`, `DropDone`); the loop serves requests meanwhile, and at most 64 drops of a mount are in the kernel at once. The daemon keeps a copy of the device for its own drops from the attach on: once the connection is gone its first descriptor is closed, and the number may be another file's.

The daemon uses a thread of its own only while no holder has the mount: it runs without one, the holder is restarting, or it is of a release that does not know the request. A daemon killed in such a drop, beside a `READ` or `WRITE` of the file in hand, can hang as above.

## What a crash leaves

A session can find a key it did not know it holds: a predecessor's, or one of its own whose request landed with the answer lost. The next grant under a found key waits for a drop, also when the state lists an owner. A listed owner was answered after a drop, but its unlock may have landed since with that answer lost, and another node written before the key was taken again; neither the list nor the key tells. An owner that does hold the lock loses pages and nothing else.

A drop, or a question for the size, asleep in the kernel keeps the mount's device open. When the daemon and the holder die together in one, or the holder had released the mount, the kernel does not end the connection: it waits for a `READ` or a `GETATTR` nobody answers, and that for the connection's end. The mount then hangs instead of ending, until `1` is written to the connection's `abort` file under `/sys/fs/fuse/connections` ([#682](https://github.com/nvcnvn/rock-solid/issues/682)).

## An open in the gap

An open after another node's close reads that close's bytes, for programs that take no lock too. An open answered without `keep_cache` drops the pages in the opener's own call, before `open` returns (`fuse_open`, `fs/fuse/file.c`), so it needs nothing of the above. One answered with it relies on an earlier open's drop, which the daemon does not see end: another process opens in between, finds its attributes equal to that open's, and reads the page (issue #681).

So an open keeps the cache only when its attributes are those of an earlier open and a request has come through a handle opened at them, which says that `open` returned. A `RELEASE` says nothing: for `lsattr` and `file_getattr` the kernel opens and releases a handle of its own (`fs/fuse/ioctl.c`) and drops no page, where a `close` sends a `FLUSH` first. Nor does a `WRITE` of a mapped page, whose handle the kernel picks. Until then each open drops the pages itself. Opens in turn cost nothing more, as each close sends a `FLUSH`. Opens at once after a change may each drop the pages. After a daemon restart the first open drops them, as it did.

Rejected: asking the holder for a drop at such an open, as a grant does. It makes the open wait on another process's `READ`, needs the rules for a daemon that dies in it, and gives nothing the opener's own drop does not.

## What it costs

A lock handed between nodes costs two round trips to the holder, a `GETXATTR` and a `GETATTR` from the kernel, one read of the attributes from the MetaStore, and the file's pages. The read takes the place of the one the first read or append under the lock made, so only a holder that does neither pays for it. A `stat` of the file, or a read whose attributes ran out, waits while the lock changes nodes. The other node's writes would have dropped the pages anyway. A node that takes a file's lock again and again with no other node writing also loses its pages each time, and reads them again from the storage nodes. Comparing the stored attributes at the grant with those at the last release would keep them, at one MetaStore read per grant.

## What it leaves open

- **A mount without daemon and holder** can hang ([above](#what-a-crash-leaves)).
- **A late `chmod`, `chown`, `truncate` or `link`.** The kernel takes the answer to these unchecked, so one answered before another node changed the file, whose thread wakes only after the grant, brings the old size back ([#736](https://github.com/nvcnvn/rock-solid/issues/736)).
- **A reader asleep through a whole grant.** A thread that stored a size before the other node let go of the lock, and sleeps until the lock's holder here has appended, still zeroes the record. It has to stay off its CPU between two instructions for as long as a lock takes to come over. Nothing the daemon sees tells of it ([#741](https://github.com/nvcnvn/rock-solid/issues/741), `neg-sleeps`). A drop that takes longer than 10 s, beside a slow `READ`, lets answers go that can end so too (`neg-not-held`): held longer, each `stat` of the file would hang as long as the storage does.
- **A grant that brought no size** ([above](#where-the-holder-cant-ask)). A process without the lock can then bring the stored size once the lock's holder appends, and its thread zero the record (`neg-size-kept-append`), as before this rule.
- **Root in a container of the node** can read the attribute by which the holder names itself, and so have the daemon raise the size instead. The holder opens the mount by its path: another mount stacked on that path is asked in its place, and a plain `umount` beside a grant can answer `EBUSY`.
- **A `link` of a file, or a `CREATE` that finds one another node just made,** whose answer the kernel takes unchecked and zeroes the page by without the file's inode lock. A `link` waits for a grant as the others do, but its answer after that can show the size from before an append under way; a `CREATE` does not wait ([#736](https://github.com/nvcnvn/rock-solid/issues/736)).
- **A process of the node that appends without the lock during the grant.** The kernel puts its records at the old size and moves that on, so the kernel's size can equal an answer, or pass one, while it is still short of the stored size. The holder takes it for good, and the lock's holder then appends in the wrong place of the page. Sizes alone cannot tell this from a process that writes in the right place. Every process that appends needs the lock ([limits](limits.md)).
- **A write back after the unlock.** What a program wrote through a mapping under the lock is stored by `msync`. Without it the page can be written back after another node had the lock, over what that one wrote.
- **Reads under no lock in a handle already open.** A read that overlaps another read of its node can return old bytes until the kernel dropped them: microseconds, or as long as the other reader's thread is not run. It can so miss another node's write for that much longer than the second a [file kept open](limits.md#a-file-kept-open) may, and a write of its own node, its own process's too, whose page another process [read back old during the write](fill-window.md#what-tier-1-leaves-open). The daemon cannot help it: dropping the pages before it answers the `GETATTR` would have the kernel discard that answer, and the read end at the old size. The simulated kernel has the gap in every seeded run, and a read in it (`History.BesideDrop`) is held to closes before its handle's open, not to those since. The own-writes check leaves it out only for a page whose `READ` was out during the write, or, after a direct write on a kernel that leaves the range's pages (before 6.6, older than any supported), sent before it (`History.ReadBack`).
- **The other drops of attributes alone:** at a [fence](sessions.md#sessions-and-fencing), a drain, a resume and an adopted key with owners. Two readers race there too. None carries a lock's promise: each lowers a size or ends the kernel's trust in attributes that may be out of date.

## Rejected

- **Having the page dropped after an append the daemon moved,** in place of the size at the grant: it comes too late for a mapped page, and it needs the size all the same.
- **`statx` from a thread of the daemon:** it waits for the daemon's own answer, and a daemon killed meanwhile does not finish exiting.
- **Marking the holder's requests by a group of its own:** it needs another capability, `CAP_SETGID`.
- **Failing the lock** where the kernel can't be asked, or takes no answer: programs see lock errors on mounts where locks worked.
- **Waiting until no `READ` or `WRITE` of the file is in hand, then writing from the loop:** the kernel may have locked a page and not yet queued its `READ`.
- **`posix_fadvise(POSIX_FADV_DONTNEED)`,** which waits for nothing, and so leaves locked and mapped pages.
- **A different `mtime` in each answer,** so that each reader drops the pages itself: a reader whose answer is discarded drops none.
- **Direct I/O for files that take locks:** a handle opened before the lock keeps the page cache.
