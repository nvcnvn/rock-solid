# rock-solid

Distributed storage in Go for homelab and small (3 to 10 node) Kubernetes clusters, ReadWriteMany (RWX) shared filesystems first. Pods on many nodes mount one volume through a FUSE client on their own node, which talks straight to the storage nodes: there is no NFS server or gateway in the path. One static binary runs the control plane, the storage nodes and the clients, and a Helm chart installs it with its CSI driver. Apache 2.0.

The documentation, with search: **https://nvcnvn.github.io/rock-solid/**

[![suite-pjdfstest](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-pjdfstest.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-pjdfstest.yml?query=branch%3Amain)
[![suite-cthon](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-cthon.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-cthon.yml?query=branch%3Amain)
[![suite-fsx](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx.yml?query=branch%3Amain)
[![suite-fsx-bad-disk](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx-bad-disk.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx-bad-disk.yml?query=branch%3Amain)
[![suite-xfstests](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-xfstests.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-xfstests.yml?query=branch%3Amain)
[![suite-ltp](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-ltp.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-ltp.yml?query=branch%3Amain)
[![suite-stress-ng](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-stress-ng.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-stress-ng.yml?query=branch%3Amain)
[![suite-jepsen-local-fs](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen-local-fs.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen-local-fs.yml?query=branch%3Amain)
[![suite-jepsen](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen.yml?query=branch%3Amain)

The last runs on `main` of public file-system test suites; [the test suites page](docs/suites.md) says what each one is, what is left out and how to run it.

## Status

Early, for test clusters with data you can lose. What runs today: RWX filesystem volumes on Kubernetes through the CSI driver, with copies on 1 to 3 storage nodes, failover when a node is lost, PVC sizes as quotas, `flock` and `fcntl` locks across nodes, mounts that survive a restart of their daemon, and the `rock-solid status` operator view. Not safe yet: no upgrades between builds, metadata restore only offline and losing every change since the export, and no port authenticates, so the network must be trusted. [Guarantees and limits](docs/operator/concepts/guarantees.md) lists every limit, and the [build checklist](docs/checklist/README.md) what is still to come. Block volumes, per-file cache modes, erasure coding, snapshots and S3 are later phases of the [roadmap](docs/design/roadmap.md#roadmap-and-open-questions).

## How it fits together

```mermaid
flowchart LR
    subgraph K8S["Each Kubernetes node that mounts a volume"]
        POD["Pods"] --> FUSE["Kernel FUSE"] --> CLIENT["Client daemon<br/>one per mounted volume,<br/>started by the CSI driver"]
    end
    subgraph CP["Control plane: rock-solid ctl, 1 or 3 voters"]
        CTL["Raft group: pools, placement table,<br/>sessions, space grants"]
    end
    subgraph SN["Storage nodes: rock-solid node, one per host"]
        CS["ChunkStore: 4 MiB chunks,<br/>copies in placement groups"]
        MS["MetaStore data groups (Raft):<br/>inodes, directories, locks"]
        DISK[("Whole drives,<br/>one log per disk")]
        CS --> DISK
        MS --> DISK
    end
    CLIENT -- "chunk reads and writes" --> CS
    CLIENT -- "metadata transactions" --> MS
    CLIENT -- "session" --> CTL
    CTL -- "placement and membership" --> SN
```

The [design overview](docs/design/overview.md) explains the goals, how rock-solid compares with Longhorn, JuiceFS and CephFS, and the full architecture.

## Try it

[Getting started](docs/operator/getting-started.md) runs a whole cluster on one Linux machine in ten minutes. [Install on Kubernetes](docs/operator/how-to/install.md): requirements (Linux 6.12, whole drives, three hosts for failover), then one `helm install` that forms the cluster on your Kubernetes nodes, or a chart that connects to voters and storage nodes [you run on hosts yourself](docs/operator/how-to/external-cluster.md). The [operator's guide](https://nvcnvn.github.io/rock-solid/) covers running, monitoring and repairing it.

## What is different

- **Sans-IO core, pluggable drivers.** Protocol logic is state machines that take events and return actions, with no I/O, clock or goroutine of their own; `io_uring`, kernel TCP and the simulator are drivers under them ([Modularity](docs/design/modularity.md#modularity-sans-io-core-pluggable-drivers)).
- **TLA+-checked protocols, with conformance traces.** Epoch changes, leases, sessions and fencing, recalls and purges are TLA+ specs checked with TLC, and simulator runs are traced and checked against the spec, so the code is shown to run the protocol that was checked ([Protocol models](docs/design/protocol-models.md#protocol-models)).
- **Seeded deterministic simulation.** Whole clusters of nodes, disks and network run in one goroutine from one seed, under crashes, partitions, disk faults and clock drift; any failing seed replays exactly, and a continuous seed sweep measures stability as new bugs per thousand seed-hours ([Testing strategy](docs/design/testing.md#testing-strategy)).

## Read more

- [The blog series](blogs/README.md): the design explained for backend, DevOps and SRE engineers who have run storage but never built it, starting with [the big picture](blogs/01-the-big-picture.md); [Caught before it shipped](blogs/13-caught-before-it-shipped.md) shows bugs the models and seeds found.
- [docs/design/](docs/design/README.md): every topic and decision, with the alternatives weighed.
- [docs/glossary.md](docs/glossary.md): the storage and distributed-systems terms, for readers new to storage.
- [spikes/](spikes/) and [studies/](studies/): the experiments and outside findings the design rests on.

## Build and check

Go, pinned by `go.mod`, is all it needs. The daemons are Linux only:

```sh
CGO_ENABLED=0 GOOS=linux scripts/build.sh ./cmd/rock-solid   # writes bin/rock-solid
scripts/lint.sh         # formatting, vet, the sans-IO analyzer, staticcheck, govulncheck, licenses, model gate
scripts/lint.sh --full  # the gate's: the same, and the tests of the lint scripts
scripts/seeds.sh        # every seeded simulation test over its per-commit seeds
```

## Acknowledgments

The Raft shard will be [etcd-raft](https://github.com/etcd-io/raft) (Copyright The etcd Authors, Apache License 2.0), used as a Go module through a pinned fork of v3.6.0 with two changes: seeded election timeouts and v3.7.0's ReadIndex retry fix ([Raft shard](docs/design/metastore-raft.md#metastore-storage-and-raft)).
