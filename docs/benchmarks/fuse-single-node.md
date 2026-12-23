# FUSE single-node overhead

**What this is.** `scripts/fuse-bench.sh` on one machine: one storage node whose disk is a file on ext4 on one
consumer NVMe drive, mounted through FUSE either by that node ("local") or by a client-role node over loopback
("remote"), against ext4 on the same drive. It measures what the FUSE path and the daemon add per operation, and where
a 4K request spends its time, layer by layer.

**What it is not.** It says nothing about a cluster's throughput or latency: no replication across machines, no real
network, one drive, one client. It is not a product figure and should not be quoted as one. It is kept as a record, so
a later change to the FUSE path, the daemon or the store can be measured against the same setup.

**Setup, unchanged across entries.** The SYS-2 box (OVH), WD SN720 NVMe without power-loss protection, Linux
7.0.0-43, `powersave` governor. Defaults of the script: 3 runs of 10 s per `fio` job on a 1 GiB file, 2,000 files in
the metadata run, a new cluster per run. Latency is the mean, in µs, median of the three runs. The per-layer split is one
sample per run. Between runs on new clusters, metadata calls move by about ±15%, more than the spread within a run
shows; `sw1m-buf` and ext4's 1 MiB `fsync`/`fdatasync` rows are too noisy to compare at all.

## The cost of an `fdatasync` that other nodes see

Measured on 2026-12-23 at 35f7423b5 plus the change for #437, by which an `fdatasync` inside a file's size
commits the `mtime` before it answers. "Without" is the same build with that rule taken out. It is not comparable with the entries below: 8 KiB writes into files of 16 MiB written
beforehand, one control-plane voter and one node on one GitHub-hosted runner of 4 cpus.

| Job | Calls/s, without → with | Mean µs | File syncs a call |
|---|---|---|---|
| write and `fdatasync`, 1 writer | 2,750 → 1,605 | 361 → 619 | 1 → 2 |
| the same, 16 writers, a file each in one directory | 14,610 → 8,800 | 1,092 → 1,814 | 0.07 → 0.22 |
| write and `fsync`, 1 writer | 1,613 → 1,610 | 616 → 617 | 2 → 2 |
| write through `O_DIRECT` and `O_DSYNC`, io_uring 4 deep | 4,340 → 2,390 | 881 → 1,631 | 0.46 → 1 |

The rates and latencies are means of three runs of 10 s on one machine; the counts of file syncs (of the store's and
the control plane's files, by the kernel's `ext4_sync_file_enter`) are of two runs of 4 s on another, faster one, where the first two rows rose by the same share, 179 → 297 and 581 → 881 µs. The kernel sends the same requests
either way: a `WRITE` and an `FSYNC` a call, and for the last row the `WRITE` alone.

The last row is of the change for #452, by which an `O_DSYNC` write by asynchronous `O_DIRECT` commits before its answer;
without it, such a write was answered before it was durable. "Without" leaves out both rules. It was measured on
2026-12-23, three runs of 10 s on a slower machine, where the first row read 1,689 → 947 calls/s; its file syncs are of
the same runs. The build was 24bfff1aa plus the change as it was that day, before its review; what landed since adds no
transaction to such a write and was not measured again. The same job without `O_DSYNC` did not change: 4,337 → 4,370.

A synchronous `pwrite` through `O_DIRECT` and `O_DSYNC` looks the same to the daemon and costs more too when Linux cuts it into
several `WRITE`s. Counted in the state machine at 7374154c1 on 2026-12-24, with no time measured, for one call past the file's
end with the `FSYNC` that follows it; "before" is the same call without `O_DSYNC`, buffered, and an `FSYNC`:

| Call | Chunk writes, before → now | Transactions, before → now |
|---|---|---|
| 8 `WRITE`s of 128 KiB | 1 → 8 | 1 → 2 |
| 8 `WRITE`s of 1 MiB | 6 → 8 | 3 → 5 |

A call of 4 KiB costs one of each, as before.

## Entries

Each entry names its commit; the full `fio` table of an entry is in the message of the commit that adds it.

### 2026-12-09, main be7106aa

| | ext4 | local | remote |
|---|---|---|---|
| `fio` rr4k-qd1-direct | 82.5 | 151.5 | 148.0 |
| `fio` rw4k-qd1-direct | 11.0 | 507.9 | 496.8 |
| `fio` rw4k-qd1-fdatasync | 322.6 | 525.4 | 508.0 |
| `fio` rw4k-qd1-fsync | 504.0 | 991.4 | 957.5 |
| `fio` rr4k-qd32-direct, IOPS | 205,832 | 55,637 | 56,280 |
| `fio` rw4k-qd32-direct, IOPS | 291,820 | 15,850 | 16,464 |
| `fio` sr1m-direct, MiB/s | 921 | 314 | 331 |
| `fio` sw1m-direct, MiB/s | 2,383 | 181 | 196 |
| `fio` sw1m-fdatasync | 1,804 | 6,172 | 5,912 |
| metadata create | 24.5 | 2,050 | 1,824 |
| metadata stat | 2.4 | 78.0 | 75.8 |
| metadata unlink | 7.3 | 1,060 | 1,033 |
| untar of 2,538 entries plus sync, s | 0.10 | 7.07 | 6.88 |

Per layer, µs, as in the entry below.

| request | local | remote |
|---|---|---|
| WRITE 4K, `O_DIRECT` | 11.0 / 32.8 / 0.2 / 438.7 / 55.7 / 8.7 = 547.2 | 3.5 / 31.0 / 0 / 377.8 / 47.3 / 8.0 = 467.7 |
| READ 4K, `O_DIRECT` | 4.9 / 24.6 / 0 / 131.6 / 29.9 / 9.1 = 200.2 | 3.8 / 18.0 / 0 / 122.5 / 20.9 / 7.2 = 172.3 |
| CREATE | 3.6 / 62.6 / 0 / 369.0 / 59.3 / 8.8 = 503.3 | 10.0 / 63.9 / 0 / 402.1 / 87.8 / 10.3 = 574.0 |
| UNLINK | 3.9 / 22.9 / 42.5 / 429.0 / 50.2 / 7.9 = 556.5 | 4.4 / 22.3 / 77.2 / 382.1 / 45.9 / 8.4 = 540.4 |

The box was not quiet throughout: its `soak.sh --forever` cluster kept the 1-minute load at 2 to 3 between soak
runs' quiet spells, and no GitHub runner job overlapped a measured config. Remote ran at load 0.2 and local at 0.2,
ext4 at 2.4. No `fio` row of local or remote moved past 10% from 45372364, nor a metadata row past ±15%; the untar
tree grew from 2,052 to 2,538 entries, 2.8 ms an entry against 2.6. ext4's `fsync` and `fdatasync` rows fell by a
third with no change of kernel or setup, the drive's own variance. The 4K READ split rose by 25 to 45%, its disk part
from 94 to 123–132 µs, against 3 to 6% for the `fio` row of the same request: the code did not move it. Run back to
back at load 2 (soak), the split read 201.5 µs at 45372364, 164.1 just before the paced scrub (69a8ae43), 157.9 at it
and 148.8 at be7106aa, while `fio` rr4k-qd1-direct read 161.6 to 164.5 µs at all four. Local's WRITE and UNLINK
splits rose by about 20%, all of it in the disk part (439 against 366 µs, 429 against 328), while remote's fell or
held and the `fio` write rows held: one sample each, the drive's flush.

### 2026-12-02, main 45372364 (after FUSE round 2)

| | ext4 | local | remote |
|---|---|---|---|
| `fio` rr4k-qd1-direct | 79.0 | 143.1 | 143.2 |
| `fio` rw4k-qd1-direct | 10.2 | 520.1 | 493.8 |
| `fio` rw4k-qd1-fdatasync | 482.7 | 493.7 | 502.9 |
| `fio` rw4k-qd1-fsync | 736.2 | 956.1 | 983.6 |
| `fio` rr4k-qd32-direct, IOPS | 236,150 | 58,906 | 61,315 |
| `fio` rw4k-qd32-direct, IOPS | 310,749 | 16,240 | 16,545 |
| `fio` sr1m-direct, MiB/s | 843 | 312 | 334 |
| `fio` sw1m-direct, MiB/s | 2,109 | 182 | 181 |
| `fio` sw1m-fdatasync | 965.5 | 6,017 | 6,478 |
| metadata create | 22.9 | 1,978 (rerun 1,741) | 1,936 (rerun 1,682) |
| metadata stat | 1.7 | 71.6 | 71.8 |
| metadata unlink | 6.8 | 1,038 (rerun 757) | 995 (rerun 777) |
| untar of 2,052 entries plus sync, s | 0.07 | 5.38 | 5.33 |

Per layer, µs: kernel→daemon / daemon→store / store's loop / disk / store→daemon / daemon→kernel = total.

| request | local | remote |
|---|---|---|
| WRITE 4K, `O_DIRECT` | 6.8 / 26.2 / 0.3 / 366.4 / 47.0 / 8.1 = 454.7 | 9.0 / 28.6 / 0 / 402.2 / 49.3 / 8.4 = 497.4 |
| READ 4K, `O_DIRECT` | 3.0 / 15.5 / 0 / 94.0 / 18.7 / 6.5 = 137.7 | 2.7 / 15.5 / 0 / 95.1 / 19.1 / 6.6 = 139.0 |
| CREATE | 6.8 / 51.5 / 0 / 389.6 / 85.6 / 8.8 = 542.2 | 4.8 / 80.1 / 0 / 468.4 / 99.6 / 10.7 = 663.6 |
| UNLINK | 3.6 / 18.7 / 74.8 / 327.5 / 35.9 / 7.5 = 468.1 | 4.0 / 21.4 / 62.8 / 372.4 / 43.2 / 7.9 = 511.8 |

A 4K write is about 70% disk: the store's `fdatasync` on a drive without power-loss protection. A 4K read is about
two thirds disk; the rest is the two loops and loopback, out and back.

### 2026-12-02, 65b75711 (FUSE round 2's tip, before review) against base 8d5b2cab

| | base local | tip local | base remote | tip remote |
|---|---|---|---|---|
| UNLINK by layer, total | 565.3 | 424.5 | 577.4 | 446.9 |
| UNLINK, store's loop | 172.7 | 21.4 | 153.2 | 40.4 |
| READ 4K qd1 by layer | 177.2 | 140.8 | 141.9 | 138.0 |
| metadata unlink | 1,096.6 | 887.0 | 1,123.3 | 1,001.0 |
| `fio` rw4k-qd1-fdatasync | 982.0 | 520.1 | 962.0 | 519.4 |
| `fio` rr4k-qd1-direct | 149.7 | 143.1 | 143.9 | 143.1 |
| `fio` rw4k-qd1-direct | 515.2 | 504.5 | 519.9 | 524.5 |
| `fio` sw1m-fdatasync | 6,522 | 5,952 | 6,644 | 5,845 |

The `fdatasync` halving is an `fdatasync` inside the file's size no longer committing a size and mtime transaction;
UNLINK's drop is an orphan's free riding in the next transaction's Raft entry instead of a round of its own.
