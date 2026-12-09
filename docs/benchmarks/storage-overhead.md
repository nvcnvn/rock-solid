# Storage overhead

**What this is.** Bytes on disk per byte an application stored through the FUSE mount, for four known data sets
written in turn into one cluster, split into what the copies cost and what each disk's block management costs
on top. Each figure says how it was got: from `rock-solid facts` (*fact*), from the data set's file sizes (*file
size*), from the disk files' allocation (`stat`, *du*), or by arithmetic on those (*derived*). It is kept as a
record, so a change to the log, the index, the MetaStore or the write path can be measured against it.

**What it is not.** Not a capacity planning figure: the disks are nearly empty (under 5% full), so the cleaner
never ran (no disk's `last_victim` moved) and dead space stays where it fell; at a fill near `write_limit` the
cleaner would have reclaimed most of it and paid in write amplification instead, which
[Write limit](../design/capacity.md#volume-size-and-capacity) covers. The control plane's own disk is not counted.
Memory is not counted: the index's memtables and a MetaStore shard's in-memory state cost no disk until a
checkpoint writes them.

**Setup.** The SYS-2 box (OVH), the WD SN720 NVMe of [FUSE single-node overhead](fuse-single-node.md), ext4 on
`/dev/nvme0n1`. One `rock-solid ctl` and one storage node holding three disks, each a sparse 256 GiB file (64 MiB
segments, the geometry of every disk from 256 GiB up), the node mounting the volume itself; the FUSE benchmark's
cluster has one disk, too few for three copies. A pool with `failure_domain: disk` and the other settings at their
defaults (`rep3`, `write_limit` 90%), or the same with `replicas: 1`, and a 64 GiB volume; a new cluster for each.
The data sets, in this order on one cluster: (i) 8 GiB as 64 files of 128 MiB, each written front to back by `fio`
in 1 MiB `O_DIRECT` writes; (ii) a 1 GiB file written the same way, then every 4 KiB block of it overwritten once
in random order (`fio` randwrite, `O_DIRECT`, queue depth 32); (iii) 100,000 files of 1 KiB in 100 directories, 16
writers; (iv) every other file of (i) deleted. After each: `sync`, then `facts` read every 10 s until three reads in
a row agree (30 to 41 s), then `facts`, `explain disk` and the files' allocation. The disks' daemon is stopped only
after (iv), for `rock-solid inspect`, so `log_writes` count from the store's start.

## Entries

### 2026-12-09, main be7106aa

Bytes on disk per logical byte, over the three disks.

| after | logical | one copy: occupied | du | live | `rep3`: occupied | du | live |
|---|---|---|---|---|---|---|---|
| (i) 8 GiB sequential | 8,192 MiB | 1.10 | 1.01 | 1.00 | 3.12 | 3.02 | 3.03 |
| (ii) + 1 GiB, overwritten once | 9,216 MiB | 1.22 | 1.14 | 1.00 | 3.49 | 3.39 | 3.03 |
| (iii) + 100,000 files of 1 KiB | 9,314 MiB | 1.31 | 1.24 | 1.04 | 3.46 | 3.50 | 3.13 |
| (iv) half of (i) deleted | 5,218 MiB | 2.34 | 2.22 | 1.07 | 6.18 | 6.25 | 3.23 |

*Occupied* is every segment not free (used and chunk-slot segments) plus each disk's superblock segment, × 64 MiB
(fact); *du* the blocks the disk files have had written, which a freed segment does not give back on a file (du);
*live* `fill_blocks` (fact). The copies are the `rep3` live over the one-copy live: 3.03, 3.02, 3.02, 3.03.

The one-copy pool, by kind, MiB over the three disks and as a share of the logical bytes:

| kind (method) | (i) | (ii) | (iii) | (iv) |
|---|---|---|---|---|
| 4 KiB block rounding (file size) | 0 | 0 | 293.0, 3.15% | 293.0, 5.61% |
| record headers, CRC32C and entry per block, and the metadata stream's writes: `disk_blocks` − `data_blocks` − segment headers (derived) | 55.8, 0.68% | 227.1, 2.46% | 716.6, 7.69% | 718.3, 13.8% |
| … of which the metadata stream: its segments less its open lanes' room (inspect) | | | | 129.3, 2.48% |
| … of which live: chunk index runs with their filters, MetaStore runs, manifests with the usage table (inspect) | | | | 28.1, 0.54% |
| segment headers, a block per used segment (fact) | 0.5 | 0.7 | 0.7 | 0.7, 0.01% |
| MetaStore Raft entries in the hot stream: `data_blocks` − the chunk data written (derived) | 2.1, 0.03% | 2.2, 0.02% | 194.1, 2.08% | 194.3, 3.72% |
| chunk-slot segments counted whole (fact) | 0 | 0 | 0 | 0 |
| dead data not yet cleaned: the overwritten and deleted blocks (file size) | 0 | 1,024, 11.1% | 1,024, 11.0% | 5,120, 98.1% |
| room left in used segments: occupied − `disk_blocks` (derived) | 581.6, 7.10% | 602.0, 6.53% | 490.0, 5.26% | 488.1, 9.35% |
| … of which the open lanes' room, three a disk (inspect) | | | | 328.2, 6.29% |
| superblock segment, one a disk (derived) | 192 | 192 | 192 | 192 |

What a disk holds back whatever it stores, at 256 GiB: the log reserve, 9 segments (576 MiB, 0.22%, fact
`reserve_segments`); the cleaner's `clean_free`, 16 segments it keeps free outside the reserve (1 GiB, 0.39%,
the default); and the `write_limit` headroom, 10% of the disk (25.6 GiB, fact `blocks` − `limit_blocks`). The
reserve and `clean_free` sit inside the headroom.

What the data sets cost, read off the table:

- **Large sequential writes** cost 0.7% in record headers and metadata, and up to 64 MiB a lane a disk of room
  left in open segments, 7% of 8 GiB here and a fixed amount on a fuller disk.
- **4 KiB overwrites** cost their dead blocks until the cleaner runs, and about 164 MiB of headers and metadata
  for 262,144 writes, 0.64 KiB a write: group commit put about six writes under one header block.
- **1 KiB files** cost about 11 KiB each on one copy: a 4 KiB block, 5.0 KiB of record headers and metadata
  and 2.0 KiB of MetaStore Raft entries; the 3 KiB of rounding is
  3.15% of the logical bytes because 100,000 KiB is 1% of them.
- **A delete** frees nothing on a disk this empty: the cleaner keeps `clean_free` segments free and has thousands,
  so the deleted half stays as dead blocks in segments of every live share (`explain disk`'s histogram).

In `rep3`, two disks took each 1 MiB-written chunk whole into chunk slots (128 slot segments each, 8 GiB,
and 3 used segments), and the third wrote its copy into its log, as the one-copy pool did on every disk.
The third was the primary of every PG: with three equal disks, placement's ties go to the lowest disk ID,
so it heads every PG, and at this commit a primary wrote its own copy, gated until the members held
theirs, to the log rather than a slot; in a one-copy pool every disk is its PGs' primary. A primary's copy
takes a slot from 2026-12-10, so a later entry should show slot segments on all three disks and in the
one-copy pool. The random overwrites of (ii) opened 16 more slot segments a disk, back to 128 by (iii).
After (iv) the slot segments still numbered 128 a disk although each disk's live blocks fell by 4 GiB: a
slot a delete empties waits for the replay floor to pass the delete, which on a disk with room takes about
`max_replay_bytes` (64 MiB) more log records, and the deletes logged a few MiB
([Chunk slots](../design/on-disk-format.md#chunk-slots)); (iii)'s 100,000 files logged enough, which is
what freed (ii)'s 16. That is why `rep3`'s occupied rises less than three times the one-copy pool's at
(iii) and its du rises past its occupied, since the freed slot segments' blocks stay allocated in the
files.
