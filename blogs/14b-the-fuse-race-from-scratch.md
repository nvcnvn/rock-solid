# The FUSE race, from scratch

[Post 14](14-a-fuse-race-found-by-simulation.md) tells how rock-solid's tests found a race in Linux
FUSE, written for kernel developers. This post is the same race for readers of this series: it
assumes [post 09](09-rwx-filesystem-and-cache-coherence.md) (the FUSE client, the page cache,
close-to-open) and no kernel code.

> **In plain words.** A `write()` puts its bytes in the kernel's page cache before it sends them to
> the daemon. If the cache drops them in that gap, a read fetches the old bytes from the daemon and
> the kernel caches them. The check that would drop them again is skipped when another write finishes
> at the same moment. A read that starts after the write returned then gets old data.

## The sequence

Processes W, R1 and R2 have a file open on one node. W writes it in a loop: `write-1`, `write-2`,
`write-3`. `write-1` has returned, so the daemon has it, and it changed the file's `mtime` after
those opens. The race takes five moments; each shows pages A and B in the kernel's cache and what
the daemon has.

**1. `write-2` fills A and waits for B.**

```text
cache   A  new bytes   unlocked; write-2 holds a reference
        B  empty       locked by R1's READ; write-2 waits
daemon  A  old         B  old
```

R1 read B, missed the cache, and the kernel cached an empty B, locked, and sent a `READ`. W then
called `write-2` over A and B: the kernel locked A, copied the new bytes in, unlocked A, and waits
for B's lock. `write-2`'s `WRITE` has not been sent; the daemon knows nothing of it.

**2. O's open drops A.**

```text
cache   A  none        write-2's page left the cache
        B  empty       locked by R1's READ; write-2 and O's open wait
daemon  A  old         B  old
```

Process O opens the file. The daemon compares the file's attributes with those it gave at the node's
last open; `write-1` changed the `mtime` since, so it answers without `keep_cache`. The kernel drops
the file's pages in order: A, then it waits for B's lock.

**3. R2 caches the old A.**

```text
cache   A  old bytes   from the daemon
        B  empty       locked by R1's READ
daemon  A  old         B  old
```

R2 reads A, misses the cache, and the kernel sends a `READ` and caches the answer. O is still inside
`open()`, but R2 does not wait for it. This is allowed so far: `write-2` has not returned.

**4. `write-2` returns.**

```text
cache   A  old bytes
        B  new bytes   or none, if O's drop takes B after write-2
daemon  A  new         B  new
```

R1's `READ` is answered and B unlocks. O's drop and `write-2` take B's lock in turn; `write-2` fills
B, sends its `WRITE`, the daemon stores it, and `write-2` returns.

**5. R2 reads the old A.**

```text
cache   A  old bytes   returned to R2
daemon  A  new         B  new
```

R2 reads A again. The kernel asks the daemon for the file's attributes (`GETATTR`), and the answer
reports a new `mtime`, which would make the kernel drop the old A. But `write-3` completes before the
answer comes back, and the kernel discards any attribute answer that a local change may have
overtaken. R2 gets the old A after `write-2` returned.

[Post 14's diagram](14-a-fuse-race-found-by-simulation.md#the-race-step-by-step) draws the same moments
with the kernel functions behind each.

## Why these moments happen

Moments 1, 2 and 5 each follow a rule that is right on its own:

- **Moment 1, unlock before sending.** Copying from the writer's buffer can page-fault, and loading that
  memory while holding the page lock can deadlock, so since 2021 the kernel unlocks each filled page
  before it sends the `WRITE`.
- **Moment 2, drop at open.** Other nodes change files, and the kernel cannot see that. Answering an open
  without `keep_cache` when the file changed is how a FUSE daemon gives close-to-open consistency.
  The drop does not check whether a write, here `write-2`, still has the page in use.
- **Moment 5, drop on a new `mtime`, and discard overtaken answers.** With `auto_inval_data`, a changed
  `mtime` drops the file's cached pages; rock-solid's daemon reports one after `write-2` to undo
  moment 3. But an attribute answer may predate a local write that finished while it was out, here
  `write-3`, and applying it could, for one, shrink the file back, so the kernel throws it away
  unread.

## Who is affected

Processes on one node that write and read the same bytes at the same moment with no lock between them,
and only when two things coincide: a page-dropping open or attribute answer lands in the writer's gap,
and another write finishes during the reader's attribute fetch. Processes that take locks
(`flock`, `fcntl`, SQLite's), a read after the writer's `close` or `fsync`, and reads on other nodes
are not affected. The operator guide lists it under
[guarantees](../docs/operator/concepts/guarantees.md).

## The fix

With the patch a write still leaves its pages in the cache. It adds one check after each `WRITE`
completes and before `write()` returns: is each page the write filled still the file's page in the
cache?

The check compares no bytes. Each cached page is a kernel structure (`struct folio`) whose `mapping`
field points to the cache of the file it belongs to. The writer keeps a reference to every page it
filled until the `WRITE` completes, so a page thrown out in the meantime still exists, but the kernel
set its `mapping` to `NULL` when it removed it. A read that refilled the page got a new structure,
since the old one cannot be reused while the writer holds it. So the patch checks, page by page,
whether `mapping` still points to the file's cache:

```c
if (READ_ONCE(folio->mapping) != inode->i_mapping)
        dropped = true;
```

Almost always it does, and nothing more happens. If one page was thrown out, the patch drops the pages
now cached in the written range, any copy with old bytes among them, and the next read fetches the
new bytes from the daemon. In the example above:

| Moment | Page A in the cache | The daemon has |
| --- | --- | --- |
| 1. `write-2` fills A and unlocks it | `write-2`'s page, new bytes | old A |
| 2. O's open drops A | none; `write-2`'s page now has `mapping = NULL` | old A |
| 3. R2's read refills A | a new page, old bytes | old A |
| 4. `write-2`'s `WRITE` completes | a new page, old bytes | new A |
| the check: `write-2`'s page has `mapping = NULL`, so the written range is dropped | none | new A |
| 5. R2's next read refills A | a new page, new bytes | new A |

The kernel already drops a written range again after a direct-I/O write, in case a read cached old
bytes while the write was in flight; the patch takes the same step for the rare cached write that
lost a page. No reader waits for a `WRITE`; in the rare case the writer waits for reads still filling
pages in its range. The common path costs one pointer comparison per page. The fix belongs in the
kernel, where it covers every FUSE filesystem that caches writes this way, and a patch for the FUSE
list is being prepared.

## Fixes turned down

The race was reported on the kernel list in October 2025; the first three fixes below were proposed
there and none was merged. The reasons against the second and third are ours.

| Fix | Why not |
| --- | --- |
| Keep the page locked until the `WRITE` is answered (the 2025 report's patch) | Brings back the 2021 deadlock of moment 1 |
| Don't drop pages over the node's own `mtime` change (the FUSE maintainer's sketch) | Leaves moment 2: an open without `keep_cache` drops the page in the same window |
| Make page drops wait for writes in flight (the maintainer's test patch) | Every page drop then waits for the write in flight; in one 30 s run, readers made 29% fewer `read()` calls and 90% fewer reads through a mapping than with the fix above |
| rock-solid's daemon drops the pages itself before answering the `WRITE` (`FUSE_NOTIFY_INVAL_INODE`) | Needs two threads off the daemon's loop and three rules that each prevent a hang, and still leaves a small window ([the fill window](../docs/design/fill-window.md#what-tier-1-leaves-open)) |

## How it was found

rock-solid's tests run the real daemon against a simulated kernel, with every run's interleaving
chosen by a seed that replays it exactly ([post 12](12-testing-for-trust.md)). One seed read old bytes
over a finished write. A small C program then showed the race on real Linux, with no rock-solid code.

## The reproducer

[`fuse-wt-stale.c`](../spikes/fuse-notify-thread/upstream/fuse-wt-stale.c) runs threads of one
process on a 64 KiB file (16 pages) on a FUSE mount:

- one writer, whose `pwrite()`s of 8 B to 12 KiB at random offsets often span two or three pages, as
  `write-2` spans A and B;
- four readers with `pread()` and one through a shared mapping, 8 B to 4 KiB at random offsets: any
  of them can be R1, holding a page locked while it fetches, or R2, reading a page the writer filled;
- in cases B to D below, two openers that open and close the file in a loop, as O does.

**Telling an old read without a copy of the file.** Each write fills every 8-byte word it covers
with its own number: write 7 puts 7 in each word. When `pwrite()` returns, the writer records 7 as
the last returned write of those words, in a table all threads share. A reader first copies the
table's entries for its range, then reads. A word with a lower number than its copied entry is
stale: a write of that word had returned before the read began, and the read saw an older one. A
higher number is fine: that write was still in flight.

**The cases.** [`run.sh`](../spikes/fuse-notify-thread/upstream/run.sh) runs the program for 30 s on
four of libfuse's example filesystems:

| Case | Filesystem | What drops the page in moment 2 | Stale reads, `pread()` / mapping |
| --- | --- | --- | --- |
| A | `passthrough`, no openers | a reader's attribute answer with `write-1`'s new `mtime`: this filesystem lets the kernel cache attributes for no time, so every read fetches them | 288 / 12,496 |
| B | `passthrough_ll` | an opener's open, answered without `keep_cache`, or an attribute answer as in A | 596 / 1,354 |
| C | `passthrough_ll -o writeback` | nothing: a write leaves its pages dirty in the cache, and a drop sends them to the daemon first | 0 / 0 |
| D | B with `auto_inval_data` off | an opener's open only | 65,387 / 21,446 |

In A and B the old A lasts as in moment 5: the writer never stops, so a write often completes while a
reader's attribute request is out. In D no attribute answer can drop it, so it stays until the next
open. The counts are from Linux 7.4-rc7 on an 8-CPU arm64 VM; with the fix there are none in any case,
on 7.4-rc7 and 6.12. The same program, as a test for fstests, Linux's filesystem test suite, is in
[`fstests/`](../spikes/fuse-notify-thread/upstream/fstests/).
