# Reproducer for the FUSE write-through race (Linux fs/fuse)

A read that starts after a `write()` returned can see older data on a FUSE mount in write-through mode
(no `writeback_cache`): an invalidation of the page cache while the write is in flight lets a concurrent
read cache the old data again. Reported on LKML in October 2025
([thread](https://lore.kernel.org/all/20251009110623.3115511-1-giveme.gulu@gmail.com/T/)); the fix
under review ([patch](https://lore.kernel.org/all/Eq05cu9EzQ3dZTBObjuspshYMltxDEZU6M9Q@devguards.com/T/)) invalidates the written range again after the `WRITE` completes. Nothing here uses
rock-solid code.

- `fuse-wt-stale.c`: one writer stamps every 8-byte word with its write's number; `pread()` readers and a
  shared-mapping reader check each word against the writes that had returned before the read began;
  opener threads open and close the file. Exit status 1 on a stale read.
- `run.sh <libfuse build dir> [seconds]`: runs it against libfuse's unmodified `example/passthrough` (A)
  and `example/passthrough_ll` (B), `passthrough_ll -o writeback` as the control (C), and
  `passthrough_ll` with `auto_inval_data` turned off by one added line (D).
- `fstests/`: the same program as an fstests generic test, laid out as in an fstests tree
  (`src/read-after-write.c`, `tests/generic/812`); it also needs `read-after-write` added to
  `src/Makefile`'s `LINUX_TARGETS` and `.gitignore`. To be sent to fstests once the kernel fix has a commit id.
- `writeback-marking/`: a deadlock in the other fix discussed, marking the folios as under writeback, with its test
  program and a small change that avoids it.
- `lock-tests/`: the same race seen by programs that lock what they read and write, SQLite among them.
- `doio/`: the race by the load of LTP's `iogen01`, on a rock-solid mount, with a trace of the kernel at a hit (issue #664).

Results on v7.4-rc7 and v6.12.122, with and without the fix, are in the patch's notes. Stale reads
without it, 30 s per case, read() / mapping: A 288 / 12,496, B 596 / 1,354, C 0 / 0, D 65,387 / 21,446
(v7.4-rc7, arm64, 8 vCPUs); none with it.
