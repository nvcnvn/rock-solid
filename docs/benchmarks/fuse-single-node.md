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

## Entries

Each entry names its commit; the full `fio` table of an entry is in the message of the commit that adds it.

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
