# Phase 1: the chunk store

Continues [Phase 1: sans-IO core and simulator](phase-1.md#phase-1-sans-io-core-and-simulator).

**ChunkStore and cleaner** (`internal/chunkstore`, `internal/disklog`)

- [x] **Single-node ChunkStore** (component, `chunkstore.Store`)
- [x] **Index recovery tests on the Store** (test, `internal/chunkstore`)
- [x] **Segment reserve** (component, `internal/disklog`)
- [x] **Merge steps** (component, `internal/lsm`, `internal/disklog`)
- [x] **Write admission** (component, `internal/disklog`, `internal/chunkstore`)
- [x] **Durable LSN in record headers** (component, `internal/disklog`)
- [x] **Manifest edits and snapshots** (component, `internal/disklog`)
- [x] **Checkpoint backpressure** (component, `internal/disklog`)
- [x] **Held items** (component, `internal/disklog`)
- [x] **Reserve from settings** (component, `internal/disklog`)
- [x] **Group commit API guards** (component, `internal/disklog`)
- [x] **One `merge_workers` setting** (lib, `internal/lsm`, `internal/disklog`)
- [x] **Metadata stream** (component, `internal/disklog`)
- [x] **Cleaner** (component)
- [x] **Chunk slots** (component, `internal/disklog`, `internal/chunkstore`)
- [x] **A disk too small for its log's reserve** (component, `internal/disklog`, `internal/chunkstore`, `internal/node`)
- [x] **A stall a checkpoint would cure** (component, `internal/chunkstore`, `internal/disklog`)
- [x] **A replay floor held by an undecided gated write** (component, `internal/chunkstore`, `internal/disklog`)
- [ ] **A held recovery or freeze op logged again** (component, `internal/chunkstore`). `relogHeld` skips a gated op with a recovered, resend or freeze entry, which replay applies where it reads it rather than holding it, so a primary's gated recovery write, or a gated write carrying a freeze, whose PG then never decides holds the replay floor until the store restarts; replay then holds only its writes, which are logged again. Log such an op again whole, with replay applying its recovered, resend and freeze entries once (at the newest copy, or skipping one a held copy already applied), or show it cannot stay undecided. Tests: a gated recovery write of a PG below `min_live` while another PG overwrites the disk many times (`TestAHeldRecoveryWriteDoesNotStallTheCleaner`).
- [ ] **A snapshot of a write that replay holds** (component, `internal/chunkstore`). Replay copies the chunk's map at a `freeze` as it reads it, while the frozen version may be a write it holds for a decision. Once the decision keeps that write, the live map has it and the snapshot reads the data before it, with OK. Unreachable while no client sends a snapshot epoch; the snapshots of phase 11 need it first. Hold the freeze back too, after its version's entries, and go over all that reads the held entries: the op it joins, a lost record's proof (`unbroken`), the versions the index already maps (`unindexed`), a held op logged again. A freeze in the disk's newest record goes with it where the record's header or data rots: its write is held in doubt and copied from another disk again, but the frozen map is not, so the disk must log both again. Tests: a chunk at 1.1, 2.1 held, a snapshot, 2.2 held, a restart, a decision that keeps both: the snapshot reads 2.1 (`TestASnapshotKeepsAWriteReplayHeld`); the same where the decision drops the frozen version and keeps the older held write, which the snapshot then reads. A freeze that became durable though its write failed is the same gap from the other side: the running index never applies it and a restart's replay does, which matters once a later write of that cut is kept. And no map a replayed freeze keeps names a slot that another chunk took since: the slot lives with a snapshot every few writes.
- [x] **Usage and slot checks that see reuse after a restart** (test, `internal/chunkstore`, `internal/node`)
- [x] **A test for `dropSlot`'s duplicate check** (test, `internal/chunkstore`)
- [x] **Slots freed past the floor stay free after a restart** (component, `internal/chunkstore`)
- [x] **A reserve segment that names the floor's manifest** (component, `internal/chunkstore`, `internal/disklog`)
- [ ] **A decision's lent segment kept for decisions** (component, `internal/disklog`). `place` lends a decision a reserve segment by the item at the head of its lane's queue, and the round then takes the items queued behind it, and later ordinary items append to that open segment while they fit: plain writes can fill the one segment lent for decisions and leave the other PGs' decisions (after a restart, one per PG) without room, which wedges their peering. Keep the lent segment to decision items, or lend per decision only while the free segments stay above the checkpoint's need. Tests: decisions of several PGs after a restart at full disk all log while plain writes wait (`TestALentDecisionSegmentTakesOnlyDecisions`).
- [x] **A disk whose log is full fails out** (component, `internal/chunkstore`, `internal/disklog`)
- [x] **The activateWithoutFull plant** (test, `internal/chunkstore`)
- [x] **A full primary's acknowledged chunk stays readable** (component, `internal/chunkstore`, `internal/ops`)
- [x] **An unfound chunk is read again from its full members** (component, `internal/chunkstore`, `internal/ops`)
- [ ] **A full disk that frees room conforms** (component, `models/epoch`, `tools/tracedata`). Needs **A full primary's acknowledged chunk stays readable**. The spec's `full` never clears, while the store's `Full` clears once its log has room for decisions again and starts false after a restart, and the disk rejoins once its heartbeats stop saying full. So a traced run where a full disk frees room or restarts fails conformance (a second fill line has no step, an up mark fails `Allowed`), and every refusal by that disk maps to `full` (`FullRefuses`, no fault) instead of `mfail` (no step), which weakens the harness's no-unexpected-refusal check (fulltrace review F1). Model the return, a step that frees a full disk's room, with a record of the store's `Full` falling that maps to it. Model: owed, that step in `models/epoch`. Tests: `TestConformScriptedFullRejoins` traces a full disk that frees room and rejoins.
- [ ] **A full member's refusals conform** (component, `models/epoch`, `tools/tracedata`). Needs **A full primary's acknowledged chunk stays readable**. A member's `NoSpace` refusal before its store counts as full maps to `mfail`, which has no step, so a run where a member other than the primary runs out of write room fails conformance; a full member refusing a recovery write gives a `fullrecover` line, for which `trace_epoch.tla` has no case; and no traced run takes `FullRefuses` (fulltrace review F2). Model: owed, the member-side counterpart of the `ownfail` fault and a `fullrecover` case. Tests: `TestConformScriptedFullMember` traces a full member, not the primary, refusing a client write and a recovery write.
- [x] **A stall checkpoint only at the formula reserve** (component, `internal/chunkstore`)
- [x] **The stall checkpoint and `retryAfter`** (component, `internal/chunkstore`)
- [x] **A failed checkpoint's wait under the replay hold** (component, `internal/chunkstore`)
- [ ] **A small-disk fault run that fills and recovers** (test, `internal/chunkstore`). `TestReplicatedWritesSurviveFaultsOnASmallMemberDisk` runs the fault run with one member on 128 segments of 256 KiB, its log at the config a node scales to it: the member never fills, so it covers the reserve's lending and the stall cures under crashes, not `NoSpace`. Find a size (between 64 and 128 segments, or more clients and writes) where some seeds stall for room and recover, once a member that cannot log a decision is failed over (the full-member wedge at 64 segments), and assert that some seed stalls; at 128 segments it is on `scripts/seeds.sh` and passes 2,000 fresh seeds. Tests: `TestReplicatedWritesSurviveFaultsOnASmallMemberDisk` at that size.
