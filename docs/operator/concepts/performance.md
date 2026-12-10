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
| 4K random write with `fdatasync` | 494 to 503 µs | 483 µs |
| 4K random read, 32 deep | 59,000 to 61,000 IOPS | 236,000 IOPS |
| 4K random write, 32 deep | 16,000 IOPS | 311,000 IOPS |
| 1 MiB sequential read / write, `O_DIRECT` | 312 to 334 / 181 MiB/s | 843 / 2,109 MiB/s |
| `stat` after a cache miss | 72 µs | 1.7 µs |
| create a small file, write 100 bytes, close | 1.7 to 2.0 ms | 23 µs |
| untar 2,052 entries and sync | 5.3 s | 0.07 s |

Every write rock-solid acknowledges is durable, so a 4K write costs about one drive flush: 0.4 ms on a
consumer drive, far less on drives with power-loss protection. Reads of a file cached on the node run at
page-cache speed. Metadata-heavy work (many small files) pays a replicated commit per create or unlink,
which is where it is slowest against a local filesystem.

## Sizing

- **Nodes:** three storage nodes for `rep3`, one per host, plus one or three voters (they can share the
  hosts): a pool's copies go to different storage nodes, so one per host puts them on different hosts.
  Metadata groups always want three nodes that hold metadata. One or two hosts work for a trial, with no
  failover; `status` then reads DEGRADED, as the first metadata group needs three storage nodes. With two
  hosts: one voter, a storage node on each, preset `rep2`, and a third, small machine running a storage
  node with `role: meta`, which holds metadata on its drive and never data. Metadata groups are always
  three voters, so without it each keeps two, one per host, and losing either host's drive loses them.
  Writes stop while either data node is down.
- **Drives:** whole drives, NVMe or SATA SSD. Usable space under `rep3` is a third of raw, and a pool is
  full when its fullest disk is: keep the disks of a pool about the same size. `status` and
  `explain pool` report raw, usable, stored and free, and whether the pool still fits after losing its
  largest node.
- **Deleted data** leaves the pool's stored and free figures and its disks' fill as soon as the delete
  is made, but the disk segments it took come free only when the disk gets round to them: a whole 4 MiB
  chunk's slot once the disk has logged about `max_replay_bytes` (64 MiB) more of other writes, or at
  once when the disk runs short of free segments, and its segment once all 16 of its slots have; a
  segment of smaller writes when the cleaner takes it, which it does only once the disk is short. So a nearly empty disk shows its segments in use
  long after a delete; the fill is what `write_limit` counts. `explain disk` says how many chunk slots wait
  for the replay floor and about how much more log frees them, its `slots` line the slots in use and those
  emptied but not given back, and its `streams` line the live blocks of the hot, cold and metadata streams,
  the MetaStore's Raft blobs among them (`facts`: `segments` and `replay_floor.waiting_slots`)
  ([why](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/on-disk-format.md#chunk-slots)).
- **Memory:** `-memory <MiB>` (`memory` in a chart storage node's entry) bounds a daemon: the Go heap is
  held at the budget less the buffers mapped outside it. 0, the default, sets no bound.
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
