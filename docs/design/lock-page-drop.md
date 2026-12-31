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

## What it costs

A lock handed between nodes costs one round trip to the holder, and the file's pages, which the other node's writes would have dropped anyway. A node that takes a file's lock again and again with no other node writing also loses its pages each time, and reads them again from the storage nodes. Comparing the stored attributes at the grant with those at the last release would keep them, at one MetaStore read per grant.

## What it leaves open

- **A mount without daemon and holder** can hang ([above](#what-a-crash-leaves)).
- **The size.** The drop leaves the kernel's size until something fetches the attributes. When a write outside the lock makes the kernel discard that answer, a read stops at the old size ([Locks](cache-coherence.md#locks)), and so does a [`sendfile`](fill-window.md#sendfile-and-splice).
- **Reads under no lock, in the same gap.** A read that overlaps another read of its node can return old bytes for the microseconds until the kernel dropped them, also just after an open: an open answered with `keep_cache`, as its attributes equal those of another process's open a moment before, does not wait for that one's drop. So a read can miss a close before its open ([#681](https://github.com/nvcnvn/rock-solid/issues/681)). It can miss a write of another process of its node too, where that went past the page cache. The simulated kernel has the gap, and the seeded runs found both. Until it is fixed the runs without locks go without the gap, and those with locks leave such a read out of their close-to-open checks (`History.BesideDrop`), never one under a lock.
- **The other drops of attributes alone:** at a [fence](sessions.md#sessions-and-fencing), a drain, a resume and an adopted key with owners. Two readers race there too. None carries a lock's promise: each lowers a size or ends the kernel's trust in attributes that may be out of date.

## Rejected

- **Waiting until no `READ` or `WRITE` of the file is in hand, then writing from the loop:** the kernel may have locked a page and not yet queued its `READ`.
- **`posix_fadvise(POSIX_FADV_DONTNEED)`,** which waits for nothing, and so leaves locked and mapped pages.
- **A different `mtime` in each answer,** so that each reader drops the pages itself: a reader whose answer is discarded drops none.
- **Direct I/O for files that take locks:** a handle opened before the lock keeps the page cache.
