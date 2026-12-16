# The write-through race under locks

Does a program that locks what it reads and writes still see old data from the [write-through race](../README.md)? It
does, unless every lock covers the whole file. The kernel fills and reads ahead whole pages without looking at locks,
so a read under the lock of *other* bytes can bring back the page being written, and the next holder of the written
bytes' lock reads it.

## Files

- `lock-stale.c`: writers stamp 512-byte slots and readers read them, each under an `fcntl` lock (`F_OFD_SETLKW`) of the
  slot, of its 4 KiB page or of the file (`-l`); a reader must find the last stamp written under the lock. Openers
  open and close the file, which drops its pages where opens are answered without `FOPEN_KEEP_CACHE`.
- `sqlite-stale.c`: one SQLite writer sets all 40 rows of a table to the next number in each transaction; readers check
  that all rows hold one number, no older than the last commit. Rollback journal (`-j delete`) or WAL (`-j wal`).
- `run.sh <directory> [seconds]`: runs both in a directory of the filesystem under test. For libfuse's example, mount it
  first: `example/passthrough_ll -o source=<dir> <mountpoint>`.

## Results

v7.4-rc7, arm64, 3 cores, SQLite 3.46.1, 2026-12-16. Bad reads over reads, files opened and closed without pause:

| Lock | ext4 | `passthrough_ll` | with the patch sent | with v2 and `send-before-fault.diff` |
| --- | --- | --- | --- | --- |
| Whole file | 0 / 15.6M | 0 / 29.2M | 0 / 18.9M | 0 / 18.2M |
| SQLite, rollback journal | 0 / 262k | 0 / 16k | 0 / 26k | 0 / 17k |
| 512 bytes | 0 / 18.5M | 4,947 / 24.8M | 0 / 16.6M | 0 / 17.2M |
| 512 bytes, one-page file, 3 writers | 0 / 20.2M | 3,659 / 12.3M | 0 / 9.7M | 0 / 9.3M |
| 4 KiB page | 0 / 18.3M | 907 / 26.6M | 0 / 19.6M | 0 / 19.0M |
| SQLite, WAL, 10 runs | not repeated | bad in 8 runs of 10 | 0 runs of 10 | 0 runs of 10 |

The two fixes are the [patch sent](../README.md) and the [writeback marking](../writeback-marking/README.md). A bad read
in WAL mode is a transaction that sees some rows from a newer commit than others. `PRAGMA integrity_check` passed after
every run.

- **Readahead exposes whole-page locks:** with it off in the readers (`-n`), 0 of 25.9M reads were stale, against 1,979
  of 28.0M with it on.
- **It takes page-dropping opens:** with none, 512-byte locks and WAL showed no bad read; with 10 opens a second, 2 of
  19.5M and none.

On a rock-solid mount (85dc1974b, the same unpatched kernel), whose daemon shows the kernel a new `mtime` after a write
over bytes other threads read back:

| Lock | Bad reads |
| --- | --- |
| Whole file | 0 / 9k |
| SQLite, rollback journal | 0 / 11k |
| 512 bytes | 0 / 321k |
| 512 bytes, one-page file, 3 writers | 8 / 2.1M, in 4 runs of 8; with the patch sent, 0 / 1.9M in 7 runs |
| 4 KiB page | 0 / 115k |
| SQLite, WAL | 0 / 4.3M |

The failing runs were not traced event by event: that the patch stops them is what ties them to the kernel's race.

Not tested: x86, `mmap` readers under locks.
