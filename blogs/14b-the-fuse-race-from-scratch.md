# The FUSE race, from scratch

[Post 14](14-a-fuse-race-found-by-simulation.md) tells how rock-solid's tests found a race in Linux
FUSE, written for kernel developers. This post is the same race for readers of this series: it
assumes [post 09](09-rwx-filesystem-and-cache-coherence.md) (the FUSE client, the page cache,
close-to-open) and no kernel code.

> **Others found this first.** Guangming Zhao reported the race, with a patch, in October 2025, and the
> FUSE developers discussed it and other fixes
> ([thread](https://lore.kernel.org/all/20251009110623.3115511-1-giveme.gulu@gmail.com/T/),
> [Other fixes](#other-fixes)). These two posts are mostly about how rock-solid's tests
> reached it independently ([How it was found](#how-it-was-found)), and what it means for programs.

> **In plain words.** A `write()` puts its bytes in the kernel's page cache before it sends them to
> the daemon. If the cache drops them in that gap, a read fetches the old bytes from the daemon and
> the kernel caches them. The check that would drop them again is skipped when another write finishes
> at the same moment. A read that starts after the write returned then gets old data.

## The sequence

Processes W, R1 and R2 have a file open on one node, and process O will open it. The mount is in
write-through mode (no `writeback_cache`, post 09): each `write()` sends its `WRITE` to the daemon
before it returns. W writes the file in a loop: `write-1`, `write-2`, `write-3`. `write-1`'s bytes
are the old A, `write-2`'s the new A. Each moment below shows pages A and B in the kernel's cache
and what the daemon has. Moments 0 to 6 are all allowed; moment 7 is the bug.

**0. `write-1` returns.**

```text
cache   A  write-1's bytes
        B  none
daemon  A  write-1's bytes      B  older bytes
```

W's `write-1` over A has returned: the daemon stored it, which changed the file's `mtime` after the
three opens, and the kernel keeps A cached with those bytes.

**1. `write-2` fills A and waits for B.**

```text
cache   A  write-2's bytes      unlocked; write-2 holds a reference
        B  empty                locked by R1's READ; write-2 waits
daemon  A  write-1's bytes      B  older bytes
```

R1 read B, missed the cache, and the kernel cached an empty B, locked, and sent a `READ`. W then
called `write-2` over A and B, covering all of A: the kernel locked A, copied `write-2`'s bytes in,
unlocked A, and waits for B's lock. `write-2`'s `WRITE` has not been sent; the daemon knows nothing
of it.

**2. O's open drops A.**

```text
cache   A  none                 write-2's page left the cache
        B  empty                locked by R1's READ; write-2 and O's open wait
daemon  A  write-1's bytes      B  older bytes
```

O opens the file. The daemon compares the file's attributes with those it gave at the node's last
open; `write-1` changed the `mtime` since, so it answers without `keep_cache` (`FOPEN_KEEP_CACHE` in
the kernel). The kernel drops the file's pages in order: A, then it waits for B's lock.

**3. R2 caches the old A.**

```text
cache   A  write-1's bytes      from the daemon
        B  empty                locked by R1's READ
daemon  A  write-1's bytes      B  older bytes
```

R2 reads A, misses the cache, and the kernel sends a `READ` and caches the answer. O is still inside
`open()`, but R2 does not wait for it. R2 getting `write-1`'s bytes is allowed: `write-2` has not
returned.

**4. `write-2` returns.**

```text
cache   A  write-1's bytes
        B  write-2's bytes      or none, if O's drop takes B after write-2
daemon  A  write-2's bytes      B  write-2's bytes
```

R1's `READ` is answered and B unlocks. O's drop and `write-2` take B's lock in turn; `write-2` fills
B, sends its `WRITE`, the daemon stores it, and `write-2` returns. The cache now holds the old A, but
no read has returned it since `write-2` returned.

**5. R2's read asks for attributes.**

```text
cache   A  write-1's bytes
kernel  local changes: 7        R2's GETATTR sent at 7
daemon  A  write-2's bytes      B  write-2's bytes      a new mtime
```

R2 reads A again. `write-2` marked the file's attributes stale, so the kernel first asks the daemon
for them (`GETATTR`) and notes its count of the file's local changes (`attr_version`), here 7. The
daemon will answer with a new `mtime`, which, applied, would make the kernel drop the old A.

**6. `write-3` returns.**

```text
cache   A  write-1's bytes
        C  write-3's bytes
kernel  local changes: 8        R2's GETATTR sent at 7
daemon  A  write-2's bytes      B  write-2's bytes      C  write-3's bytes
```

W's `write-3`, over another page C, completes before the answer comes back, and the kernel counts
it: 8.

**7. R2 reads the old A: the bug.**

```text
cache   A  write-1's bytes      returned to R2
kernel  local changes: 8        R2's answer, sent at 7, discarded
daemon  A  write-2's bytes      B  write-2's bytes      C  write-3's bytes
```

The answer arrives. The count moved since it was sent, so the answer may predate `write-3`, and the
kernel discards it unread. R2's read uses the cached A: it started after `write-2` returned and gets
`write-1`'s bytes, older than a completed write, which POSIX forbids.

[Post 14's diagram](14-a-fuse-race-found-by-simulation.md#the-race-step-by-step) draws the same moments
with the kernel functions behind each.

## Why these moments happen

Moments 1, 2, 5 and 7 follow rules that are each right on their own:

- **Moment 1, unlock before sending.** Copying from the writer's buffer can page-fault, and loading that
  memory while holding the page lock can deadlock, so since 2021 the kernel unlocks each filled page
  before it sends the `WRITE`.
- **Moment 2, drop at open.** Other nodes change files, and the kernel cannot see that. Answering an open
  without `keep_cache` when the file changed is how a FUSE daemon gives close-to-open consistency.
  The drop does not check whether a write, here `write-2`, still has the page in use.
- **Moments 5 and 7, drop on a new `mtime`, and discard overtaken answers.** With `auto_inval_data`,
  a changed `mtime` drops the file's cached pages; rock-solid's daemon reports one after `write-2` to
  undo moment 3. But an attribute answer may predate a local write that finished while it was out,
  here `write-3`, and applying it could, for one, shrink the file back, so the kernel throws it away
  unread.

## Who is affected

Processes on one node that write and read the same page at the same moment, and only when two things
coincide: a page-dropping open or attribute answer lands in the writer's gap, and, for a `read()`,
another write finishes during its attribute fetch; a read through a mapping fetches no attributes, so
the gap alone is enough. Not affected: programs that all lock the whole file, a read after the writer's
`close` or `fsync`, and reads on other nodes. The operator guide lists it under [guarantees](../docs/operator/concepts/guarantees.md).

**Why the lock must cover the whole file.** A lock works here by keeping R1 out of the gap: while W
holds it, nobody reads, so nobody brings the old page back. `fcntl` can also lock only some bytes, say W
locks bytes 0 to 511 of page A and R1 locks bytes 512 to 1023. The two don't conflict, so R1 reads
during `write-2`. But the kernel caches whole pages: R1 brings back all of A, W's old bytes included,
and the next program to lock bytes 0 to 511 reads them. It followed every rule and still got old data.

| What each program locks | libfuse's `passthrough_ll` | rock-solid |
| --- | --- | --- |
| The whole file | no stale reads | no stale reads |
| SQLite, rollback journal (its default) | no stale reads | no stale reads |
| Its own 512 bytes of a shared page | stale reads | 8 in 2.1 million reads |
| Whole 4 KiB pages | stale reads | none seen |
| SQLite in WAL mode | half-old, half-new transactions, in 8 runs of 10 | none seen |

Whole-page locks fail because of readahead: a program reading page A makes the kernel fetch B early,
locked by someone else or not. SQLite's WAL mode lets readers read the log while a writer adds to it.
rock-solid's new `mtime` makes both rare enough that we saw none, which is not a promise
([programs and numbers](../spikes/fuse-notify-thread/upstream/lock-tests/README.md)). With the patch below,
none of these failed.

## The fix

With the patch a write still leaves its pages in the cache. It adds one check after each `WRITE`
completes and before `write()` returns: is each page the write filled still the file's page in the
cache?

The check compares no bytes. Each cached page is a kernel structure (`struct folio`) whose `mapping`
field points to the cache of the file it belongs to. The writer keeps a reference to every page it
filled until the `WRITE` completes, so a page thrown out in the meantime still exists, but the kernel
set its `mapping` to `NULL` when it removed it. R2's read in moment 3 got a new structure for A,
since the old one cannot be reused while the writer holds it. So the patch checks, page by page,
whether `mapping` still points to the file's cache:

```c
if (READ_ONCE(folio->mapping) != inode->i_mapping)
        dropped = true;
```

Almost always it does, and nothing more happens. If one page was thrown out, the patch drops the pages
now cached in the written range, any copy with old bytes among them, and the next read fetches the
new bytes from the daemon. In the example, moments 0 to 4 are unchanged. After moment 4 the check
finds `write-2`'s page A with `mapping = NULL` and drops the written range, the old A with it:

```text
cache   A  none                 the check dropped it
        B  none                 in the written range too
daemon  A  write-2's bytes      B  write-2's bytes
```

In moment 5, R2's read misses the cache and fetches the new A, whatever happens to its attribute
answer.

The kernel already drops a written range again after a direct-I/O write, in case a read cached old
bytes while the write was in flight; the patch takes the same step for the rare cached write that
lost a page. No reader waits for a `WRITE`; in the rare case the writer waits for reads still filling
pages in its range. The common path costs one pointer comparison per page. The fix belongs in the
kernel, where it covers every FUSE filesystem that caches writes this way, and the patch is
[on the kernel list](https://lore.kernel.org/all/Eq05cu9EzQ3dZTBObjuspshYMltxDEZU6M9Q@devguards.com/T/).

## Other fixes

The race was reported on the kernel list in October 2025; the first three fixes below were proposed
there and none was merged. What is said against the second and third is ours.

| Fix | What it leaves or costs |
| --- | --- |
| Keep the page locked until the `WRITE` is answered (the 2025 report's patch) | Brings back the 2021 deadlock of moment 1 |
| Don't drop pages over the node's own `mtime` change (the FUSE maintainer's sketch) | Leaves moment 2: an open without `keep_cache` drops the page in the same window |
| Make page drops wait for writes in flight (the maintainer's test patch) | **Still a candidate, and the better one in principle:** old bytes never get back into the cache, where the fix above removes them afterwards. Every page drop then waits for the write in flight, which [can deadlock](../spikes/fuse-notify-thread/upstream/writeback-marking/README.md) unless the write is sent before its source is faulted in; in one 30 s run, readers made 29% fewer `read()` calls and 90% fewer reads through a mapping than with the fix above |
| rock-solid's daemon drops the pages itself before answering the `WRITE` (`FUSE_NOTIFY_INVAL_INODE`) | Needs two threads off the daemon's loop and three rules that each prevent a hang, and still leaves a small window ([the fill window](../docs/design/fill-window.md#what-tier-1-leaves-open)) |

## How it was found

rock-solid's tests run the real daemon against a simulated kernel: a model of the kernel side of a
FUSE mount, written by reading `fs/fuse` function by function ([post 12](12-testing-for-trust.md)).
Seeded runs have processes on simulated nodes read and write shared files, and a check fails any
read that returns older data than a write on its node that had returned. On 2026-12-14 one seed
failed that check. It ran the plain model, Linux's usual order; the adversarial kernel, which takes
liberties the protocol allows, came later.

Catching it took some luck. The model happened to split a cached write into the kernel's two steps,
filling pages and sending the `WRITE`, so a drop could land between them; a model that did both at
once could never have failed this way. And a failing seed is not a Linux bug. The model was written
by reading, and a misreading fails runs just as well: a failure says that the daemon, the check, the
model or Linux is wrong, not which.

Telling which took five steps, the first two possible only because the run is simulated:

- **Replay.** Every choice in a run comes from its seed, so the failing run plays again exactly,
  event by event, as often as needed.
- **A checked slice.** Prints in the model during a replay listed its steps around the failing read:
  each `READ` and `WRITE`, each page drop, each attribute answer applied or discarded. Each step
  follows a named kernel function, and checking each against the source showed the slice is a
  sequence Linux can produce: the moments above.
- **Not the daemon's.** Its answers followed its rules, and it cannot see the gap or repair it
  ([post 14](14-a-fuse-race-found-by-simulation.md#the-daemons-bug-or-the-kernels)).
- **Already known.** rock-solid did not find this race first. With the slice checked, a search of
  the kernel list found it reported in October 2025, shown with libfuse's passthrough example, and
  discussed there without a merged fix (see [Other fixes](#other-fixes)).
- **Real Linux.** The slice said what to provoke, and the reproducer below provokes it on current
  kernels, 7.4-rc7 and 6.12. The same program then tested the fix.

## The reproducer

[`fuse-wt-stale.c`](../spikes/fuse-notify-thread/upstream/fuse-wt-stale.c) runs threads of one
process on a 64 KiB file (16 pages) on a FUSE mount:

- one writer (`writer`), whose `pwrite()`s of 8 B to 12 KiB at random offsets span two to four
  pages, as `write-2` spans A and B;
- four readers with `pread()` (`reader`, `-r 4`) and one through a shared mapping (`mreader`,
  `-m 1`), 8 B to 4 KiB at random offsets: any of them can be R1, holding a page locked while it
  fetches, or R2, reading a page the writer filled;
- two openers (`opener`, `-o 2`) that open and close the file in a loop, as O does. Case A has none
  (`-o 0`): there a reader's attribute answer does O's drop.

**Telling a stale read without a copy of the file.** Each write fills every 8-byte word it covers
with its own number: write 7 puts 7 in each word. When `pwrite()` returns, the writer records 7 as
the last returned write of those words, in a table all threads share (`returned`). A reader first
copies the table's entries for its range (`want`), then reads (`got`). A word where `got < want` is
stale: a write of that word had returned before the read began, and the read saw an older one. A
higher number is fine: that write had not returned when the reader copied the table. The program
prints the first few, such as:

```text
stale pread: offset 8200 (page 2) has write 41, write 43 had returned
```

**The cases.** [`run.sh`](../spikes/fuse-notify-thread/upstream/run.sh) runs the program for 30 s
each on four setups of libfuse's two passthrough examples:

| Case | Filesystem | What drops the page in moment 2 | Stale reads, `pread()` / mapping |
| --- | --- | --- | --- |
| A | `passthrough`, no openers | a reader's attribute answer with `write-1`'s new `mtime`: each completed write marks the kernel's attributes stale, so the next `pread()` fetches them | 288 / 12,496 |
| B | `passthrough_ll` | an opener's open, since `passthrough_ll` answers every open without `keep_cache`; or an attribute answer as in A | 596 / 1,354 |
| C | `passthrough_ll -o writeback` | openers' opens still drop pages, but a written page is dirty and the drop sends it to the daemon first; attribute answers drop nothing | 0 / 0 |
| D | B with `auto_inval_data` off | an opener's open only | 65,387 / 21,446 |

In A and B a `pread()` fetches attributes first, so it gets the old A only as in moments 5 to 7: the
writer never stops, so a write often completes while that request is out. A load through the
mapping fetches none and sees the old A until another thread's attribute answer or an open drops
it. In D no attribute answer drops it, so it stays until the next open. The counts are from Linux
7.4-rc7 on an 8-CPU arm64 VM; with the fix there are none in any case, on 7.4-rc7 and 6.12. The
same program, as a test for fstests, Linux's filesystem test suite, is in
[`fstests/`](../spikes/fuse-notify-thread/upstream/fstests/).
