# FUSE step 4 windows spike

**Question.** Can one small kernel change close the three windows that [step 4 of entering
WriteShared](../../docs/design/cache-coherence.md#entering-writeshared) leaves open for handles opened before the switch,
and does the #185 fix (drop a `WRITE`'s range again after its reply when a folio left the cache, [The fill
window](../../docs/design/fill-window.md#what-tier-1-leaves-open)) or a generalisation of it close several?

- **W1:** the kernel discards an attribute reply when a local write, cached or direct, completes during the fetch or
  another reader's reply is applied first (`attr_version`), or a write runs past the size (`FUSE_I_SIZE_UNSTABLE`),
  and the read then serves the pages it holds.
- **W2:** an `O_APPEND` write through a cached handle copies its bytes into pages at the kernel's stale size
  (`fuse_perform_write`) while the server stores them at the file's real end.
- **W3:** a node streaming direct I/O to the file holds an old handle's attribute answer, since every direct request
  overtakes the daemon's fetch. This is rock-solid's daemon's own wait: `passthrough` answers at once, so the spike
  cannot show it. What it shows is the kernel's side: a completed direct write makes the kernel discard an answer (W1),
  a direct read never does.

New to the kernel side? [Post 15](../../blogs/15-three-windows-in-the-page-cache.md) explains these windows from scratch.

**Setup.** Lima VM `study-ws4-build` (vz, Ubuntu 26.04, arm64, 8 vCPU, 12 GiB, on the Mac mini M4 Pro; deleted
afterwards). Kernels built from v7.4-rc7 and v6.12.122 with fuse as a module, so each variant is an `insmod`
(`vm/build.sh`). libfuse 3.18.3's `example/passthrough`, changed in one line (`run.sh` opens the backing file without
`O_DIRECT`, whose alignment libfuse's read buffer lacks): attribute timeout 0, `auto_inval_data` on by default, an
`O_DIRECT` open answered with `direct_io`, and the backing file opened with the caller's flags, so a `pwrite` through an
`O_APPEND` handle lands at the backing file's end whatever offset the kernel sent. **Stand-in for another node:** a
thread writing the backing file directly and then setting a new `mtime` with `futimens`. `WS4_COUNTER=1` makes the
daemon answer every attribute request for a regular file with a new `mtime`, as rock-solid's daemon does for a
WriteShared file (`run.sh`, a few lines of `sed`). `fuse-ws4.c` (no rock-solid code) runs the cases; a read is stale when
it returns a word older than a write of that word that returned before the read began, or, for appends, a byte the
backing file never held at that offset.

| Case | Threads on the mount besides the readers | Window |
| --- | --- | --- |
| none | none, one reader (control) | |
| readers | none, four readers on one handle | W1: every applied reply moves `attr_version` too |
| write | a cached `pwrite` to other pages | W1 |
| extend | a cached `pwrite` past the end, `ftruncate` back every 64 | W1 (`FUSE_I_SIZE_UNSTABLE`) |
| dwrite | an `O_DIRECT` `pwrite` stream to other pages | W1 (a completed direct write) |
| dread | an `O_DIRECT` `pread` stream (control) | none: a direct read never discards |
| append | an `O_APPEND` writer, while the other client appends too; four `pread` readers and one mapped reader | W2 |

Variants (each a `fuse.ko`): **stock**; **k185**, the #185 patch alone; **w1**, k185 plus a discarded attribute reply that still drops the page cache when its size or `mtime` differs from the inode's
(`fuse_change_attributes_i`); **w1t**, w1 only for a reply with no attribute timeout; **w2**, k185 plus an append's
range dropped after its `WRITE`, beside the #185 condition (`fuse_send_write_pages`); **w2t**, w2 only when the
attributes had expired; **final2**, k185 + w1t + w2t, the drafted series. (**all** and **final**, k185 + w1 + w2 and
k185 + w1 + w2t, are intermediate steps whose raw output is kept.) The drafted patches are in `patches/<tree>/`:
`0001-*`, the #185 patch, and `followup/`, the two-patch series (w1t, w2t) with its cover letter. They were revised
after the runs without a rebuild: w1t's `mtime` comparison now clamps `tv_nsec` as an applied reply does, which changes
nothing for the in-range values every run sent.

```
limactl create --name study-ws4-build vm/study-ws4-build.yaml   # vm/hold.sh does this under the Mac's ledger
vm/setup.sh; vm/fstests-setup.sh             # in the VM: sources, libfuse, fstests into ~/k, local.config; copy this directory to ~/k/repro
vm/build.sh mainline -ws4 k185-mainline.patch; vm/build.sh 612 -ws4 k185-612.patch   # then vm/reword.sh
vm/batch-mainline.sh; vm/batch-mainline2.sh; vm/batch-mainline3.sh; vm/final.sh; vm/final2.sh   # each in turn
vm/counter.sh stock mainline-k185 mainline-final2
# boot 6.12.122-ws4, then
vm/batch-612.sh; vm/coarse.sh; vm/counter.sh stock 612-k185 612-final2
```

## Results

Raw output in `results/`, one file per kernel, variant and run (first line: kernel and the `fuse.ko` loaded).
Branch `study-ws4`, 2026-12-15.

**Reproducer, Linux 7.4-rc7, 30 s per case** (stale `pread`s / `pread`s; for append also the mapped reads):

| Case | stock | k185 | w1 | w1t | w2 | w2t | final2 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| none | 0 / 464k | 0 / 462k | 0 / 463k | 0 / 450k | 0 / 468k | 0 / 456k | 0 / 456k |
| readers | 12k / 1.25M | 12k / 1.25M | 318 / 843k | 337 / 832k | 12k / 1.25M | 11k / 1.18M | 290 / 830k |
| write | 117k / 508k | 118k / 507k | 0 / 445k | 0 / 435k | 115k / 505k | 122k / 496k | 0 / 434k |
| extend | 756k / 851k | 773k / 866k | 1 / 421k | 0 / 413k | 744k / 836k | 749k / 839k | 0 / 414k |
| dwrite | 106k / 508k | 111k / 512k | 0 / 450k | 0 / 411k | 107k / 499k | 116k / 500k | 0 / 446k |
| dread | 0 / 462k | 0 / 462k | 0 / 462k | 0 / 457k | 0 / 462k | 0 / 456k | 0 / 457k |
| append | 1630 / 3.86M; mapped 12.02M / 13.31M | 1362 / 3.84M; mapped 12.02M / 13.32M | 0 / 200k; mapped 0 / 516k | 0 / 192k; mapped 0 / 362k | 3 / 3.76M; mapped 4 / 2.19M | 1 / 3.60M; mapped 1 / 2.79M | 0 / 205k; mapped 0 / 223k |

- W1 and W2 show on the stock kernel, and #185's fix (k185) changes neither.
- **W1 closes with w1/w1t**, its direct-write trigger included: a discarded reply that still drops the pages. **W2
  closes with w2/w2t**. The stale appended bytes on stock and k185 are this node's records at offsets where the backing file holds the other
  client's (`stale mmap: offset 17024 has 0xb000000000000009, expected 0xa0000000000000cc`).
- **readers is a W1 trigger the design had not listed** (it named the daemon's answer order for it, [The kernel
  rules](../../docs/design/cache-coherence.md#the-kernel-rules)): with no local writer, four readers on one handle discard each other's
  replies, as each applied reply moves `attr_version` (`fuse_change_attributes_common`). w1 cuts it from 12k to about
  300 of 830k. The rest is, by code reading and not measured, a reader that applied the new `mtime` and drops the
  pages only after `spin_unlock`, in its own thread, while a second reader's discarded reply carries the same `mtime`
  and finds it already equal. With a new `mtime` at every answer, as rock-solid's daemon gives, no two replies are
  equal and the case closes (tables below), which fits that reading.
- w1 alone and w1t alone show 0 for append, but by drowning it: their page drops cut mapped reads from 13.3M to 0.5M.
  w2 and w2t alone leave 3 and 1 stale `pread`s and 4 and 1 stale mapped reads in millions, all zeros where the
  backing file has records. A guess from code reading, not measured: a page cached as the partial last page, past the
  old end, served once an applied size moved the end and before that reader's thread dropped it, the same window as
  readers'.
- dread stays clean on stock: the kernel never discards an attribute reply for a direct read, only for a direct write
  (`fuse_direct_write_iter` calls `fuse_write_update_attr`).

**Reproducer, Linux 6.12.122, 30 s per case, the daemon reporting a new `mtime` at every answer** (`WS4_COUNTER=1`, as
rock-solid's daemon does for a WriteShared file):

| Case | stock | k185 | final2 |
| --- | --- | --- | --- |
| none | 0 / 536k | 0 / 506k | 0 / 533k |
| readers | 12k / 1.23M | 12k / 1.11M | 0 / 905k |
| write | 216k / 566k | 170k / 501k | 0 / 463k |
| extend | 738k / 823k | 717k / 800k | 0 / 475k |
| dwrite | 202k / 579k | 173k / 503k | 0 / 473k |
| dread | 0 / 476k | 0 / 456k | 0 / 476k |
| append | 8428 / 2.95M; mapped 4.26M / 18.17M | 11k / 3.72M; mapped 5.75M / 18.89M | 0 / 1.65M; mapped 0 / 222k |

Without that, even the control is stale on 6.12 (18k of 581k, `results/6.12.122-ws4-stock-30s.txt`): `passthrough`
reports the backing file's `mtime`, which ext4 on 6.12 sets from the coarse clock (multigrain timestamps came in 6.13),
so a write can set it to a value the kernel already holds. The other client pausing 2 ms after each write cleans the
control (`*-pause2ms-30s.txt`), but the local writes still reset it, so even the series (final2, the only patched
variant run that way) keeps 71 to 3,965 stale reads per case. The table above removes the stand-in's flaw instead, so
6.12's closure rests on these new-`mtime` runs alone, one 30 s run per case.

**Reproducer, Linux 7.4-rc7, `WS4_COUNTER=1`:**

| Case | stock | k185 | final2 |
| --- | --- | --- | --- |
| none | 0 / 477k | 0 / 430k | 0 / 457k |
| readers | 12k / 1.25M | 9038 / 849k | 0 / 691k |
| write | 108k / 507k | 130k / 464k | 0 / 378k |
| extend | 766k / 861k | 704k / 786k | 0 / 373k |
| dwrite | 103k / 504k | 140k / 474k | 0 / 380k |
| dread | 0 / 397k | 0 / 413k | 0 / 429k |
| append | 5881 / 2.81M; mapped 6.85M / 12.62M | 1479 / 3.39M; mapped 12.33M / 14.49M | 0 / 213k; mapped 0 / 292k |

**fstests**, `-g quick` on `FSTYP=fuse` with libfuse's `passthrough_ll` (as kernel185's runs; `local.config` in
`vm/fstests-setup.sh`): 652 listed, 496 of them not run, the same 22 failures on stock, all (k185 + w1 + w2), final
(k185 + w1 + w2t) and final2. `passthrough_ll` ran with its default 1 s attribute timeout, so w1t's branch never ran
there. Not run on 6.12, nor with `-o timeout=0`.

**Cost (fio, `passthrough_ll`, 20 s per run, variants interleaved, medians).** Mixed load (`bench/bench.sh`): one job
of 4 KiB random `pwrite`s, four of 4 KiB random `pread`s of one 64 MiB file. Append load (`bench/append.sh`): `dd`
appending 256-byte records through `O_APPEND` beside four `pread` jobs.

| Load | Variant | Writes or appends /s | Reads /s | Read p50 |
| --- | --- | --- | --- | --- |
| mixed, attribute timeout 1 s (the default), 3 runs | stock | 23,290 | 39,986 | 79 µs |
| | w1 | 24,002 | **25,495** | **144 µs** |
| | w1t | 22,847 | 39,297 | 79 µs |
| mixed, `timeout=0`, 3 runs | stock | 23,304 | 37,690 | 83 µs |
| | w1 | 24,198 | 25,027 | 146 µs |
| | w1t | 24,196 | **25,020** | **144 µs** |
| append, timeout 1 s, 5 runs | stock | 23,705 | 59,265 | |
| | w1 | 26,534 | **3,700** | |
| | w2 | **17,306** | 49,423 | |
| append, timeout 1 s, 5 runs (second set) | stock | 24,992 | 65,832 | |
| | w2 | **18,188** | 53,014 | |
| | w2t | 24,309 | 59,161 | |

Page cache drops (`invalidate_inode_pages2_range` calls, function profiler, mixed load, 10 s, timeout 1 s): stock
68,971, k185 86,821, w1 266,111, w2 87,775, w2t 87,052. Under a steady local writer most of stock's attribute
replies are discarded unread, so stock drops the cache far less often than `auto_inval_data` asks for; w1 makes
every one of those replies drop it.


## Conclusions

1. **W1 and W2 happen on a real kernel** (7.4-rc7 and 6.12), on libfuse's own `passthrough` with no rock-solid code,
   and #185's fix closes neither: they are not the fill window. A direct write is one more W1 trigger. W3, the daemon's
   hold, is not something `passthrough` does, so it was not shown. One 30 s run per case and kernel; on 6.12 only with
   a new `mtime` per answer.
2. **One change closes W1** (direct writes and the readers window, 5, included): in `fuse_change_attributes_i`, a
   reply discarded for `attr_version` or `FUSE_I_SIZE_UNSTABLE` still drops the page cache when its size or `mtime`
   differs from the inode's, applying none of its values. Limited to a reply with no attribute timeout (w1t): on cached attributes the
   unlimited form (w1) cost 36% of reads on the mixed load and 94% on the append load, by dropping the cache about four
   times as often. With a timeout of 0, which rock-solid's daemon gives an old handle of a WriteShared file, the cost is
   the same 34% either way: it is what `auto_inval_data` asks for, which stock skipped by discarding.
3. **One change closes W2:** after an append's `WRITE`, drop its range when the attributes had expired (w2t), beside
   #185's condition in `fuse_send_write_pages`. Dropped at every append (w2) it cost 27% of 256-byte appends; with the
   expiry check, on the default timeout, medians of 2.7% fewer appends and 10% fewer reads than stock, within stock's
   own spread (its reads ranged 55.8k to 69.3k); on a timeout of 0 every append drops its range.
4. **#185's patch does not generalise to W1**: its stale page was cached long before any write, and no write's
   folio left the cache. W2 shares its location and form (drop a write's range after the reply), so it goes in the
   same `if`, but its condition is a different fact (the offset came from a size the server no longer vouches for).
5. **The readers window closes too with a daemon like rock-solid's**, which reports a new `mtime` at every answer: 0
   stale of 691k on 7.4-rc7 and of 905k on 6.12 with the series. With `passthrough`'s own `mtime` two replies can
   carry the same one, and about 300 of 830k stay stale.
6. **Left open:** a discarded size (the read stops at the size the node held; by code reading, not measured);
   w2t reads `i_time` after the `WRITE`, so a reply applied between `generic_write_checks()` and
   `fuse_perform_write()`'s `set_bit(FUSE_I_SIZE_UNSTABLE)` (another reader's, or the `SETATTR` that clears setuid
   bits) renews the attributes and skips the drop, which matters only with a non-zero timeout, as later replies are
   discarded while the bit is set; and W3, the daemon's hold, until the [roadmap's
   question](../../docs/design/roadmap.md#roadmap-and-open-questions) is settled.
7. **Rejected:** applying the larger of the discarded size and the kernel's, as a truncate that completed during the
   fetch would come back; fetching again in the read when a reply was discarded, which under a steady writer is
   discarded again; fetching the attributes before each append, which costs a round trip per append and still races
   another client's append; making an append direct, which drops the page cache before and after every append; and
   dropping at every append or every discarded reply, for the costs above.
8. **Decision:** step 4's windows stay limits of handles opened before the switch until the oldest supported kernel
   carries both changes; the two patches are drafted to follow #185's.

