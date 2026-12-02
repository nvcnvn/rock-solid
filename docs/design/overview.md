# Overview

## Goals

Build a distributed storage system in Go ([Runtime in Go](modularity.md#runtime-in-go)) whose headline feature is **ReadWriteMany (RWX) shared filesystems** for a 3 to 10 node homelab Kubernetes cluster: many pods on many nodes mounting one directory, with no NFS gateway in the path, caching that stays correct when files are shared, and Longhorn-level ease of install. Block volumes come from the same core, at near-raw NVMe latency.

**Target user:** homelab and small-cluster Kubernetes operators. They have several NVMe or SATA solid-state drives per node, 10 to 25 Gigabit Ethernet (GbE), and some nodes with Remote Direct Memory Access (RDMA) capable cards. For RWX today they choose between a Network File System (NFS) server (single server, fragile), Longhorn RWX (an NFS server pod in front of each volume), JuiceFS (needs an external metadata database and object store) and CephFS (heavy on RAM, CPU and operator knowledge).

**Product goals, in priority order**

1. **RWX filesystem** (`volumeMode: Filesystem`, `ReadWriteMany`): a Filesystem in Userspace (FUSE) client on every node, talking straight to the storage nodes, with close-to-open consistency first and automatic per-file cache coherence next. macOS and Windows clients reach the same volumes over Server Message Block (SMB), through a Samba gateway on the FUSE mount ([What is not free](file-frontend-ops.md#what-is-not-free)).
2. **Block volumes**: ReadWriteOnce (RWO) Persistent Volume Claims (PVCs), plus RWX block for KubeVirt live migration.
3. **S3** later, on the same core.
4. **Easy to run:** a single binary (one daemon per node, which also serves as the FUSE client) plus a Container Storage Interface (CSI) driver. No hugepages, pinned cores or external database to get started.
5. **Low CPU per operation**, so storage does not eat the cluster.
6. **Permissive license** (Apache 2.0).

**Performance targets.** Stated as round trips, because absolute numbers depend on the network and drives. The runs behind the measured column, one entry per run, are kept in [FUSE single-node overhead](../benchmarks/fuse-single-node.md). Every figure in the measured column comes from `scripts/fuse-bench.sh` on the SYS-2 box: one storage node whose disk is a file written in full on ext4 on a consumer NVMe drive without power-loss protection (WD SN720), the mount on that node or on a client node over loopback (a range spans the two), the `powersave` governor, queue depth 1 unless stated, mean latency, median of three runs; ext4 on the same drive is in brackets. Buffered reads run on a page cache filled first. Each layer's share comes from the kernel's FUSE tracepoints and the nodes' trace rings (`tools/fuselayers`), on a new cluster before the `fio` jobs. Every write is durable when it returns, buffered or not, because the daemon writes through: it has no write-back buffer until **Write-back buffer under space grants** ([phase 6](../checklist/phase-6.md#phase-6-file-frontend)) lands, so the write rows measure today's write path, not the design's unshared one.

| Operation | Target cost | Measured |
| --- | --- | --- |
| Read of a cached file (one writer, or readers only) | Page-cache speed: no FUSE or network trip | 4K read 1.0 µs (ext4 1.0 µs); 32 deep, 700,000 per second, as ext4 |
| Read or write of a file being written from two or more nodes | One network round trip to the chunk primary, plus about 5 to 20 µs of FUSE overhead | 4K `O_DIRECT` read 260 µs (ext4 88 µs); split on a 64 MiB file, 150 µs: the kernel's FUSE trip 10 µs, the loops and loopback 36 µs, the disk 100 µs. 4K write 0.7 to 0.76 ms (ext4 with `fdatasync` 0.48 ms); split, 0.61 to 0.65 ms: the disk 0.4 ms, about the drive's flush, the loops and loopback 0.17 ms, the kernel's FUSE trip 35 µs. A write followed by `fsync` or `fdatasync` takes 1.3 ms, as the sync commits the size and mtime in a second durable write. Neither scales with queue depth on one file: 32 deep gives the same IOPS as 1 for writes and `O_DIRECT` reads. Sequential 1 MiB `O_DIRECT`: reads 82 MiB/s (ext4 850), writes 93 MiB/s (ext4 2,100), one flush per 128 KiB request |
| `stat`, `lookup` within the cache timeout | Local | |
| `stat`, `lookup` after a cache miss | One round trip to the MetaStore shard leader (lease read, no disk write) | `stat` 71 to 81 µs (ext4 1.7 µs) |
| `create`, `unlink`, same-directory `rename` | One Raft commit on one shard | `CREATE` 0.55 ms, one flush; `UNLINK` 0.6 ms in three trips, and 1.9 to 2.1 ms per `unlink` call over 2,000 files (ext4 6.9 µs). A create with a 100-byte write and a close takes 3.7 to 4.0 ms, four durable writes (ext4 23 µs, durable at none of them); untarring the 2,022 entries of the source tree 12 s (ext4 0.07 s) |
| `open` of a file | One round trip to the inode's owner (memory only, no disk write) | |
| Block 4K write at queue depth 1 | Around 0.1 ms (Vitastor class) on drives with power-loss protection; Ceph is around 1 ms. Consumer drives without it floor at about 1 ms per durable write ([NVMe flush spike](spikes.md#appendix-nvme-flush-spike)) | |

**Learning goals:** Go for systems code, the Storage Performance Development Kit (SPDK), the Data Plane Development Kit (DPDK) and RDMA, extended Berkeley Packet Filter (eBPF) tracing, plus distributed-systems correctness testing.

**Non-goals for v1:** SMB leases on files that pods on other nodes also write, several SMB gateways per volume, GPU-cluster scale, shared-writable `mmap` across nodes, cross-directory hard links, a custom kernel module, hard disk drives (HDDs), which can come later as a capacity tier behind flash ([Addresses belong to the log](on-disk-format.md#on-disk-format)), and authentication or encryption between daemons. v1 trusts the cluster network: any host that can reach a daemon's port can read and write any volume.

## Landscape and positioning

The open gap is **RWX without a gateway**: every client reads and writes the storage nodes directly, caches aggressively while it is safe, and stops caching automatically when it is not. It installs like Longhorn and is licensed like SeaweedFS.

| System | What it covers | Why it doesn't fill the gap |
| --- | --- | --- |
| Longhorn | Easy Kubernetes block; RWX through a share-manager pod running NFS-Ganesha | All RWX traffic goes through one pod per volume: a bottleneck and a failover pause |
| [JuiceFS](https://github.com/juicedata/juicefs) | FUSE file system, CSI driver, Apache 2.0 | Needs an external metadata engine (Redis, TiKV, SQL) and an object store; close-to-open consistency only |
| CephFS | POSIX file system with full client capabilities | Around 1 ms writes, heavy CPU and RAM, steep operations learning curve |
| [SeaweedFS](https://github.com/seaweedfs/seaweedfs) | Single binary, S3, FUSE mount, CSI driver | Built around objects; no cache-coherence protocol for shared writes |
| [Vitastor](https://vitastor.io) | Ceph-like block, file, S3 at around 0.1 ms | Solo project; server under a GPL-based network-copyleft license that deters adopters |
| [OpenEBS Mayastor](https://github.com/openebs/mayastor) | Rust + SPDK + NVMe over Fabrics (NVMe-oF) block | Block only; requires hugepages and dedicated cores |
| [Weka](https://docs.weka.io/weka-system-overview/weka-client-and-mount-modes), DAOS, [DeepSeek 3FS](https://github.com/deepseek-ai/3fs) | AI-cluster file systems with kernel bypass | Built for GPU clusters; commercial or heavy to deploy |
| [MinIO](https://github.com/minio/minio), [RustFS](https://github.com/rustfs/rustfs), Garage | S3 | Object storage only |

**Takeaways**

- Homelab RWX today means NFS somewhere in the path. Removing it is the visible win.
- Weka shows that per-file cache-mode switching gives most of the benefit of full client capabilities with a much smaller protocol. Our spike shows it can be done on FUSE, without a kernel module (see [FUSE coherence spike](spikes.md#appendix-fuse-coherence-spike)).
- Vitastor proves one person can get a 10x latency win over Ceph without DPDK, by shortening the code path. The same lean core serves block.
- Trust is the adoption gate. Storage people wait years before trusting a new system, so correctness work is the product.

## Strategy

Win on a short code path, correct caching and low CPU per operation. Kernel bypass is an opt-in fast path, never a requirement.

On homelab hardware the network caps throughput before the kernel does:

```
one NVMe Gen4 drive:  ~7 GB/s sequential, 4K write in ~0.04 ms (into its write cache)
10 GbE link:          ~1.2 GB/s
25 GbE link:          ~3 GB/s
kernel TCP stack:     saturates 10-25 GbE with one or two cores
```

So DPDK buys almost no throughput here. The latency gap between the disk and Ceph is almost all software path, which is what we attack. One caveat: a *durable* write is bounded by the drive's flush latency. On the consumer NVMe drive we measured, a 4K write plus flush takes 0.95 ms at p50, 98% of it inside the drive, and about 2 ms after the drive has idled for 100 ms ([NVMe flush spike](spikes.md#appendix-nvme-flush-spike)), so the 0.1 ms block target applies to drives with power-loss protection.

**Principles**

1. **RWX first:** the file frontend and its coherence protocol are the first usable product. Block and S3 reuse the same core.
2. **Lean data path:** client → chunk primary in one hop → log append in parallel with sends to replicas → acknowledge. Every frontend uses it.
3. **Cache where safe, never where unsafe:** a file is cached on a node only while no other node writes it. Correctness never depends on timeouts alone.
4. **Defaults that need no tuning:** `io_uring` for disk, kernel TCP for network, FUSE for the file client. No hugepages, pinned cores or kernel modules just to try it.
5. **Opt-in fast paths:** SPDK for dedicated drives, RDMA for nodes with capable cards. DPDK stays a learning experiment.
6. **Correctness before features:** deterministic simulation from day one, including the coherence protocol.
7. **Apache 2.0** to stand apart from Vitastor's network-copyleft license.

## Architecture overview

The system is a two-part core (ChunkStore for data, MetaStore for metadata) under three protocol frontends, over pluggable input/output drivers.

```mermaid
flowchart TB
    subgraph FE[" "]
        direction LR
        FILE["<b>File: RWX (first)</b><br/>FUSE client on every node<br/>MetaStore: namespace, opens, cache modes"]
        BLK["<b>Block volumes</b><br/>ublk + CSI; NVMe-oF/TCP remote<br/>MetaStore: attach only"]
        S3["<b>S3 gateway (later)</b><br/>PUT writes, then seals chunks<br/>MetaStore: commit, LIST"]
    end
    subgraph CORE["Core: sans-IO state machines (events in, actions out)"]
        direction LR
        CS["<b>ChunkStore (data)</b><br/>Versioned chunks, deterministic chunk IDs<br/>Redundancy per pool:<br/>1 to 3 copies or erasure coding"]
        MS["<b>MetaStore (metadata)</b><br/>Ordered transactional key-value, multi-Raft<br/>Control group: pools, placement table + PG intervals<br/>Inodes, leases, S3 index"]
    end
    subgraph DRV["Drivers: pluggable, chosen by flags"]
        direction LR
        DISK["<b>Disk</b><br/>Default: io_uring<br/>Opt-in: SPDK on dedicated NVMe"]
        NET["<b>Network</b><br/>Default: kernel TCP<br/>Opt-in: RDMA or Soft-RoCE"]
        SIM["<b>Simulator (tests)</b><br/>Simulated disk, network, time<br/>One seed replays a whole run"]
    end
    FILE --> CORE
    BLK --> CORE
    S3 --> CORE
    CORE -- "actions out, events in" --> DRV
```

*Three frontends share one core; they differ only in how much metadata they need.*

The same daemon runs on every node. On storage nodes it serves chunks and MetaStore shards; on every node, including compute-only ones, it is also the FUSE client for RWX mounts. The core never touches real I/O, so the simulator can stand in for every driver. Every daemon also reports what it holds, from its own memory and disks, on an admin port that the `rock-solid` command line and web UI read from off the cluster, so an operator can see the cluster's state when the cluster cannot report it ([Operating the cluster](operating.md#operating-the-cluster)).
