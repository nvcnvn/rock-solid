# What a crash keeps

A mount's daemon answers a `write()` from its buffer, before any disk has the bytes. This page is how those bytes outlive the daemon: a crash loses no acknowledged write, and the next daemon sends them on as if nothing had happened. Not built yet: **Write-back buffers that outlive the daemon** in the [build checklist](../checklist/phase-6-restarts.md) builds it, and until then a crash loses the buffer and [says so](lost-writes.md#lost-writes). The protocol is `models/keepbuf/keepbuf.tla` ([Map](#map)).

It exists because telling of a loss is not enough. PostgreSQL on a mount lost committed rows after its daemon was killed (issue #494): a backend read the old page, changed it and logged it whole. The rules of [Lost writes](lost-writes.md#lost-writes) close that only for a program that stops in the instant its `fsync` fails, and that runs on one node ([What the rules leave open](lost-writes.md#what-the-rules-leave-open)).

## The rule

**The buffers and an index of them lie in the mount's state memfd, which the [holder](file-frontend-ops.md#the-holder) keeps too. The successor takes each file's buffer as its predecessor had it, and goes on under the rules of a daemon that never died.**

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
- **No file ever takes another's bytes** (`NoStrangeBytes`).

**What is still lost**, and told as today:

- **The node dies**, or its kernel, or its power: the memfd is memory. A program that needs its data past that calls `fsync`, as on any filesystem.
- **The holder is gone when the daemon dies**: the mount itself ends, and its programs get "Transport endpoint is not connected".
- **The session ended first**, as the next daemon came more than a lease (`session_lease`, 10 s) after the last renewal. Another node may have taken the file's lock and written since, so the buffers are dropped. A daemon that dies again and again on what a buffer holds ends this way too, once its restarts back off past the lease.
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
| The inode, the buffer's place and size, the range of the file it holds | What to flush, and where the next write joins |
| The end of the file's writes no commit carried | The size to commit, also when the bytes are flushed already or were written through |
| The end of those of them that are on the disks | The size to commit once a flush is refused |
| The `ctime` the furthest write was made under | A truncate's drain cuts the claims of writes from before it, and only those |
| The time of the last write | The `mtime` to commit |

**The bytes have no checksum.** A later write changes buffered bytes in place, so a crash in that copy leaves some of each. Those bytes belong to a write nobody was answered, which the kernel sends again, and a write in flight may show in part; a checksum would make the successor refuse the earlier, answered bytes around it. It would also double the cost of a 128 KiB write.

**The daemon alone writes the area, and only one daemon.** One loop serves a mount, so an entry has one writer. A successor first takes a POSIX lock on the memfd (`F_SETLK`), which the kernel ties to a process and frees only once the process has let go of its memory; if it is refused, a predecessor still runs, and the successor waits as for a holder that does not answer. A process loses its POSIX lock when it closes any descriptor of the file, so the daemon keeps every one it has.

### The order of writes

Each line is a step the next one relies on, with the configuration that breaks without it:

1. **A write:** the bytes, the entry, the answer (`neg-entry-before-data`, `neg-answer-before-entry`). A write sent through past the size sets its entry's end between the chunk's answer and its own (`neg-entry-no-end`).
2. **A buffer that grows:** the new buffer filled, the entry, the old buffer freed (`neg-reuse-first`).
3. **A flush:** sent, answered, the entry without its bytes, the buffer freed (`neg-clear-at-send`).
4. **A commit:** answered, the entry gone. A successor may find the size committed already, by a commit whose answer its predecessor never saw; that entry goes too, though nothing is left to send (`neg-covered-kept`).
5. **Letting go:** only after that, the next write of those bytes sent through, an unlock, a drain's answer, a release at the owner (`neg-clear-late-own`, `-lock`, `-cut`, `-close`).
6. **A loss:** the state that tells of it, then the entry gone (`neg-clear-before-loss`).

**On arm64 too.** The order that counts is the program's own, not the order another core sees while the daemon runs, since the successor looks only after the daemon has ended. A kill falls between two instructions, on both architectures: every earlier store was made and no later one. The kernel's own barriers at the exit and at the lock's hand-over put those stores before the successor's reads. So no barrier is needed for a crash. What must not happen is that the compiler moves a store: the entry's number is stored with `sync/atomic`, which Go moves nothing across.

### Which entries count

The state names a *generation*, and an entry counts only if it carries that number. A daemon draws a new one, its start time or the present on `CLOCK_BOOTTIME`, above every earlier one:

- **When it makes the area**, for a new mount or after a state that names none.
- **When it leaves its session.** The one state write that names the new session and the losses also voids every buffer of the old one, before the daemon clears them (`neg-leave-keeps-generation`, `neg-flush-new-session`).

An entry of a file the state lists no handle of is dropped and told too: the node's open is what keeps the file's chunks from being freed, and without it a flush may bring one back.

The generation, the area's layout version and the files whose writes are lost or not kept follow the state as its losses do, behind the part older releases read. They are written before that part, always: a state found whole without them would void every buffer.

### Upgrade and rollback

- **From today's release:** its state names no generation, so nothing in the memfd counts. The successor goes by the handles' marks, as today, and draws a generation.
- **Back to it:** the older release reads the slots alone. The daemon goes on marking the handles of a file with unsaved writes lost, so the older one tells of them after a crash. It writes a state that names no generation, so a newer release that comes after it takes none of the entries it left (`neg-no-generation`).
- **A planned stop** flushes and commits first, as today, so neither direction loses anything unless the daemon crashed.
- **A later layout** raises the area's version. A release that does not know the version treats the area as today's treats it.

### What the holder and systemd must do

Nothing new. The holder keeps the memfd it keeps today, for as long: while a daemon that crashed may come back. It now holds up to 34 MiB per busy mount and pod data rather than names of handles, both behind a socket that serves root alone. A holder that restarts gets the same memfd again from the running daemon.

systemd's descriptor store serves as a holder on a host that has no other ([FUSE restart spike](spikes.md#appendix-fuse-restart-spike), F5c): the unit needs `FileDescriptorStoreMax=` and a restart well under the session's lease, so `RestartSec=` of a second rather than ten. It keeps descriptors over a crash and a restart; a `systemctl stop` lets go of them, unless the unit says `FileDescriptorStorePreserve=yes`. The daemon has no code for that store today.

## What it costs

- **23 ns per write** for the entry, against 187 ns to copy 4 KiB and about 5 µs for the FUSE request around it ([kept buffers spike](spikes.md#appendix-kept-buffers-spike)). The bytes cost what they cost in private memory.
- **No more memory:** the buffers move out of the loop's pool. The index takes 2 MiB if every entry was ever used. Pages once touched stay, as the pool's do, and stay after a crash.
- **A restart does more:** up to 32 MiB to flush, each file's at its next read, sync, close or write that does not join. The successor counts those blocks as buffered from its first heartbeat, so the [space grants](file-frontend.md#space-grants) of other nodes leave room for them.
- **One more thing that must be right.** An entry forgotten after its flush is worse than a lost one: it writes old bytes over new ones after some later crash. The order above is therefore checked by the seeded runs with each rule planted out, not by review.

## Decisions

- **Rejected: writing through**, so that no buffer exists. Every write would cost a round trip to the chunk's primary, about 1 ms against 5 µs, for a case that needs a daemon to die.
- **Rejected: the whole state written for each write** (issue #493). It takes 0.5 µs with 100 files open and grows with their number, and the bytes would still need a place.
- **Rejected: a journal on the node's disk.** It would survive the node's crash too, but only with a disk flush per write; without one it promises what memory does. Client nodes need no disk of ours, and a journal found after the session's end is as useless as the buffer.
- **Rejected: flushing after the session ended**, if the file looks unchanged. Its owner freed the lock and closed the open, so nothing holds back a truncate or a deletion between the look and the flush.
- **Rejected: a session number in each entry** beside a rule for older releases. The generation covers both.
- **Rejected: a log of writes** in place of a buffer and an entry. The successor would replay it, a second way to do what the flush does, and overwrites would fill it.
- **The index is bounded, at 8,192 files.** With 32 MiB of buffers in blocks of 4 KiB no more can hold bytes; the rest would be files that owe a size alone. A file past the bound is told of as lost after a crash. Rejected: committing its size before each answer, a second write path for a case no workload is known to have.

## Failure classes

| Failure | Handled by | Checked by |
| --- | --- | --- |
| A crash between any two steps of a write, a flush or a commit | [The order of writes](#the-order-of-writes) | `NoSilentLoss`, `CrashLosesNothing` (`ci`) |
| A crash in the copy of an entry | Two copies | `neg-entry-in-place` |
| The dead daemon's flush lands late | The successor sends nothing until its incarnation is acknowledged | `neg-flush-unsettled` |
| The dead daemon's commit lands late | Its transaction compares the size and the `ctime` | `ci-cut` |
| Another node takes the lock, truncates or deletes the file | It waits for the session, as for a live daemon; the entry goes before the daemon lets go | `ci`, `ci-cut`, `ci-unlink` |
| The session ends between the crash and the flush | The buffers are dropped and the loss told | `ci`, `neg-flush-new-session` |
| The disks refuse the flush | As a live daemon's | `ci-refused` |
| An older release has the mount in between | No generation in its state | `ci-older` |
| A new primary | The chunk client sends again, and one incarnation's write applies once | the epoch model's resends |
| A predecessor that still runs | The POSIX lock | (no spec checks this) |

## Map

| What | Where |
| --- | --- |
| Spec | `models/keepbuf/keepbuf.tla`; what a loss still does, `models/loss/loss.tla` |
| Buffers, adoption | `internal/fsclient`: `writeback.go`, `adopt.go` |
| State, memfd, holder | `internal/frontend/fuse`: `state.go`, `statelosses.go`, `holder_linux.go` |
| Settings | the mount's write-back share ([tech debt](../tech-debts.md#workaround-a-mount-buffers-at-most-32-mib)), `session_lease` |
