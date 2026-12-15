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
those opens. Then, step by step, with the state of pages A and B in the kernel's cache:

| Step | What happens | Page A in the cache | Page B in the cache | The daemon has |
| --- | --- | --- | --- | --- |
| 0 | R1 reads B: a miss, so the kernel caches an empty B, locked, and sends a `READ` | old bytes | empty, locked by R1's read | old A, old B |
| 1 | W calls `write-2` over A and B. The kernel locks A, copies the new bytes in, unlocks A, then waits for B's lock | new bytes, unlocked; `write-2` holds a reference | locked by R1's read; W waits | old A, old B |
| 2 | Process O opens the file. The daemon answers without `keep_cache`, so the kernel drops the file's pages in order: A, then it waits for B's lock | none: `write-2`'s page left the cache | locked by R1's read; W and O wait | old A, old B |
| 3 | R2 reads A: a miss, so the kernel sends a `READ` and caches the answer | old bytes | locked by R1's read | old A, old B |
| 4 | R1's `READ` is answered and B unlocks. O's drop and `write-2` take B's lock in turn; `write-2` fills B, sends its `WRITE` and returns | old bytes | new bytes, or none if O's drop came after `write-2` | new A, new B |
| 5 | R2 reads A again. The kernel sends a `GETATTR`, but `write-3` completes before the answer comes back, so the kernel discards the answer | old bytes, returned to R2 | as in step 4 | new A, new B |

- **Step 2.** The daemon knows nothing of `write-2`, whose `WRITE` has not been sent. It compares the
  file's attributes with those it gave at the node's last open; `write-1` changed the `mtime` since,
  so it leaves out `keep_cache`.
- **Step 3.** O is still inside `open()`, but R2 does not wait for it. Caching the old A is allowed so
  far: `write-2` has not returned.
- **Step 5.** The discarded answer reported a new `mtime`, which would have made the kernel drop the
  old A. R2 gets the old A after `write-2` returned.

[Post 14's diagram](14-a-fuse-race-found-by-simulation.md#the-race-step-by-step) draws the same steps
with the kernel functions behind each.

## Why each step is there

Steps 1, 2 and 5 each follow a rule that is right on its own:

- **Step 1, unlock before sending.** Copying from the writer's buffer can page-fault, and loading that
  memory while holding the page lock can deadlock, so since 2021 the kernel unlocks each filled page
  before it sends the `WRITE`.
- **Step 2, drop at open.** Other nodes change files, and the kernel cannot see that. Answering an open
  without `keep_cache` when the file changed is how a FUSE daemon gives close-to-open consistency.
  The drop does not check whether a write, here `write-2`, still has the page in use.
- **Step 5, drop on a new `mtime`, and discard overtaken answers.** With `auto_inval_data`, a changed
  `mtime` drops the file's cached pages; rock-solid's daemon reports one after `write-2` to undo
  step 3. But an attribute answer may predate a local write that finished while it was out, here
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

| Step | Page A in the cache | The daemon has |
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
| Keep the page locked until the `WRITE` is answered (the 2025 report's patch) | Brings back the 2021 deadlock of step 1 |
| Don't drop pages over the node's own `mtime` change (the FUSE maintainer's sketch) | Leaves step 2: an open without `keep_cache` drops the page in the same window |
| Make page drops wait for writes in flight (the maintainer's test patch) | Every page drop then waits for the write in flight; in one 30 s run, readers made 29% fewer `read()` calls and 90% fewer reads through a mapping than with the fix above |
| rock-solid's daemon drops the pages itself before answering the `WRITE` (`FUSE_NOTIFY_INVAL_INODE`) | Needs two threads off the daemon's loop and three rules that each prevent a hang, and still leaves a small window ([the fill window](../docs/design/fill-window.md#what-tier-1-leaves-open)) |

## How it was found

rock-solid's tests run the real daemon against a simulated kernel, with every run's interleaving
chosen by a seed that replays it exactly ([post 12](12-testing-for-trust.md)). One seed read old bytes
over a finished write. A small libfuse program then showed the same sequence on Linux 7.0
([the spike](../spikes/fuse-notify-thread/README.md)).
