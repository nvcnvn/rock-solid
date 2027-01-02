# Phase 1: the simulator

Continues [Phase 1: the chunk store](phase-1-chunkstore.md#phase-1-the-chunk-store).

**Simulator** (`internal/sim`; [Testing strategy](../design/testing.md#testing-strategy))

- [x] **Trace records** (lib, `internal/trace`)
- [x] **Deterministic scheduler** (component)
- [x] **Simulated disk** (component)
- [x] **Crash at every action** (test, `internal/disklog`, `internal/chunkstore`)
- [x] **Crash oracle** (component, `internal/sim`)
- [x] **Chunk index under the crash oracle** (test, `internal/chunkstore`)
- [x] **Crash oracle hardening** (test, `internal/disklog`)
- [x] **Every ticket resolves** (test, `internal/disklog`)
- [x] **Harness failures in scripted cases name their line** (test, `internal/disklog`)
- [x] **Scripted cases that expect a harness failure** (test, `internal/disklog`)
- [x] **Invariant checker** (component)
- [x] **Reuse checked against the named manifest** (test, `internal/chunkstore`)
- [x] **History recorder** (component)
- [x] **Seed runner in CI** (test, `internal/sim/seeds`, `scripts/seeds.sh`)
- [x] **Data-driven files** (lib)
- [x] **Recovery cases in one place** (test, `internal/disklog`)
- [x] **Scripted recovery checks a live model** (test, `internal/disklog`)
- [x] **Scripted oracle mismatches fail** (test, `internal/disklog`)
- [x] **Flush cadence counts absorbed writes** (test, `internal/sim/metamorphic`)
- [x] **Planted-bug check** (test, `internal/sim/toy`)
- [x] **Client replies as outputs** (component, `internal/sim`, `internal/sim/toy`)
- [x] **Cleaner write amplification in simulation** (test, `internal/chunkstore`)
- [x] **A failing run's state dump** (test, `internal/sim`, `internal/node`, `internal/ops`)
