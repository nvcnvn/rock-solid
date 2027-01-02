# Phase 1: sans-IO core and simulator

**Tooling**

- [x] **Module, toolchain and lint** (lib)
- [x] **Sans-IO analyzer** (lib, `tools/sansio`)

**Foundations** (`internal/core`)

- [x] **Event and Action types** (component)
- [x] **Buffer pool interface** (component; heap pool in `internal/sim`)
- [x] **Seeded RNG** (lib)
- [x] **IDs and hashing** (lib)
- [x] **CRC32C** (lib)
- [x] **Lease clocks in the context** (component)
- [x] **Peer requests** (component)

**Disk log** (`internal/disklog`; [On-disk format](../design/on-disk-format.md#on-disk-format))

- [x] **Segments and superblock** (component)
- [x] **Record codec** (component)
- [x] **Group commit** (component)
- [x] **Write-side decode check** (test)
- [x] **Segment usage table** (component)
- [x] **Recovery** (component)
- [x] **Superblock copy** (component)
- [x] **Quarantined segments** (component)

**LSM tree and chunk index**

- [x] **LSM tree** (component, `internal/lsm`)
- [x] **Compaction** (component, `internal/lsm`)
- [x] **Chunk index** (component, `internal/chunkstore`)
- [x] **Range removals** (component, `internal/lsm`, `internal/chunkstore`)
- [x] **Run checks** (component, `internal/lsm`)
- [x] **Metamorphic index tests** (test, `internal/sim/metamorphic`, `internal/lsm`, `internal/chunkstore`)
- [x] **Run filters** (component, `internal/lsm`, `internal/chunkstore`)
- [x] **Filter option sets** (test, `internal/lsm`, `internal/chunkstore`)
- [x] **Chunk reader** (component, `internal/lsm`, `internal/chunkstore`)
- [x] **Heap merge** (component, `internal/lsm`)
- [x] **Absent freeze** (component, `internal/chunkstore`)
