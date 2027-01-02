# Phase 3: replication and placement

The control-plane Raft group arrives in phase 4, so here a simulated single authority stands in for it.

- [x] **Wire messages** (lib, `internal/chunkstore`)
- [x] **Pools** (component, `internal/chunkstore`)
- [x] **Placement computation** (component, `internal/chunkstore`)
- [x] **Replica primary** (component, `internal/chunkstore`)
- [x] **Peering and read leases** (component, `internal/chunkstore`, `internal/lease`)
- [x] **A late grant costs a rate gap** (component, `internal/lease`)
- [x] **Failure and fail-slow detection** (component, `internal/chunkstore`)
- [x] **Recovery per PG** (component, `internal/chunkstore`)
- [x] **Simulated network** (component, `internal/sim`)
- [x] **Placement faults and invariants** (test, `internal/sim`, `internal/chunkstore`)
- [x] **Consistency check of chunk histories** (test, `internal/chunkstore`)
- [x] **Resend table** (component, `internal/chunkstore`, `models`)
