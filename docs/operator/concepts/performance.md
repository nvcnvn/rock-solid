# Performance

## What to expect

rock-solid is not tuned yet, and no multi-node throughput figure has been measured. One single-node run is
kept as a record ([FUSE single-node overhead](https://github.com/nvcnvn/rock-solid/blob/main/docs/benchmarks/fuse-single-node.md)): one storage node whose
disk is a file on a consumer NVMe drive without power-loss protection, mounted through FUSE on the same
machine, against ext4 on that drive. It measures what FUSE and the daemon add per operation, not what a
cluster delivers. From its entry of 2026-12-02 (main `45372364`), mean latency at queue depth 1 unless
stated:

| Operation | rock-solid | ext4 on the same drive |
| --- | --- | --- |
| 4K random read, `O_DIRECT` | 143 µs | 79 µs |
| 4K random write, `O_DIRECT` | 494 to 520 µs | 10 µs (not durable) |
| 4K random write with `fsync` | 956 to 984 µs | 736 µs |
| 4K random read, 32 deep | 59,000 to 61,000 IOPS | 236,000 IOPS |
| 4K random write, 32 deep | 16,000 IOPS | 311,000 IOPS |
| 1 MiB sequential read / write, `O_DIRECT` | 312 to 334 / 181 MiB/s | 843 / 2,109 MiB/s |
| `stat` after a cache miss | 72 µs | 1.7 µs |
| create a small file, write 100 bytes, close | 1.7 to 2.0 ms | 23 µs |
| untar 2,052 entries and sync | 5.3 s | 0.07 s |

Every write rock-solid acknowledges is durable, so a 4K write costs about one drive flush: 0.4 ms on a
consumer drive, far less on drives with power-loss protection. An `fsync` or `fdatasync` after a write costs
two, one for the bytes and one for the file's new modification time, by which other nodes find them; syncs that
run together share both. That is the price of a database's commit here: about 0.6 ms for one writer on a small
cloud machine, 1.8 ms each for 16 at once (8,800 a second). Reads of a file cached on the node run at
page-cache speed. Metadata-heavy work (many small files) pays a replicated commit per create or unlink,
which is where it is slowest against a local filesystem. Several nodes writing interleaved strides into one
file are slow while its size is still growing: set the size first (`truncate -s`).

A storage node works on up to 24 MiB of writes per disk at a time, so that writes never take all the memory reads need; the rest waits in
the network and is slower, never lost. In a simulation of four nodes with 35 to 50 MiB of writes waiting for every
disk, every write was answered, the slowest after 1.3 to 1.5 s, and no read was refused. If one disk is much slower than the
others, writes that wait for it can fill that room and hold up other writes to the disks it shares data with.

### File locks

Taking a file's lock (`flock` or `fcntl`) and letting it go took about 1 ms in a test, and it empties the node's cache of that file, so the next
reads come from the storage nodes, also when no other node wrote. A program that locks and unlocks a large file for every
read is slow for that reason: in the same test it read 1 MiB under a new lock 190 to 280 times a second. Keep the lock over
several reads where you can: only the first one finds the cache empty.
([Why](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/lock-page-drop.md#what-it-costs))

## Sizing

- **Nodes:** three storage nodes for `rep3`, one per host, plus one or three voters (they can share the
  hosts): a pool's copies go to different storage nodes, so one per host puts them on different hosts.
  Metadata groups always want three nodes that hold metadata. One or two hosts:
  [Small or unusual setups](guarantees.md#small-or-unusual-setups).
- **Drives:** whole drives, NVMe or SATA SSD. Usable space under `rep3` is a third of raw, and a pool is
  full when its fullest disk is: keep the disks of a pool about the same size. `status` and
  `explain pool` report raw, usable, stored and free, and whether the pool still fits after losing its
  largest node.
- **Deleted data** leaves the pool's stored and free figures at once; a disk's segments come free later
  ([A disk's segments stay in use after a delete](../how-to/troubleshoot.md#a-disks-segments-stay-in-use-after-a-delete)).
- **Memory:** `-memory <MiB>` (`memory` in a chart storage node's entry) bounds a daemon: the Go heap is
  held at the budget less the buffers mapped outside it. 0, the default, sets no bound.
  After a restart, leave room for the PGs to agree on their data again: about 0.4 GB for each disk that
  leads a million chunks and 1.2 GB for one that leads 5 million; with a disk just replaced, 0.8 GB for a
  million; and while a disk that all its PGs must hear from stays silent, 0.6 GB for a million and 3.3 GB for
  5 million (measured in a simulator). A file takes a
  chunk for every 4 MiB, at least one, and each is led by one of the disks that hold it.
- **CPU after a restart:** a restarted node's PGs agree on their data before they serve again, which may take
  up to a minute on a slow processor. `status` lists them under `now` as `pg_peering`; it is working while
  their number falls, as they come back one after another. If it does not fall and disks keep going down and up, a
  PG has too many chunks for the processor, from about 80,000 on a fast one and 8,000 on one ten times slower:
  such a PG may never finish, and more PGs (`pg_count`) make each smaller.
- **Local disk:** 1 GiB per voter for its log, and up to 2 GiB of flight-recorder files per daemon under
  `/var/lib/rock-solid` (`-recorder-bytes`, kept 7 days).
- **Network:** every write crosses the network once per copy; 10 GbE or faster suits it.

## Knobs

| Knob | Where | Effect |
| --- | --- | --- |
| Copies | `rock-solid pool <id> -preset rep2\|rep3\|none`, or `-replicas` and `-min-live` | Fewer copies, less write traffic and more usable space, less safety |
| `-write-limit` | pool | The fill, in percent, past which writes that add data are refused; `NearFull` warns 10 points below |
| `-pg-count` | pool | PGs over the pool's disks: more spread rebuilds wider |
| `-memory` | `ctl`, `node` | The daemon's memory budget |
| `-max-replay-bytes` | `ctl` | Log written between checkpoints: bounds a voter's restart time |
| `-trace-records` | `ctl`, `node` | Each loop's in-memory trace ring, counted in `-memory` |

Every flag is in the [command line reference](../reference/cli.md); pool settings are in
[Configuration](../reference/config.md#pool-settings).
