# Phase 6: data repair and recovery under load

Continues [Phase 6: metadata repair, automation and overrides](phase-6-repair.md#phase-6-metadata-repair-automation-and-overrides).

**Recovery under load**

- [x] **A recovery read has a deadline** (component, `internal/chunkstore`; [#118](https://github.com/nvcnvn/rock-solid/issues/118))
- [x] **A store hosting shards serves through a log out of room** (component, `internal/chunkstore`; [#117](https://github.com/nvcnvn/rock-solid/issues/117))

**Data repair**

- [x] **Read repair and scrub** (component, `internal/chunkstore`, `internal/sim`, `internal/node`, `internal/ops`)
- [x] **Rot among the other faults** (component, `internal/chunkstore`)
- [x] **A bad data block in the replay range does not fail the disk** (component, `internal/disklog`)
- [ ] **A chunk with a block lost on every copy takes writes** (component, `internal/chunkstore`). When every copy of a block is bad, or the only copy of the version peering kept is (the members' newer copies are writes recovery discards: seeds 997 and 224), recovery of a member that lists its chunk finds no source and never ends, and the primary holds every client write to the chunk for good (`listedHolds`): one lost block makes its whole chunk unwritable, though a write is what brings a lost block back. Seed 435 of `TestRotAmongFaultsIsRepairedOrTrulyLost` holds 34 writes so; the run lets a chunk with such a block keep its writes held, as it lets its recovery wait, until this is fixed. Recovery could finish with the block listed lost on its target, or the primary order writes over a lost block. Tests: the run with that allowance removed over its seeds, and a scripted test named when built.
- [ ] **A bad block whose version no other member holds is listed lost** (component, `internal/chunkstore`). A member's bad copy of a block at a version the other members hold at another version, all whole, is neither repaired nor listed: an answer at another version proves nothing, as it may be the version this member holds once a write commits. So a sole copy of a version that rots is lost unreported until a client read fails on it. Listing it once no write of the chunk is in flight, or once the members agree on the chunk's committed version, would tell the operator; which rule is safe is the open part. The rot run counts such a block as lost without demanding the listing. Tests: a sole copy of a version rotted, the others answering at the version before, listed once its write committed, named when built.
- [x] **A member reports its unvouched tail records in doubt** (protocol, `models/epoch`, `internal/disklog`, `internal/chunkstore`)
- [x] **A version in doubt survives a second crash** (component, `internal/chunkstore`, `internal/disklog`)
- [x] **A bad header block of the last acknowledged record loses no write** (component, `internal/disklog`, `internal/chunkstore`)
- [x] **A rotten record header mid-log loses no write** (protocol, `models/epoch`, `internal/disklog`, `internal/chunkstore`, `internal/ops`)
- [x] **A rotten header of the last acknowledged record is told from a torn one** (component, `internal/disklog`, `models/epoch`)
- [x] **A lost record stays lost at every later start** (protocol, `models/epoch`, `internal/disklog`, `internal/chunkstore`, `internal/meta`; [#405](https://github.com/nvcnvn/rock-solid/issues/405))
- [x] **A member holding the kept version under a dropped write serves it** (protocol, `models/epoch`, `internal/chunkstore`; [#354](https://github.com/nvcnvn/rock-solid/issues/354))
- [x] **A version whole on a former disk alone gives way to a member's later one** (protocol, `models/epoch`, `internal/chunkstore`; [#337](https://github.com/nvcnvn/rock-solid/issues/337))
- [x] **A version in doubt a former disk proves unacknowledged is dropped** (protocol, `models/epoch`, `internal/chunkstore`; [#355](https://github.com/nvcnvn/rock-solid/issues/355))
- [x] **The source checks excuse a version kept for a lost member** (protocol, `models/epoch`, `internal/chunkstore` tests; [#312](https://github.com/nvcnvn/rock-solid/issues/312))
- [x] **A version kept in doubt drops once a disk proves nobody has it** (protocol, `models/epoch`, `internal/chunkstore`; [#576](https://github.com/nvcnvn/rock-solid/issues/576))
- [x] **A damaged record of a disk's newest decision drops no write** (protocol, `models/epoch`, `internal/disklog`, `internal/chunkstore`; [#583](https://github.com/nvcnvn/rock-solid/issues/583))
- [x] **A disk that forgets its newest decision takes no write with it** (protocol, `models/epoch`, `internal/chunkstore`; [#587](https://github.com/nvcnvn/rock-solid/issues/587))
- [ ] **A store hosting Raft shards opens past a lost record** (component, `internal/chunkstore`, `internal/raftshard`, `internal/meta`). Such a store still fails to open, as its shard replicas may have lost a Raft entry or vote they acknowledged. It could open with its shard replicas on the disk not started and reported, so their leader replaces the voter by the path a replica whose boot round fails takes (it stops and never reports; `members_test` replaces a never-reporting voter). Tests: a voter's disk with a lost record opens, the group keeps a quorum and the voter is replaced, named when built.
- [x] **A member restarted past a lost record takes nothing its old answer earned**
- [x] **The conformance check maps a lost record** (component, `tools/tracedata`, `models/epoch`)
- [x] **A bad blob block in the last record leaves its chunk writes in doubt** (component, `internal/disklog`)
- [ ] **An operator sees a version lost on every copy** (component, `internal/chunkstore`, `cmd/rock-solid`). Peering drops a version in doubt on every member up in its interval and whole on none, the one loss `NothingCommittedDropped` allows: it may be an acknowledged write lost to rot or a torn write on each copy, or a write a power loss tore before any client heard OK, which nothing on disk tells apart. Nothing reports it. A `status` item naming the PG, the chunk and the version, kept until acknowledged, would tell the operator to check that chunk's file. Tests: rot of a chunk's last record on every copy of a rep-2 PG shows the item in `status`, named when built.
- [x] **A bad metadata block does not fail the disk** (component, `internal/disklog`, `internal/chunkstore`, `internal/raftshard`, `internal/meta`)
- [x] **A bad block past the tail does not fail the disk** (component, `internal/disklog`)
- [x] **Two bad head blocks of a slot or quarantined segment do not fail the disk** (component, `internal/disklog`, `internal/chunkstore`; [#156](https://github.com/nvcnvn/rock-solid/issues/156))
- [ ] **An old log segment with both head blocks bad opens** (component, `internal/disklog`; [#156](https://github.com/nvcnvn/rock-solid/issues/156)). A log segment the table lists used, all its records before the replay point, whose blocks 0 and 1 both fail their reads, fails the store open (`TestAnOldSegmentWithBothHeadBlocksUnreadableFailsOnBlock1`), though it is most often what it looks like, a segment holding nothing replay needs. The table cannot prove that: `Free` lets a lane open a cleaned segment again at once, before any manifest lists it free, so block 1 may hold the acknowledged first record of a round past the replay point (`TestBothHeadBlocksOfASegmentReopenedSinceTheManifest`). Keeping a freed segment closed to lanes until a named manifest lists it free, as a quarantined one is, would make the table's listing proof enough; its cost is on a disk short of free segments, where each segment the cleaner frees then waits for a checkpoint and a round naming it before a lane can use it, so writes stall or fail for room that is already clean. Tests: an old listed segment with blocks 0 and 1 unreadable opens quarantined, and the reopened one still never loses its record, named when built.
- [x] **A torn tail beside a slot segment's bad head blocks does not fail the disk** (component, `internal/disklog`)
- [x] **A bad block in a chunk slot is repaired** (component, `internal/chunkstore`)
- [x] **The scrub reads blocks only a snapshot holds** (component, `internal/chunkstore`)
- [x] **A quarantined segment whose blocks were repaired is freed** (component, `internal/chunkstore`, `internal/disklog`)
- [x] **A rollback opens a disk whose quarantined segment was freed** (component, `internal/disklog`)
- [x] **Acknowledged records in a freed quarantined segment survive a crash** (component, `internal/disklog`)
- [x] **Read repair's model rules have plants** (component, `internal/chunkstore`)
- [x] **`conform.sh plants` checks the late repair** (component, `scripts/conform.sh`, `internal/chunkstore`)
