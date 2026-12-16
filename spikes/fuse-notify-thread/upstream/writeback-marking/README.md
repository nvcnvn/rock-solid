# Writeback marking can deadlock with an open

The other fix discussed for the [write-through race](../README.md), a test patch by Miklos Szeredi, marks each folio of
the request as under writeback until the server replies, so an invalidation waits for the write
([v2, 15 October 2025](https://lore.kernel.org/all/CAJfpegsiREizDTio4gO=cBjJnaLQQNsmeKOC=tCR0p5fkjQfSg@mail.gmail.com/)).
It fixes the stale reads. It can also hang when the write's source is a mapping of the same file:

- **Writer:** `fuse_fill_write_pages()` has folio A under writeback, in a request it has not sent yet, and faults on the
  source, which maps A. It waits for A's lock.
- **Opener:** `fuse_open()` calls `invalidate_inode_pages2()`, which holds A's lock and waits for A's writeback to end.

The server is idle: it was never sent the request. `SIGKILL` to the writer's process clears the hang.

## Files

- `fuse-wb-deadlock.c`: one thread loops over `pwrite(fd, map, 256k, 4096)`, with `map` a shared mapping of the same
  file; two others open and close it.
- `run.sh <libfuse build dir> [seconds] [openers]`: runs it, as root, on libfuse's unmodified `example/passthrough_ll`
  with the loaded fuse module, and prints every thread's kernel stack if it hangs.
- `v2-on-v7.4-rc7.diff`: what was tested as "v2": that patch applied to v7.4-rc7, plus the unconditional
  `mapping_set_writeback_may_deadlock_on_reclaim()` suggested in reply to it.
- `send-before-fault.diff`: on top of that, send the folios already filled before faulting in the source.
- `hang-stacks.txt`: the stacks of one hang.

## Results

v7.4-rc7, arm64, 6 vCPUs, libfuse master at 12de0f6, 2026-12-16:

| fs/fuse | Result |
| --- | --- |
| v7.4-rc7 | no hang in 30 s |
| v7.4-rc7 with the fix sent on 15 December 2026 (invalidate again after the write) | no hang in 30 s |
| v2 | hung within seconds, 5 runs of 5; no hang in 30 s without openers |
| v2 and `send-before-fault.diff` | no hang in 60 s, 4 runs of 4 |

With `send-before-fault.diff`, `../run.sh` found no stale read in 20 s per case; unpatched v7.4-rc7 did in its cases A,
B and D. While the file is being opened, this writer completes far fewer writes per second with it than on unpatched
v7.4-rc7: about 140 against 1,600. v2 alone has no number to compare, as it hangs.

Not tested: x86, lockdep.
