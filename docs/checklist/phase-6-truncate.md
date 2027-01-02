# Phase 6: truncate and freeing space

Continues [Phase 6: file frontend](phase-6.md#phase-6-file-frontend), whose items these need.

**Truncate**

- [x] **Truncate** (component, `internal/fsclient`, `internal/meta`)
- [x] **The truncate run writing back** (test, `internal/fsclient`)
- [x] **A truncate elsewhere drops the kernel's size** (component, `internal/fsclient`)
- [x] **Drains reach a session newer than the owner's table** (component, `internal/meta`)
- [x] **A late drain ask cuts no write** (component, `internal/fsclient`, `internal/meta`)
- [x] **A read after its node's fsync reaches the synced write** (test, `internal/fsclient`)
- [x] **A cut file read before its purge shows no cut byte** (component, `models`, `internal/fsclient`)
- [x] **A node shows a lower truncate after its own** (component, `models`, `internal/fsclient`)
- [x] **A settle never leaves an entry nobody can read** (component, `models`, `internal/meta`, `internal/fsclient`, `internal/ops`)
- [x] **An extension commits while another node keeps changing the file** (component, `internal/fsclient`, `internal/meta`)
- [x] **An extending write's fsync commits while another node keeps changing the file** (component, `internal/fsclient`)
- [x] **A drain evicts no node whose writes wait for disks** (component, `models`, `internal/fsclient`, `internal/meta`, `internal/node`, `internal/ops`)
- [x] **Nobody is evicted for a wait of the control plane's own** (component, `models`, `internal/meta`, `internal/fsclient`)
- [x] **Nobody is evicted for a connection the owner holds back** (component, `models`, `internal/meta`, `internal/driver/tcp`, `internal/sim`, `internal/node`)
- [x] **A CREATE that truncates an open file flushes that file** (component, `internal/fsclient`, `internal/sim`)
- [x] **A failed direct write leaves what other nodes wrote** (component, `internal/fsclient`, `internal/frontend/fuse`, `internal/sim`; real kernel, `cmd/rock-solid`)

**Freeing space**

- [x] **Purger** (component, `internal/meta`, `internal/chunkstore`)
- [x] **Purger on a storage node** (component, `internal/node`)
- [x] **A stuck punch holds up only its own file** (component, `internal/meta`, `internal/node`, `internal/ops`)
- [x] **A purger's punch names its session-table floor** (component, `internal/meta`, `internal/node`)
- [x] **A raise of the size never shows uncommitted bytes** (component, `internal/fsclient`, `internal/meta`)
- [ ] **Purge and session conformance** (test, `models`, `internal/trace`, `tools`). The [spec conformance check](../design/protocol-models.md#protocol-models) for the purge model against the registry, purge and truncate runs, which is done, and for the sessions model's client half against Client sessions and its stores' half, that none takes a chunk write of a fenced session, which are open, as **Spec conformance of the untraced protocols** owes them once their code exists, on the mapping of real time onto the spec's `Tick` that **Spec conformance of the lease half** built. Tests must show what the conformance check shows for the epoch and voter models: the traces pass, fail with a rule removed, and cover the spec or list what they leave out. `ci-drain` and `ci-drain-owner` run the owner's drain in steps, each node's answer a message. Tests: `TestConformPurgeRegistry`, `TestConformPurgeRun`, `TestConformPurgeTruncate`; `scripts/conform.sh plants purge`.
