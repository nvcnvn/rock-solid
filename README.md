# rock-solid

**Simple shared storage for Kubernetes. No NFS server.**

Give it a spare drive on three machines and install one Helm chart. Pods on every node can then read and write the same files, and each
file is kept three times, so one machine can fail.

- **Nothing in the middle.** Each node talks straight to the machines that hold the data: no NFS server, no gateway.
- **Nothing else to run.** One program does it all, with no database or object store beside it.
- **Open source**, Apache 2.0.

> **It is early. Use it on test clusters, with data you can lose.**

**[Try it in ten minutes](docs/operator/getting-started.md)** · [Install on Kubernetes](docs/operator/how-to/install.md) · [Documentation](https://nvcnvn.github.io/rock-solid/)

## Is it for you?

| Worth a try if | Not yet if |
| --- | --- |
| you have three or more machines, at home or at work | it would hold the only copy of something you need |
| several pods need the same files: media, build caches, uploads, models | you need snapshots, block volumes or S3 |
| your NFS server is the one machine that must not fail | you need dozens of machines today: we test with a handful |
| you want to start small and add machines later | people you don't trust can reach the storage network |
| each storage machine has a spare, empty drive and Linux 6.12 | you need the speed of a local disk ([numbers](docs/operator/concepts/performance.md)) |

## What works today

- Shared volumes on Kubernetes, with the size of the claim as the limit.
- One, two or three copies of the data. With three on three machines, one can fail and the volume keeps working.
- File locks (`flock`, `fcntl`) that hold across nodes.
- A volume stays mounted while its daemon restarts.
- `rock-solid status`, or `rock-solid ui` in your browser, says in plain words what is wrong and whether data is at risk ([the web page](docs/operator/how-to/monitoring.md#in-a-browser)).

![The web page of a cluster with one machine down: degraded, data safe, and when the rebuild starts](docs/operator/images/ui.png)

## What doesn't, yet

Rare failures can still lose data, nothing asks for a login, and some upgrades need the whole cluster stopped.
**[All limits, each with its issue or details](docs/operator/concepts/guarantees.md#what-does-not-yet)**

## How it works

```mermaid
flowchart LR
    subgraph K["Your Kubernetes nodes"]
        P1["pod"] --> M1["shared folder"]
        P2["pod"] --> M2["shared folder"]
    end
    subgraph S["Machines with drives"]
        A["copy 1"]
        B["copy 2"]
        C["copy 3"]
    end
    M1 & M2 --> A & B & C
```

The [overview](docs/operator/concepts/overview.md)
explains the parts, and the [design](docs/design/README.md) every decision.

## How it is tested

These are public test suites, not written by us. Each badge is the last run on `main`, red ones too. [What each suite checks, and what we leave out](docs/suites.md).

[![suite-pjdfstest](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-pjdfstest.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-pjdfstest.yml?query=branch%3Amain)
[![suite-cthon](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-cthon.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-cthon.yml?query=branch%3Amain)
[![suite-fsx](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx.yml?query=branch%3Amain)
[![suite-fsx-bad-disk](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx-bad-disk.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-fsx-bad-disk.yml?query=branch%3Amain)
[![suite-xfstests](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-xfstests.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-xfstests.yml?query=branch%3Amain)
[![suite-ltp](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-ltp.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-ltp.yml?query=branch%3Amain)
[![suite-stress-ng](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-stress-ng.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-stress-ng.yml?query=branch%3Amain)
[![suite-jepsen-local-fs](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen-local-fs.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen-local-fs.yml?query=branch%3Amain)
[![suite-jepsen](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen.yml/badge.svg?branch=main)](https://github.com/nvcnvn/rock-solid/actions/workflows/suite-jepsen.yml?query=branch%3Amain)

Besides those:

- **Simulated clusters.** Thousands of runs with crashes, network cuts and bad disks, each replayed exactly from a number when it fails ([testing](docs/design/testing.md#testing-strategy)).
- **Checked protocols.** The protocols that keep copies in agreement are written in TLA+ and checked by machine, and recorded runs of the code are compared with them ([models](docs/design/protocol-models.md#protocol-models)).

[Caught before it shipped](blogs/13-caught-before-it-shipped.md) shows bugs they found.

## Read more

- [The blog series](blogs/README.md): how storage like this works, for people who have run it but never built it.
- [Glossary](docs/glossary.md): the terms, explained.
- [Build checklist](docs/checklist/README.md): what is done and what comes next.

## Build it

Go, in the version `go.mod` names, is all it needs. The daemons run on Linux only.

```sh
CGO_ENABLED=0 GOOS=linux scripts/build.sh ./cmd/rock-solid   # writes bin/rock-solid
scripts/lint.sh    # before every commit
scripts/seeds.sh   # the simulated clusters
```

Metadata is replicated with [etcd-raft](https://github.com/etcd-io/raft) (Copyright The etcd Authors, Apache License 2.0), through a pinned fork of v3.6.0 with two changes ([Raft shard](docs/design/metastore-raft.md#metastore-storage-and-raft)).
