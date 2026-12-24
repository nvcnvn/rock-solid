# Overview

rock-solid is distributed storage for small Kubernetes clusters, three to ten nodes. Today it gives pods
ReadWriteMany filesystem volumes: many pods on many nodes mount one directory, each node talking straight
to the storage nodes, with no NFS server in the path. It is one static Go binary, `rock-solid`, that runs
every role, plus a Helm chart for the CSI driver.

It is early: run it on test clusters with data you can lose. [Guarantees and limits](guarantees.md) says
exactly what holds today.

## The parts

```mermaid
flowchart LR
    subgraph K["Every Kubernetes node that mounts"]
        POD["pods"] -- "files" --> FUSE["client daemon<br/>(FUSE mount)"]
    end
    subgraph S["Storage nodes"]
        D1["storage node<br/>disks: chunks + metadata"]
        D2["storage node"]
        D3["storage node"]
    end
    V["control-plane voters (1 or 3)<br/>the cluster map"]
    FUSE -- "data and metadata" --> D1 & D2 & D3
    D1 & D2 & D3 -- "heartbeats" --> V
    FUSE -- "session" --> V
    OP["rock-solid status<br/>(your machine)"] -. "GET /facts on each admin port" .-> D1 & D2 & D3 & V
```

- **Control-plane voters** (`rock-solid ctl`) keep the *cluster map*: the pools, which disks hold each
  placement group, which disks are up, and the client sessions. One voter or three, replicated with Raft.
- **Storage nodes** (`rock-solid node`) own whole drives. Each drive holds *chunks*, the pieces of every
  file's data, and replicas of the *metadata groups* that hold the directory tree and inodes, also
  replicated with Raft, three voters each.
- **Client daemons** mount a volume through FUSE on the node whose pods use it. The chart's mounter starts
  one per volume per node. A client reads and writes chunks directly on the storage nodes that hold them.
- **Pools** say how data is kept: `rep3` keeps three copies on three nodes, `rep2` two, `none` one. A
  pool's data is spread over *placement groups* (PGs), each a few disks holding one copy each, so a lost disk
  is rebuilt from many disks at once.

## How it reports on itself

Every daemon answers `GET /facts` on its admin port with what it holds in its own memory and disks, with
no leader and no quorum. `rock-solid status`, `explain` and `facts` run on your machine, read every node
directly and set each report beside the cluster map. So they work when the cluster can't report on itself:
the control plane without a leader, Kubernetes down, half the nodes off. The exporter is the same reader
running in the cluster for Prometheus. See [Read why the cluster is not healthy](../how-to/troubleshoot.md).

## Failures

A disk or node that stops answering is marked *down* within seconds, or within 16 when most storage nodes fall
silent at once, as the control plane first rules out that its own network failed; its PGs keep serving from the other
copies. It is not *gone*: the cluster waits `refill_after` (10 minutes) for it to return, since a reboot is
far more common than a dead drive, then rebuilds its copies on other disks. A PG with fewer than its
`min_live` copies up stops taking writes rather than accept them onto too few copies.

When a machine dies, writes to the PGs it held wait until it is marked down, then go on by themselves, with no
error to the application: usually 3 to 6 seconds, also when the machine ran the control plane's leader. With one
copy, or a single machine, they wait until the machine is back, and about 8 seconds more. The design has
[what each case waits for](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/failure-detection.md#how-long-a-write-waits).

## Deeper

The design, with every decision and the alternatives weighed, is in the repository:
[Overview](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/overview.md), and the [design map](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/README.md). The
[deep dives](../../../blogs/README.md) explain each part in plain words.
