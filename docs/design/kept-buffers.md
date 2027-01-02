# What a crash keeps

A mount's daemon answers a `write()` from its buffer, before any disk has the bytes. This page is how those bytes outlive the daemon: a crash loses no acknowledged write, and the next daemon sends them on as if nothing had happened. A mount that no [holder](file-frontend-ops.md#the-holder) keeps ends with its daemon, so it keeps nothing. The protocol is `models/keepbuf/keepbuf.tla` ([Map](#map)).

It exists because telling of a loss is not enough. PostgreSQL on a mount lost committed rows after its daemon was killed (issue #494): a backend read the old page, changed it and logged it whole. The rules of [Lost writes](lost-writes.md#lost-writes) stop that, but at the price of a database that fails and recovers after each crash, and with [gaps](lost-writes.md#what-the-rules-leave-open): a program that takes a file's size from `fstat`, or one on another node, still builds on the loss.

## The rule

**The buffers and an index of them lie in the mount's state memfd, which the [holder](file-frontend-ops.md#the-holder) keeps too. The successor takes each file's buffers as its predecessor had them, and goes on under the rules of a daemon that never died.**

```mermaid
sequenceDiagram
    participant P as Program
    participant D as Daemon
    participant M as Memfd, also the holder's
    participant S as Successor
    participant N as Storage nodes
    P->>D: write()
    D->>M: the bytes
    D->>M: the entry: which bytes of which file
    D-->>P: done
    Note over D: kill -9
    S->>M: state, entries, bytes
    S->>N: its new incarnation, which fences D's messages
    S->>N: flush, under the same session
    S->>N: commit of the size
    S->>M: the entry goes
```

**Why it is right.** A daemon's crash becomes a pause. Its successor holds the same session, so the file's lock, its open and its place in a drain are still the node's: whatever another node had to wait for, it still waits for. What the predecessor had in flight is refused before the successor sends anything, by the [incarnation](sessions.md#counting-the-lease) it already waits for. So a flush the predecessor sent can only land before the successor's, and landing twice stores the same bytes. And no promise is given back early, since an entry stays until its flush and its commit are done, and goes before the daemon tells anyone so.

## Promises

- **A daemon's crash loses no acknowledged write** and shows no older size or bytes, however many crash one after another, a crash in the successor's own flush included (`CrashLosesNothing`). The exceptions are the losses below.
- **A loss that does happen is told**, by the rules of [Lost writes](lost-writes.md#lost-writes) (`NoSilentLoss`).
- **A kept write does no harm later.** It never lands over a newer write, of this node or of the next holder of the file's lock (`NoOldOverNew`); it brings back no byte a truncate cut and no size (`CutStaysCut`), and no chunk of a deleted file (`NoChunkOfDeletedInode`).
- **A `close` or `fsync` that returned leaves nothing to land**, one that failed included: the bytes go before anything that may fail the call without them, as another node may write over them from then on.
- **No file ever takes another's bytes** (`NoStrangeBytes`).
- **An append is in the file once** (`AppendOnce`), though the kernel sends it again after a crash.
- **No commit takes back a size another node's write reached** (`NoSizeLowered`).

**What is still lost**, and told as today:

- **The node dies**, or its kernel, or its power: the memfd is memory. A program that needs its data past that calls `fsync`, as on any filesystem.
- **The holder is gone when the daemon dies**: the mount itself ends, and its programs get "Transport endpoint is not connected".
- **The session ended first**, as the next daemon came more than a lease (`session_lease`, 10 s) after the last renewal. Another node may have taken the file's lock and written since, so the buffers are dropped.
- **The disks refuse the flush**: a full log, or a volume being deleted.
- **A release that knows no entries takes the mount**, in a rollback after a crash.
- **More files than the index has entries hold unsaved writes at once**: those past it are kept in the daemon alone.

## The memory

The state memfd is sparse, and its two state slots end at 2 GiB. Behind them lies the *kept area*: a header, the index and the buffers, the mount's write-back share of 32 MiB. The daemon maps the area shared and hands the buffer part to a pool of its own, so buffering a write stays one copy into mapped memory.

**Same memfd, not a second one.** The holder and its protocol do not change, nor does what a daemon hands over: a device and a state. An older release that finds a third descriptor refuses the mount, but it never looks past the slots.

**An index entry** is for one file and has two copies, each with a number and a CRC-32C, as the state has. A change is written over the older copy, its number last, so a crash in the middle leaves the entry as it was. The CRC tells a half-written copy. It holds:

| Field | Why |
| --- | --- |
| The generation | An entry counts only if the state names it ([below](#which-entries-count)) |
| The inode, and for each of the file's buffers, up to three, its place and size and the range of the file it holds | What to flush, and where the next write joins. Two are of [chunks on their way](file-frontend.md#writes-and-the-write-back-buffer), which the successor sends again before it sends the third |
| The end of the file's answered writes no commit carried | The size to commit, also when the bytes are flushed already or were written through. A write that syncs is answered once committed, so it is never counted here |
| The `ctime` the furthest write was made under | A truncate's drain cuts the claims of writes from before it, and only those |
| How far past the kernel's offset the last append under a lock was placed | The kernel undoes a [failed direct write](failed-direct-writes.md#failed-direct-writes) by a truncate to the size it holds, which knows nothing of that; without it the successor would take an answered append for the failed call's |

Two things a running daemon knows are not in it, as a successor does without. The `mtime` it commits is the time of the `fsync` or `close` that commits. And once the disks refuse a successor's flush, the file shows the committed size, where a live daemon shows the end of the writes that landed; the loss is told either way.

**The bytes have no checksum.** A later write changes buffered bytes in place, so a crash in that copy leaves some of each. Those bytes belong to a write nobody was answered, which the kernel sends again, and a write in flight may show in part; a checksum would make the successor refuse the earlier, answered bytes around it. It would also double the cost of a 128 KiB write.

**The daemon alone writes the area, and only one daemon.** One loop serves a mount, so an entry has one writer. A successor first takes a POSIX lock on the memfd (`F_SETLK`), which the kernel ties to a process and frees only once the process has let go of its memory; if it is refused, a predecessor still runs, and the successor waits up to `session_lease` for it, after which it stops and leaves the mount to the holder. A process loses its POSIX lock when it closes any descriptor of the file, so the daemon keeps every one it has.

### The order of writes

Each line is a step the next one relies on, with the configuration that breaks without it:

1. **A write:** the bytes, the entry, the answer (`neg-entry-before-data`, `neg-answer-before-entry`), and before the entry, for an append the daemon placed, [the state that lists it](#an-append-sent-again) (`neg-append-again`). A write sent through past the size sets its entry's end between the chunk's answer and its own (`neg-entry-no-end`).
2. **A buffer that grows:** the new buffer filled, the entry, the old buffer freed (`neg-reuse-first`).
3. **A flush:** sent, answered, the entry without its bytes, the buffer freed (`neg-clear-at-send`). Two of a file may be on their way at once, answered in any order, while a third buffer fills: each answer takes its own bytes out of the entry and no others (`neg-behind-cleared`), and no write joins bytes on their way (`neg-behind-joins`), as the answer would let go of it unsent.
4. **A commit:** answered, the entry gone. One the metadata leader refuses, as another node changed the file meanwhile, is made again from the file as it now is, and the entry stays (`neg-commit-changed-clears`). A successor may find the size committed already, by a commit whose answer its predecessor never saw; that entry goes too, once it reads the file and before it lets go of it, though nothing is left to send but a new `mtime` (`neg-covered-kept`).
5. **Letting go:** only after that, whatever counts on the flush: the next write of those bytes sent through, a punch, a truncate of the node's own, a copy into the file, an unlock, a drain's answer, a release at the owner. A truncate's drain takes the size it cuts out of the entry before it answers, while the daemon itself drops that claim only with the reply; the purge may run between the two (`neg-clear-late-own`, `-lock`, `-cut`, `-close`, `neg-close-unsettled`). Which calls end a claim on the size is the live daemon's rule, and the entry follows it: a truncate or `fallocate` of the node's own ends it once the stored size covers the writes, or a successor would show the old size over another node's later, lower cut; another node's truncate ends it with the drain, and until then a successor's reads stop at the cut; a settle's drain ends none, and marks the end the entry holds.
6. **A loss:** the state that tells of it, the entry gone, the buffer freed (`neg-clear-before-loss`).

**The state is written in the middle of a step for a loss.** The daemon writes its state once per pass, after the machine has handled an event and before any answer leaves. That is too late here: in the one step that learns of a refused flush, the machine also frees the buffer and takes in the write that waited behind it, whose entry would replace the lost bytes' own while no state tells of them. A crash there would lose an acknowledged write in silence. So the machine reaches the area through four calls: set an entry, clear an entry, write the state now, and draw a new [generation](#which-entries-count) for the next state to name. It makes the third before it touches the entry or the buffer, for a refused flush, a release's commit that failed and a session left. These are rare, so a state write in the step costs nothing that matters. An append under a lock makes the third call too. If that write fails, the holder is told to drop the mount, as after any failed state write, and the daemon goes on alone; if the holder does not answer either, the daemon stops there, before the entry or the buffer goes and with nothing sent, and its successor goes on from the state before.

**The same holds on arm64.** The order that counts is the program's own, not the order another core sees while the daemon runs, since the successor looks only after the daemon has ended. A kill falls between two instructions, on both architectures: every earlier store was made and no later one. The kernel's own barriers at the exit and at the lock's hand-over put those stores before the successor's reads. So no barrier is needed for a crash. What must not happen is that the compiler moves a store: the entry's number is stored with `sync/atomic`, which Go moves nothing across. On each of x86 and arm64, 1,500 kills lost no answered write and left no entry before its bytes ([kept buffers spike](spikes.md#appendix-kept-buffers-spike)).

### An append sent again

The kernel sends a write again if the daemon died before it answered. That is harmless where the kernel gives the offset: the bytes land over their own first copy. But an `O_APPEND` write made under a lock of the file is placed by the daemon, at the end of the file as it knows it ([Locks](cache-coherence.md#locks)), and a successor's end already counts the kept first copy. The append would go in after itself (`neg-append-again`).

The mount's state lists each append in hand with its request number and its place, and a successor puts a resent one back there. Two rules make that list enough, with nothing in the entry:

1. **The state lists the append before its entry is set.** The state is otherwise written at the end of a request, before its answer, and an append that is buffered and answered in one go was in no state at all.
2. **Every state lists it until it is answered,** a successor's too, though its bytes are flushed and its size committed meanwhile, as a second crash may come before the answer (`neg-append-forgotten`). The list is no part of the entries, so no generation voids it, and a daemon of the release before, which knows the list but no entries, hands it on.

**The first rule costs a state write in the middle of a request,** and the list's end one more: 0.4 µs each with 10 files open, 1.2 µs with 100 and 17 µs with 1,000. So the daemon makes it only where the list decides the place: not where the file has no lock and no lock request, the append went to the kernel's own offset and the newest state is current, as for most loggers. Such an append finds the same offset again.

### Which entries count

The state names a *generation*, and an entry counts only if it carries that number. A daemon draws a new one, above every earlier one:

- **When it makes the area**, for a new mount or after a state that names none: its start time on `CLOCK_BOOTTIME`, in microseconds.
- **When it leaves its session,** or finds that its predecessor's ended: one more than the last, which stays below every later start's, as no daemon leaves a session each microsecond. The one state write that names the new session and the losses also voids every buffer of the old one, before the daemon clears them (`neg-leave-keeps-generation`, `neg-flush-new-session`).

An entry of a file the state lists no handle of is dropped and told too: the node's open is what keeps the file's chunks from being freed, and without it a flush may bring one back. So is one whose bytes the area can't give, as two entries name one place; both only after a fault, as no daemon leaves either.

The generation, the area's layout version, the volume's pool and a byte of marks for each handle follow the state as its losses do, behind the part older releases read. They are written before that part, always: a state found whole without them would void every buffer. The pool is there for the successor's [first heartbeat](#what-it-costs), which goes out before it can read the volume's record.

**A handle's marks** say what a successor can't work out from the entries:

- **It still has an old loss to report.** The state calls a handle lost for two reasons: it was never told of an old loss, or its file has unsaved writes, which an older release would lose. A successor that takes the writes back clears the second and must keep the first, or the handle's `EIO` is dropped.
- **Its file's writes have no entry,** as the index was full, and died with the daemon. Without this mark a file whose handles are called lost and that has no entry lost nothing: the daemon flushed and committed the writes, cleared the entry, and died before its next state.
- **The open file is `O_DIRECT`,** and **a direct write of its file failed** whose undoing may still come. By these a daemon tells the kernel's truncate from a program's where [nobody can say who sent it](failed-direct-writes.md#a-caller-that-cant-be-told). A successor without them takes the kernel's for a program's, cuts an answered append that was placed past the kernel's offset, and answers 0.
- **The handle only reads.** A flush refused after the restart is then still counted as a loss when no writer has the file open.
- **The old loss is gone from the file,** which was cut to no bytes since. The writer is still told at its `close` or `fsync`, but reads of what was written since are not refused.

**A handle called lost is no loss by itself** where the state names a generation. An entry goes in the middle of a request, at a commit or at a drain's cut, and the state that no longer calls the handle lost is written at its end. A daemon that dies between the two leaves a lost handle and no entry, though every write is stored, or cut. So a successor tells of a loss only where the state has a mark or lists the loss itself, or where an entry can't be read. An unreadable entry names no file, so then each file called lost that has no entry counts.

### Upgrade and rollback

- **From today's release:** its state names no generation, so nothing in the memfd counts. The successor goes by the handles' marks, as today, and draws a generation.
- **Back to it:** the older release reads the slots alone. The daemon goes on marking the handles of a file with unsaved writes lost, so the older one tells of them after a crash. It writes a state that names no generation, so a newer release that comes after it takes none of the entries it left (`neg-no-generation`). A handle that state calls lost gets the mark of an old loss in the next state that names a generation.
- **A planned stop** flushes and commits first, and a write answered after that is [stored before its answer](file-frontend-ops.md#a-daemons-stop). So neither direction loses anything unless the daemon crashed or gave up on a commit after 8 s.
- **Another layout** has another version in the area's header; this one's is 2. A release that finds a version it does not know treats the area as the release without one does: unsynced writes the old daemon left in its buffers are lost, and told. It leaves some in the two cases above.

### What the holder must do

Nothing new. The holder keeps the memfd it keeps today, for as long: while a daemon that crashed may come back. It now holds up to 34 MiB per busy mount and pod data rather than names of handles, both behind a socket that serves root alone. A holder that restarts gets the same memfd again from the running daemon.

### A daemon that dies on what a buffer holds

A buffer may hold bytes that crash the daemon that flushes them, and then its successor, and so on. Today the CSI mounter ends that: it waits 1, 2, 4, 8 and 16 s between restarts, so after a few of them the session's lease has run out and the buffers are dropped. Where another node waits for the file, the control plane also ends the session of a daemon that keeps restarting ([sessions](sessions.md#sessions-and-fencing)).

A host that restarts the daemon at once would renew the session each time, and nothing would end it. The rule for such a host:

- **The start that finds 3 drops everything.** The area's header counts starts. A successor adds one before it reads any entry. The count goes back to 0 once an adopted entry is gone, or once the daemon has served for `session_lease`.
- **It drops all files, not one,** as no start can tell which buffer killed the last one.
- **It drops them as a session left does:** one state write tells of the losses and names a new generation, before it looks at a buffer (`ci-giveup`, `neg-giveup-keeps-generation`).

It is built together with the first holder that restarts so fast, systemd's descriptor store, for which the daemon has no code ([the item](../checklist/later.md#phase-6)).

## What it costs

- **23 ns per write** for the entry on a cloud Xeon and 12 ns on an arm64 VM, against 187 and 105 ns to copy 4 KiB and about 5 µs for the FUSE request around it ([kept buffers spike](spikes.md#appendix-kept-buffers-spike)). The bytes cost what they cost in private memory.
- **No more memory on the node:** the buffers move out of the loop's pool. The index takes 2 MiB if every entry was ever used. Pages once touched stay, as the pool's do.
- **More on the pod's bill.** The kernel charges a page of the area to the container that first touched it, and keeps charging the pod once that container has crashed and gone. The new container pays nothing for them, even as it writes them again, but the pod's limit counts them beside the new daemon's own memory. So a limit on the mounter's pod, where the chart sets none, needs 34 MiB for each busy mount on top of what its daemons use, or a restart ends in an out-of-memory kill. The charge was measured with control groups of versions 1 and 2, the kill with version 1. A successor that drops the area, for a session's end or an unknown layout, punches it (`fallocate`), which gives the memory back.
- **The first check of the volume's size after a restart reads more:** the attributes of each file with kept writes past its committed size, once, as only what they add is growth, not the whole file.
- **A restart does more:** up to 32 MiB to flush, the chunks that were on their way as soon as it may write, and the rest of each file's at its next read, sync, close or write that does not join. The successor counts those blocks as buffered from its first heartbeat, so the [space grants](file-frontend.md#space-grants) of other nodes leave room for them.
- **One more thing that must be right.** An entry forgotten after its flush is worse than a lost one: it writes old bytes over new ones after some later crash. The order above is therefore checked by the seeded runs, which end daemons at random points of it, and by a test for each rule that plants it out, not by review.

## Decisions

- **Rejected: writing through**, so that no buffer exists. Every write would cost a round trip to the chunk's primary, about 1 ms against 5 µs, for a case that needs a daemon to die.
- **Rejected: the whole state written for each write** (issue #493). It takes 0.5 µs with 100 files open and grows with their number, and the bytes would still need a place.
- **Rejected: a journal on the node's disk.** It would survive the node's crash too, but only with a disk flush per write; without one it promises what memory does. Client nodes need no disk of ours, and a journal found after the session's end is as useless as the buffer.
- **Rejected: flushing after the session ended**, if the file looks unchanged. Its owner freed the lock and closed the open, so nothing holds back a truncate or a deletion between the look and the flush.
- **Rejected: an append's number and place in the entry,** which would save the state write. It takes three more rules: the entry stays past its commit until the append is answered, its place counts under any generation, and a file's next append waits for the answer to the last, which holds up the pieces of one large append. The list has to exist beside it, for an append sent through, which has no entry until its bytes are stored.
- **Rejected: failing or redoing an append at its new place.** Failing it gives an error for a write that is in the file. Dropping the kept first copy, as a crash does today, drops an entry that may hold earlier, answered writes too.
- **Rejected: the last write's time in the entry.** A successor commits the time of the call that commits, as today, which is later, so other nodes drop their pages all the same.
- **Rejected: a session number in each entry** beside a rule for older releases. The generation covers both.
- **Rejected: a log of writes** in place of a buffer and an entry. The successor would replay it, a second way to do what the flush does, and overwrites would fill it.
- **The index is bounded, at 8,192 files.** With 32 MiB of buffers in blocks of 4 KiB no more can hold bytes; the rest would be files that owe a size alone. A file past the bound is told of as lost after a crash. Rejected: committing its size before each answer, a second write path for a case no workload is known to have.

## Failure classes

| Failure | Handled by | Checked by |
| --- | --- | --- |
| A crash between any two steps of a write, a flush or a commit | [The order of writes](#the-order-of-writes) | `NoSilentLoss`, `CrashLosesNothing` (`ci`) |
| A crash in the copy of an entry | Two copies | `neg-entry-in-place` |
| The dead daemon's flush lands late | The successor sends nothing until its incarnation is acknowledged | `neg-flush-unsettled` |
| The dead daemon's commit lands late | The metadata leader refuses it once a successor is served; before that, its transaction compares the size and the `ctime` | `ci-cut`, `neg-commit-size-unchecked` |
| The kernel sends an append again | [The state lists it with its place](#an-append-sent-again) | `ci-append`, `ci-append-drop`, `ci-append-other` |
| The owner asks again for a drain that ended | It cuts only writes from before its truncate, by their `ctime` | `neg-late-ask-cuts` |
| Another node writes, truncates or changes the mode of the file under no lock | As for a live daemon | `ci-nolock`, `ci-shared` |
| Another node takes the lock, truncates or deletes the file | It waits for the session, as for a live daemon; the entry goes before the daemon lets go | `ci`, `ci-cut`, `ci-unlink` |
| The session ends between the crash and the flush | The buffers are dropped and the loss told | `ci`, `neg-flush-new-session` |
| The disks refuse the flush, or one or both of two | The state tells of the loss before the entry goes; the other's bytes stay in it | `ci-refused`, `neg-clear-before-loss` |
| A buffer whose flush crashes each daemon | The mounter's restarts back off past the lease | `ci-giveup` |
| An older release has the mount in between | No generation in its state | `ci-older` |
| A new primary | The chunk client sends again, and one incarnation's write applies once | the epoch model's resends |
| A predecessor that still runs | The POSIX lock | (no spec checks this) |

## Map

| What | Where |
| --- | --- |
| Spec | `models/keepbuf/keepbuf.tla`; what a loss still does, `models/loss/loss.tla`; the code checked against it, [the kept buffers' traces](conformance-traces.md#the-kept-buffers-traces) |
| Buffers, entries, adoption | `internal/fsclient`: `writeback.go`, `kept.go`, `adopt.go` |
| The area, state, memfd, holder | `internal/frontend/fuse`: `kept.go`, `keptarea_linux.go`, `state.go`, `statelosses.go`, `statekept.go`, `holder_linux.go` |
| Settings | the mount's write-back share ([tech debt](../tech-debts.md#workaround-a-mount-buffers-at-most-32-mib)), `session_lease` |
