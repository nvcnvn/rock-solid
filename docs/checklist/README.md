# Build checklist: phases 1 to 7

Phases 1 to 5 of the [roadmap](../design/roadmap.md#roadmap-and-open-questions) produce nothing a user can run; phase 6, the file frontend, is the first usable product. This list breaks phases 1 to 7 into building blocks that can each be reviewed on their own. An item is a **component** (a state machine or driver), a **lib** (a dependency or a shared encoding) or a **test** (a suite, harness or measurement). Each one names its package under `internal/` and what must hold before it is reviewed. The design lives in [docs/design/](../design/README.md); items link to it rather than restate it. Each item ends with its test plan: what its tests must show, by test name. An item's open question is settled in the design before the item is reviewed.

A finished item is one line, its name and its packages: the commit that ticks it cuts the rest, which the code, its tests and the design hold from then on. Items are in build order within a phase. An item can start once the items it uses are reviewed. Phase 6 is the minimum usable product, so an open item of phases 1 to 6 stays in its phase when it bears on correctness, data safety, stability, performance, a feature the roadmap promises (the web UI among them) or the runs that prove it works; test-harness polish, fleet tooling, extra views and second ways to do what works wait in [Later](later.md), which no phase waits for.

**Every item, before review**

- `scripts/lint.sh` passes, and sans-IO packages pass the sans-IO analyzer ([Modularity](../design/modularity.md#modularity-sans-io-core-pluggable-drivers)).
- Hot-path benchmarks report zero allocations per operation.
- Unit tests feed events and assert on actions, with no mocks; every decoder has a fuzz test.
- New invariants are registered with the simulator's checker in the same change.
- `scripts/seeds.sh` passes, with every new seeded property test in its list, and every failing seed found so far is a regression test.
- `docs/design/` matches the code, and `docs/tech-debts.md` lists any pin or workaround.
- An item an operator runs or sees (a command, a flag, a state, a procedure) updates its page under `docs/operator/`: a how-to for a task, the reference for a flag or state.
- A change to a protocol that a model under `models/` covers updates that model and, where they change, its negative variants and their rows in `scripts/model-rules.tsv` in the same change, and `scripts/models.sh ci` passes; the model gate (`scripts/model-gate.sh`) holds each commit to it. A protocol no model covers gets its model before its code, and code that has a model is held to it ([From spec to code](../design/protocol-models.md#protocol-models)). `deep` runs come at milestones, and no item waits for one.

## Map

One file per phase, or per part of a long one, in build order:

- [Phase 1: sans-IO core and simulator](phase-1.md)
  - Tooling · Foundations · Disk log · LSM tree and chunk index
- [Phase 1: the chunk store](phase-1-chunkstore.md)
  - ChunkStore and cleaner
- [Phase 1: the simulator](phase-1-simulator.md)
  - Simulator
- [Phase 2: protocol models](phase-2.md)
- [Phase 3: replication and placement](phase-3.md)
- [Phase 4: embedded MetaStore](phase-4.md)
- [Phase 4: keys and the control plane](phase-4-control-plane.md)
- [Phase 5: default drivers](phase-5.md)
- [Phase 6: file frontend](phase-6.md)
  - Milestone 1: one node · Many nodes, Tier 1
- [Phase 6: restarts, Kubernetes and SMB](phase-6-restarts.md)
  - Restarts, Kubernetes and SMB
- [Phase 6: deleting volumes](phase-6-volumes.md)
  - Volume deletion
- [Phase 6: truncate and freeing space](phase-6-truncate.md)
  - Truncate
- [Phase 6: locks](phase-6-locks.md)
  - Locks
- [Phase 6: operating the cluster](phase-6-operating.md)
  - Operating the cluster
- [Phase 6: metadata repair, automation and overrides](phase-6-repair.md)
  - Metadata repair · Automation and overrides
- [Phase 6: data repair and recovery under load](phase-6-data-repair.md)
  - Recovery under load · Data repair
- [Phase 6: the web UI](phase-6-web-ui.md)
  - Web UI
- [Phase 6: file system test runs](phase-6-testing.md)
  - File system test runs
- [Phase 6: protocol fuzzing](phase-6-fuzzing.md)
  - Protocol fuzzing
- [Phase 6: process wiring](phase-6-process.md)
  - Process wiring
- [Phase 7: Tier 2 cache coherence](phase-7.md)
  - Cache modes · Real mounts and SMB · Seeing it work
- [Phase 7: snapshots and copies](phase-7-snapshots.md)
  - What a chunk and a key keep · Snapshots · Copies
- [Later: nice to have](later.md)
  - Phase 1 · Phase 2 · Phase 4 · Phase 5 · Phase 6
