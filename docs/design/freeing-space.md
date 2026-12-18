# Freeing space

Three things free a volume's space: a **purge** frees the chunks of a file that was unlinked or truncated, a **discard** frees the blocks a block volume's filesystem deleted, and a **sweep** frees every chunk of a deleted volume. Each one ends in [punches](chunkstore.md#data-layer-chunkstore), and none needs to find a chunk by searching: chunk IDs are computed, so a purge lists the IDs and punches them, batched per PG. A punch to a chunk that doesn't exist succeeds, so a purge interrupted by a crash simply runs again. Punches carry the snapshot epoch as writes do, so a purge never frees a block a [snapshot](block-and-snapshots.md#snapshots-and-clones) still holds.

## Happy paths

**A file grows past its allocation.** Each inode records its allocation, the chunks that may hold data: those below `alloc_end`, one past the highest, but for one hole, a run of chunks below it that hold none.

1. A `CREATE` commits `alloc_end` as 1 (a `MKNOD` as 0), so a small new file's first write needs no raise: its create, its data and its size at close are its three durable writes, and a purge of a file never written punches a chunk that is not there, which succeeds.
2. Before a daemon writes a chunk the allocation does not hold, it raises the allocation in a transaction that also commits the size already written. A write at or past `alloc_end` raises it by a step, 1 chunk at the file's first raise, doubling up to 16; the chunks it skips become the hole. A write into the hole splits it. The hole kept is the widest gap of the two or three this leaves (`meta.Attr.Raise`); the others join the allocation. Since a raise commits the node's writes past the size, it waits for a pending purge of the file as an extension does, a raise into the hole too.
3. Only then does it send the chunk write.

So other nodes see a file grow while it is written, at most 64 MiB behind, a purge never misses a chunk written before a crash, and a sparse file's purge costs the chunks it may hold, not its size: generic/308's one block at 16 TiB, on a file created with `alloc_end` 1, leaves chunks 1 up to 4 Mi a hole, and its purge is two punches.

**Unlink.**

1. Removing a file's last link puts the inode on its slot's orphan list (`o/{inode}`, see [Tier 1](cache-coherence.md#cache-coherence-tiers)).
2. Once no node has it open, its owner, in a transaction of its own checked on the attributes it read, removes the inode's whole key range, deletes the orphan entry and adds a purge entry (`p/{inode}` → `0 .. alloc_end` but the hole), merged with any entry already pending.
3. The slot's purger punches the range in the background (below).

**Truncate to a smaller size.**

1. One transaction commits the new size, the allocation cut to the new end, and a purge entry from the new size to the old `alloc_end`, with the old hole, merged with any pending entry; under Tier 2 it commits only while the file's [append key](cache-coherence.md#cache-coherence-tiers) is free. `truncate` returns.
2. Before running the entry, the purger asks the inode's [owner](metastore-keys.md#metastore-keys-and-transactions) to drain the file, and the owner asks each node that had it open, again every 100 ms (`ReclaimGap`) until it answers.
3. A node draining the file flushes its buffer, holds its new writes and attribute changes, waits until every chunk write it sent under the older size has returned, and answers with a read of the attributes marked drained (`RegDrained`), which the owner answers with the file's purge entry too while one is pending. The node takes the new size from it, cutting its writes past it only while the entry is pending ([A drain beside a recall](cache-coherence.md#cache-coherence-tiers)).
4. The purger's first punch zeroes the rest of the new end's block, by a [merge](chunkstore.md#data-layer-chunkstore), and of its chunk; the others delete the whole chunks after it. Then it removes the entry.
5. An extension over the cut has waited meanwhile, reading the file's purge entry again every 1 ms (`fsclient.PurgePollMin`) for its first 10 ms, then every 10 ms (`fsclient.PurgePoll`), until it finds none; the owner asks the file's mounts to drain in the purger's pass that found the entry, so the wait is the purge's few round trips and fsyncs plus at most 1 ms. Rejected: a poll that doubles its wait, which overshoots a purge's end by up to its last wait; and the owner answering the extension when the purge ends, a new message for 1 ms. A write waits so before its chunk write once its node took a truncate, its own or another node's. A truncate up, any `SETATTR` past the committed size, even one below the node's own writes not yet committed, and a close's or `fsync`'s commit of writes past it check the entry absent in their `Txn`, and wait so only while a read of the entry sent with the attributes' finds one: that read may be answered before a truncate whose attributes the `Txn` then checks, and waiting instead for a read sent after the attributes would starve them while another node keeps changing the file.

**The purger's run.** The leader of a slot's shard runs the slot's purge list, only while it holds its lease:

1. It reads a run of up to 256 entries (`PurgeRun`) of the next slot's list that has any, with the pool of their volume's record: from the list's start, or from the entry after a long one that just yielded its turn. A long entry, of more than 256 chunks (`PurgeProgress`), is only ever first in its run.
2. It punches each entry's chunks in that pool in order, with up to 16 punches in flight (`PurgeWindow`), each under the session `chunkstore.PurgerSession(shard)` at its Raft term.
3. Every 256 chunks of a long entry, once the punches before have completed, it records its progress in the entry. At the entry's first record, and at any later one after a wake or another entry's run since its last, it yields: it drops its run and reads on from the entry after it, through the other slots' lists, before the long entry's next turn. Otherwise it punches on.
4. It removes the run in one checked range removal.
5. It reads the list again at once if a `Txn` added an entry or a node answered a drain since its pass began, and otherwise `PurgeIdle` (100 ms) later.

**Block discard** (phase 8). A discard (TRIM) from the pod's filesystem, which the CSI driver mounts with `discard` ([Block frontend](block-and-snapshots.md#block-frontend)), reaches the daemon through ublk and becomes a punch of the range, so a thin-provisioned block volume gives space back as soon as files in it are deleted.

**Deleting a volume.** A filesystem volume has millions of small files, so its deletion never lists them. The control plane's leader runs it, since it alone knows every disk of the pool, down and lost ones included, and every session:

```mermaid
sequenceDiagram
    participant CSI as CSI controller
    participant SL as Shard group leader
    participant CP as Control-plane leader
    participant ST as Every store
    participant D as Every disk's sweeper
    CSI->>SL: Txn checked on the record: set deleting, remove fs/{volume}/ (meta.FS.DeleteVolume)
    SL->>CP: heartbeat names the deleting record
    CP->>ST: session table lists the volume (round start, next session ID)
    ST->>ST: refuse the volume's chunk writes; wait for earlier writes and copies (Store.Flush)
    ST->>CP: acknowledge the listing
    CP->>D: a new version marks the round acknowledged
    D->>D: pass over its chunk index, punch each chunk through its PG's primary, until a pass finds nothing
    D->>CP: heartbeat names the volume swept, with the round its pass started in
    CP->>SL: once every disk that must has reported, a new version marks the volume swept
    SL->>SL: DropVolume, checked on the deleting record
```

The record, still naming the pool, stays until the drop. A volume leaves the session table once it is swept, the table's oldest live session started after it was listed, and no node's latest heartbeat names its record deleting. A block volume (phase 8) is deleted by the same sweep: the sweep is keyed on the volume ID, so it finds a block volume's chunks `(volume_id, 0, k)` too, and it already fences the volume's writers and waits for down and lost disks. Purging the chunks `0 .. size ÷ CHUNK_SIZE` instead was rejected: a purge entry lives in a filesystem volume's slot, which a block volume has none of, and a purge has no writer fence. A volume that still has snapshots or clones keeps the chunks they need (see [Deletion](block-and-snapshots.md#snapshots-and-clones)).

## Promises

Each names the property of `models/purge` or `models/voldel` that checks it; the purge's 100 ms bound and the record's wait for refills are operating facts no property states:

- **A purge never deletes newer data**: no acknowledged byte is zeroed except by the truncate or unlink that cut it (`NeverDeletesNewer`).
- **Cut bytes are zero on disk** once a file's purge has run, whatever crashed (`TruncatedBytesZero`), and an extension never shows a byte a truncate cut off, nor one a write that read an older size landed past the size (`ExtensionNeverExposes`).
- **Nothing of a deleted inode is left** once its purge settles (`NoChunkOfDeletedInode`), and an orphan is never freed while a live session has it open (`OrphanNotFreedWhileOpen`).
- **A purge interrupted anywhere runs again safely** (`RerunSafe`), and every purge entry is eventually removed (`PurgeSettles`, deep configurations). Once faults heal and the group's owner is out of its grace period, a purge entry is gone within 100 ms of its last change: the drain's round trips, a round trip for each 16 punches and the removal's commit, with no idle wait between them. That bound is `PurgeIdle`'s and `ReclaimGap`'s, so a purge that waits on either idle period exceeds it, and a silent node adds up to `recall_timeout` plus `session_lease`.
- **No chunk of a deleted volume is live** once its record is gone, and none comes back later (`NoChunkOfDeletedVolume`, `StaysGone`). The record goes only once every disk of the pool is up or declared lost and a lost disk's PGs have refilled: a pool with no disk to refill them on keeps every deleted volume's record, and its space, until one is added.

An extension over a truncate has no bound of its own: another node that keeps truncating the file starts a purge each time, and one that keeps committing its size fails the extension's check, which then goes again, as any attribute change does; once the last purge ended, it waits only its own round trips.

## Failure classes

| Failure | Mechanism | Property | Configurations |
| --- | --- | --- | --- |
| A daemon crashes between a raise and its chunk write | `alloc_end` raised before the write | `NoChunkOfDeletedInode` | `neg-raise-after-write` |
| A crash anywhere in a purge | Punch of a missing chunk succeeds; the entry runs again | `RerunSafe` | `neg-missing-punch-fails` |
| A crash right after a truncate, before its tail is zeroed | Tail zeroed by the purger's first punch, on disk, from the byte the truncate cut | `TruncatedBytesZero` | `neg-tail-in-memory`, `neg-skip-partial-block`, `neg-trunc-at-chunk` |
| Another node's write that read the old size lands past the cut | Drain before the purge; the drain cuts the node's claim on the size | `ExtensionNeverExposes`, `NeverDeletesNewer` | `neg-no-drain`, `neg-no-cut` |
| An extension races a pending purge | Extension waits for the entry to go; the purger, not the truncating daemon, sends the first punch | `NeverDeletesNewer` | `neg-extend-over-purge`, `neg-daemon-punch` |
| A truncate and an unlink before the purger runs | One entry per inode, merged | `NoChunkOfDeletedInode` | `neg-overwrite-entry` |
| An entry added below the purger's position | Every purger write checked | `NoChunkOfDeletedInode` | `neg-unchecked-removal` |
| A purger deposed or crashed with punches in flight | Punches fenced by term; sent only under the lease; progress recorded after the punches complete | `NeverDeletesNewer` | `neg-purger-no-term`, `neg-purger-no-lease`, `neg-progress-before-punch` |
| An owner failover or a fenced session while an orphan is open | Grace period and registration rules of [Tier 1](cache-coherence.md#cache-coherence-tiers) | `OrphanNotFreedWhileOpen`, `NoChunkOfDeletedInode` | `neg-unlink-open`, `neg-orphan-in-grace`, `neg-grace-by-time`, `neg-handle-on-first-answer`, `neg-release-on-commit`, `neg-no-incarnation-fence` |
| A drain target newer than the owner's session table | Owner fetches a newer table rather than evict the mount | None (no spec checks this yet) | `TestADrainOfASessionNewerThanTheOwnersTableReachesItsMount` |
| A purge entry that does not decode, which FS never writes | Passed over, counted in `Server.BadPurges`, left on the list | None (no spec checks this yet) | `TestAPurgerPassesOverAnEntryThatDoesNotDecode` |
| A write of a deleted volume, queued, resent or failed and landing late | Stores refuse it once they hold the listing, and acknowledge only after earlier writes and copies | `NoChunkOfDeletedVolume` | `ci-sweep`, `ci-copylate`; `neg-write-after-deleting`, `neg-ack-before-answered`, `neg-stray-landed`, `neg-copy-landed`, `neg-pass-before-own-ack` |
| Recovery copies a swept chunk back | Punches go through the primary | `NoChunkOfDeletedVolume` | `neg-local-delete` |
| A punch lost with its primary, or a sweeper crash | Swept only after a pass that found nothing | `NoChunkOfDeletedVolume` | `neg-done-on-send` |
| A disk down through the sweep | Every disk reports, down ones on their return | `NoChunkOfDeletedVolume` | `neg-up-disks-only` |
| A disk declared lost after others reported | The loss starts a new round | `NoChunkOfDeletedVolume` | `neg-lost-no-reset` |
| A disk that left a PG holds the chunk's newest copy after an operator's give-up | Tombstones are never collected | None (no spec checks this yet) | None |
| A sweeper restarted, its old punches still in flight | Incarnation is the session-table version at the client's start, which never falls | None (no spec checks this yet) | `TestEveryDiskSweepsADeletedVolumeAcrossARestart` |

## Unlink and the allocation mark

The unlink cannot free the file itself: the open registry lives in the owner's memory, not the log, so an open registered between the unlink's proposal and its apply would be missed. The cost is one more transaction per unlinked file.

## Truncate

**The cut is zeroed on disk.** The purger's first punch zeroes the cut bytes of the new end's block, so they are zero whatever crashes. Zeroing only in memory is the bug XFS fixed in 2015 (commit `5885ebda`) and FreeBSD's fusefs kept until 2019 (`e312493b`, found by fsx). The truncating daemon does not send the first punch itself, since it could land after the purger finished and another node extended the file, and zero that write.

**A truncate drains the file before its purge.** A write from another node that read the old size could otherwise land past the cut after the purge ran, where a later extension would show it. The rules:

- The owner finds each node in its node's session table, which the node holds only as of its last fetch, so a mount whose session started since, and has sent that node no chunk write, is not in it: the owner fetches a newer table, as for a [grace period](metastore-keys.md#metastore-keys-and-transactions), rather than letting the mount go silent and evicting it.
- The bytes a drained node wrote past the new size lose their claim on the file's size: its next size commit, which waits for the purge as every extension does, covers only writes sent after the drain. A node that no longer has the file open is not asked, so its last close ends the claim of every write no flush committed, a failed one's included.
- A silent node is evicted as for an unanswered [recall](cache-coherence.md#cache-coherence-tiers), and its writes die with its session ([Sessions and fencing](sessions.md#sessions-and-fencing)); a crashed daemon's successor answers once its new incarnation is acknowledged ([Daemon restart and upgrade](file-frontend-ops.md#daemon-restart-and-upgrade)).

The cost is one round trip before the purge, which an extension over the cut waits for and `truncate` does not, up to `recall_timeout` plus `session_lease` for a silent node. Zeroing the gap instead, as XFS does (`xfs_zero_eof`), does not hold across nodes: a gap punch can land after another node's extension was acknowledged.

## The purge list and its purger

**One purge entry per inode, merged.** The purge list is keyed by inode, so a truncate, unlink, rename-over or an orphan's last close that finds an entry pending replaces it with the union of the pending range and its own, checked against what it read. Every pending range lies past the file's current size, so the union never covers live data. The union keeps one hole too: the widest run of chunks that neither entry punches, taken over both at once. A chunk either entry punches never joins it, as it may hold data or the zero block a partial punch of a deleted chunk writes; the inode's later entry, which punches it whole, would then miss it and leak it. The narrower gaps are punched whole, which frees nothing where no data is. Only the start's chunk is punched from inside, and a partial punch of a chunk that holds nothing writes the zero block there, in a chunk the file's hole still holds and its later entries step over: so when the union starts inside a chunk neither entry punches, the gap from that chunk is the hole instead of the widest one. The start stays the size the truncate asked for, which the client reads as the cut. Overwriting the old range would leak chunks: a truncate then an unlink before the purger runs would leave only `0 .. alloc_end` at the lowered `alloc_end` ([MetaStore API study](../../studies/metastore-api/README.md), finding 3).

**The purger runs only under its lease.** A leader whose state trails the log could see an entry its predecessor removed and punch a chunk written since, and a deposed leader still sending would race its successor. That wait, up to a lease after an election, delays only space reclaim.

**Its waits.** A failed punch or `Txn` abandons the run once its punches are in, and the purger reads the list again `PurgeIdle` later. The wake on a new entry or a drain answer exists because an extension over a truncate waits for the purge, and would otherwise wait an idle period for the entry and another after its drain. A failed punch waits the idle period all the same: its PG may refuse it for a while, and the wakes of a busy group would otherwise send it again at round-trip rate.

**A long entry takes turns.** The purger punches every chunk of an entry's allocation, written or not, so a file written all over, or sparse with many gaps, costs its allocation: before the hole, generic/308's one block at 16 TiB took about 4 million punches, over 20 minutes on a hosted runner. Run to its end before anything else, such an entry holds every other file's purge that long, and so every extension waiting on one (generic/313 took 1,398 s against NFS's 4 s, #213). So a long entry yields at a record of its progress, and the rest of the lists go before its next turn, whenever there may be other work: at its first record, which lets every entry already pending go first, and later only if a `Txn` added an entry, a drain was answered or another entry ran since its last turn. A long entry alone punches on, since each turn waits a pass over every slot of the group with a key, which is one per directory, so yielding at every record made its rate fall with the group's directory count. The entry as its record of progress left it is not drained again: its mounts drained before its first punch, and writes sent since then use the new size, which lies below its start. A new leader, which has no such record, drains it once. Rejected: a separate purger, or a priority, for entries an extension waits on, which the purger cannot see.

**One hole, in the attributes.** The purger punches only what the allocation may hold, and the allocation is the only record of a file's chunks a shard keeps. Rejected: listing a file's chunks from the stores, since a disk's chunk index is ordered by the chunk ID's hash, so finding one inode's chunks reads every chunk key of the pool; a range punch per PG, for the same reason, and a new message; and a list of extents per file, which costs a variable attribute and entry, and every write into a gap a raise, for files with many large gaps that no workload seen yet makes. One hole covers a file truncated or written far past its end, the case that cost 20 minutes.

**The purger's writes are checked.** The list is not a queue: an entry for any inode can be added or merged at any time, below the purger's position too. So every purger write carries a `Check` that the entries it read are unchanged: removing a finished entry, recording progress in a long one, and removing a consumed run, which also carries a `CheckEmpty` over each gap ([Lists consumed in key order](metastore-keys.md#metastore-keys-and-transactions)). An unchecked removal, or a blind delete retried after an election, would delete a newer entry and leak chunks (finding 4).

**The purger's punches carry its term.** A shard leader that lost its term may still have a punch in flight, which could land after its successor finished the entry and the file was written again. So each punch carries its shard and Raft term as its identity: the session `chunkstore.PurgerSession(shard)`, which the control plane never hands out and the session table never fences, with the term as its incarnation. A primary that has seen a newer term of that shard rejects an older one's punches when it orders them, as it fences an older incarnation's writes. The identity also gives the purger's punches the resend table, so a copy of a punch sent again never lands after its answer. Since progress is recorded only once the punches before it completed, every chunk an older leader may still punch lies past a new leader's resume point.

**Lease exclusion makes an in-memory fence enough.** The primary's table of terms lives in memory and is lost when the PG's primary changes or its store restarts, and unlike a dead daemon, a deposed purger may still be running. So a purger sends and resends a punch only while its lease holds, where sent means put in the event loop's queue for a live connection to a known start of the peer:

- The storage node hosting the shard's replica sends a term's punches through one `chunkstore.Client` and checks the lease before every call into it, so before a punch is written, a resend fires or a new table moves a punch. Once the lease or the term ends it drops the client, which resends nothing after, and answers its punches failed.
- A punch to another node goes out marked `Established`, which the network driver writes only on a connection whose peer's hello it already heard: a connect that completes after the lease ended would reach whatever start of the peer now listens, so it writes nothing and the punch waits for a resend under the lease. A punch to the node's own chunk replica, and the replica's answer, never leave its event loop.
- A later client of the same term, once the lease is back, takes request IDs above the dropped one's, so a primary's resend table never answers it with a dropped punch's result.

**The purger's punches name a session-table floor.** An owner frees a fenced session's opens once the fence is acknowledged, and a store marked down counts as acknowledging it, though it may still be cut off from the control plane with the session's late write in a socket. A punch it orders first is undone by that write, which recreates a chunk of the unlinked inode. So each punch names as its floor the acknowledged version the purger's server holds, and a primary orders it only once its store holds that version, fetching the table first, as it does a client write's ([Sessions and fencing](sessions.md#sessions-and-fencing)). An entry an earlier term's owner wrote after acting on a newer acknowledgment than the new leader's server holds would get too low a floor, so a purger sends no punch before its server holds a session table fetched in its term, which every new owner asks for anyway to start its grace period. Rejected: keeping the acknowledged version an entry was written under in the entry, a format change of every purge entry and a floor per writer, for what one fetch per term gives. Model: `PunchFloor` in `models/purge` (`neg-punch-no-floor`).

A newer term reads the list only under its own lease, which starts after the old one's ended, so every punch of the old term was sent before. One still in flight on a live connection reaches a primary that either orders it before the newer term's punch of that chunk, which deletes the chunk again, or has seen the newer term and fences it; one on a connection to a primary that failed or restarted dies with the connection, as a dead daemon's copy does ([Daemon restart and upgrade](file-frontend-ops.md#daemon-restart-and-upgrade)). So a new primary never hears from an older term. A durable fence, a new primary seeding its table from the PG's resend watermarks, which travel with recovery, would also hold, but adds state for a guarantee the lease already gives. A PG forgets a purger's resend records of older terms once a newer term's punch is logged there: no session table fences a purger's session, which is how a daemon's records go, and an older term never sends again, so a PG keeps one term's records per shard.

## Volume deletion

The deletion's [session table](sessions.md#sessions-and-fencing) entry carries the version that first lists the volume, the version its current *round* of sweeps starts at and the session ID the table would hand out next. Each disk's heartbeat names the volumes its disk swept and the round each pass started in. The reports live only in the leader's memory: a disk names a swept volume on every heartbeat while the table lists it unswept, so a new leader hears them again, and a disk down across a failover delays the drop until it returns. A shard leader that missed the version marking a volume swept, or whose drop failed, finds it swept in a later one, since the volume stays listed while any node's latest heartbeat names its record deleting. A volume that leaves the table before its record goes, as when a new leader has heard no heartbeat yet, is heard again and swept again, which costs passes and frees nothing twice. Four rules make the sweep complete:

**Writers stop first.** A chunk write landing after a disk swept stays for good, so the sweep starts only once none can land, as an orphan is freed only once no node has it open. The volume's keys are gone with the flag, so no `Txn` of the volume commits after it and no mount opens a file of it, but a chunk write needs none below `alloc_end`, and a handle opened before the flag, a crashed daemon's queued write or a successor's resend can still send one. So the volume's writers are fenced as a session is:

- A store holding a version that lists the volume refuses its chunk writes: a primary's when it orders one, queued ones included, and a member's replicated one when it arrives, whatever interval it was ordered in. The application sees `EIO`. A punch of the volume is still ordered, so the sweep and the purgers go on.
- The refusal bounds when a write is ordered, not when it lands, and a sweep finds only what has landed: a disk's index takes a write once its log records are durable, and a primary sends a write to its members before its own copy is. So a store acknowledges a version listing a volume only once every write of the volume and every recovery copy of its chunks it took before applying that version, as primary, member or recovery target, is durable or failed, as `Store.Flush` waits. A failed write may still reach a member later, which then refuses it.
- The leader commits each volume's round as acknowledged on its own, once every storage node not marked down holds it and acknowledges it, rather than with the table's acknowledged version, so a PG that cannot activate, holding one volume's write unanswered, delays that volume's sweep and no session's fence ([Sessions and fencing](sessions.md#sessions-and-fencing)).
- A disk starts its sweep once the table has the round acknowledged and its own store has acknowledged it (`Store.Sweeps`): the table counts without its acknowledgement a store marked down in all its PGs, and one on a node that runs no replica yet, whose heartbeat names no volume, and either may come back with a write it ordered before still to land.

Asking each mounting session to drain the volume, as a truncate drains a file, was rejected: nothing records which sessions mount a volume, every client would need a volume drain that holds its writes for good, and the refusal would rest on each client's code; fencing those sessions instead would stop their other volumes too. A member refusing only a write of an interval older than its own was rejected as no simpler and no better: failing a write of a volume being deleted costs nothing.

**Punches go through the primary.** A disk punches each chunk of the volume whose live map holds a block there, in every PG it is a member of whatever its mark, through a `chunkstore.Client` to the PG's primary, which orders the punch above every version of the chunk, so every member converges on it. Deleting its own copy would be undone by the next recovery from a member not yet swept. A member marked down may hold a chunk's newest copy, one written while the other members were away, so its sweep covers the PGs that mark it down too; the punch reaches its copy only once it is marked up again and recovery gets to it, and until then each pass finds the chunk again, so the disk reports swept only after its return.

A disk does not sweep a PG it left. Its copy there is one the PG committed, since a PG's gated writes on a disk it left are dropped, so the members hold that version or a later one, and their punch leaves a tombstone above it, over which peering recovers if the PG returns. That holds only while some member holds a version of the chunk: a primary drops a punch of a chunk that neither it nor, by its lacking mark, its members hold (`Store.submit`), so after an operator's give-up dropped the members' versions the left copy would be the newest. It stays dead only because tombstones are never collected, so a tombstone cleanup must account for disks that left a PG. The left copy's space stays used, as every left PG's chunks do for now.

**A disk is swept after a pass that found nothing.** A pass punches what it finds, up to 16 punches in flight, and the next starts over once their answers are in; a disk reports swept only after a whole pass that found no chunk of the volume. A punch lost with its primary, or one the disk has not applied yet, leaves its chunk for the next pass, and a crash loses only the pass it cut short: the sweep keeps no progress, so a new sweeper starts from the pool's first PG.

- A pass reads the disk's chunk index in key order, at most `SweepScan` (1,024) chunk keys a call, and resumes from the key it stopped at: the index lives on the disk's data-path loop, and a pass that finds nothing reads every chunk key of the pool, millions on a large disk, which in one call would hold the loop past the member timeout. Reading a PG a call was rejected, since a PG of a large disk holds as many.
- A storage node runs its disks' sweepers (`internal/node`) when its session table changes, when their client takes an answer, at once while a pass has more of the index to read, and every 50 ms (`SweepIdle`) while the table lists a volume unswept, which covers a pass waiting for a newer placement table or for its store's acknowledgement. A disk whose last pass started in an older round than the table's sweeps again.
- A disk's sweepers punch under one session of their own, `SweeperSession(disk)`: at or above `purgerSessions`, which the session table neither parks nor refuses, and apart from every `PurgerSession(group)`, so neither fences the other's punches or shares its resend records. Its incarnation must never fall: a store keeps the newest incarnation it has seen of a session and refuses an older one's punch for good (`ErrFenced`), so a sweeper restarted lower would never report. It is the session-table version the node held when the session's client started, which a restart never lowers, since a node takes tables only from the control plane. A clock was rejected: `CLOCK_BOOTTIME` starts over at every boot and the wall clock can step back. So was a new session ID per start: a store drops a session's resend records only once the table fences it, which a sweeper's never is, so every start would leave its records on every primary. A restart under the same version keeps the incarnation, and the primaries answer the new client's first request IDs stale or from the old one's records, which costs passes, never safety, since only a pass that found nothing reports.

**Every disk reports, from the current round.** A down disk may hold the newest copy of a chunk, which its return would spread again, so the record waits for it. A disk declared lost or removed counts as swept, since its log is gone and none of its copies returns, but a disk that reported before may have taken a copy from it by recovery since, which is then the newest one, and a report is never withdrawn. So declaring a disk lost or removed starts a new round, which voids every report:

- The volume's record keeps how many disks the disk record held gone when its round started, a count that only grows, and while that count lags the volume is not marked swept.
- The leader lists the volume's new round in a version committed once every PG that named the disk has activated a later interval, after which no member takes a copy read from it ([Requests are checked against their PG's interval](epochs.md#epoch-changes-and-failure-detection)).
- A disk reports only from a pass started once that round is acknowledged, by which time every copy a store took before is in its index, since the acknowledgement waits for recovery copies as for writes.
- A loss before the listing is no different, since its PGs may still name the disk: a volume listed while they do keeps one gone disk fewer than the record holds, so its first round never counts and the round that does starts once they moved on.

Bounding only when a copy is taken would not do: a copy taken under the old interval can reach the index after the new round's pass. Voiding only the reports of disks that took a copy from the lost one was rejected, since nothing records where recovery copied from; so was holding the record until a lost disk returns, which may be never.

The disks that must report are every disk the record holds and has not gone when the volume is marked swept, not when it was flagged, so a disk added after the flag sweeps too; and every pool's, since every disk sweeps every listed volume and a disk that left a pool by a class change may still be a leaving member holding its chunks. A loss in any pool starts a new round, which costs only passes. An added disk's pass may come before backfill copies a chunk of the volume onto it; that is safe for the reason any disk's report is: the member it copied from still holds the chunk live, so its own pass punches above the copy, and if that member is lost first, the new round has the added disk sweep again, with its backfill from the lost member in its index by then. Reading the disk set once, at the mark, is also simpler than keeping the set the flag saw.

## Map

| What | Where |
| --- | --- |
| Purge protocol: allocation mark, unlink, truncate, drain, purger | `models/purge/purge.tla`; each negative configuration leaves out one rule ([rules](../../scripts/model-rules.tsv)) |
| Volume deletion protocol | `models/voldel/voldel.tla`, negative configurations likewise |
| Purge list entries, the purger, the drain | `internal/meta` (`Purge` in `fs.go`, `purger.go`, `openreg.go`; `PurgeRun`, `PurgeWindow`, `PurgeProgress`, `PurgeIdle`, `ReclaimGap`) |
| Raise, drain answer, extension's wait | `internal/fsclient` (`io.go`) |
| Purger and sweeper sessions, term fence | `internal/chunkstore` (`sessiontable.go`: `PurgerSession`, `SweeperSession`) |
| Volume deletion records | `meta.FS.DeleteVolume`, `meta.FS.DropVolume` (`internal/meta/fsops.go`) |
| A disk's sweep | `chunkstore.Sweeper` (`sweep.go`, `SweepScan`), run by `internal/node` (`sweep.go`, `SweepIdle`) |
| Block discard | Phase 8 ([roadmap](roadmap.md#roadmap-and-open-questions)), not built yet |
