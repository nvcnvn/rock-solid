# Phase 6: operating the cluster

Continues [Phase 6: file frontend](phase-6.md#phase-6-file-frontend).

**Operating the cluster**

The operator's view of [Operating the cluster](../design/operating.md#operating-the-cluster): the command line first, then the [web UI](phase-6-web-ui.md#phase-6-the-web-ui) over the same documents. Every item keeps the section's words, its decisions in `internal/ops` (sans-IO, fuzzed decoders) and its I/O in `cmd/rock-solid`. Facts v1 holds what **Node facts endpoint** built; each later item adds the facts its "Adds to facts" names as v1 fields of [Node facts](../design/operating.md#node-facts), copied by the loop that holds each, unless an earlier item added them.

- [x] **Node facts endpoint** (component, `internal/node`, `internal/ops`, `cmd/rock-solid`)
- [x] **Collector, `rock-solid status` and `explain`** (component, `internal/ops`, `cmd/rock-solid`)
- [x] **`rock-solid facts --diff`** (component, `internal/ops`, `cmd/rock-solid`)
- [x] **Exporter and alert rules** (component, `internal/ops`, `cmd/rock-solid`, the Helm chart)
- [x] **Auditor** (component, test, `internal/ops`, `internal/node`)
- [x] **Auditor plants in scripted runs** (test, `internal/node`, `internal/ops`)
- [x] **Plant setters only in tests** (test, `scripts/lint.sh`)
- [x] **Facts allocate nothing, as a test** (test, `internal/node`)
- [x] **Offline `inspect`** (component, `internal/chunkstore`, `cmd/rock-solid`)
- [x] **Flight recorder and support bundle** (component, `internal/trace`, `internal/node`, `internal/ops`, `cmd/rock-solid`)
- [x] **Maintenance expiry in the epoch model** (test, `models`)
- [x] **Out of service in the sessions model** (test, `models`)
- [x] **Storage nodes from the chart** (component, `cmd/rock-solid`, the Helm chart)
- [x] **Voters and the first pool from the chart** (component, the Helm chart, `scripts/k8s-lima.sh`)
- [x] **Mount daemons in status and explain** (component, `internal/ops`, `cmd/rock-solid`)
- [x] **A pod waiting to mount raises an item** (component, `internal/ops`)
- [x] **A pool is stuck only when it is** (component, `internal/ops`)
- [x] **Refused drives in disk failed, status and explain** (component, `internal/ops`, `cmd/rock-solid`)
- [x] **Why a disk is down, and why a pool grants nothing** (component, `internal/node`, `internal/ops`, `cmd/rock-solid`)
- [x] **A store's replay floor in facts** (component, `internal/chunkstore`, `internal/node`, `internal/ops`, `cmd/rock-solid`)
- [x] **A release binary** (component, `.github/workflows/release.yml`)
- [x] **Node actions and the audit log** (component, `internal/meta`, `internal/chunkstore`, `internal/ops`, `cmd/rock-solid`)
- [x] **Maintenance ends when the node is back** (test, `models`, then component, `internal/chunkstore`, `internal/meta`, `internal/ops`)
- [x] **Node safe to stop** (component, `internal/ops`, `cmd/rock-solid`, `internal/meta`)
- [x] **CLI gaps from agents' feedback, second round** (component, `internal/ops`, `cmd/rock-solid`, `internal/meta`, `internal/node`, `internal/fsclient`)
- [x] **CLI gaps from agents' feedback, third round** (component, `internal/ops`, `cmd/rock-solid`, `internal/fsclient`, `internal/node`, `internal/meta`)
- [x] **CLI gaps from agents' feedback, fourth round** (component, `internal/ops`, `internal/fsclient`, `internal/frontend/fuse`, `internal/node`, `internal/meta`, `cmd/rock-solid`)
- [ ] **Operator CLI stable** (test, `cmd/rock-solid`, `internal/ops`). Needs **Exporter and alert rules**, **Auditor**, **Node actions and the audit log** and **Node safe to stop**. The gate before the web UI ([The web UI and Learn](../design/operating.md#operating-the-cluster)). Every agent report that debugs a cluster ends with CLI feedback, each item tagged *missing*, *wrong* or *nit*, and says what it used to find the cause. Review condition: ten consecutive debugging reports, over the remaining phase 6 items and the soak cluster, with no *missing* item and no cause found only by reading raw facts JSON, recorder files or code; then a review that merges overlapping commands and flags, leaves one way to do each thing, and freezes `-o json` as v1 with its schema goldens. Tests must show: the tally of those reports, and the schema goldens unchanged since the freeze.
- [ ] **Drives under dm-crypt** (test, benchmark, `scripts`, `docs/operator`). The [security page](../operator/concepts/security.md) tells operators to encrypt under the drives, and nothing has run there. A cluster whose every drive is a dm-crypt device (LUKS2, `aes-xts-plain64`), with the drive's own write cache on. Review when an operator can read what it costs and which `cryptsetup` options to use. Tests: a drive under dm-crypt is taken in, with its size, block size and discard support read as they are, and a freed range is trimmed only when the mapping passes discards (`TestADriveUnderDMCrypt`); the kill suites pass on it, a power cut played below the mapping included; `scripts/rwx-bench.py` runs on the same drives with and without it, with the slowdown and CPU per operation in `docs/benchmarks/`; the security page gives the options, the cost, that memory, names on the wire and a stolen host with its key are not covered, and drops its warning.
