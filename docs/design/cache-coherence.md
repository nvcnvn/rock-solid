# Cache coherence tiers

Coherence ships in tiers. Each tier is correct for the workloads in its row, and each one is a usable release.

| Tier | What | Correct for | Effort |
| --- | --- | --- | --- |
| 0 | RWX block: multi-attach, no daemon-side cache, fencing | KubeVirt live migration, cluster-aware apps | Small |
| 1 | Close-to-open consistency, short attribute and directory-entry timeouts, flock, unlink and rename of open files, fencing | One writer per file at a time: media, configs, uploads, datasets, CI caches | Medium |
| 2 | Per-file cache mode switch: cache while one node holds the file or all are readers; uncached once two or more nodes share it and one has written | Concurrent writers on a file, automatically, with no tuning | Medium |
| 3 | Byte-range locks, directory caching with pushed invalidations | SQLite-style apps that lock byte ranges; large directory trees | Large |

Tier 1 already beats Longhorn RWX: there is no NFS pod per volume, so no single-server bottleneck or single point of failure.

**Tier 1: close-to-open**

- **On `open`:** the kernel takes a file's size from `LOOKUP` and `GETATTR` replies and keeps it for the attribute timeout, cutting it only at a `READ` answered short of it, and while a write on the node runs past the size it holds it discards every attribute reply (`FUSE_I_SIZE_UNSTABLE`, `fs/fuse/inode.c`, Linux 6.18.44, the spikes' kernel). So the daemon keeps four rules, which the [simulated FUSE clients](testing.md#testing-strategy) (`internal/sim`, `sim.Mount`) check against a model of that kernel:
  - **A regular file's directory entry has a timeout of 0,** so every open by path sends `LOOKUP`, which the daemon answers with the file's current attributes from the inode's owner; with `auto_inval_data` a changed `mtime` or size drops the node's old pages. An open is returned with `keep_cache` only when the attributes equal those of the node's previous open of the file, never at a first open. The strongest reason for the timeout of 0 is rename-over, an editor's atomic save: with the entry cached, an open on another node resolves the name to the old, unlinked inode and reads the old file until the entry expires. It also brings the size, which an open with a cached entry would miss.
  - **The daemon never writes an attribute reply whose attributes it fetched before it read another request for the same inode;** it fetches them again, as often as that takes. The kernel drops a reply to a request sent before the inode's attributes last changed (`attr_version`), so a stale reply landing after a later open's `LOOKUP` was sent would make the kernel keep its old size and drop the fresh one. A `LOOKUP` that has not yet read its entry counts as a request for every inode. The daemon reads the device dry before it takes a meta answer, so a request the kernel queued before the reply counts too. Nor does the daemon keep attributes fetched before it last changed them itself (a commit, a raise of `alloc_end`, a `setattr`, an unlink or rename), since an old leader's lease read could otherwise put back the old size.
  - **The daemon never lowers a size it gave the kernel without dropping the kernel's attributes of the file** (`inval_inode`). A `READ` answered short of the size the kernel holds cuts that size and moves the inode's `attr_version` (`fuse_read_update_size`, `fs/fuse/file.c`), so the kernel discards the answer to a `LOOKUP` it sent before, which may carry the size another node's close committed, and the open it served reads too few bytes. The size the daemon gives counts the node's writes not yet committed, so this applies whenever it drops them: at a [fence](sessions.md#sessions-and-fencing) and at the last close after a failed flush. A [drain](freeing-space.md#freeing-space) at another node's truncate compares the size it gave before taking the truncated attributes with the size after, so it drops the kernel's attributes both when it cuts the node's writes and when every write was committed and the stored size alone fell. With its attributes dropped, the kernel fetches them before a read or an `O_APPEND` write relies on the size.
  - **A name that does not exist is answered with `ENOENT`,** which the kernel does not cache, never with an entry of node ID 0, which it keeps as a negative entry and so hides a file another node creates.

  What it costs: every open, every `stat` of a path and each name of an `ls -l` sends a `LOOKUP` and an owner round trip, so `READDIRPLUS` answers names and types with node ID 0, which the kernel takes as a name to look up, and a listing costs one scan of the directory. The node's own close moves `mtime`, so its next open drops its pages too.

  What it leaves open: a stream of requests, each read during the last one's fetch, holds a fetch as long as it lasts, and a stream of `LOOKUP`s anywhere in the mount, such as a `find`, holds every attribute fetch; waiting for such `LOOKUP`s to read their entries instead of fetching again would narrow that to one inode. A `LOOKUP` the kernel sends in the microseconds between that dry read and the reply's write still finds the stale reply landing after it. An open that skips the path walk sends no `LOOKUP`: a reopen through `/proc/self/fd/N` or `/dev/stdin` (FUSE defines no weak revalidation) or `open_by_handle_at` may see the size and pages the node held for up to the attribute timeout. [Tier 2](#cache-coherence-tiers)'s recalls in phase 7 are where this can close ([What is not free](file-frontend-ops.md#what-is-not-free)).
- **On `close` and `fsync`:** the daemon flushes buffered writes and commits size and mtime. The next open on any node sees them.
- **Metadata:** attributes, and the entries of names other than regular files, are cached for 1 second by default, never past the [session lease](sessions.md#sessions-and-fencing). A `strict` mount option sets every timeout to 0.
- **flock and `fcntl` locks:** MetaStore keys owned by the client's session, one per file and session whatever processes on the node hold it. A byte-range `fcntl` lock is widened to the whole file: a read lock of any range takes the file shared and a write lock exclusive. The daemon keeps each lock owner's ranges, so two owners on one node conflict in its memory before any `Txn`, and the session's key holds the strongest mode any owner still holds and goes with the last. A key belonging to a session the node's newest session table shows gone with every fence acknowledged is free, as `Control.Holding` has it; a `SETLKW` held out by a live key reads the keys again after `PurgePoll`, twice as long each time up to `LockPollMax` (200 ms) and after `PurgePoll` again once the node's session table changes, and one held out by an owner of the same mount waits in memory. A node holding a table older than the acknowledged version the control plane's last answer names fetches it again, as the push that acknowledges a fence goes once.
  - **A lock carries the file's writes with it.** Taking the key drops the kernel's pages and attributes of the file, as another node may have written it meanwhile, and a release or a downgrade from exclusive commits the file's buffered writes before the key weakens, so the next holder on any node reads what was written under the lock with no `fsync` or `close` between. NFS does the same: it writes dirty pages back at an unlock and revalidates its cache at a lock.
  - **Locks survive a daemon restart.** The state memfd lists each lock owner's ranges and each file whose key the session may hold ([Daemon restart and upgrade](file-frontend-ops.md#daemon-restart-and-upgrade)). The predecessor may have died with a lock `Txn` sent and its outcome unknown, so the successor re-reads each listed file's key and sets it to the strongest mode its owners hold, deleting it when they hold none. It adopts them only under the session it resumes; a successor on a new session holds no lock, as the old session's keys are freed by its fence. Lock `Txn`s carry no replay key, since a resent unlock whose first send applied would replay it and delete the key that settling put back; they are guarded by their checks instead. A key's value names the daemon that wrote it, an unlock deletes the key only if it holds the unlocking daemon's value, and the successor rewrites a key it finds naming its predecessor before relying on it, so a dead daemon's unlock that lands late, after its successor took the key again, deletes nothing (the sessions model's `LateUnlock`). A daemon writes its state in each pass before the pass's sends leave, and a lock request lists its file from its first pass, so a lock `Txn` on the wire always has its file in the state the successor settles. A dead daemon's `Txn` that puts a key and commits after its successor's settling read the keys can still leave one no owner holds, until the session ends.
  - **Widening keeps exclusion, at a cost in concurrency.** SQLite in rollback-journal mode (`journal_mode=DELETE`; WAL works from one node at a time only, [What is not free](file-frontend-ops.md#what-is-not-free)), which locks single bytes, keeps its transactions apart from any number of nodes under widening: on a Tier 1 mount, where a lock's grant drops the kernel's cache of the file and its release commits the file's writes first, processes on two nodes counting in `BEGIN IMMEDIATE` transactions lose no update and leave `PRAGMA integrity_check` ok (`scripts/fuse-review.sh`). Not shown: SQLite's own test suite, recovery of a transaction cut by a crash (its hot journal), and a daemon restart or fence during a transaction. What widening costs is concurrency: SQLite's `RESERVED` byte conflicts with every reader's `SHARED` range, so a writer gets `SQLITE_BUSY` while any connection reads, where real ranges let it hold `RESERVED` beside readers until it commits. Writers that start together on two nodes can each take `SHARED`, be refused `RESERVED` for the other's, drop `SHARED` and retry on SQLite's fixed busy schedule, in step for as long as their retries fall within a lock round trip of each other. So the daemon answers a lock that another session's key refuses only after a random wait of `PurgePoll` (10 ms) plus up to as much again, drawn from a source the mount seeds with its session, and the two nodes' retries fall out of step within a few rounds (`scripts/fuse-review.sh` measures the first transaction of four connections starting together on two nodes). Each mount's facts count the lock requests another session's key refused (`locks_refused`). Rejected: a wait of at most a round trip, which needs a timer of the mount's own below the polls' `PurgePoll`, to save 10 ms on a refusal the application will retry anyway; and leaving it to real ranges ([Tier 3](#cache-coherence-tiers)), where `SHARED` and `RESERVED` are different bytes and do not conflict. `F_GETLK` is not widened: it answers from the ranges the node's own owners hold, and from another session's key only when that key is exclusive, as a shared key says only that some range is read. SQLite asks `F_GETLK` of its `RESERVED` byte to tell a live writer from a hot journal left by a crash, and a reader's `SHARED` range answered there would skip the rollback; so `F_GETLK` can report free a lock that `F_SETLK` then refuses. Widening also makes deadlocks where none were: two owners holding read locks on disjoint ranges, each asking `F_SETLKW` for a write lock of its own range, each wait for the other's shared lock. The daemon detects no such cycle and never answers `EDEADLK`, so both wait until a signal interrupts one (`EINTR`); SQLite never blocks (`F_SETLK` and a busy handler), so it does not meet this.
  - **Rejected:** refusing byte ranges with `ENOLCK`, which breaks SQLite even from one node; leaving `fcntl` locks to each node's kernel (no `FUSE_POSIX_LOCKS`), which excludes nothing across nodes; and real ranges now, a key per range and a scan per request, which [Tier 3](#cache-coherence-tiers) brings when a workload needs readers and a writer together.
- **Unlink and rename-over of open files:** removing an inode's last link records it in its slot's orphan list rather than freeing it ([Unlink](freeing-space.md#freeing-space)). The owner moves an orphan to the [purge list](freeing-space.md#freeing-space) once no node has it open, and only after any failover grace period. This replaces NFS's `.nfsXXXX` silly rename. It is in Tier 1 because temp files, log rotation and "write a temp file, then rename it over the original" are common.

**Tier 2: the per-file cache mode switch**

Weka caches file data in the page cache by default. When several servers access a file and at least one writes, it bypasses the page cache and sends all I/O to the backend. We do the same, and the inode's owner tracks the mode:

```go
// Exclusive: one node; it caches reads and the daemon buffers its writes.
// ReadShared: several nodes, none has written; everyone caches reads.
// WriteShared: several nodes, one or more has written; nobody caches.
type CacheMode struct {
	Kind    ModeKind
	Members []ClientID
}
```

The mode is computed from the open registry. A node counts as writing after its first write to the file, whatever flags it passed to `open()`. In ReadShared and WriteShared that first write waits for the owner to record it. In Exclusive it goes straight to the buffer; instead, a second node's open of an Exclusive file recalls the holder, whose acknowledgment says whether it has written. One that has written carries out the recall below, and the file becomes WriteShared; one that has not stops buffering, so its first write will register, keeps its cache, and the file becomes ReadShared. The round trip falls on the rare second open rather than on every file's first write, at the cost that a second open of an Exclusive file always waits for the holder. The owner records a writer only while it still has the file open, since an acknowledgment can arrive after its sender closed.

```mermaid
stateDiagram-v2
    direction LR
    Exclusive: Exclusive<br/>One node has the file open<br/>Cached reads, buffered writes
    ReadShared: ReadShared<br/>Several nodes, no writer<br/>Everyone caches reads
    WriteShared: WriteShared<br/>Several nodes, 1+ has written<br/>Nobody caches
    Exclusive --> ReadShared: 2nd node opens (recall), holder has not written
    Exclusive --> WriteShared: 2nd node opens (recall), holder has written
    ReadShared --> WriteShared: first write (recall)
    ReadShared --> Exclusive: all but one node close
    WriteShared --> Exclusive: all but one node close
```

*Caching turns off only while a file is write-shared, and turns back on when only one node still has it open.*

**Entering WriteShared.** The owner sends a recall to every other member and waits for every acknowledgment, or for that member's session to expire and be fenced; a timeout alone never counts as an answer. The write or open that caused the switch waits too, up to the recalled node's `session_lease`, or `recall_timeout` plus `session_lease` if it renews but does not answer, plus the fence ([Sessions and fencing](sessions.md#sessions-and-fencing)). Each recall carries the owner's term and the owner counts an acknowledgment only in the term it names, so a delayed acknowledgment of a failed owner's recall never stands for a newer one; within a term, one recall pending per file and fenced sessions never returning make the term enough. The cache-mode recall model, `models/recall/recall.tla`, checks these rules. A recall does four things on the receiving node:

1. **Flush:** write the daemon's buffered writes for the file to the ChunkStore.
2. **Drop cached pages:** `notify_inval_inode` (a few µs).
3. **Uncache new opens:** from now on, open the file with `direct_io`.
4. **Revalidate old handles:** a one-time drop is not enough, because an already-open cached handle refills the page cache on its next read (spike test T3). So while the file is WriteShared, the daemon answers every attribute request for it with a new change counter in the mtime field, with an attribute timeout of 0: the larger of the stored `mtime` and the last it reported for the file, plus 1 ns. With `auto_inval_data` on, the kernel then drops the cached pages before each `read()` on an old handle and fetches fresh data (spike T5c, about 15 µs per read locally), with no extra network trip.

```mermaid
sequenceDiagram
    participant A as Node A (writer)
    participant O as Inode owner
    participant B as Node B (reader, cached)
    A->>O: first write to file (mode ReadShared)
    O->>B: recall(inode)
    B->>B: flush buffer, drop pages, direct_io for new opens, revalidate old handles
    B-->>O: ack
    O-->>A: mode = WriteShared
    A->>A: write goes straight to the chunk primary
```

**While WriteShared:**

- **Data:** every read and write goes to the chunk primary, which orders them, at one network round trip per I/O. Write-sharing is rare in homelab workloads, so this is acceptable.
- **File size:** a write that extends the file updates the size in the MetaStore before it is acknowledged, so readers on other nodes can read past the old end of file. Writes inside the file don't touch the MetaStore.
- **Appends** (`O_APPEND`) from several nodes use a MetaStore compare-and-set on the size.
- **mmap:** FUSE does not tell the daemon when a file is mapped, and mapped pages are not revalidated on access (spike T5b). So after each write it commits, the writing node tells the other members' daemons, and each calls `notify_inval_inode` on its own kernel: mapped readers see the write within one message delay. The `mmap_sync` mount option (off by default) makes each write wait for those invalidations. Shared-writable `mmap` across nodes stays a non-goal.

**Leaving WriteShared.** When all but one node have closed the file, the owner returns it to Exclusive with no recall, since no other node is caching. The change counters ran ahead of the stored `mtime`, so a daemon never reports a lower `mtime` for a file than it last did, and each closing node's `close` transaction carries the largest `mtime` it reported ([Modification time](file-frontend.md#client-design)): a node that sees the file afterwards sees an `mtime` at least as late as any the closed nodes showed.
