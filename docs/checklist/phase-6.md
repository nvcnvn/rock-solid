# Phase 6: file frontend

Phase 6 is built beside the unticked items of phases 4 and 5, not after them: an item names the ones it needs, and the rest wait for nothing. Its first milestone, **FUSE mount on one node**, is one node with a FUSE mount that can create, write, read, close-to-open and unlink. That mount writes through under a grant of 0, so it needs none of phase 4's unticked space items, and leaves unlinked files' chunks on the purge list until **Purger on a storage node** consumes it. Every protocol phase 6 runs has its model already: the [sessions](../../models/sessions/sessions.tla), [purge](../../models/purge/purge.tla) and [cache-mode recall](../../models/recall/recall.tla) models, the last for the open registry and the owner's grace period, whose cache modes wait for [phase 7](phase-7.md#phase-7-tier-2-cache-coherence). The daemon's side of space grants is accounting, which the simulator's grant invariant checks. Each negative that phase 6 plants is named in its item, and its row in `scripts/model-rules.tsv` names that item. Phase 6 is done once every item here and in its other files is ticked and, from phase 4, **Grants against a stuck refill** and **No grant raised while copies run** are too: both bound how much a refill can take of the room the grants promise, which matters only once daemons buffer.

Its other files: [restarts, Kubernetes and SMB](phase-6-restarts.md#phase-6-restarts-kubernetes-and-smb), [deleting volumes](phase-6-volumes.md#phase-6-deleting-volumes), [operating the cluster](phase-6-operating.md#phase-6-operating-the-cluster), [metadata repair, automation and overrides](phase-6-repair.md#phase-6-metadata-repair-automation-and-overrides), [data repair and recovery under load](phase-6-data-repair.md#phase-6-data-repair-and-recovery-under-load), [the web UI](phase-6-web-ui.md#phase-6-the-web-ui), [truncate and freeing space](phase-6-truncate.md#phase-6-truncate-and-freeing-space), [locks](phase-6-locks.md#phase-6-locks) and [file system test runs](phase-6-testing.md#phase-6-file-system-test-runs).

**Milestone 1: one node**

- [x] **FUSE protocol codec** (lib, `internal/fuseproto`)
- [x] **Simulated FUSE clients** (test, `internal/sim`)
- [x] **Chunk client** (component, `internal/chunkstore`)
- [x] **Client sessions** (component, `internal/node`, `internal/meta`)
- [x] **Request IDs apart across starts** (component, `internal/chunkstore`, `internal/meta`, `internal/node`)
- [x] **Filesystem client** (component, `internal/fsclient`, `internal/meta`)
- [x] **Volume records and the first data group** (component, `internal/meta`, `cmd/rock-solid`)
- [x] **MetaStore reads over the wire** (component, `internal/meta`)
- [x] **FUSE mount on one node** (component, `internal/frontend/fuse`, `cmd/rock-solid`)
- [x] **A mount takes its pool from its volume's record** (component, `internal/fsclient`, `cmd/rock-solid`)
- [x] **Mount glue under the seeded run** (test, `internal/frontend/fuse`, `internal/fsclient`)

**Many nodes, Tier 1**

- [x] **Inode owner's open registry** (component, `internal/meta`, `internal/fsclient`, `internal/node`)
- [x] **Owner failover and grace period** (component, `internal/meta`, `internal/fsclient`, `internal/node`)
- [x] **Orphan scan in bounded steps** (component, `internal/meta`)
- [x] **Multi-node mounts** (test, `internal/fsclient`, `cmd/rock-solid`)
- [x] **Rest of the namespace** (component, `internal/fsclient`, `internal/fuseproto`)
- [x] **FUSE operations a full client still lacks** (component, `internal/fuseproto`, `internal/fsclient`)
- [x] **No send to a member with no known loop** (component, `internal/chunkstore`, `internal/node`)
- [x] **Quotas and statfs** (component, `internal/fsclient`, `internal/meta`)
- [x] **Write-back buffer under space grants** (component, `internal/fsclient`, `internal/node`, `internal/meta`)
- [x] **Write-back under a live leader's grants, end to end** (test, `internal/fsclient`, `internal/node`, `internal/meta`)
- [x] **A failed resent OPEN releases the handle its first send listed** (component, `internal/fsclient`)
- [x] **A refused flush fails a close in the write-back adoption run** (test, `internal/fsclient`)
- [x] **A short read before a loss is reported is one the kernel cut** (test, `internal/fsclient`)
- [x] **Client fencing** (component, `internal/fsclient`, `internal/node`)
- [x] **New files take a setgid directory's group** (component, `internal/fsclient`)
- [x] **FUSE request costs, round 1** (component, `internal/fsclient`, `models/purge`)
