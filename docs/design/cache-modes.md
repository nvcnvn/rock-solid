# Tier 2: the per-file cache mode switch

One node that has a file to itself caches it and buffers its writes. Nodes that only read a file all cache it. Once two or more nodes have a file open and one of them opened it for writing, nobody caches it, and each write is seen by the next `read()` on every node, with no `close` between. This page is that switch: who decides it, what each node does, and why. It is the third row of the [cache coherence tiers](cache-coherence.md#tiers); [phase 7](../checklist/phase-7.md#phase-7-tier-2-cache-coherence) builds it, on [Tier 1's kernel rules](cache-coherence.md#the-kernel-rules) and on [sessions and fencing](sessions.md#sessions-and-fencing).

## Happy paths

The inode's [owner](metastore-keys.md#inode-owner) keeps, per open file, the nodes that have it open and which of them opened it for writing. The mode follows from that and nothing else:

```mermaid
stateDiagram-v2
    direction LR
    Exclusive: Exclusive<br/>One node has the file open<br/>Cached reads, buffered writes
    ReadShared: ReadShared<br/>Several nodes, none for writing<br/>Everyone caches reads
    WriteShared: WriteShared<br/>Several nodes, 1+ for writing<br/>Nobody caches
    Exclusive --> ReadShared: 2nd node opens, both only read
    Exclusive --> WriteShared: 2nd node opens, one of the two writes (recall)
    ReadShared --> WriteShared: an open for writing (recall)
    WriteShared --> ReadShared: the last writer closes
    ReadShared --> Exclusive: all but one node close
    WriteShared --> Exclusive: all but one node close
```

**A second node opens a file that is being written.**

```mermaid
sequenceDiagram
    participant A as Node A (writer, buffering)
    participant O as Inode owner
    participant B as Node B
    B->>O: open(inode, read or write)
    O->>A: recall(inode, term, number)
    A->>A: flush, drop attributes, direct_io for new opens, revalidate old handles
    A-->>O: ack(term, number)
    O-->>B: WriteShared, term, number
    B->>B: opens the file with direct_io
```

1. Every open asks the owner, as in Tier 1, and says whether it is for reading or for writing.
2. If the open makes the file WriteShared, the owner first *recalls* every other node that has it open, and answers once each has acknowledged or been fenced. Any other open is answered at once: a second *reader* costs nobody a recall.
3. In WriteShared, reads and writes go to the chunk primary. `tail -f` on B shows each line as A's `write()` returns.

**The other node closes the file.** Nobody caches in WriteShared, so leaving it needs no recall. A learns that it is alone from the owner's next answer:

```mermaid
sequenceDiagram
    participant A as Node A (a logger, never re-opens)
    participant O as Inode owner
    participant B as Node B (tail -f)
    B->>O: close: my last handle of the file
    O->>O: one node left, the mode is Exclusive
    A->>A: write() goes to the disks, as before
    A->>O: commit the file's time, within a second of the write
    O-->>A: committed, and: Exclusive, term, number
    A->>A: caches and buffers again
```

**What each mode means on a node.**

| | Exclusive | ReadShared | WriteShared |
| --- | --- | --- | --- |
| A new handle | Cached | Cached | Direct |
| A cached handle from before the file became write-shared | – | – | Asks for the attributes before every `read()`, and drops its pages at each |
| `stat` | The node's attributes, up to a second old | The same | The stored `mtime`, and the size read at the owner |
| `write` | Into the daemon's buffer | – (nobody has it open for writing) | To the chunk primary; a longer size is committed before it returns |
| A mapping | The kernel's pages | The kernel's pages | The kernel's pages, until the node fetches attributes that changed |

Four kernel terms carry the rest of this page:

- **Direct handle:** opened with `direct_io`. Each `read` and `write` goes to the daemon, past the kernel's page cache. The kernel fixes this at `open`, so a handle that was opened cached stays cached.
- **`keep_cache`:** an answer to `open` that lets the kernel keep the pages it held of the file. Without it the kernel drops them.
- **Attribute timeout:** how long the kernel trusts the size and `mtime` it was given. After that, and at once with a timeout of 0, a `read()` through a cached handle first asks the daemon for them, and drops the file's pages if either changed.
- **Dropping the attributes:** `inval_inode` with offset −1. The kernel trusts its attributes no longer but keeps the pages. It also throws away the answer to an attribute request it sent before.

"Attribute answer" below means every reply that carries a file's attributes: `GETATTR`, `STATX`, `LOOKUP`, `CREATE`, `LINK` and `READDIRPLUS`.

## Promises

- **A `read()` on any handle returns every write acknowledged before it, or newer** (`NoStaleReadWriteShared`), while the file is WriteShared: on every kernel for a handle opened after the file became write-shared and on every handle of an [uncached volume](old-handles.md#uncached-volumes), and as a best effort for an older handle, short of the windows [step 4 leaves open](old-handles.md#what-step-4-leaves-open).
- **`stat` shows the file's stored `mtime`,** which in WriteShared moves within a second of a write. It is never a made-up time, so a time `rsync -t` or `cp -p` sets stays.
- **A mapped read** returns every write acknowledged before the last stored `mtime` its node fetched (`MappedFresh`): a `stat` refreshes a mapping, up to a second late.
- **Appends from several nodes never overlap** and never show zeros ([Appends from several nodes](shared-appends.md)).
- **After `truncate` returns, no other node acknowledges a write that the truncate cuts, nor reads the cut bytes** (`TruncateSeen`), except a node that did not answer the owner's ask within the [bound](#a-truncate-waits-for-the-drain).
- **A node is evicted only for silence** ([below](#entering-writeshared)).

Not promised:

- **`sendfile` and `splice`,** which skip the attribute request ([why](fill-window.md#sendfile-and-splice)). The kernel's NFS server reads a file it exports by `splice`, so a volume exported again over NFS is in the same hole (by reading the source, not measured).
- **A shared writable mapping** beside any other node that has the file open. It tells nobody of its stores until `msync` or `munmap`, so even a mere reader elsewhere sees them late; and the kernel writes a dirty page back whole, over another node's bytes in it.
- **A write that is not yet answered when its node's daemon dies or is upgraded** can be stored a second time by the next daemon, over what another node wrote to the same bytes meanwhile. A lock around the writes prevents it. [Phase 7](../checklist/phase-7.md) closes it (**A resent `WRITE` is stored once**).

## Who counts as a writer

**A node is a writer of a file from its open for writing until it closes its last handle opened for writing.** Every way to change a file through a handle needs one opened for writing: `write`, `fallocate`, `ftruncate`, `copy_file_range` into it, a shared writable mapping. So one message covers them all, before the first of them, and no write ever asks the owner for leave. The kernel keeps a handle until its last mapping is gone, so a writable mapping counts for as long as it lives. `truncate(2)`, an open with `O_RDONLY|O_TRUNC` and `utimes` by path register no writer; the [drain](#a-truncate-waits-for-the-drain) covers the first two, and the third changes no bytes.

**Closing the last handle for writing: store, commit, then tell the owner.**

1. The daemon stores what it buffers of the file.
2. It commits the size and the `mtime` that no `close` or `fsync` committed. This happens at the kernel's `RELEASE`, not only at its `FLUSH`: a write can come after the last `FLUSH`, from a mapping written after `close(fd)`, or a file closed by io_uring, which sends none (`neg-release-no-commit`).
3. Once the commit is answered, it sends the owner "no longer writing", or, if the node has no handle left, "closed". Until then the node counts as a writer, so an open elsewhere still recalls it.

The commit is an ordinary one. A size it extends waits for a pending purge, and the node, still a member, drains meanwhile. A `RELEASE` can report no error to a program: if the commit fails, the bytes are lost as after a failed flush, and are reported the same way (the log and `status`).

**What the daemon does not know counts as writing.** A handle adopted from a release that did not record how it was opened is one for writing, and so is a registration that does not say. The daemon records it for every handle from v0.1.0 on.

**What it costs.** A program that opens a file read-write and never writes makes it uncached while another node has it open: SQLite opens its database so, for readers too. Such files are nearly always written by someone anyway. A file on one node pays nothing more.

Rejected:

- **Counting a node from its first write.** Every node then asks at its first `write()`, and that answer is in flight beside recalls, a new owner's grace period and another node's first write. Four of the ten histories the plan was checked against lost data there. `fallocate`, `ftruncate`, copies and mappings would each need the same gate, and each second open, a reader's too, would have to recall the first node to learn whether it had written. What it buys is only the read-write open that never writes.
- **A writer until its last close of any kind,** one message fewer. A configuration file that every node keeps open for reading, changed once in place by a process on one of them, would stay uncached on every node until that node's reader closes it.

## Which message is newer

The owner's answers and its recalls travel on their own, so a node can receive an answer after a recall the owner sent later. One rule decides between them.

1. **The owner counts its recalls,** in one counter for each of its terms and all its files. A recall takes the next number. A recall, and every answer to an open or to a commit of a file's size or time, carries the term and the counter as it stands.
2. **An answer says one of three things:**

   | The answer | When | What the daemon does |
   | --- | --- | --- |
   | A mode | Tier 2 is on, no recall of the file is pending, no grace period | Takes the mode |
   | "Tier 1" | Tier 2 is off for the file's volume or not yet on in the cluster | Caches and buffers, as if alone |
   | "No change" | A recall of the file is pending, or the owner is in its grace period | Nothing. Only a commit gets this answer: an open waits, or is refused |

3. **A daemon keeps the newest term and number it has seen for a file,** from recalls and from answers that name a mode or Tier 1, for as long as it has the file open or an open of it in flight.
4. **An older answer turns nothing on:** its open succeeds and its commit counts, but the file is cached and buffered only if it was already (`neg-late-answer`, `neg-tier1-no-number`).
5. **A daemon carries out a recall at once,** whatever requests of the file it has in flight.

Every change to WriteShared from a mode in which someone caches sends a recall with a new number, so an answer from before it is always older.

**Why "no change".** With a recall pending, the counter is the recall's already, while the mode is still the one the recall ends (`neg-pending-names-none`). In a grace period the owner has not heard from every member, and would tell the first one that it is alone (`neg-grace-names-mode`).

**Why one counter for all files.** A number kept with the file's registration would start again at 1 once everyone closed the file. A late acknowledgment of the old recall 1 would then count for the new one, and let a node in while another still caches (`neg-number-again`).

**An answer of a dead owner's term counts only until the node has re-registered with the new owner.** After that the node sends the request again (`neg-dead-owner-answer`), as the new owner learned what the node holds without it.

**A node stops trusting its own cache before it asks to open for writing** (`neg-self-late`). If it has the file open only for reading, its daemon takes steps 2 to 4 [below](#entering-writeshared) on its own kernel, writes that to its state memfd, and only then sends the request; no other answer undoes it while the request is out. Otherwise a second node could be answered, write, and have its write acknowledged, all while the first node's answer is still on the way and its processes read old pages. On a file nobody else has open it costs one attribute request, at the next read through an old handle. If the open fails, the node goes on revalidating until the next answer that names a mode, or its close: slower reads, never stale ones.

### A mode comes with a session-table version

**An answer that names a mode also carries the version of the owner's [session table](sessions.md#sessions-and-fencing) it was given under. The node raises its *floor* to that version before it serves anything by the mode,** and goes by no size it learned under a lower one. The floor is the oldest table a node accepts: it names it in every request, and a server whose table is older fetches a newer one first, and so refuses what a fenced session sent.

What breaks without it: node A flushes bytes past size S, sends its size commit, and is cut off and fenced. The owner drops A and tells B that it has the file to itself. B buffers an append at S. A's commit was only delayed. It lands now, no message tells B, and B's file ends in bytes that A's programs were told are lost. A late truncate or unlink of A's cuts or removes what B wrote. The fence alone does not stop them: a metadata request reaches a shard that may not have heard of it ([#434](https://github.com/nvcnvn/rock-solid/issues/434)).

- **"Tier 1" and "no change" carry no version,** since neither promises that the node is alone.
- **An older answer still raises the floor,** which only ever goes up.
- **A restarted daemon** needs none in its memfd: its floor is at least the version that lists its new incarnation, which is newer than any its predecessor was given.

The rule rests on #434's floor for metadata requests, which is being built. The recall model takes a fence as one step that stops everything, so it does not show this yet.

### One open at a time, and nothing else waits for it

The owner takes a file's opens one at a time, a member's second open like any other. So a node's open can wait there for as long as another node's recall takes. Two rules keep that wait from spreading:

- **At the owner, only opens stand in that line.** A release, an acknowledgment, a drain's answer and a truncate's wait are taken as they come.
- **On the node, an open that waits for the owner keeps out only other opens and releases of the file.** A recall, a drain, an `fsync`, a read or a write goes on. If the open held the whole file, the recall that must end before it could not flush, and a healthy node would be evicted for opening a file twice.

A node sends the owner one message at a time about who has the file open (an open, "no longer writing", "closed", a re-registration), each once the last is answered, so two of them never overtake each other on two connections.

Rejected: a recall that waits for the answer to the node's own open, which is that deadlock; and one rule for each pair of messages (a member's open overtakes the pending recall and is answered with the mode to come, a re-registration voids answers in flight), each right only beside the others.

## Entering WriteShared

The owner sends a recall to every other member and waits for every acknowledgment, or for that member's session to expire and be fenced; a timeout alone never counts as an answer. A member that closes the file meanwhile counts as answered. The owner sends a recall again every `ReclaimGap` (100 ms) until it is acknowledged, as it does a [drain](freeing-space.md#freeing-space), so a recall lost with a connection, or read by a daemon that died before answering, comes again. An acknowledgment counts only for the term and number it names, and says nothing else.

A recall does four things on the receiving node:

1. **Flush:** commit the owed `mtime` (below), write the daemon's buffered writes for the file to the ChunkStore, commit the size they extend, and drop the kept last block ([Client design](file-frontend.md#client-design)). The daemon lets go of the file while it waits for any of these, or a drain of the file could not run and each would wait for the other.
2. **Drop the kernel's attributes,** never its pages, for Tier 1's reason, and set the *revalidation mark*, unless the mark is set ([one drop, never two](#one-drop-never-two)).
3. **Open new handles direct.** The daemon asks for `FUSE_DIRECT_IO_ALLOW_MMAP`, without which the kernel refuses a shared mapping of a direct handle with `ENODEV`; every supported release has it ([Uncached volumes](old-handles.md#uncached-volumes)).
4. **Revalidate old handles.** A drop alone is not enough, because an old cached handle fills the page cache again on its next read (spike T3). So while the file is WriteShared, every attribute answer for it has a timeout of 0 and the size read from the owner after the request was read, never one the node knew.
   - The request a `read()` sends names its handle. Its answer carries a *change counter* in the `mtime` field, larger than any `mtime` the kernel was shown, so the kernel drops the file's pages and reads afresh (spike T5c).
   - A `stat` or `fstat` names no handle and gets the stored `mtime`.
   - Each such read costs a round trip to the owner; only handles opened before the switch pay it. What it leaves open: [Old handles in a write-shared file](old-handles.md#old-handles-in-a-write-shared-file).

**The mapping flag is fixed when the volume is mounted.** The kernel agrees on it once, at `INIT`, and a daemon upgrade keeps the mount. So the daemon asks for it from v0.1.0 on, before any of its releases needs it, and adopts a mount that lacks it. On such a mount a direct handle would break shared mappings, so a new handle of a write-shared file is opened cached and revalidates as an old one does, short of the same windows, until the volume is mounted again.

**The counter stays on its node.** No `close` stores it and the state memfd does not keep it; a successor shows a `read()` an `mtime` past the clock instead, as it does for [a file with uncommitted writes](fill-window.md#a-new-mtime-at-a-write-over-read-back-bytes).

### One drop, never two

**While a file's revalidation mark is set, nothing drops its attributes again:** not a recall, not a node's own preparation to write, not a drain, a lock's grant, or a successor that settles a lock. The mark says that every attribute answer since the last drop had a timeout of 0, so the kernel trusts nothing and every read asks anyway. A second drop would only make the kernel throw away the answer a read is waiting for, and that read would then serve the page it holds, from before another node's write (`neg-recall-inval-again`, `neg-drain-inval-again`).

- The mark is set in the state memfd in a pass after the one that wrote the drop. A successor goes by the mark, never by the mode, so it never skips a drop its predecessor did not write (`neg-restart-trusts-mode`).
- The first drop is written even while the daemon holds an attribute request for the file.
- The mark outlives the mode. It goes with the first attribute answer that carries a timeout, not with the owner's answer that names a looser mode, since a recall can come right after that (`neg-mode-ends-mark`). One window stays between the daemon writing such an answer and the kernel applying it ([Old handles](old-handles.md#what-step-4-leaves-open)).

### Whom the owner evicts

A node silent for `recall_timeout` (30 s) is evicted. An open that waits for a silent node therefore waits up to that node's `session_lease` (10 s) if its session ends by itself, or `recall_timeout` plus `session_lease` if it renews but does not answer, plus the fence.

**A node that says "still writing" is not silent.** A flush can wait for a placement group with fewer than `min_live` members up, for as long as they are down. Evicting its node for that would fail every file the node has open and lose what it buffers, for a fault of the disks. So the daemon answers a repeated recall with the word a [drain](freeing-space.md#truncate) uses (`RegDraining`), naming the recall as its acknowledgment does, while a write its flush waits for is at a disk. The word is no acknowledgment, and the open goes on waiting.

**That wait has no limit.** A node that says "still writing" because it alone cannot reach healthy disks holds up every other node's open of the file for as long as that lasts; `status` names the file, the node and what it waits for, and an operator evicts it. A limit is a [later item](../checklist/phase-7.md) (**An owner's limit on "still writing"**).

**With the control plane down, a restarted daemon answers no recall,** since its new incarnation cannot be acknowledged ([below](#restarts-drains-and-new-owners)). The owner counts it silent after 30 s and asks for its eviction, which the control plane decides once it is back.

### The writer commits a new `mtime` before its first store

Before a daemon's first store to a file that no `fsync`, `close` or last release commits, it commits a new `mtime`: the stored one plus 1 ns, read in the commit's own `Txn`. "First" counts from an open the owner answered with a mode, a recall it carried out, or its adoption of the file from a predecessor. A store here is a direct write or append, a recall's flush, an `fdatasync`, or a write sent through for want of a [space grant](file-frontend.md#client-design).

A writer fenced before its `close` never commits its own `mtime`. Without this rule a node holding pages from before that store would reopen the file with `keep_cache` and read them (`neg-writer-no-mtime`). Once per open or recall is enough, since a node that caches the file after the commit either recalls the daemon first or opens it direct. The rule sits with the writer because only the writer knows it stored. An open answered "Tier 1" owes none, since Tier 1 promises close-to-open alone and [the raise to Tier 2](#turning-tier-2-on-and-off) commits or recalls every open file. It costs at most one MetaStore write per open or recall that stores before its `close`.

**So a database pays for one `fdatasync`, not for each.** Under Tier 1 every `fdatasync` must commit a new `mtime`: another node can open the file and cache its pages between two of them, and nobody tells the writer. In a mode, no other node can cache the file while the writer has it open for writing. The invariant: *once a node in a mode has stored something, the stored `mtime` is newer than every `mtime` under which another node still holds pages of the file.* It holds from the first store on, whoever dies afterwards:

- **The writer's node is fenced:** the owner has nothing to do for the file. The next open finds an `mtime` its node's pages do not have, and drops them.
- **The writer's daemon dies and a successor takes over:** the successor owes the commit again for each file it adopts in a mode, once.
- **A program sets the time back with `utimes`** after the first store: an open compares the `ctime` too, which moved.

### Rejected, on entering

- **Writing the drop at every recall, or at a successor's first recall of each file:** the second drop above.
- **Dropping the pages at the recall,** from a thread of its own on a cloned descriptor (`FUSE_DEV_IOC_CLONE`): Tier 1 rejected it, and here it buys only mapped readers.
- **Showing the counter to `stat` too, and storing it at each `close`.** A reader's `close` then destroys the time another node set: `rsync -t --inplace` on A sets a file's old time, B, which had only read the file, closes it, the time becomes "now", and the next `rsync` copies the file again, every night.
- **Refusing a mount without the mapping flag:** an upgrade would restart every pod.
- **For the first store's `mtime`:** the owner committing as the file enters WriteShared, which misses writers it never saw store; and the owner moving the `mtime` when it drops a fenced writer, before it answers the next open. That would save the one commit left, but the owner may have died together with the writer. The new one waits for the writer's session until its fence and never learns which files it had open, so it cannot know whose `mtime` to move, short of a durable record of every open for writing.

## While WriteShared

- **Data:** every read and write goes to the chunk primary, which orders them, at one network round trip per I/O. Write-sharing is rare in homelab workloads, so this is acceptable.
- **File size:** a write that extends the file stores its bytes, then commits the size in the MetaStore, then is acknowledged, so a reader on another node never sees a size covering bytes not yet stored. A drain that cuts the file while such a write waits to commit cuts that write too: it is answered as one that came just before the truncate, with no size commit, or the size would grow back over the purge's zeros. A reader learns the size at the owner: an old handle through step 4's answer, and a direct read that reaches the size the daemon last read by reading it again before it answers. A `copy_file_range` reads its source by the same rule, or a copy of a file that grew elsewhere would stop short and pass for complete; it holds neither file while it waits for a recall of the other.
- **Time:** a daemon that stored into the file commits its `mtime` at most once a second while the writes go on, and at the latest a second after the last one. Without it a file written in place for hours would show no change to `make`, `tail -F` or a web server's file cache on another node. It costs one MetaStore write a second for each file and node that writes it, and its answer tells the writer [when it is alone again](#leaving-writeshared). `utimes` counts as the commit of the writes before it, so the timer never moves a time a program set.
- **Appends** take turns under the file's append key: [Appends from several nodes](shared-appends.md).
- **Mapped pages** get no message of their own. FUSE does not tell the daemon when a file is mapped, and the kernel never revalidates a mapped page on access (spike T5b). So a mapped page of a write-shared file lasts until its node next takes attributes whose size or `mtime` changed: from a `stat` or an open by path, once a writer's commit moved the stored `mtime`, or at once from a `read()` through a cached handle opened before the switch. Each drops every page of the file. A `read()` through a direct handle fetches nothing, so a program that maps the file and reads it through another descriptor never refreshes its mapping that way. That is about the level of the Linux NFS client. A program that maps a file another node writes, and polls the mapping for changes, sees none; shared-writable `mmap` across nodes stays a non-goal.

Rejected:

- **An `mtime` commit per write,** as an NFS server makes, which doubles the cost of each small write; and none before `close`, which hides the writes.
- **The writing node telling every member's daemon after each write to drop its kernel's pages,** with a mount option (`mmap_sync`) making the write wait for them: the page drop rejected above.

## Leaving WriteShared

The mode follows from the registry, so it changes as a node closes the file: ReadShared once no writer is left, Exclusive once one node is. No recall is needed, as nobody caches in WriteShared. A node learns of it from the owner's next answer that names a mode, under the [number rule](#which-message-is-newer):

- **The answer to an open:** the new handle is cached, and the file's old handles trust their attributes again.
- **The answer to a commit of the size or time:** a logger that opens its log once, and that someone on another node ran `tail` on for a minute, buffers again within a second of its next line. Without this it would send each line to the disks until it restarts.

A node that only reads, and never opens the file again, is told nothing: each `read()` through its old cached handle still asks for the attributes, at a round trip to the owner, and a direct handle stays direct until it is closed.

Rejected: a message from the owner when the mode loosens, a second message type with its own losses and resends, for what the next answer brings.

## Restarts, drains and new owners

### A daemon restart

A daemon restarted by [descriptor handoff](file-frontend-ops.md#daemon-restart-and-upgrade) keeps each file's mode. The state memfd lists, for every file it holds in a mode, that mode, which handles were opened for writing, and the revalidation mark, written in each pass before the pass's replies and acknowledgments leave. A successor:

- **opens a write-shared file direct, revalidates its old handles,** and shows their reads an `mtime` past the clock;
- **owes the first store's `mtime` commit for every file it adopts in a mode,** since the memfd does not say whether its predecessor still owed it;
- **says again what the owner may not have heard.** The memfd keeps a file's entry until the owner answered the last message about it. So if the predecessor died after an application closed its last handle for writing, and before the owner heard "no longer writing", the successor sends it, or the file would stay uncached for everyone. The same goes for a file whose open the owner registered and no program ever got;
- **acknowledges no recall until its new incarnation is acknowledged,** as it answers no drain, since its predecessor's last flush could still reach a primary after the recalling node's writes. A recall the predecessor read and never acknowledged comes again at the owner's next resend.

The newest term and number need no place in the memfd: an answer to a request of the predecessor never reaches the successor, and the successor's own requests are newer.

### A drain beside a recall

A [drain](freeing-space.md#freeing-space) and a recall of one file are two messages, each answered once its own steps are done, in either order, at most one of each pending per file. They share only the flush:

- A recall that finds a drain's flush in flight waits for that flush and no further.
- A recall's flush that extends the file waits for a pending purge as every extension does, which the drain ends by cutting the node's writes past the new size.
- Neither holds the file while it waits.
- A drain drops the kept last block too, and holds new writes and attribute changes the kernel asks for, never the recall's step 2.
- A drain that lowers the size the kernel was shown drops the kernel's attributes, so that the answer the kernel fetches next cuts its pages past the new size (`SeenAfterDrain`, `neg-drain-no-drop`), unless the [mark](#one-drop-never-two) is set: every answer there already carries the size read at the owner.
- A drain asked again after its purge ran cuts nothing: the node cuts only while the answer's own read shows the purge pending (`neg-drain-late-ask`), and cutting twice while it is pending is safe (`ci-drain-resend`).

A truncate recalls no one, and its drain meets no append in flight on a live node, since the truncate waited for the [append key](shared-appends.md).

### A new owner

Every new term of the inode's group starts a [grace period](metastore-keys.md#grace-period), a planned leader transfer's as a crash's. The registry is learned again from re-registrations, which say whether the node has the file open for writing (`neg-rereg-no-wrote`).

- **What goes on meanwhile:** I/O on open handles, size commits and append keys, as none needs the registry. A commit is answered "no change". An open is refused, and the router sends it again after its election wait (1 s).
- **A recall pending at the old owner ends with it.** The open it held is refused until the grace period ends, and recalls again in the new term if it still needs to.
- **The grace period ends only once the owner knows whether Tier 2 is on:** the format level and the volumes' `cache` settings come with the session table it waits for anyway, fetched after its term began. A node learns them from the control plane, so one that was cut off from it can win an election without them. It would take the file for Tier 1, and two writers would each go back to buffering (`neg-owner-lags-level`).
- **At its end every file open on two or more nodes, one of them for writing, has every member recalled.** The old owner may have died before the recall reached a node, or before the answer that would have turned a mode on. A node that revalidates already only acknowledges. So a re-registration need not say which mode the node holds. The owner sends these recalls a bounded number at a time.

What a planned transfer costs: opens in the group wait for a session-table fetch and one re-registration round, and up to about 2 × `session_lease` when a session does not answer. Planned transfers come from voter-replacement plans and upgrades, and the [upgrade walk](file-frontend-ops.md#daemon-restart-and-upgrade) moves a node's leaderships off before it stops the node's processes, so the node's own daemon still answers the new owners' asks.

### Rejected, on restarts, drains and owners

- **Learning the mode from the owner at re-registration:** the successor answers the kernel before any answer could come back.
- **One message for a drain and a recall:** a truncate would wait on cache steps it does not need, and a recall on chunk writes in flight it does not need.
- **A drain's ask naming the truncate it is for,** by a version on the purge entry: a counter in the entry and the message for what the answer's read already shows. **The mount reading the purge entry itself before it answers:** a truncate committing between the two reads has the answer counted for it without its cut (`neg-drain-decide-at-take`).
- **Handing the registry over at a planned transfer:** a message carrying members, writers, modes and pending recalls and drains, a rule for when the old owner stops answering, a target that takes it only in the very next term, an orphan scan started without a grace period's end, and all of it in the recall and the purge models, to save that pause. One path serves a crash and a transfer.

## A truncate waits for the drain

`truncate` commits the new size and a [purge entry](freeing-space.md#freeing-space) in one `Txn`. Until another node with the file open has drained, it still goes by the old size: it acknowledges a write that the truncate cuts, and its direct reads return cut bytes. So **a truncate of a file other nodes have open returns only once they have drained it**, whatever the file's mode (`neg-truncate-returns-early`). `truncate`, `ftruncate`, `O_TRUNC` on any open and a `CREATE` that truncates are all truncates.

- **The ask leaves as the `Txn` commits.** The owner is the leader that applies it, and asks each member at once. Left to the purger, the ask would wait behind a large `rm -r` in the same shard. The purger later finds the drain done.
- **The `Txn`'s answer says whether another node has the file open.** If none has, `truncate` returns as it does today, at no extra cost. Otherwise the daemon asks the owner to be told when the drain is done, one round trip while every member answers. An owner in its grace period cannot know, and says so; the daemon then asks as well. A truncate sent again, to a new owner too, gets the same answer from its replay record.
- **The wait has a bound, `session_lease` (10 s), after which `truncate` returns success.** The size is committed by then, and the drain goes on for the purge. The owner counts it from when it has asked every member, so never within a grace period: a member it has not heard of yet was not asked, and would go on writing past the new size. Without a bound, `cp new f` on one node would hang behind another node's broken disk group.
- **No node waits while it holds the file.** Two nodes that truncate one file each wait for the other's drain; if either held the file, neither could drain, and both would be evicted.

**What the bound leaves open.** A member that says "still writing" holds its new writes while it drains, and one cut off from the whole cluster stopped acknowledging writes when its lease ran out. One case remains: a node that still renews its lease at the control plane, but cannot reach the owner. `truncate` returns after 10 s, and that node goes on acknowledging writes that the drain later cuts, until the owner has it evicted, about 40 s after the ask (`recall_timeout` plus `session_lease`).

It is not rare: `> file`, `cp` over a file open elsewhere and `logrotate`'s `copytruncate` all do it. Each pays the drain's round trip, plus the flush of what the other node buffers.

A page of cut bytes can still outlive the drain on the node that held it (**A page of cut bytes outlives its drain**, [phase 7](../checklist/phase-7.md#phase-7-tier-2-cache-coherence)).

Rejected: letting `truncate` return first and saying that a write racing it may be cut. A program that is told "truncated", then writes from another node and is told "written", has raced nothing, and its bytes are gone.

## Turning Tier 2 on and off

**On, once.** An owner computes cache modes only once the cluster's [format level](file-frontend-ops.md#daemon-restart-and-upgrade) reaches the release that brings Tier 2. Until then it answers "Tier 1" and sends no recall. A daemon of an earlier release answers no recall, so finalize also waits until every session the table holds unfenced has a heartbeat naming a release at or above the new level (a heartbeat naming none counts as older); the check and the level's commit are one `Txn` over the session table, and from then on the control plane refuses a session whose heartbeat names an older release, so no owner ever has an older daemon as a member.

**At the raise** an owner treats its files as at a grace period's end: every file open on two or more nodes, one of them for writing, has every member recalled. A registration made before the raise does not say how the file was opened, and counts as one for writing. For a file open on one node the owner commits a new `mtime`, since other nodes may have cached it under Tier 1 and its holder, whose open was answered "Tier 1", owes no commit of its own. A grace period's end that turns Tier 2 on does the same, which covers an owner that failed over before those recalls were answered. It costs one MetaStore write per such file, and a file that several nodes only read stays uncached until those nodes close it, once per file.

**Off, at any time.** The format level never goes back, so Tier 2 has a switch of its own: a volume's `cache` setting takes `auto` (the default), `close-to-open`, which turns its recalls off, and `none` ([Uncached volumes](old-handles.md#uncached-volumes)); a cluster setting says what `auto` means, Tier 2 unless changed. It exists so that a user who meets a bug in the switch can go back to Tier 1 the same minute, where `none` runs the same new code.

- **The owner alone decides,** from the setting it learns the way it learns the format level, so nodes that hear of a change at different times never disagree.
- **Turned off,** it lets a pending recall finish, then answers "Tier 1", and each node goes back to Tier 1 as it takes such an answer.
- **Turned on again,** it does what the raise does. An answer "Tier 1" still on its way is older than the recall that follows, by its number (`neg-tier1-no-number`).
- While it is off, two nodes that write one file overwrite each other's buffered bytes, as in Tier 1.

Rejected, for the raise:

- for the commit, the holder committing before each store no `close` or `fsync` commits, which costs a long-lived Tier 1 open a `Txn` for each write it sends through; and the daemon owing the commit from when it learns of the raise, which misses stores between the owner's raise and the daemon learning of it;
- counting an older daemon's session a writer of every file it opens, which cannot reach its cache, as it never acknowledges a recall; holding each file's switch until every member speaks Tier 2, which puts each registration's release in the registry; and refusing an older daemon's opens at once, which a rolling upgrade would meet on every node not yet upgraded.

## Failure classes

Configurations are in `models/recall` unless named otherwise; each `neg-` configuration removes one rule, and `scripts/model-rules.tsv` names its Go plant and test, or the phase 7 item that owes them. What the model folds into one step or leaves out is in `recall.tla`'s header.

| Failure | Mechanism | Property | Configurations |
| --- | --- | --- | --- |
| An answer of the owner arrives after a later recall | The [number rule](#which-message-is-newer): an older answer turns nothing on | `NoStaleReadWriteShared` | `ci-modes`, `neg-late-answer` |
| An answer "Tier 1" arrives after Tier 2 was turned on again | It carries a number too | `NoStaleReadWriteShared` | `ci-modes-off`, `neg-tier1-no-number` |
| A commit is answered while a recall is pending, or in a grace period | ["No change"](#which-message-is-newer) | `NoStaleReadWriteShared` | `ci-modes`, `ci-modes-failover`; `neg-pending-names-none`, `neg-grace-names-mode` |
| An acknowledgment arrives after everyone closed the file and opened it again | One counter per term, for all files | `NoStaleReadWriteShared` | `neg-number-again` |
| A write follows the kernel's last `FLUSH` | The last release [commits](#who-counts-as-a-writer) before it tells the owner | `CloseToOpen` | Every configuration; `neg-release-no-commit` |
| A recall right after an answer that loosened the mode | The [mark](#one-drop-never-two) outlives the mode, so the recall writes no second drop | `NoStaleReadWriteShared` | `ci-modes`, `neg-mode-ends-mark` |
| A node's answer is slow while others go on | The node stops trusting its cache before it asks to write | `NoStaleReadWriteShared` | `ci-modes`, `neg-self-late` |
| An answer of a dead owner arrives after the re-registration | Asked again | `NoStaleReadWriteShared` | `ci-modes-failover`, `neg-dead-owner-answer` |
| A recalled node's flush waits for disks | "Still writing" is no silence | `NoHealthyEviction`, `SilentEvicted` | `models/asks` |
| A write acknowledged after another node's truncate returned | [The truncate waits for the drain](#a-truncate-waits-for-the-drain) | `TruncateSeen` | `ci-modes-truncate`, `neg-truncate-returns-early` |
| A recall or its acknowledgment is lost, delayed or duplicated | Resend every `ReclaimGap`; term and number on each | `NoStaleReadWriteShared` | `ci-resend`, `ci-failover` |
| A recalled node paused or cut off | Wait for the fence, never a timeout; no attribute timeout past the lease | `NoStaleReadWriteShared` | `ci-failover`, `ci-raise-lapse`, `deep-raise-lapse` |
| A fenced node's metadata request arrives after another node was given the file | The answer that names a mode [carries a session-table version](#a-mode-comes-with-a-session-table-version), the node's floor from then on | None yet in `models/recall`; the floor itself in `models/sessions` with #434 | – |
| A writer fenced before its `close` | The writer's `mtime` commit before its first store | `NoStaleReadWriteShared` | `ci-raise-lapse`, `heavy-mapped-lapse` |
| The inode owner fails over | Grace period, which ends only once the owner knows whether Tier 2 is on; a re-registration names an open for writing; every member of a write-shared file recalled at its end | `NoStaleReadWriteShared` | `ci-failover`, `ci-raise`; `neg-owner-lags-level` |
| A truncate, its drain and its purge beside a mode switch | The flush shared; step 2 never held; [one drop](#one-drop-never-two); a recall's extension waits for the purge | `NoStaleReadWriteShared`, `SeenAfterDrain`, `NeverDeletesNewer`, `ExtensionNeverExposes` | `ci-drain-zero`, `ci-drain-tail`, `deep-drain`, `deep-drain-tail` and the other `deep-drain-` configurations |
| A drain ask sent again, or arriving after its purge | A cut only while the purge entry the answer's state holds is pending | `TruncatedBytesZero`, `NoRegrowOverPurge` | `ci-drain-resend`, `deep-drain-resend` |
| A mapped page of a write-shared file | Every page dropped at a fetch that finds the stored `mtime` moved | `MappedFresh` | `ci-mapped` |
| Daemons of an older release during an upgrade | Finalize waits; full recall at the raise | `NoStaleReadWriteShared` | `ci-raise`, `ci-raise-lapse`, `deep-raise-lapse` |
| A daemon dies beside a commit, a truncate's drain or an append | The successor reports what no commit carried, shows its kernel a new `mtime` of that file, owes the commit again, is asked for the drain again, and frees the append key before it stores the resent append | `LockCarriesWrites`, `UncommittedOwed`, `TruncateSeen`, `AppendsKept` | The `ci-restart` and `deep-restart` configurations; `neg-restart-old-mtime` |
| A daemon dies mid-recall, or holding modes | Modes and the revalidation mark in the state memfd; no recall acknowledged before the incarnation | `NoStaleReadWriteShared`; the incarnation's rule in none | `ci-modes-restart`, `neg-restart-trusts-mode` |

## Map

- **Spec:** `models/recall/recall.tla`; `models/asks/asks.tla` for whom an owner's wait evicts; `models/sessions` for fencing.
- **Code** (phase 7): the owner's registry, modes and recalls in `internal/meta`; the daemon's steps in `internal/fsclient`; the simulated kernel in `internal/sim` (`sim.Mount`).
- **Settings:** a volume's `cache` (`auto`, `close-to-open`, `none`) and the cluster's meaning of `auto`; `recall_timeout` (30 s), `session_lease` (10 s), `ReclaimGap` (100 ms), `PurgePoll` (10 ms).
- **Facts** (phase 7): each open file's mode, members, writers and pending recall, at the owner.
