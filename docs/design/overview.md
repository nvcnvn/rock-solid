# Overview

## Goals

Build a distributed storage system in Go ([Runtime in Go](modularity.md#runtime-in-go)) whose headline feature is **ReadWriteMany (RWX) shared filesystems** for Kubernetes clusters from three nodes up: many pods on many nodes mounting one directory, with no NFS gateway in the path, caching that stays correct when files are shared, and Longhorn-level ease of install. Block volumes come from the same core, at near-raw NVMe latency.

**First users:** operators of small Kubernetes clusters, at home or in a small team. The design sets no upper size, but it is tested with a handful of nodes, and one metadata group serves all volumes until [phase 13](roadmap.md#phases) splits it. These users have several NVMe or SATA solid-state drives per node, 10 to 25 Gigabit Ethernet (GbE), and some nodes with Remote Direct Memory Access (RDMA) capable cards. For RWX today they choose between a Network File System (NFS) server (single server, fragile), Longhorn RWX (an NFS server pod in front of each volume), JuiceFS (needs an external metadata database and object store) and CephFS (heavy on RAM, CPU and operator knowledge).

**Product goals, in priority order**

1. **RWX filesystem** (`volumeMode: Filesystem`, `ReadWriteMany`): a Filesystem in Userspace (FUSE) client on every node, talking straight to the storage nodes, with close-to-open consistency first and automatic per-file cache coherence next. macOS and Windows clients reach the same volumes over Server Message Block (SMB), through a Samba gateway on the FUSE mount ([What is not free](file-frontend-ops.md#what-is-not-free)).
2. **Block volumes**: ReadWriteOnce (RWO) Persistent Volume Claims (PVCs), plus RWX block for KubeVirt live migration.
3. **S3** later, on the same core, its objects readable as files from any pod without a copy ([S3 frontend](block-and-snapshots.md#s3-frontend-later)).
4. **Easy to run:** a single binary (one daemon per node, which also serves as the FUSE client) plus a Container Storage Interface (CSI) driver. No hugepages, pinned cores or external database to get started.
5. **Low CPU per operation**, so storage does not eat the cluster.
6. **Permissive license** (Apache 2.0).

**Not a goal: a SQL database of its own.** PostgreSQL runs on a volume. A database that replicates itself belongs on a [one-copy pool](pools.md#one-copy-pools-and-locality) or local disks, or it keeps nine copies under two failover mechanisms.

**Performance targets.** Stated as round trips, because absolute numbers depend on the network and drives. Measured figures and their setup are in [FUSE single-node overhead](../benchmarks/fuse-single-node.md), and bytes on disk per stored byte in [Storage overhead](../benchmarks/storage-overhead.md); the FUSE record's write figures are today's write path, since the daemon writes through until **Write-back buffer under space grants** ([phase 6](../checklist/phase-6.md#phase-6-file-frontend)) lands.

| Operation | Target cost |
| --- | --- |
| Read of a cached file (one writer, or readers only) | Page-cache speed: no FUSE or network trip |
| Read or write of a file being written from two or more nodes | One network round trip to the chunk primary, plus about 5 to 20 µs of FUSE overhead |
| `stat`, `lookup` within the cache timeout | Local |
| `stat`, `lookup` after a cache miss | One round trip to the MetaStore shard leader (lease read, no disk write) |
| `create`, `unlink`, same-directory `rename` | One Raft commit on one shard |
| `open` of a file | One round trip to the inode's owner (memory only, no disk write) |
| Block 4K write at queue depth 1 | Around 0.1 ms (Vitastor class) on drives with power-loss protection; Ceph is around 1 ms. Consumer drives without it floor at about 1 ms per durable write ([NVMe flush spike](spikes.md#appendix-nvme-flush-spike)) |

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

### A file write, end to end

```mermaid
sequenceDiagram
    participant A as Application (pod)
    participant D as Daemon on its node (FUSE client)
    participant O as Inode owner (MetaStore shard leader)
    participant P as Chunk primary
    participant M as Other members of the chunk's PG
    A->>D: open(path)
    D->>O: LOOKUP, register the open
    O-->>D: attributes (from memory)
    A->>D: write
    D->>P: chunk write, tagged with the session and the PG's interval
    par
        P->>P: append to its log
    and
        P->>M: replicate
        M-->>P: logged
    end
    P-->>D: acknowledged
    A->>D: close
    D->>O: commit size and mtime (one Raft commit)
```

*One hop to the chunk primary, which logs and replicates in parallel; a write inside the file touches no metadata until its close.*

### What holds when something fails

Each owning page names the failure classes it handles and what checks them: a [TLA+ model](protocol-models.md#protocol-models) where one exists, else Go tests.

| Failure | What still holds | Where |
| --- | --- | --- |
| A node crashes, or a disk hangs or slows | No acknowledged write is lost while a copy survives; its PGs' writes pause for seconds, then run on the other copies | [Epoch changes and failure detection](epochs.md#epoch-changes-and-failure-detection) |
| A disk is lost, replaced or formatted again | Its PGs refill from the other copies; a disk never answers for the log it replaced | [Epoch changes and failure detection](epochs.md#epoch-changes-and-failure-detection) |
| A network partition, or a paused process or VM | An old primary stops serving reads before a new one starts; a cut-off client's writes are refused before its locks move | [Epoch changes](epochs.md#epoch-changes-and-failure-detection), [Sessions and fencing](sessions.md#sessions-and-fencing) |
| A time daemon slews a clock, or a clock was calibrated wrong | Leases hold, counted on two clocks with a measured rate bound | [Epoch changes](epochs.md#epoch-changes-and-failure-detection) ("Lease time") |
| A MetaStore or control-plane leader fails over | Writes pause; no committed metadata is lost and no live client is fenced | [MetaStore storage and Raft](metastore-raft.md#metastore-storage-and-raft), [Sessions and fencing](sessions.md#sessions-and-fencing) |
| Two nodes write one file | Caching turns off for that file; close-to-open always holds | [Cache coherence tiers](cache-coherence.md#cache-coherence-tiers) |
| A release writes wrong metadata on every replica | A verified export outside the shared code restores it | [Metadata exports](safe-operations.md#metadata-exports) |
| An operator stops a node | `safe-to-stop` says whether it holds a last copy or a group's majority | [Safe operations](safe-operations.md#safe-operations) |
