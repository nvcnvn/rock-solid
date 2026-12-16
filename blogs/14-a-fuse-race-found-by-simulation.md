# A race in Linux FUSE, found by a simulated kernel

On one Linux machine, a process `write()`s 8 KiB to a file on a FUSE filesystem, and the call
returns. Another process on the same machine then `read()`s those bytes and gets the old ones. No
crash, no network, no second machine: two processes, one file, one kernel. POSIX says a read that
starts after a write returned sees that write, and Linux breaks that promise here.

rock-solid did not find this by watching a real machine. Its tests run the real client daemon
against a *simulated* Linux kernel, thousands of seeded runs a day, and one of those runs read old
bytes over a finished write. This post follows that one failure from the seed that found it to a
reproduction on a real Linux 7.0 kernel, and to the mailing-list thread that had already named the
cause over a year earlier. It is written for a kernel or FUSE developer, or a storage engineer, who has
never seen rock-solid's code: every term is explained once, and every claim names the file it
rests on.

> **Others found this first.** Guangming Zhao reported the race, with a patch, in October 2025
> ([thread](https://lore.kernel.org/all/20251009110623.3115511-1-giveme.gulu@gmail.com/T/)).
> Joanne Koong and Miklos Szeredi explained it there, and Miklos posted a test patch of his own
> ([Already known upstream](#already-known-upstream)). This post claims no discovery. It is about
> rock-solid's testing method: how a simulated kernel reached the same bug on its own, and how we
> checked that it was real.

> **In plain words.** For a moment during a write, the new bytes sit only in the kernel's
> memory, not yet handed to the filesystem. If the kernel throws that memory away in that moment, a
> read fetches the old bytes and the kernel keeps them. Linux has a later check that would catch
> this, but it skips the check when another write lands at the same time.

## Words you need

- **FUSE, daemon, request.** FUSE (filesystem in userspace) lets an ordinary program, the
  **daemon**, serve a filesystem. The kernel turns each system call into **requests** such as
  `READ`, `WRITE`, `OPEN` and `GETATTR` (get a file's attributes), writes them to `/dev/fuse`, and
  the daemon answers each one there. A process never talks to the daemon itself; every call goes
  through the kernel. rock-solid's file client is such a daemon
  ([post 09](09-rwx-filesystem-and-cache-coherence.md)).
- **Page cache, page, uptodate, locked.** The kernel keeps file data it has read or written in
  memory, in 4 KiB **pages**. A page is **uptodate** when its bytes are valid, and **locked** while
  someone is filling it; a reader of a locked page waits. A read the cache can answer never
  reaches the daemon.
- **Write-through.** The mode FUSE uses unless the daemon asks for `writeback_cache`: a `write()`
  copies the bytes into cached pages *and* sends them to the daemon in a `WRITE` before it returns.
  The pages stay cached for later reads.
- **`keep_cache`.** A flag in the daemon's answer to `OPEN` (`FOPEN_KEEP_CACHE`). Without it the
  kernel drops every cached page of the file at the open. A daemon whose files can change on other
  machines leaves it out when the file did change, so the next read fetches the new bytes.
- **Attributes, `mtime`, `auto_inval_data`.** A file's attributes are its size, modification time
  (`mtime`) and the rest of what `stat` shows. With the `auto_inval_data` option, the kernel
  fetches them before a cached read and drops the file's cached pages when the size or `mtime`
  changed.
- **`attr_version`.** A counter the kernel keeps per mount and per file. A local change to the file
  (a completed write, among others) bumps it. When an attribute answer comes back, the kernel
  compares the counter at the time the request was sent with the file's current one, and if the
  file changed locally in between, it **discards the whole answer**, unread: the answer may predate
  that change.
- **Deterministic simulation, seed.** Running many machines, disks, networks and, here, kernels in
  one process, every step chosen by one random number generator. The number that starts the
  generator is the **seed**; the same seed gives the same run, step for step, so a failure can be
  replayed at will.
- **Invariant.** A rule a run checks; breaking it fails the run.

## The race, step by step

Every claim here is read from `fs/fuse` of Linux 6.18; the same code is in 6.12 and 7.0, and
master at 7.4-rc7 still unlocks early (the
[study](../studies/fuse-same-node-coherence/README.md#the-race-in-the-kernel-linux-v618) has the
line numbers). All four failing seeds below followed this sequence:

```mermaid
sequenceDiagram
    participant W as Writer
    participant O as Opener
    participant R as Reader
    participant K as Kernel
    participant D as FUSE daemon
    W->>K: write() over pages N and N+1
    K->>K: copy new bytes into page N, unlock it
    Note over K: page N+1 is locked by another READ,<br/>so the writer waits, its WRITE unsent: the fill window
    O->>K: open()
    K->>D: OPEN
    D-->>K: answer without keep_cache
    K->>K: drop every cached page, page N with it
    R->>K: read() page N
    Note over K: miss: page N is not cached
    K->>D: READ page N
    D-->>K: old bytes, no WRITE yet
    K->>K: cache the old bytes as uptodate
    K-->>R: old bytes (allowed: the write has not returned)
    K->>D: WRITE pages N and N+1
    D-->>K: done
    K-->>W: write() returns
    R->>K: read() page N
    K->>D: GETATTR
    W->>K: next write() completes, bumps attr_version
    D-->>K: new mtime
    K->>K: answer predates a local change: discarded
    Note over K: hit: page N is cached
    K-->>R: old bytes of page N from the cache, STALE
```

**The fill window.** A cached `write()` runs `fuse_perform_write` under the file's inode lock. For
each `WRITE` it calls `fuse_fill_write_pages`, which copies the caller's bytes into each page,
marks a page it filled whole uptodate, and **unlocks every uptodate page at once**, filled whole or
already cached and partly overwritten; only a partly filled page not yet uptodate stays locked,
ending the batch. Then `fuse_send_write_pages` sends the `WRITE` and waits for the answer. If a later
page is locked, the writer waits there, its earlier pages filled and unlocked, their `WRITE` not
sent.

**The drop.** The writer holds a reference to those pages, and most of the kernel's page drops
either take the inode lock or skip a referenced page. Several do neither; two follow from a
daemon's ordinary answers: an `OPEN` answered without `keep_cache`, and an applied attribute answer
whose size or (with `auto_inval_data`) `mtime` changed. Both call `invalidate_inode_pages2`, which
removes a page whatever its reference count. In the seeds the daemon left out `keep_cache` because
the file's `mtime` had moved since the node's last open; in three of the four, the move was the
daemon's own repair, below, for an earlier write: one repair opening the next window.

**The lost repair.** When the `write()` finishes, `fuse_write_update_attr` bumps `attr_version` and
marks the attributes stale. rock-solid's daemon, having seen a `READ` of bytes this `WRITE`
overwrites since a reply that could have dropped pages, shows a new `mtime` at the next attribute
answer (its rule for issue #151, [The fill window](../docs/design/fill-window.md)), so
`auto_inval_data` drops the old page at the next read. Unless that answer is discarded: if any
write of the file completed while the `GETATTR` was out (`attr_version`), or a write past the
cached size is still in flight (`FUSE_I_SIZE_UNSTABLE`), `fuse_change_attributes_i` returns before
it looks at the answer's values, and `fuse_cache_read_iter` serves the old page. That read's fetch
was its only one.

## The simulated kernel

rock-solid's client daemon is a sans-IO state machine: it never touches a file descriptor itself,
it takes events and returns actions ([post 11](11-runtime-in-go.md)). That lets the tests run the
real daemon code against anything that speaks its frames. In production the frames come from
`/dev/fuse`. In the simulator they come from `sim.Mount`
([`internal/sim/fuse.go`](../internal/sim/fuse.go)), a model of the kernel side of a FUSE mount,
written function by function from `fs/fuse`, each rule citing the kernel function it follows. It
speaks to the daemon only in real `/dev/fuse` frames, encoded and decoded by the same code the
production daemon uses.

What it models, for this story:

- **A page cache** of 4 KiB pages, each uptodate or not, locked or not, with a count of the cached
  `WRITE`s that still reference it. A read goes page by page (`readCached`, after `filemap_read`),
  waiting on a locked page and sending a `READ` for a missing one, which locks the page until the
  answer (`readPage`, after `fuse_read_folio`).
- **Write-through `WRITE`s in two steps**: `fill` and `sendWrite`, after the two kernel
  functions above, so any drop between them can hit the filled pages. Each write's result records
  whether a page it filled left the cache before its `WRITE` went out: the simulator sees the
  window, which the daemon never can.
- **`keep_cache` at open** (`open`, after `fuse_open`) and **`attr_version`** (bumped in
  `updateSize`, after `fuse_write_update_attr`, checked in `changeAttributes`, after
  `fuse_change_attributes_i`), with the drops and discards described above.
- **Releases.** Since 2026-12-14 each run plays a Linux release drawn by its seed (7.3, 6.18, 6.12
  and an unpatched 6.12.0, plus older lines in the sweep), each rule that changed between releases
  branching on the commit that changed it
  ([`internal/sim/fusekernel.go`](../internal/sim/fusekernel.go),
  [Simulated kernels](../docs/design/testing-kernels.md)). None of the rules in this race differs
  between them.
- **The adversary.** A quarter of the runs also get an adversarial kernel that takes liberties the
  FUSE protocol and the VFS allow and Linux rarely takes: any waiting request next, a clean page
  dropped as reclaim would, readahead, short `WRITE`s
  ([`internal/sim/fuseadversary.go`](../internal/sim/fuseadversary.go)).

The model also simplifies. `invalidate_inode_pages2` waits for a locked page; the model marks it
and drops it when it unlocks, so the dropping open returns sooner than on Linux. It sends no
`FORGET`, models no `READDIRPLUS` and no large folios. It was written from the source by reading,
and a misreading passes every simulated test; recorded transcripts of real kernels, which would
check it, are planned and not built
([Kernel transcripts](../docs/design/testing.md#kernel-transcripts)).

Worth saying plainly: the releases and the adversary landed after this bug was found. The seeds
below failed on the single-kernel model, Linux's usual order, no liberties taken; one of them,
1551, fails the same way on 6.18.67 with no adversary.

## The runs, and the check that failed

The **mount runs** in [`internal/fsclient`](../internal/fsclient/) start a small cluster in the
simulator: storage nodes with simulated disks, a metadata shard of three replicas, and two mounts,
one on a client-only node and one on a storage node, each a daemon with its simulated kernel. Processes on each node open, read, write,
`fsync`, truncate and close a handful of shared files, while the run partitions the network,
reboots storage nodes, pauses nodes and crashes daemons. Several variants exist; the four seeds of
this story came from three of them: the crash run
(`TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes`), the same with writes buffered in the
daemon (`TestAMountsHistoriesKeepTheirInvariantsWritingBack`) and the lease-lapse run
(`TestTheMountsLapseRunKeepsItsInvariants`).

Each write stamps its data so a reader can tell whose bytes it got: every 8-byte word holds a
number the run gives each open for writing (the check calls it the handle) in its high half and its own offset divided by 8 in the low half
([`internal/sim/fuse.go`](../internal/sim/fuse.go), the `File*` constants). A read's result then
reports two numbers: the least handle number among the words it returned (`least-id`), and the
offset of the first zero word (`first-zero`), or the read's end if there is none.

The check that failed is **own-writes** (`ownWrites` in
[`runchecks_test.go`](../internal/fsclient/runchecks_test.go)): a read on a node that starts after a
write on the same node returned must return, over the bytes that write covered, that write's words
or a later writer's. A handle number below the write's means an older writer's words. Reads that a
fault may have cut, a crashed daemon's lost buffer, or a session change are excused, each named in
the check.

## How a seed failed

On 2026-12-14 a gate ran a change through its **fresh seeds**: beside the seeds every change runs,
each test of a touched package runs about ten minutes of seeds no gate has run before
([Which seeds a gate runs](../docs/design/testing-clusters.md#consistency-checks-real-clusters-and-ci)).
Seed 322195185660 of the write-back run failed. The gate replayed it on main's tip, where it failed
too, so the bug was main's and not the change's: the gate let the change through and opened
[issue #185](https://github.com/nvcnvn/rock-solid/issues/185) with the replay. Reviews' fresh-seed
runs found three more seeds the same day: 1543 of the crash run, 1135 of the lapse run, 1551 of the
write-back run. Three runs, so not a write-back bug.

The failing line, at commit `9f1f2b1d044d`:

```
seed 322195185660: invariant "a read on a node returns, over the bytes a write on that node
returned before it, that write's words or a later writer's": op 11011 client 184
read [1840, +1896) invoked 31536518 returned 31543114 errno 0 got 1896 least-id 358 first-zero 3736
    over a write of [568, 7288) by handle 359 on its node
```

Read the numbers before guessing. `first-zero` 3736 is the read's end (1840 + 1896), so no zeros:
nothing was lost. `least-id` 358 is below the write's handle 359: the read returned the previous
writer's words over bytes its own node's write had finished. The write spans pages 0 and 1; the
read lies inside page 0.

## Replaying it

Every source of randomness in a run comes from the seed: the scheduler's choices, the network's
delays, the disks' faults, the processes' operations, and the kernel's release and adversary, drawn
from a source of their own mixed from the seed. Nothing reads a clock or the machine. So the failure
is a command, run at the commit it failed on:

```
git worktree add --detach ../replay-9f1f2b1d044d 9f1f2b1d044d
cd ../replay-9f1f2b1d044d
go test ./internal/fsclient -run '^TestAMountsHistoriesKeepTheirInvariantsWritingBack$' -seed 322195185660
```

It fails in about a second of test time, at the same operation, every time. Seed 1551 failed at op
23475 at three commits, `3d4ace25d`, `8940f4b3c` and `9f1f2b1d0`, as no change between them moved
that run's draws. At today's main, with the check's excuse for this case (below) taken out, seeds
322195185660 and 1551 still fail at the same operations, 11011 and 23475; 1543 and 1135 pass, moved
off the bug by changes to the runs since. That is why, in rock-solid, a seed finds a bug and never
guards it: the guard is a scripted test of the bug's sequence, like the one below.

## Tracing the slice

A failing run prints its state: each daemon's requests and handles beside its kernel's, and the
processes' last 50 operations on the failing file
([Debugging a failing seed](../docs/design/testing.md#debugging-a-failing-seed)). That said who read
and wrote what and when, but not what the simulated kernel did with its pages. For that, temporary
prints went into `sim.Mount`, gated on the failing inode's number: each `READ`
answer with the writer's number every 512 bytes, each `WRITE` sent and answered, each attribute
answer applied or discarded, and each open answered without `keep_cache`, tagged with the mount.
Filtering those to the failing read's mount and time window gave the slice. A quicker first test
turned out to be enough to name it: one print in the read's completion of the time the kernel last
discarded an attribute answer that carried a change. It fell inside the failing read.

The slice was the sequence drawn above. It was not news to the project. Two days earlier, when
the daemon's new-`mtime` rule (#151) went in, its
author had read `fuse_change_attributes_i`, written this exact case as a scripted test,
`TestAReadAfterAWriteWhosePageLeftTheCacheReturnsItBesideALaterWrite`
([`open_test.go`](../internal/fsclient/open_test.go)), and left it skipped as a known gap owed by a
checklist item.

## The daemon's bug, or the kernel's?

The first question for any failure is whether the model or the check is wrong. Here neither was:
the trace showed each kernel step citing the function it follows, and the check's reading was right
once the numbers were read. The second is whether the daemon could have answered differently. An
attempt to fix it in the daemon stopped before writing code, at these walls:

- **The answer that would repair it is the one discarded** (above), whatever the daemon puts in it.
- **An error answer to the `GETATTR` fails the `read()`.** It does not make the kernel try again.
- **The daemon cannot see the window.** Between unlocking page N and sending its `WRITE`, the writer
  may wait on a page lock, fault in its source buffer, or be preempted. No request marks either end,
  so holding `READ`s back has nothing to wait for.
- **The only page drop the daemon can start itself is a notification** (`FUSE_NOTIFY_INVAL_INODE` with
  a page range). Sent from the daemon's request loop it can deadlock: the drop waits on a page lock
  held by a request that only that loop can answer (rock-solid's issue #21). A separate thread
  avoids that, at a cost (below).

The daemon does open the window, with its `OPEN` answer: an `OPEN` without `keep_cache` is how a
FUSE filesystem whose files change on other machines keeps its cache honest, and the kernel's own
documentation says of cached mode that "the cache is always kept consistent after any writes to the
file" (`Documentation/filesystems/fuse/fuse-io.rst`). So the race is in the kernel's write-through
path, and the simulator alone could not prove that. The model could be wrong about Linux.

## Already known upstream

A study of how other FUSE filesystems handle this
([`studies/fuse-same-node-coherence`](../studies/fuse-same-node-coherence/README.md)) found it on
the kernel list. "[PATCH 5.15] fuse: Fix race condition in writethrough path" (Guangming Zhao,
9 October 2025, [thread](https://lore.kernel.org/all/20251009110623.3115511-1-giveme.gulu@gmail.com/T/))
reported the same window with libfuse's passthrough example and LTP, and proposed keeping the pages
locked until the `WRITE` returns. Joanne Koong pointed out that this runs into an earlier deadlock.
Miklos Szeredi, the FUSE maintainer, placed the cause in `auto_inval_data` dropping pages over the
node's own `mtime` change: "mtime changes triggered by this client should not cause data to be
invalidated". He sketched a `FUSE_I_MTIME_UNSTABLE` flag modelled on `FUSE_I_SIZE_UNSTABLE`, or a
`GETATTR` answer that says whether to invalidate, the latter with read/write exclusion, and posted
a test patch that marks the pages under writeback across the `WRITE`. Nothing was merged.

The survey also found that every FUSE filesystem it read which keeps the page cache in
write-through mode has this window, and none closes it in the daemon. ceph-fuse narrows the stale
copy's life the most, with a new `mtime` at every `WRITE`, and is left with the same residue as
rock-solid: a read whose fetch the kernel discards.

## On a real kernel

A spike ([`spikes/fuse-notify-thread`](../spikes/fuse-notify-thread/README.md)) built a small
libfuse 3.18 daemon (`notifyfs.c`, no rock-solid code) serving one file, and staged the sequence
above on Linux 7.0.0 (Ubuntu 26.04, arm64), attribute timeout 0, `auto_inval_data` on, no
`writeback_cache` (`run.py`, `staged`), with held answers in place of the scheduler's luck (the
`READ` of page 1 held 400 ms). After the `write()` returns, the reader reads page 0 again in three ways: **S1**, a plain `read()`; **S2**, the same
with its `GETATTR` held 300 ms while the writer writes page 2; **M1**, through a shared mapping.
Three daemons answer: `none` never changes the `mtime`; `mtime` shows a new one at the next answer
after such a `WRITE`, as rock-solid's rule does (one that changes it at every write behaves the
same here); `notify` drops the read-back pages with `FUSE_NOTIFY_INVAL_INODE` from a separate
thread before it answers the `WRITE`.

| Read of page 0 after the `write()` returned | none | mtime | notify |
| --- | --- | --- | --- |
| S1, a plain `read()` | stale | fresh | fresh |
| S2, its `GETATTR` overlapping the writer's next `write()` | stale | **stale** | fresh |
| M1, through a shared mapping | stale | **stale** | fresh |

S2 is issue #185, in both recorded runs, on a real kernel. M1 is the same old page reached with no
attribute fetch at all, which Tier 1 already lists as a limit of mapped pages.
Unstaged, with a writer, readers and openers of one file running with no delays, the `mtime` rule
left about one stale `pread` in 4,000 at some 12,000 page-dropping opens a second, and 1 to 6 in
about 1.5 million with an open every 100 ms, both on a hot 64 KiB file
([results](../spikes/fuse-notify-thread/results.txt)). That is a pathological upper bound; how
often real workloads hit it is unknown, since it needs, on one node with no lock between them, a
writer and a reader of the same bytes, a page-dropping answer inside the writer's window, and the
writer's next `write()` finishing during the reader's attribute fetch.

## What we did

Nothing in rock-solid's daemon can close it within the rules its first cache tier keeps, so the
decision, on 2026-12-14, was to state it as a limit
([What Tier 1 leaves open](../docs/design/fill-window.md#what-tier-1-leaves-open)), in the operator
guide's [guarantees](../docs/operator/concepts/guarantees.md) too: on one node, a read can return
bytes older than a write that already returned when another process on that node reads the same page
during the write. Processes that all lock the whole file (`flock`, or SQLite's default rollback
journal) are not affected, nor a read after the writer's `close` or `fsync` returned, nor any read on
another node.

Locks on parts of a file are not enough, because the kernel caches and reads ahead whole pages
without looking at locks. On a rock-solid mount, programs that each locked their own 512 bytes of one
page read old bytes 8 times in 2.1 million, and never in 1.9 million with the patch below. On libfuse's
`passthrough_ll`, locks on whole pages and SQLite in WAL mode fail too
([lock tests](../spikes/fuse-notify-thread/upstream/lock-tests/README.md)).

The own-writes check now excuses exactly that case: a read during which the kernel discarded an
attribute answer that showed a change. That covers 23 of 3,426 checked reads in seed 1543 and 45 of
4,540 in seed 1551, and it names issue #185 beside it, to go when the issue does. An excuse can
hide a real bug, as [post 13](13-caught-before-it-shipped.md) learned the hard way, so it is kept
as narrow as the kernel's condition. The scripted test stays skipped, naming the issue, and the
issue stays open.

## What is next

- **A kernel fix.** The cause is in `fs/fuse`, and the right fix is there, so every FUSE filesystem
  gets it. A [patch](https://lore.kernel.org/all/Eq05cu9EzQ3dZTBObjuspshYMltxDEZU6M9Q@devguards.com/T/)
  is on the kernel list, with a reproducer that needs only libfuse; the maintainer's own approach,
  marking the pages as under writeback, is the other candidate.
- **No daemon-side drop.** The spike's `notify` column closes the window for whole pages, mapped
  readers included, but needs three rules that each guard a hang and leaves a residue on the
  `WRITE`'s partial last page; rock-solid rejected it
  ([What Tier 1 leaves open](../docs/design/fill-window.md#what-tier-1-leaves-open)).
- **Checking the model against real kernels.** The kernel transcripts above would replay recorded
  real-kernel sessions through `sim.Mount` on every commit, so a misreading of `fs/fuse` shows as a
  failing comparison rather than as a bug report like this one.

## The lessons

- **A simulated kernel finds kernel races too.** It was built to catch daemon bugs, and it caught a
  race where the daemon did nothing wrong. Model the other side of every interface the code relies
  on, not just the code.
- **A predicted gap still needs its seed.** The case was written down and skipped two days before
  the seeds reached it; the seeds showed it was reachable without steering, which is what moved it
  from a note to a decision.
- **A model's finding is a hypothesis.** Confirm it on the real system before calling it someone
  else's bug.
- **Search the mailing list before deriving.** The cause, and two fix sketches, were on LKML.

## Further reading

- The issue: [#185](https://github.com/nvcnvn/rock-solid/issues/185).
- Design: [The fill window of a cached write](../docs/design/fill-window.md), [Simulated
  kernels](../docs/design/testing-kernels.md), [Testing strategy](../docs/design/testing.md).
- The [study of other FUSE filesystems](../studies/fuse-same-node-coherence/README.md) and the
  [real-kernel spike](../spikes/fuse-notify-thread/README.md).
- How rock-solid tests itself: [Testing for trust](12-testing-for-trust.md) and [Caught before it
  shipped](13-caught-before-it-shipped.md).
