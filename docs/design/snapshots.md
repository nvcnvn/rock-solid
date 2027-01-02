# Snapshots and copies of a file volume

A snapshot is a volume as it was at one moment, kept until it is deleted. A copy is a new, writable volume that starts as a snapshot and shares its bytes. Going back means working on a copy of an earlier snapshot. None of it is built yet: the items are in [Phase 7: snapshots](../checklist/phase-7-snapshots.md), and the protocols are `models/snapshot`, the cut, and `models/share`, what a chunk keeps. [Block volumes](block-and-snapshots.md#snapshots-and-clones) and pool moves will use the same machinery.

## Happy paths

**Taking a snapshot.** The storage nodes stop the volume's writes for a moment. No mount takes part.

```mermaid
sequenceDiagram
    participant U as CSI or CLI
    participant SL as Shard group leader
    participant CP as Control-plane leader
    participant P as Each placement group's primary
    U->>SL: Txn: snapshot record E, "taking"
    SL->>CP: heartbeat names the record
    CP->>P: session table: volume held
    P->>P: order no more of its writes and punches, wait for those ordered
    P->>CP: held
    CP->>SL: marker Txn, checked on the record: "taken"
    CP->>P: session table: volume released, epoch E
    P->>P: order the waiting writes, stamped E
```

**The first change after it.** A write or punch stamped with a newer epoch than the chunk's last one makes each member keep the chunk's block map under its version before it changes the live one: the frozen version and the live one share every 4 KiB block the write does not touch. A metadata change keeps the key's old value beside it, once per snapshot.

**Making a copy.**

1. One `Txn` checks the snapshot's record, adds the copy to it, and makes the new volume's record, which names the snapshot as its parent.
2. The control-plane leader lists the copy and its parent in the session table, and waits until the primaries hold the list, as for a cut.
3. It copies the snapshot's metadata into the new volume, key by key, in `Txn`s of bounded size. Only locks and replay records are left out. Inode numbers stay.
4. The record says ready, and the volume mounts as any other.

**Reading and writing a copy.** A read of a chunk the copy has never written goes to the copy's primary, which reads the parent's chunk at the snapshot and passes it on. The first write or partial punch of such a chunk makes the primary read the whole chunk from the parent and log it with the write, as one version. From then on the chunk is the copy's own.

**Going back** is a new PVC made from the snapshot, which is a copy.

**Deleting**, in any order. A snapshot, a copy or the source volume goes from the user's view at once. An epoch is freed once neither a snapshot nor a copy needs it: the session table drops it from the volume's list, each disk releases the frozen versions that serve no epoch left, and the record goes once every disk has said so.

## Promises

Each of the first four names the properties of the two models that check it.

- **A snapshot is one moment across the whole volume**, whichever mounts write and whatever programs tell each other outside the filesystem: with the effect of an operation it holds every operation answered before that one was sent (`CutIsOneMoment`). It is what a power cut of every client at that moment would leave, *crash-consistent*.
- **What an `fsync` or a `close` covered before the snapshot was asked for is in it** (`HoldsWhatWasAnswered`). Bytes still in a mount's buffer are not, as after a crash: a program that needs them calls `fsync` first.
- **A snapshot never changes**, and is readable until it is deleted, whichever disks fail within what the pool survives (`NeverChanges`, `ReadsTheCut`, `StaysReadable`, `DecisionStands`). A read returns the snapshot's bytes or fails; it never returns later ones.
- **A copy reads its own writes and, elsewhere, the snapshot** (`CopyReads`). A snapshot of a copy shows both (`CopysSnapshotReads`), and no deletion of anything a copy was made from takes a byte from it. Space comes back once nobody needs it, in any order of deletions (`NothingLeft`).
- **A volume with no snapshot pays nothing**: no message, no log bytes, no index lookup.

After an operator's [give-up](give-up.md) of a chunk, a snapshot taken before may show the chunk's older bytes, or those of a write that had failed before it, as the live file then does. It never shows a write from after it, and stays readable.

**What a snapshot can cost the volume is a stall.** Without snapshots a volume's writes need neither the control plane nor its metadata group. During a cut they need both ([below](#the-cut-is-taken-at-the-storage-nodes)).

## Failure classes

| Failure | Mechanism | Property | Configurations |
| --- | --- | --- | --- |
| A mount stands still through the cut and writes after it | The primary stamps, by the table it holds; a write carries no epoch | `CutIsOneMoment` | `neg-mount-stamps` |
| Primaries hear of the epoch one after another | Each holds the volume's writes until all do | `CutIsOneMoment` | `neg-not-held` |
| An old primary, marked down, has not heard and still answers | A group counts as held by its active primary's word alone | `CutIsOneMoment` | `neg-down-counts` |
| A node named primary, during the cut or long after, holds a list from before it | A replica activates no interval before its store holds the session table its placement table names | `CutIsOneMoment` | `neg-table-behind` |
| A write is ordered and unanswered at the cut | The primary says held only once it is answered | `NeverChanges` | `neg-no-drain` |
| A write failed at a member, and peering has yet to keep or drop it | The primary says held only once its group is active with nothing undecided | `ReadsTheCut` | `neg-take-undecided` |
| A give-up lands after the marker | It is checked on the record: taken stays taken | `DecisionStands` | `neg-give-up-unchecked` |
| The cut takes too long, or the leader changes | The record decides: taken or failed, whichever `Txn` commits first; writes go on only after | `CutIsOneMoment` | `neg-release-undecided` |
| A marker of a snapshot given up arrives during the next | A marker names its snapshot | `NeverChanges` | `neg-marker-unnamed` |
| A freeze is lost and its write is not | The freeze is part of the write's record | `ReadsTheCut` | `neg-freeze-alone` |
| Peering drops the first write after a snapshot | Its freeze and its epoch go with it, so the next write freezes | `ReadsTheCut` | `neg-drop-keeps-epoch` |
| The disk that held the frozen versions is lost | Recovery copies them too | `StaysReadable` | `neg-frozen-not-recovered` |
| A member has not heard of a deletion and answers a read | Only the primary reads at an epoch | `ReadsTheCut` | `neg-member-reads` |
| A read names an epoch whose versions were freed | It is refused: the disk's list does not hold the epoch | `ReadsTheCut` | `neg-read-unlisted` |
| A member has not heard of a new snapshot when its first write comes | It keeps what was frozen for an epoch newer than its list | `StaysReadable` | `neg-newer-dropped` |
| A recovery copy lands after the disk said it released | A disk takes only the versions its list needs | `NothingLeft` | `neg-copy-unfiltered` |
| A crash replays a freeze whose version was released | A release is a log entry | `NothingLeft` | `neg-release-unlogged` |
| A disk is down when an epoch is freed | The list names the epoch until every disk reported or is declared lost | `NothingLeft` | `neg-up-disks-only` |
| A snapshot is deleted while a copy reads it | The copy is on the snapshot's record, which keeps the epoch | `StaysReadable` | `neg-copy-unpinned` |
| A copy is deleted while a snapshot of it, or a copy of that, is in use | Its record keeps its place on the parent's until then | `StaysReadable` | `neg-lineage-unpinned` |
| A snapshot of a copy shows a chunk the copy had not written | It reads through to the parent, as the copy did | `CopysSnapshotReads` | `neg-absent-zeros` |
| A copy is used before its primaries know its parent | It is ready only once the list is held | `CopyReads` | `neg-copy-unknown` |
| A file of a copy is purged before its chunks were ever written there | The punch leaves a tombstone, though the chunk is absent | `CopyReads` | `neg-punch-dropped` |
| A punch lands while a write waits for the parent's chunk | The primary looks again when the chunk arrives | `CopyReads` | `neg-base-late` |

Give-ups are in `share/ci-give-up`, copies of copies in `share/ci-lineage`. The `neg-reach-` configurations fail if an edit leaves a model where no snapshot, or no copy of a copy, can come about. No spec checks the kept metadata values, which one Raft group orders, the copying of a snapshot's metadata, nor a [metadata restore](#across-a-metadata-restore).

## The cut is taken at the storage nodes

Each chunk has its own primary and all metadata its own Raft group, so none of them can name the moment alone: a write answered after the cut at one primary could cause a write that another, which has not heard, still counts as before it. Something has to stop for a moment. Three ways were weighed:

| Way | Cost without snapshots | At the cut | Why, or why not |
| --- | --- | --- | --- |
| **Hold at the primaries** (chosen) | None | The volume's writes wait for two control-plane commits, two pushes, an acknowledgement and one `Txn` | A mount need not know. The list, its acknowledgement and the refusal exist for [volume deletion](volume-deletion.md) |
| Pause every mount | A record of each mount, kept right over crashes | The same round trips, and up to `session_lease` more for a silent mount | Nothing records which sessions mount a volume, and every mount would need a state in which it holds writes, metadata calls and buffers, which it may leave only once it knows the outcome |
| Tag writes, pause nobody: each answer carries the epoch on | Eight bytes a message | Nothing | A program in one pod that tells one in another over TCP carries no epoch, so a snapshot could hold the second's write and not the first's. That breaks a database with its log on one file and a reader elsewhere |

What the hold rests on:

- **The hold covers punches and the writes of every sender**, purgers and sweepers included, since the primary stamps them. A punch is sent only after its unlink or truncate committed. So if that came after the marker, the punch comes after the hold, and the snapshot keeps the file's bytes.
- **Every placement group of the pool needs an active primary.** For a [fence](sessions.md#how-a-session-ends) a store marked down counts as having heard, since a later check catches its writes. Nothing catches a write answered under the old epoch, so here only the active primary's word counts. With a group below `min_live` the leader refuses the snapshot at once from its placement table, naming the group, and holds nothing: an hourly schedule and Kubernetes' retries would otherwise stall the whole volume for 2 s each time.
- **Held means decided.** A primary says held once the writes it ordered itself are answered, none of them failed with its group still to peer again: peering could keep such a write under its old stamp, and the snapshot would change after it was read. Writes an earlier primary ordered and peering kept are in the chunk by then, and need no wait. After that nothing a snapshot shows is undecided, so its group's active primary answers reads at its epoch even while a later write is.
- **A new primary never orders under an older list**, for as long as the volume has a snapshot and not only during a cut: a node named primary a day later with a list from before would put its writes into the snapshot. So a placement table names the session table it was committed under, and a replica activates no interval before its store holds that one. Lock holders [need no such rule](sessions.md#how-a-session-ends), since they name the version they rely on; a write names nothing of a snapshot.
- **The metadata's moment lies inside the hold.** All of a volume's keys are in one Raft group until phase 13, so the marker's place in its log is the cut, and metadata calls do not wait. Once phase 13 splits a volume over groups, each group's leader has to hold the volume's `Txn`s as the primaries hold writes, or a rename across groups could be half in.
- **A hold is short or given up.** After 2 s (`snapshot_hold`) the leader commits the record as failed and then releases. Releasing on time alone was rejected: a late marker would pair newer metadata with older chunks. So the writes wait longer where nobody can decide or tell:
  - while the metadata group has no leader, as the volume's opens and `fsync`s do anyway;
  - while the control-plane group has none, since the release is its commit;
  - at a primary cut off from the control plane, until it is marked down and another takes its place.
- **Held writes do not fill a node.** A primary parks up to 64 per loop, as it does writes that wait for a newer table, and refuses the rest. Other volumes go on. A client sends a refused write again after 100 ms, then after twice as long each time up to 3.2 s, so after a long hold some writes resume that much later.

The heartbeat that carries the acknowledgement is sent at once rather than at its next second, so the hold should last well under 100 ms. That is a target to measure, and for parked writes alone: a refused one adds its wait.

**A mount with buffered writes learns nothing, and need not.** What it flushes later is stamped when it lands. Its space grants cover the new blocks an overwrite then needs, since a grant is taken for every buffered write. Having mounts flush first, a `flush: true` in an earlier design, is left out: it would need the list of mounts, and bytes no `fsync` covered are promised to nobody.

## Chunks: frozen versions

The chunk store already freezes and shares blocks between versions ([Snapshots share blocks](log-cleaning.md#log-space-and-cleaning)). Four things change before a snapshot may rest on it:

- **The freeze rides in the record of the write that causes it**, as the epoch the write is stamped with. As an entry of its own it could be lost alone, and the disk would [not notice](give-up.md#what-a-disk-past-a-lost-record-can-prove). A write that peering drops takes its freeze and its stamp with it, so the next write freezes the chunk.
- **Recovery copies frozen versions.** It copies the live version only today, so a refilled disk would hold no snapshot, and the snapshot would die with the last disk that saw the cut. Blocks shared with the live version are sent once. The source is whichever member recovery reads, and a primary that lacks the chunk itself refuses reads at an epoch until it is recovered.
- **A release is logged.** Without an entry, a replay from before it would bring back a map whose blocks were written over since. Waiting for every replay point to pass the freeze was rejected: it ties each release to a checkpoint and has to be remembered across one.
- **Reads at an epoch go to the primary**, which stamps by the list it reads by. Serving them from any member would spare the primary during a backup, but a member that has not heard of a deletion would answer with later bytes.

**Which version serves which snapshot.** A version frozen at epoch e serves every snapshot up to e and after the chunk's frozen version before it, so a chunk unchanged over five snapshots keeps one version. A write is stamped with the newest epoch still *needed*, so once the last snapshot is gone writes freeze nothing. A read at an epoch not in the list is refused, never guessed.

**What it costs while a snapshot exists.** The first write to a chunk after each snapshot adds a copy of its block map to the index, and an overwritten block's old copy stays on disk. The data of a file deleted before the snapshot, but not yet purged, stays too. It all counts toward the pool.

Rejected: **a new set of chunks per snapshot**, with the live volume reading through to the old ones, as qcow2 backing files do. It needs no frozen versions and serves copies and snapshots by one rule. But after each snapshot the first 4 KiB write to any chunk would copy 4 MiB, in the volume people work in, and its reads would take one more hop per snapshot kept.

## Metadata: old values beside the new

While a volume has a snapshot, the replicated state keeps a key's old value the first time a `Txn` changes it: under `snap/{volume}/{key}/{epoch}`, or a mark that there was none. Every replica does so as it applies the `Txn`, so it is part of the state and of each Raft snapshot, checkpoint and export. Reading at an epoch takes the oldest kept value at or after it, else the live one, the chunks' rule. A volume without snapshots costs one lookup in a small table in memory. With one, the first change of each key costs a seek and a put. Locks and replay records are not kept.

Rejected:

- **Copying the whole range at each snapshot**, which the design had before. At about 270 bytes a file, an hourly snapshot of a million files writes hundreds of MB a time on each replica for a few changes. The view it copies from lives in memory, so a replica that restarts in the middle has lost the cut.
- **A version in every key**, as CockroachDB has. It changes every read and every key for all volumes, and needs garbage collection even where nobody takes snapshots.

**The source volume is deleted while it has snapshots.** Its record says so and its `Txn`s and chunk writes are refused, but its keys stay, since unchanged ones are the snapshots'. The sweep punches its live chunks, each freezing what a snapshot needs. Keys and record go with the last epoch. Unlike Longhorn, where a volume's snapshots die with it, this covers the PVC deleted by mistake.

## Copies

**The copy's primary reads the parent, not the client.** Clients name only the copy's chunks, and mounts, purgers and sweepers need no change. Each loop of a storage node has a bounded number of such reads in flight, with buffers of their own, so two nodes that read from each other cannot block each other.

**Every key is copied as it is**, orphans, pending purges and allocations included. The copy then starts as a volume whose every client has crashed, and the rules that hold there clean it up: purges run again, an orphan nobody has open is freed, and a write past the size [looks at the gap first](freeing-space.md#happy-paths). No rule is special to copies.

**A copy has snapshots and copies too.** A restored database gets backed up like any other. Its metadata is its own, so only chunks form a chain:

- The first write to a chunk the copy had not written freezes it as *absent*. In a plain volume an absent chunk reads as zeros; here it reads through to the parent, or the snapshot would lose every chunk the copy had not written yet. A chunk that was punched freezes as a tombstone, and reads as zeros.
- A copy deleted while a snapshot of it is in use, by its users or by a copy, keeps its record and its place on its parent's. So a chain is freed from its end, whatever the order of the deletions.

**What a copy costs.** Making it takes one pass over its metadata and no data. Each chunk's first write reads and writes 4 MiB, so a database that writes at random over a fresh copy is slow until its chunks are its own. Restored volumes are copies, so how slow is [measured](../checklist/phase-7-snapshots.md) before this is built. A buffered write in a copy takes its space grant for the whole chunk, or a full pool could refuse a write already acknowledged. A read of an unwritten chunk takes one hop more for each parent, 8 at most; a longer chain is refused.

Rejected:

- **Copying all data at once.** A backup tool's temporary volume, read once and deleted, would pay for a full copy.
- **Sharing by 4 KiB block**, as snapshots do. The copy's chunks would have to be in their parent's placement groups, and one index would hold two volumes' chunks that share blocks. It is the better end state if slow first writes hurt, and no promise changes with it: the measurement above decides.
- **The client reads the parent.** It saves a hop, but a client then needs the right to read two volumes (below).

Cutting a copy loose from its parent in the background, *flatten*, comes with phase 11's [pool moves](pools.md#moving-a-volume-to-another-pool), which need it: it frees the parent's space sooner and shortens reads, and nothing depends on it.

## Tenants and keys, later

One cluster may later serve several tenants, each with its own identity and perhaps a key per volume. The design leaves room for it:

- **The check stays local.** A client names only chunks of the volume it mounts. So the storage node decides from the chunk ID's volume and the connection's identity. The read of the parent is between storage nodes, which have the right to every chunk.
- **The right follows the record.** Making a copy checks that the caller may read the snapshot, and a copy belongs to its source's tenant. A copy for another tenant would be a full copy of the data.
- **The key belongs to the lineage.** A volume, its snapshots and its copies share one data key, which each record holds wrapped for its own volume. Storage nodes copy encrypted blocks without the key. So what a block's encryption is bound to must not include the volume's ID, only the inode, the chunk and the block. A new key for a copy means a full copy.

## Going back in time

**A point in time is a snapshot.** How far back, and how finely, is how often snapshots are taken, by a Kubernetes snapshot schedule or `cron`. Between two snapshots there is no way back: that would mean keeping every chunk ever freed. The [metadata export](safe-operations.md#metadata-exports) stays what it is, a way back from lost metadata: it cannot bring back the bytes of files purged since.

**The way back is a new PVC made from the snapshot**, Kubernetes' own way. Going back under the same PVC is [for later](../checklist/later.md#phase-7), since it makes every volume that ever went back a copy.

## Across a metadata restore

A restore brings back the snapshot records of the export, which the disks have moved on from:

- **Deleted since the export:** its epoch is freed on the disks, and a chunk may hold later bytes where its version was. So each disk logs, before it orders under a new list, which epochs the list dropped, and refuses reads at them for good. The restore lists such snapshots as lost. An epoch a copy still needed never left the list, so the copy reads on.
- **Taken since the export:** no record names it, yet its frozen versions look newer than the list, which a disk keeps. So the restore lists every epoch above the export's newest and below its own first as one to free.
- **Taken after the restore:** its epoch starts above every earlier one, by the restore's [generation](safe-operations.md#ids-after-a-restore), or a chunk stamped since the export would not freeze for it.

Until that is built, a restore marks every snapshot of its export lost. A copy of a lost snapshot would lose each chunk it had not written, so no copy is offered before.

## Limits

64 snapshots per volume and 4,096 in a cluster, since each storage node gets the whole list with its session table; past them a snapshot fails with `RESOURCE_EXHAUSTED`. A copy has at most 8 parents, a copy of a snapshot of a copy having two. One snapshot of a volume is taken at a time.

## Map

| What | Where |
| --- | --- |
| The cut | `models/snapshot/snapshot.tla` |
| Frozen versions, release, copies and copies of copies | `models/share/share.tla` |
| What exists: freeze entries, frozen maps, reads at a version | `internal/chunkstore` (`index.go`), `internal/disklog` (`EntryFreeze`) |
| What to build | [Phase 7: snapshots](../checklist/phase-7-snapshots.md) |
| The list of a volume being deleted, which the hold extends | `chunkstore.SessionTable`, `internal/meta/sessions.go` |
