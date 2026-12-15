# FUSE notification thread spike

New to the kernel side? [The FUSE race, from scratch](../../blogs/14b-the-fuse-race-from-scratch.md) explains the race this spike measures.

**Question.** Can the client daemon close the fill window of issue #185 by dropping pages with `FUSE_NOTIFY_INVAL_INODE` from a thread of its own, the WRITE's reply waiting for the drop, without the deadlock of issue #21, and at what cost? ([The fill window](../../docs/design/fill-window.md) describes the race.) Tier 1's rule (a new `mtime` shown at a `WRITE` over pages other threads read since a page-dropping reply, [The kernel rules](../../docs/design/cache-coherence.md#the-kernel-rules)) loses when the kernel discards the attribute answer (`attr_version`) and never reaches mapped readers.

**Setup.** Linux 7.0.0-48-generic (Ubuntu 26.04, arm64, the Mac's Lima VM `rs-ci`, 10 vCPU shared with its CI runners), libfuse 3.18.2. `fs/fuse` write-through code read against v6.12, v6.18 and v7.0: `fuse_fill_write_pages` and `fuse_send_write_pages` keep a partial, not-uptodate last page locked until the reply in all three (v6.12 with pages, the others with folios). `notifyfs.c` serves one file and keeps the daemon's side of the rule: an open without `keep_cache` marks the file; the pages each `READ` asks for are counted, with the asking thread, until the next write-through `WRITE`; a `WRITE` over pages another thread asked for *fires*. A firing `WRITE` either shows a new `mtime` (`mtime`, the current design) or hands the fired pages to a notification thread and replies after the drop (`notify`), leaving out the `WRITE`'s last page unless it covers that page whole; `notify_write` drops the whole `WRITE` range and `notify_file` the whole file. A firing `WRITE` waits at most 2 s for its drop, then replies and counts a deadlock. The daemon can hold a `READ` at an offset or the next `GETATTR` for a set time, and hold `READ`s behind a `WRITE` in hand (rock-solid's "a `READ` waits for the `WRITE`s of its bytes sent before it"). `stress.c` runs without delays: one writer stamping every 8-byte word with its write's number, readers (pread and a shared mapping) checking each word is no older than the last write that returned before the read began, and openers that the daemon answers without `keep_cache`. Attribute timeout 0, `auto_inval_data` on, `writeback_cache` off.

```
./build.sh ~/spike185/out                 # fetches libfuse3-dev headers without root, builds notifyfs and stress
python3 run.py ~/spike185/out             # all parts; or name them: staged deadlock stress cost
```

## Results

The standalone reproducer and fstests test sent with the kernel fix are in [upstream/](upstream/README.md).

Raw output: [results.txt](results.txt) (every part, one run), [results-lastpage.txt](results-lastpage.txt), [results-after-one-thread.txt](results-after-one-thread.txt).

**Staged #185** (the daemon holds page 1's `READ` 400 ms; the writer, an opener and a reader of page 0 go in that window; every run's reader got page 0 old inside it):

| Test | none | mtime (current) | notify |
| --- | --- | --- | --- |
| S1: read of page 0 after the `write()` returned | stale | fresh | fresh |
| S2: as S1, the read's `GETATTR` held 300 ms while the writer's next `write()` (another page) completes | stale | **stale: #185 on a real kernel** | **fresh** |
| M1: as S1, the read through a shared mapping | stale | **stale** | **fresh** |

**Deadlock checks** (#21):

| Test | Result |
| --- | --- |
| D1: page 0 read since the mark; another thread writes [0, 6000), so page 1 is partial, uncached and locked until the reply | `notify` (page 0 only): `write()` 0.1 ms, drop 4.8 µs. **`notify_write` and `notify_file`: the drop waits on page 1 until the 2 s timeout replies; without the timeout, a hang** |
| D2: an unrelated `READ` of page 2 held 300 ms while a fired `WRITE` of pages 0-1 drops | `notify`: drop 8.2 µs. `notify_file`: the drop waits 250 ms for page 2's lock; other daemon threads answer the `READ`, so no deadlock |
| D3: the fired `WRITE`'s drop starts 200 ms late; an open without `keep_cache` drops pages 0-1 and a reader asks for page 0 again | **The daemon holding that `READ` behind the `WRITE`: deadlock (2 s timeout)**. Answering it from the written data: no deadlock, the read gets the new bytes, the drop takes 18.9 µs |

**Stress** (no delays; 16-page file; X1: writes of up to 3 pages, 4 pread readers, 1 mapped reader, 2 openers opening back to back, about 12,000 page-dropping opens a second; X2: writes of up to 1 page, no mapped reader; 30 s each). Stale reads over reads; `after` drops the left-out last page after the reply from a second thread:

| Test | none | mtime (current) | notify | notify+after | mtime+notify+after |
| --- | --- | --- | --- | --- | --- |
| X1 pread | 692 / 985k | 192 / 754k | 63 / 894k | 3 / 736k | 0 / 800k |
| X1 mapped | 2,651 / 767k | 1,931 / 553k | 235 / 669k | 48 / 600k | 41 / 491k |
| X2 pread | 106 / 806k | 33 / 721k | 44 / 791k | 5 / 857k | 0 / 686k |
| X3 rerun, stale reads on the left-out partial last page of the write they missed ([results-lastpage.txt](results-lastpage.txt)) | | | X1 298 of 298, X2 31 of 31 | X1 99 of 99, X2 0 of 0 | X1 24 of 24, X2 1 of 1 |
| X4 the `after` drop on the same thread as the waited drops ([results-after-one-thread.txt](results-after-one-thread.txt)) | | | | **27 deadlocks in 30 s (X1), 21 (X2)**: the drop waits on the page, which the writer's next `WRITE` holds locked until its reply, and that `WRITE`'s drop queues behind it | |

No run of `notify` alone or with `after` on its own thread deadlocked.

**Cost** (64 MiB file unless named, 1 writer and 4 readers of random 8 bytes to 16 KiB, 20 s). The VM's load average was 0 to 13 across the runs, partly the spike's own threads, so latencies are upper bounds; the drop itself is the `inval` column:

| Test | WRITEs fired | Fired `WRITE` p50 / p99 (µs), mtime vs notify+after | Plain `WRITE` p50 (µs) | `inval` p50 / p99 (µs) | Daemon CPU per op (µs), mtime vs notify+after | Stale reads, mtime vs notify+after |
| --- | --- | --- | --- | --- | --- | --- |
| C1: opens keep `keep_cache` (no page-dropping reply) | 0 of 306k | none fired | 11 | none | 38.5 vs 37.5 | 0 vs 0 |
| C2: an open without `keep_cache` every 100 ms | 118 of 272k (0.04%) | 14 / 80 vs **68 / 188** | 13.6 | 7.9 / 34.9 | 80.8 vs 80.3 | 0 vs 0 |
| C3: 64 KiB hot file, an open without `keep_cache` every 100 ms | 302 of 350k (0.09%) | 3.7 / 54 vs **51 / 298** | 3.3 | 5.7 / 29.4 | 37.0 vs 36.1 | 1 vs 0 |
| X1 (above), pathological opens | 54% | 3.7 / 88 vs 39 / 297 | 3.5 | 5.0 / 176 | 60.4 vs 69.4 | |

A fired `WRITE` pays the drop (5 to 8 µs at p50) plus two thread handoffs (condition variables here, about 45 µs together on the loaded VM). Fires need a page-dropping reply first (the mark), then a write over pages another thread read since the file's previous write; under C3 the `mtime` rule fires four times as often as `notify`, since its own page drops bring more `READ`s.

## Conclusions

1. **#185 happens on a real kernel** (Linux 7.0, S2): a read whose `GETATTR` answer the kernel discards (`attr_version`, the writer's next `write()` completing during its round trip) returns the old page under the current `mtime` rule, in both recorded runs; so does a mapped reader (M1). Under stress the rule leaves 1 stale read in 4,000 (X1) and 1 to 6 in about 1.5 million with opens every 100 ms on the hot 64 KiB file (C3; the 64 MiB file showed none).
2. **A notification thread closes it for whole pages.** The daemon drops the fired pages (`inval_inode` over pages other threads' `READ`s asked for since the file's previous write-through `WRITE`, once a page-dropping reply marked the file) from a thread other than the request loop, after the `WRITE`'s bytes are readable, and replies to the `WRITE` once the drop returns. S1, S2 and M1 are fresh, mapped readers included, with no attribute answer involved.
3. **The drop must leave out the `WRITE`'s last page unless the `WRITE` covers it whole.** The kernel keeps a partial, not-uptodate last page locked until the reply (`fuse_fill_write_pages`, `fuse_send_write_pages`; v6.12 to v7.0), so a drop over it waits for good (D1), and so does a whole-file drop. Only the fired pages: a wider drop also waits on every `READ` in flight in its range (D2, 250 ms).
4. **No `READ` may wait on a `WRITE` whose drop is pending.** rock-solid holds a `READ` behind a `WRITE` of its bytes in hand; a page dropped and asked for again while the drop waits stays locked by that `READ`, and the drop, the `WRITE` and the `READ` wait on each other (D3). The `WRITE`'s bytes must be in the daemon's buffer before the drop starts, and a `READ` over them answered from it.
5. **The left-out last page needs a drop after the reply, on a second thread.** Every stale read the waited drop leaves is on that page (X3). Dropping it after the reply cuts them 2.6 to 21 times ([results.txt](results.txt): X1 pread 63 to 3, mapped 235 to 48, X2 44 to 5; rerun: 57 to 6, 241 to 93, 31 to 0); a read in the microseconds between the reply and that drop still gets the old page, so pread readers keep the `mtime` rule as backstop (0 to 2 stale left per 30 s) and mapped readers keep a residue (41 in 491k at 12,000 drops a second). On the waited drops' thread it deadlocks (X4).
6. **Cost is paid only by fired `WRITE`s, which are rare:** 0.04 to 0.09% of `WRITE`s under opens without `keep_cache` every 100 ms, none without such opens; each pays the drop, 5 to 8 µs at p50, plus the handoffs, about 45 µs at p50 on a loaded VM. Daemon CPU per operation is unchanged within noise.
7. Not measured: a successor taking over while the thread waits in the kernel (the wait is uninterruptible; it ends when the successor answers the `READ` holding the page), a launder `WRITE` from a dirty shared mapping inside the drop (it must be answered while the drop waits, and never fire), and kernels other than 7.0 (the write-through code read is identical in 6.12 and 6.18).
