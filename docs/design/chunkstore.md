# Data layer: ChunkStore

The ChunkStore is dumb, fast and versioned. It knows nothing about files, buckets or volumes.

```go
type ChunkStore interface {
	Write(c ChunkID, off uint32, data []byte, expectVer *uint64) (uint64, error)
	Punch(c ChunkID, off, n uint32, expectVer *uint64) (uint64, error) // zero a range; the whole chunk deletes it
	Read(c ChunkID, off, n uint32, atVer *uint64) ([]byte, error)
	Seal(c ChunkID) error     // now immutable -> eligible for erasure coding
	Flush(cs []ChunkID) error // durability barrier
}
```

Three sans-IO machines in `internal/chunkstore` carry it: `Store` runs one disk, `Replica` runs a disk's store as a member of every placement group (PG) the table puts on it, and `Client` is a client daemon's side. The protocol between them is `models/epoch/epoch.tla` ([Epoch changes](epochs.md#epoch-changes-and-failure-detection)), which owns intervals, peering and recovery; this page owns the data path, placement and the per-disk store.

## Happy paths

**Finding a chunk.** Every step is computed or read from memory; the hot path never looks anything up:

```
chunk_id = (volume_id, inode_id, offset / CHUNK_SIZE)        // computed
pool     = volume record → pool                              // learned once, at attach or mount
h        = xxh3_64(chunk_id as 16 big-endian bytes, seed 0)  // computed
pg       = (pool, h >> (64 - log2(pool.pg_count)))           // top bits of the hash
members  = placement_table[pg]                               // in-memory; [primary, r1, r2] in rep3
```

**A write or punch.** The primary orders it, members log it in parallel with the primary's own log, and the client hears OK once every member holds it:

```mermaid
sequenceDiagram
    participant C as Client
    participant P as Primary (Replica + Store)
    participant M as Members
    C->>P: write(chunk, bytes, identity, expect_ver)
    P->>P: admission against write_limit
    P->>P: resend table: identity already logged? answer with that version
    P->>P: Store orders it: merge partial blocks, next version
    par
        P->>P: own log appends the merged blocks
    and
        P->>M: merged blocks, version
        M->>M: log; map once durable
        M-->>P: ack + disk fill
    end
    P->>P: commit: own record durable, every member sent to acked
    P->>P: map committed versions in version order
    P-->>C: OK, version
```

**A read.** The client sends it to the primary, which reads the newest committed version from its chunk index, checks each block's CRC32C, and answers; a read at a frozen version (`at_ver`) can go to any member holding that version.

**A placement change.** The control-plane leader computes the next table from the last one and the cluster's state (`chunkstore.Next`), commits only the changed PG entries and the new table's CRC32C as one Raft entry, and every node applies the delta and checks the CRC. A PG whose members changed starts a new interval, and its new primary peers before it serves ([Epoch changes](epochs.md#epoch-changes-and-failure-detection)).

## Promises

- **Reads see only acknowledged writes.** A version *commits*, and its write is acknowledged, once every live member of the chunk's PG holds it. A read without `at_ver` returns the newest committed version, never one still replicating: a primary crash could lose that one, since the new primary may be a member that never got it.
- **One order per chunk.** One primary applies a chunk's writes in one order and every member holds them in that order, so RWX block and uncached shared files need no client-side protocol.
- **Every write applied once**, however often its client resends it ([Resend table](#every-write-applied-once)).
- **Compare-and-set on data.** `expect_ver` is compared with the chunk's newest *ordered* version, pending writes included, since a write ordered behind a pending one it never saw would otherwise overwrite it unseen; `expect_ver` 0 creates a chunk only if it is absent.
- **A fenced client writes nothing more.** Each write carries its session ID. When a session expires ([Sessions and fencing](sessions.md#sessions-and-fencing)) the control plane publishes it as fenced and every storage node refuses its writes; its locks and cache rights are released only after every storage node has applied the fence or been marked down, so a paused or partitioned client cannot write after they are gone.
- **No rot is served or copied forward.** Every read checks each 4 KiB block's CRC32C, a merge never builds a new version on a block that fails it, and a member that holds a bad block rewrites it from another member's copy ([Read repair and scrub](#read-repair-and-scrub)).
- **A move never loses a copy** the PG would have kept without it ([Moves](#a-move-adds-the-new-member-before-it-removes-the-old-one)).

## Failure classes

| Failure | Mechanism | Checked by |
| --- | --- | --- |
| Primary crashes before a write commits | Primary maps only committed versions; the next primary peers and keeps or drops each pending version | `ReadsAcked`, `ReadsMapped`, `NothingCommittedDropped` in `models/epoch` `ci-faults.cfg` |
| An old primary still acts after an interval change | Versions carry the interval; members take only the current interval of their own table | `OneReader`, `OneWritePerVersion`, `VersionsGrow` (`ci-faults.cfg`); `neg-serve-after-other-primary` |
| An acknowledgment is lost; the client resends | Resend table answers with the first attempt's version | `AppliedOnce` (`ci-resend*.cfg`), `StaleOnlyHeard` (`ci-resend-trim.cfg`); `neg-resend-*` |
| A session is fenced while its write is parked or being copied | Range removal per PG plus the recovery copy's session floor | `CarryFence` under `AppliedOnce` in `ci-resend-fence*.cfg`; `neg-resend-fence`; `NoFencedWriteApplied` in `models/sessions` |
| A crashed block daemon's write is reissued | The incarnation fence orders the old copy first or refuses it | `NoResurrectedWrite` (`ci-faults.cfg`) |
| A member refuses a version, runs out of space or fails to log it | The version ends the interval; peering decides | `IntervalEnds` (`ci-answers*.cfg`); `neg-order-past-failed`, `neg-log-past-failed` |
| A write was merged on a version peering drops | Peering drops only a suffix; a new primary merges only on kept versions | `DropsAreSuffix`, `MergesOnKept` (`ci-faults.cfg`); `neg-merge-on-dropped`, `neg-merge-before-kept` |
| Fewer than `min_live` copies prove a kept version | Clients refused, resends held until recovery | `AckedOnMinLive` (`ci-answers*.cfg`); `neg-ack-on-lone-copy` |
| The lone holder of a refused version dies | Chunk unfound until an operator gives it up | `GiveUpOnlyLost` (`ci-giveup-*.cfg`) |
| A primary–member connection drops | Resend in order after `ResendAfter` | `neg-log-out-of-order`, `neg-resend-reorders` |
| A primary restarts | It takes a new interval of each PG it leads and peers | `neg-restart-same-interval`, `neg-restart-no-ask` |
| A member is down while its PG moves | The leaving member stays until the move recovers | `RemovalKeepsCopies`, `NoStranded` (`ci-moves*.cfg`); `neg-remove-before-recovered`, `neg-drop-all-leaving` |
| A merge's base block is rotten | Read the block from another member at the same version | (no spec checks this yet) `TestBaseReadFails`, `TestTwoRottenEdgeBlocksAreBothFetched` |
| A read hits a block that fails its checksum or its read | Fetch the block from another member at its version, rewrite it as a copy | (no spec checks this yet) `TestARottenBlockIsReadFromAMemberAndRewritten`, `TestAnUnreadableBlockIsRepaired`, `TestARepairLosesToANewerWrite` |
| Rot in a block nobody reads | The scrub reads every live block once per `scrub_period` | (no spec checks this yet) `TestTheScrubRepairsRotNobodyReads`, `TestStickyBadRegionsAreRepairedAndNoAcknowledgedWriteIsLost` |
| The disk fails with records in flight | `ErrInDoubt`; recovery decides at the next open | (no spec checks this yet) `TestInDoubt` |
| A node skips a table or a delta arrives corrupt | CRC check, then fetch the whole table | (no spec checks this yet) `TestTablesAreAppliedAsDeltasAndFetchedWholeAfterAGap` |
| Disks fill | Admission against `write_limit`, `NoSpace` | (no spec checks this yet) `TestWriteLimitAdmission` |

## Chunk IDs and versions

**Deterministic chunk IDs.** `chunk_id` is computed, never looked up, so the hot path needs no metadata; a block volume uses inode 0. It packs into 128 bits, a 32-bit volume, a 64-bit inode and a 32-bit chunk index, which allows files up to 16 PiB. Volume and inode IDs are never reused, and inode IDs are scoped to their volume, so a [restored or cloned](block-and-snapshots.md#snapshots-and-clones) volume keeps every inode number and differs from its source only in `volume_id`. `CHUNK_SIZE` is 4 MiB, Ceph RBD's default object size; the nightly benchmarks keep it honest.

**Versions.** Every write and punch returns a new 64-bit version: the high 32 bits are the number of the chunk's PG [interval](epochs.md#epoch-changes-and-failure-detection) in which its primary ordered it, the low 32 bits count the chunk's writes in that interval. Each interval has one primary and a PG's interval numbers only grow (a split PG's halves start one above it), so no two primaries can give one version to different data, and a member returning with a write its new primary never saw is told apart by the version alone, as with Ceph's `eversion_t` and Vitastor's per-PG epochs; a plain counter would take that stale write for the current one. Version 0 is the absent chunk, and a punch of a chunk with no version logs nothing and returns 0. A chunk whose counter runs out, after 4.3 billion writes in one interval, asks for a new interval of its PG alone.

The high half counts the PG's own intervals rather than [table epochs](epochs.md#epoch-changes-and-failure-detection) because table epochs follow the whole cluster: in the [PG epochs spike](spikes.md#appendix-pg-epochs-spike), one node flapping every 10 seconds would use up 32 bits of table epochs in 207 days, while the busiest PG's intervals would take 272 years. The layout is disk format: versions sit in every record entry, index key and extent ([On-disk format](on-disk-format.md#on-disk-format)), and 128-bit versions would add 8 bytes to each ([PG epochs study](../../studies/pg-epochs/README.md)).

A primary maps a write into its [chunk index](on-disk-format.md#on-disk-format) only when it commits, so until then a read finds the previous version's blocks without waiting. A member that is not the primary maps writes as they become durable, since it serves no live reads, and a restarted primary takes a new interval of each PG it leads and [peers](epochs.md#epoch-changes-and-failure-detection) before it serves. A read at a frozen version needs no ordering against writes, so any member holding that version serves it without waiting for a writer. A primary keeps an old version only while a [snapshot](block-and-snapshots.md#snapshots-and-clones) pins it.

## Every write applied once

A client resends whenever a first attempt may have committed: an acknowledgment lost with a connection or a primary, or a refusal peering may still reverse. Applying it again under a newer version would let another node's write land between the two, so a reader would see X, Y, then X again, and a resent `expect_ver` write would fail although it succeeded.

So every client write and punch carries its *identity*, the session, incarnation and a per-chunk-write request ID kept across resends, and the oldest request ID its session still has outstanding. Every disk keeps a *resend table* in its chunk index, identity → (chunk, version) for the versions it logs, and a primary looks a write up once it would order it: a version it holds answers the write with that version (OK if mapped, the outcome if pending), and no entry means the write is ordered. The contract that keeps the table small and sound:

- **An entry lives only while its disk holds the version.** Every path that drops a version on a disk (a settle, a decision's marker, replay's gating, a failed log write, a give-up) removes that chunk's entries of every earlier interval. Erring toward removal is safe: the disk then lists the chunk and answers no write of it until recovery brings the source's entries back.
- **The table holds only writes a client may still send.** Each update names its session's oldest outstanding ID, below which every ID has a final answer and is never sent again; each disk it reaches removes the session's entries in the PG below that ID and raises the session's *watermark* there. A write at or below the watermark is answered `Stale`, which the client takes as final. Without the watermark a trimmed write waiting at an unpeered primary would be ordered again; NFSv4.1 does the same per slot with `NFS4ERR_SEQ_MISORDERED`.
- **A window bounds the table.** A client assigns no ID more than `RequestWindow` (4,096) past its oldest outstanding one, and a member refuses one that does, so one unanswered write cannot pile up a hot chunk's entries past what its recovery carries.
- **A fenced session's entries go in one range removal per PG**, applied again after a replay rather than logged, since a disk holding the fence refuses the session's writes before any lookup. A disk that has not applied the fence yet may still take one of its writes, and a copy from a disk that dropped the entries brings none of them, so a recovery copy's head names the newest session table its source holds or copied under: the target's *session floor*. A store whose session table is older refuses every client write it would order and asks for the table, while as a member it still takes the session's versions.
- **The session floor lives in memory.** A store opened, after a restart or again in a running node, parks every client write until its own fetch brings the committed table, never older than one handed out, since a control-plane leader answers a fetch only once a session transaction of its own term committed.
- **Rejected for fences:** keeping the floor on disk, which needs a durable record at every raise and its replay to save the one fetch an open makes anyway; removing the entries once every node acknowledged the fence, since that count includes nodes marked down, which may still copy and order in an interval they have not left; a marker per fenced session and PG, which no point in time makes safe to remove; fetching the table before every copy, a fetch per chunk during a rebuild. The head's floor changed the recovery wire with no version of its own: the chunkstore wire has no cross-release compatibility yet, which the rolling-upgrade item of [phase 6 testing](../checklist/phase-6-testing.md) owes.
- **A recovery write carries the source's watermarks for the PG and its entries for the chunk**, those of overwritten versions too, since the target may lead the PG next; a gated copy whose interval's writes covered every block still hands the members its head. Copying only the live map's versions would forget X once Y overwrote it; copying the source's whole range would bring entries of versions the target never holds, and answer a resend OK for a version no disk holds.

Ceph answers resends the same way from its PG log and `dups` (`PrimaryLogPG::do_op`), but keeps a count of request IDs per PG (3,000 by default); trimming by the client's oldest outstanding ID means a busy PG cannot push out a write still unanswered. The MetaStore's [replay records](file-frontend-ops.md#daemon-restart-and-upgrade) do the same for metadata. A block daemon's reissue after a crash is the one resend that is a new write: the [incarnation fence](file-frontend-ops.md#daemon-restart-and-upgrade) orders the old copy before it or refuses it, so at worst the same bytes land twice.

The cost is a 65-byte `writer` entry per version in the header its first data shares, about 60 bytes of index per write until the session's next update passes it, a watermark key per session and PG, and, in a recovery write, 48 bytes per carried record: at most `RequestWindow` entries per session per chunk, so the 16 MiB frame bounds a chunk at some 60 sessions with full windows.

## Byte ranges become whole blocks at the primary

The API takes byte ranges; records, checksums, the chunk index and snapshots hold whole 4 KiB blocks. For each block an operation covers in part, the primary *merges*: it overlays the operation's bytes on the newest version of that block it has ordered (a pending write's merged block, else its live map, else zeros) and sends and logs only whole blocks, so members need no base and hold the same bytes under every version. The base must be the newest *ordered* version: in the [sub-block writes spike](spikes.md#appendix-sub-block-writes-spike)'s model, merging against the committed version lost bytes on every seed as soon as two writes to one block were in flight. Merging on the client lost bytes without compare-and-set and retried 0.64 to 1.28 times per write with it (VitastorFS merges that way); merging on every member, as BlueStore does, costs a read per member and needs identical histories ([sub-block writes study](../../studies/sub-block-writes/README.md)).

What follows from merging against pending versions:

- A write merged against a pending version is acknowledged only after that version commits, and refused if the base is, so no byte of a write that never committed survives in a later one. Across intervals peering keeps that dependency: it drops only a suffix of a chunk's pending versions, and a new primary merges only once it holds every kept version.
- A base read from disk has its CRC32C checked, and one that fails is read from another member at the same version, which serves it only while its live map holds that block at that version. The chunk's later operations wait behind the base read, so they keep their order, as Ceph's erasure-coded extent cache does.
- Each loop keeps a small cache of recently merged blocks (64, 256 KiB), valid only while the index still maps the block at the cached version, so nothing invalidates it. With the [client](file-frontend.md#client-design) sending whole blocks wherever it holds the bytes, base reads fall on write-shared files and 512-byte [block](block-and-snapshots.md#block-frontend) writes.

**Punch** zeroes a byte range as a new version: whole blocks inside the range get a punch entry, and a block it covers in part is merged with zeros like a write. Punched blocks are freed once no snapshot needs them. Punching a whole chunk deletes it and leaves a tombstone. File unlink and truncate, `fallocate` hole punches, block discard and volume deletion all free space this way ([Freeing space](freeing-space.md#freeing-space)).

## The primary's write path

A member in `maintenance` counts toward `min_live` but is sent nothing, and a PG with fewer than `min_live` live members refuses writes. The store maps a chunk's committed versions in version order and the primary replies after mapping, since a reply on commit alone would let a following read miss the write while an older version waited. One copy of the merged blocks goes to every member, as the [driver contract](modularity.md#modularity-sans-io-core-pluggable-drivers) allows. A member logs a version only from the PG's current interval in its own table and while it is an up member there, and answers once it is durable, with its disk's fill.

**A failed version ends the interval.** A version a member refuses, or that runs out of space or fails in the primary's own log, ends the PG's interval: neither it nor any later pending version of its chunk can commit, since each merged version holds the bytes of the one below and members may differ in which they logged. The primary orders nothing more in the interval, refuses the writes still waiting in its store, holds new ones, and asks for the next interval, in which it peers and leaves each pending version to [Which versions survive](epochs.md#epoch-changes-and-failure-detection). Its clients are refused, which tells them to resend, not that the write failed; should peering keep the first attempt, the resend table answers the second. A failed version keeps its number, since members may hold it. Superseding the failed versions within the interval would save a table change and a peering, but its writes can fail in turn ([Alternatives considered](alternatives-storage.md#writes-versions-and-peering)).

What peering hands back through the store (`Store.Settle`, chunk by chunk, before activation and only once every up member has persisted its missing list, so no client hears of a decision that is not durable):

- Pending versions the kept one rests on are mapped, the rest dropped. A version rests on the kept one if it is at or below it in the kept version's interval, or below such a version; one from an earlier interval with none of the kept interval above it is dropped though it is lower by number, since an interval this primary missed may have dropped it.
- A kept version's client hears OK only if the decision proves at least `min_live` copies: the up members it leaves off the list and the members in `maintenance`. A member that lists the chunk is no copy, even if it holds the version. With fewer copies the clients are refused and the versions stay kept; the primary holds the resends until recovery clears every up member's list of the chunk ([A write to a chunk a member lists](epochs.md#epoch-changes-and-failure-detection)).
- A refused version is never dropped, since only the primary that ordered it knows it was never acknowledged. So if its one holder dies the chunk is unfound, with the acknowledged versions below it, though they are whole on other disks; no operator path gives those back ([Alternatives considered](alternatives-storage.md#writes-versions-and-peering)).
- Peering decides a chunk only once none of its writes waits to be ordered and every record of it on the primary is durable or failed; the primary names the chunks only it logged (`Store.Unsettled`) and refuses to activate while one is left.

A primary that loses its lead refuses its pending versions' clients and maps them as a member would. A rebuild of the store's index ends the interval of every PG the disk leads, as a restart does. A primary whose store failed refuses everything and takes no more, leaving its versions to another primary's peering. A member that fails to log a version refuses the chunk's later versions in that interval, so it never holds one without the versions below it; telling apart only the versions merged on the failed one would track a dependency per block for a case that means the member is full or gone.

**Sends and reconnects.** A primary sends each member its writes in the order it ordered them over one connection per loop pair, and after a `PeerLost` waits `ResendAfter` (10 ms) and sends again, in order, every write of the current interval the member has not acknowledged; a write ordered meanwhile waits behind that resend, so a member never logs k.(n + 1) before k.n of a chunk. A member answers a resent version with its first copy's outcome, or OK if its index holds the version whole in the current interval, and otherwise refuses, since a multi-record version may be durable only in part. So an acknowledgment lost with a connection costs a resend, not an interval change. Until a primary has peered in an interval it holds the PG's client writes; afterwards it orders them only if it led every interval since it held them, and otherwise refuses them.

**Admission against `write_limit`.** Before it orders a write, the primary checks every disk holding one of the PG's members, down ones at their last fill, against [Write limit](capacity.md#volume-size-and-capacity). It learns each member's live blocks from every acknowledgment and the leader's heartbeat answer, its own disk's at most every 100 ms, and each disk's size, log reserve, the pool's outstanding grants and its `write_limit` from the leader's answer to its node's report ([The control-plane host](metastore-sharding.md#metastore-sharding-and-hosts)). Two windows follow from learning the limit there. After an operator lowers `write_limit`, the leader grants against the new limit at once while primaries admit plain writes to the old one until their node's next answer, up to 1 s, so plain writes can take room a raise then promised. A replica created from the answer of a leader that has not yet stepped, which lists no pool, admits against each disk's default limit until the next answer; it copies nothing meanwhile, since it holds no grants as of its intervals' tables. A refused write gets `NoSpace` unless it is a flush under a space grant, which the client flags beside `expect_ver`, or an overwrite, looked up only once a member is at its limit. Punches and recovery copies are never checked. In phase 3 the primary trusts the grant flag; phase 4's control-plane group supplies the grants to check it against.

**Tables reach a primary as deltas.** A replica applies each table as the delta from the one it holds and checks the CRC, and asks for the whole table after a gap or a mismatch; a message tagged with a newer interval from a newer table waits for that table.

## The chunk client

A client daemon reaches chunks through one `chunkstore.Client` per session incarnation, shared by the FUSE daemon and the block frontend. Exactly one per incarnation, because request IDs and every disk's trim by the oldest outstanding one are the incarnation's: a second client naming its own oldest would raise the watermark past the first's unanswered writes. Answers carry only the request ID, and a disk sends one on whatever connection holds the peer's address then, so a client's IDs also differ from those of every client its node had before, by the rule for [request IDs](wire-messages.md#wire-messages): a later session's client numbers above the one it replaces, and a process's first numbers from its start's random tag, as its MetaStore client does, since a restarted daemon has the dead one's address and a disk may answer a write the dead one sent after the restart. The client places each chunk by the hash over its node's table, sends each request to the primary that table names after a hello naming the session and incarnation, and keeps a write's bytes in a pool buffer until a final answer. Its retry rules:

- A refusal naming a newer table waits for that table and goes to its primary; one naming no newer table, or an unfound write, goes again after 100 ms doubling to 3.2 s. No reachable primary retries after 100 ms, no answer after 2 s, a lost connection after `ResendAfter`.
- A write to an unfound chunk stays outstanding until a candidate returns or an operator gives the chunk up; an unfound read completes with `EIO`, since a read is idempotent.
- `NoSpace` is final and returns `ENOSPC`. A fenced session's writes are refused and resent until the daemon replaces the client with one of its new session.
- IDs are taken in order, so a write past the window waits in the client's queue, never in the network.

## Operations on one disk

`chunkstore.Store` is the ChunkStore of one disk, driven by its owner loop with requests and disk completions. It serves every pool placed on the disk: a chunk is named by its pool and ID, which every request and every call about a chunk or a PG carries, so one pool's peering, recovery and give-ups never touch another's chunks. A write's bytes come in one pool buffer laid out from the start of its first block, so whole blocks need no copy, and each write or punch carries its volume's snapshot epoch, which is how the store learns a cut ([Snapshots and clones](block-and-snapshots.md#snapshots-and-clones)). Its contract:

- A range lies inside one chunk and is at least a byte long, or it is refused with `ErrRange` and no disk action; callers split at a chunk's end.
- A write is answered once every record holding it is durable and the chunk's earlier writes are mapped, so `Flush(cs)` adds no disk action: it completes once every write and punch to `cs` submitted before it is answered. Until a write is mapped the store keeps its buffers, and later writes to the same blocks merge against them in memory.
- Every read checks each block's CRC32C against its record header. The store keeps the last one-block record headers it read (1,024 per disk, 4 MiB, one per header LBA modulo that), so a read of a block whose header it kept issues one disk read, not two; the cleaner's free of a segment drops the headers kept from it, and a read in flight keeps its segment from being freed. The 4 MiB comes from the disk's loop pool at the first header kept; a pool that cannot hold it then turns the cache off for good, rather than search for the space at every read, and the disk's facts show `header_cache_blocks` 0. A write whose base fails or cannot be read fails (`ErrBadChecksum` or the disk's error) rather than carry rot forward; on one node the block stays unreadable until overwritten, and in a PG [read repair](#read-repair-and-scrub) rewrites it.
- A write larger than one record goes to the log as several items of one version, freeze first, and a crash or `NoSpace` can keep some of them. Live state must be what recovery produces, so the store keeps the durable items mapped: an unacknowledged large write may be partly visible, as on a local disk, and a failed one's error carries its version for compare-and-set. All or nothing would need a commit record per write, which [chunk slots](on-disk-format.md#on-disk-format) make unnecessary for whole chunks.
- Items in flight when the disk fails report `ErrInDoubt`, and the store refuses writes (`ErrUnavailable`) until it is opened again and recovery decides.
- On one node the version's interval is the store's own: 1 at each open, never below the interval of the version it increments, raised when a counter runs out. A restart may reuse the version of a write lost at the crash, which was never durable or acknowledged.
- `Seal` returns `ErrSeal` until [encoding](pools.md#when-chunks-are-encoded) exists.

**Integrity.** Each 4K block, and each 4K block of an erasure-coded shard, carries a CRC32C in its record's header in the [on-disk format](on-disk-format.md#on-disk-format), which catches bit rot, torn writes and misdirected writes. Go's `hash/crc32` interleaves three SSE4.2 streams on x86-64: 167 ns per 4 KiB block, 7× faster than a table-driven implementation ([Go CPU spike](spikes.md#appendix-go-cpu-per-operation-spike), C0); on arm64 it takes 359 ns on an Apple M4 Pro.

## Read repair and scrub

A block whose copy on a disk fails its CRC32C or its read stays bad until something writes it again, so without repair a disk holds a bad copy until a second failure needs it. Two pieces close that, both on the disk's own store:

- **Read repair.** Any read on a member that finds a bad block, by checksum or by an I/O error, the client's read at the primary, a read served for another member, recovery's source read or the scrub's, has its replica ask the PG's other up members in turn for that block at its version, with the at-version read a [merge's base fetch](#byte-ranges-become-whole-blocks-at-the-primary) sends, which a member serves only while its live map holds the block at that version. The answer is checked against the checksum the local record header holds, when that header is sound, and logged as a copy entry, the cleaner's own ([Log cleaning](log-cleaning.md#log-cleaning)), whose source is the bad block: once durable it points every map, live or frozen, that still stores the block there at the new copy, and replay does the same, so a newer version mapped meanwhile wins and the repair writes nothing over it. A drive remaps a sector on write, and the log never writes in place, so the new copy lands on sound media. A client read at the primary waits for the fetch and is answered with the fetched block; any other read fails as before and the repair runs behind it. When no member holds the block at that version, because each refused or none is up, the block stays bad and counts as unrepaired, the read fails with `EIO`, and the next read or scrub pass tries again; a newer version in flight makes the old one moot once it maps.
- **Scrub.** Each store reads every block of its chunks' live maps once per `scrub_period`, 7 days, Ceph's deep-scrub interval, in index key order from a chunk chosen at random at each open, so restarts more often than the period still cover the disk evenly without a persisted position. Each second it may read its live blocks divided by the period, about 14 MB/s on a full 8 TiB disk, one chunk at a time, and nothing while the cleaner is short of room, so it costs a client at most one chunk read queued ahead of its own. What it finds goes through read repair, and its checksum failures and I/O errors count toward the [failing-disk rule](operating.md#alerts-and-capacity) as a read's do.

Repair needs no protocol step: it rewrites bytes the disk already holds under the same version, so which members hold which versions, what `models/epoch` tracks, never changes, and its fetch is the base fetch's read. A block only a snapshot still holds, overwritten since, is read by no scrub, and a segment the cleaner quarantined keeps its state after repair moves its blocks out ([phase 6 repair](../checklist/phase-6-repair.md#phase-6-metadata-repair-automation-and-overrides)).

## Placement groups

Chunks are not placed one by one. Each chunk hashes into one of a fixed number of PGs in its volume's [pool](pools.md#pools-and-redundancy), as in Ceph, and placement is decided per PG. The hash spreads a volume's consecutive chunks over many PGs, and so over every disk of its pool, so a volume is not bounded by any one drive ([Volume size and capacity](capacity.md#volume-size-and-capacity)). The PG is also the unit of recovery and rebalancing: adding a disk moves whole PGs onto it, never single chunks. The hash function and bit layout are disk format and never change.

Each pool's `pg_count` is a power of two, sized so that each disk holds around 100 PG members summed over all pools (`pg_count × width ÷ disks`); unset, it is the smallest power of two giving each disk at least 100 members of the pool alone, 2048 for a 3-replica pool on 60 disks. It grows only by doubling, since a halving would merge PGs: a PG is one contiguous range of the hash's top bits, so doubling splits PG `p` into `2p` and `2p + 1` without rewriting the per-disk index.

**The placement table** maps each PG to its members in order (its primary is the first member up), and to its interval state: the current and last activated interval, the members and `min_live` of intervals since, a pin flag, whether its primary reported the current interval recovered, and which members are *leaving* during a move or refill. Each pool's part carries its split epoch, and the table a *table epoch*, its version. Its size follows the pools' PG counts and widths, not the data: 2048 `rep3` PGs take 52 KiB and a 4096-PG `ec16-2` pool about 404 KiB, whether the cluster holds 1 GB or 100 TB. So it is **not sharded**: it lives in the single control-plane Raft group, every node caches a full copy, and it changes on pool, disk and node events and on primaries' activation and recovered reports, never on the I/O path. Every change raises the table epoch, but only a change to a PG's members, their order, live or leaving marks, its pool's `replicas` or `min_live`, a split, or its primary's request starts a new interval of that PG ([Epoch changes](epochs.md#epoch-changes-and-failure-detection)), and a member rejects only requests from an earlier interval of their PG.

Nodes never compute placement themselves: they apply the leader's delta, as Ceph's daemons do with incremental maps. Each entry carries its interval number, so a node that skips tables loses nothing, where Ceph's daemons walk every map to work out each PG's interval; deltas only save bytes. In the [PG epochs spike](spikes.md#appendix-pg-epochs-spike), a homelab year with moves staged one per table pushed 2.25 GB of whole tables to 10 nodes against 105 MB of changes; activation and recovered reports change an entry at most once per interval each, at most tripling that.

**Why a computed table.** A computed table gives exact balance on small clusters with mismatched disks, where a placement function every node evaluates (Ceph CRUSH, Weka's algorithmic ownership) leaves disks unbalanced; Ceph patches that with `pg-upmap` exception tables written by a balancer, so in practice it runs a table too, and warns that on mismatched devices a tight deviation can leave it "shuffling data forever". At thousands of disks the table and its recomputation would grow enough to revisit computed placement; that is outside the target. What does grow with data lives elsewhere: each disk keeps its own [index](on-disk-format.md#on-disk-format) of the chunks and shards it holds, and file-to-inode metadata lives in the sharded MetaStore.

## Computing the next table

`chunkstore.Next` in `placement.go` is a pure function of the previous table and the cluster's state, deterministic (ties go to the lowest disk ID, then PG number, and no map order enters it), in two steps:

1. **Refill** every missing member, never held back. A member is missing once its disk has left the pool or lost its log, once it has been down `refill_after` (or `degraded_refill_after` in a PG below `min_live`) unless peering waits for it anyway ([Failure detection](epochs.md#epoch-changes-and-failure-detection)), or once its PG is `Stuck` and it sits on a full disk lacking copies ([A member on a full disk moves before the report](epochs.md#epoch-changes-and-failure-detection)). An up leaving member takes a missing member's place if it can; otherwise a new member goes onto the eligible disk furthest below its target, replacing a member whose disk has left the pool and standing beside one merely down or full, which may hold a chunk's last copy and so stays as a leaving member ([A refilled member stays a source](epochs.md#epoch-changes-and-failure-detection)).
2. **Balance**: while a disk is outside its fill margin, move one member of an unpinned PG from the disk furthest above its target to the eligible disk furthest below, without leaving the destination higher than the source. Greedy moves alone stall where the failure-domain rule leaves the only way in through a full disk: under `rep2` on three nodes, a disk whose every PG has its other copy on one node can shed only to the third node's disk, which first has to shed to that node. So when no greedy move exists, a move brings a disk outside its margin nearer it without taking another outside its own, and failing that a disk at its margin's top that such a move needs first gives a member to a disk below its target. Each move lowers a well-founded measure, so the loop ends.

Lowering `replicas` narrows a PG through a move's removal, one member per recovered report, never a deletion: a refill member may still be recovering and the table cannot tell, so deleting a live member could delete the only complete copy. Only a member whose disk has left the pool is deleted at once. The leader allows `max_moves` (1) balance moves in flight across the cluster, as Ceph's `osd_max_backfills` of 1 does per OSD, since a move copies a whole PG while it serves; the count is cluster-wide because pools share disks and choose moves pool by pool. A move that cannot end, because another member of its PG is down, holds that budget until the member returns or its disk is declared lost: it slows moves, never refills or data.

### A move adds the new member before it removes the old one

A move, from balance or off a draining disk, adds the destination and marks the member it replaces *leaving*, in one table that starts an interval. It starts only on a PG whose entry records a recovered report for its current interval with its members unchanged since, so every member is complete; the one exception is refill's park of a member on a full disk. Until the move ends the PG is one member wider: the leaving member acknowledges every write and is a recovery source, the new one counts toward `min_live` while it recovers, balance counts the leaving member as gone, and the failure-domain rule ignores it, so a move between two disks of one node works on 3 nodes. The first table after the current interval's primary reports it recovered removes the leaving members, unless that table marks another member down or in `maintenance`. Any change that lets a member miss writes starts an interval and so voids an older report, which would otherwise remove the leaving member while a member that missed writes still recovered.

A swap in one table would leave the chunks written before the move with one copy fewer on every routine move, since recovery copies only from the current interval's members and past intervals' lists are dropped at activation. Ceph keeps its old acting set as `pg_temp` until backfill ends, and CockroachDB adds a learner before removing the old replica, for the same reason. A leaving member stays while it is down, however long, and goes without a report only once its disk leaves the pool. The cost is a second interval per moved PG and a PG one member wider while it copies. The model does not cover a holder that truly dies (`LoneCopy` in `models/epoch/epoch.tla`).

### Pins and drains

An operator pins a PG with `rock-solid pg pin <pool> <pg> [<disk,...>]`, clears the pin with `rock-solid pg unpin <pool> <pg>`, and reorders it unpinned with `rock-solid pg edit <pool> <pg> <disk,...>`. An edit only reorders the PG's current members: one that changed the disk set would drop a member with no leaving mark to keep it until its replacement recovered, and could lose a last copy, so moving a PG off a disk is a drain's work. An edit naming more disks than the pool's width, a disk twice, or more per failure domain than `max_per_domain` allows is ignored, pin and all. Balance never moves a pinned PG's members, but refill still replaces a missing one, since a pin must not leave data on a lost disk.

A drain is a mark on the disk in the membership record (`rock-solid disk drain <disk>`, `rock-solid disk undrain <disk>`): the disk's target becomes 0, so balance moves its members off while they serve and refill puts nothing on it. A drain goes on while a disk of the pool has no known size after a failover ([Volume size and capacity](capacity.md#volume-size-and-capacity)), its moves going only to sized disks; balancing, which evens the fill of the disks that keep their members, waits until that disk is sized or sheds its members. The leader refuses a drain while placement finds no destination for some member of the disk, as on three nodes under `rep3`, since a drain that cannot finish would only stop refills onto the disk. It finishes once no PG names the disk, a leaving member or a past interval included; a pinned PG holds it until an operator edits or unpins that PG. Removing the drained disk from the pool is refused until then, and the refusal says how many PGs still name it, which is how an operator follows a drain. Removal is final: the drive returns only formatted again, under a new disk ID.

### Targets and margins

A disk's target is its [capacity](capacity.md#volume-size-and-capacity) for the pool, water-filled over failure domains so that no domain is asked for more than `max_per_domain` of a PG's width, and split within a domain by capacity. Capacity counts the pool's own data as held, so a finished move does not shift the targets; targets by free room shifted with every move, and after a disk was added settling took 1.5 to 2 times the moves and 3 to 5 computations, against 2 by capacity ([capacity conditions study](../../studies/capacity-conditions/README.md)). A target proportional to size alone cannot be met when failure domains differ (under `rep2`, nodes of 0.7 and 2 GB each hold a copy of every PG), and in the [capacity model spike](spikes.md#appendix-capacity-model-spike) a loop aiming at it never converged, while capped targets reached the pool's [balanced capacity](capacity.md#volume-size-and-capacity) within 1%.

A disk's *fill margin* is max(5% of its target, 1 member). The 5% is Ceph's balancer deviation of 5 PGs at about 100 per disk and CockroachDB's rebalance threshold. The floor is needed because a 0.5 TB disk beside 8 TB disks has a target of 10 to 20 members, which no single move brings within 5%: without it the loop stopped outside the margin in 15 to 18 of 200 random tables. Balance takes its source from the disk furthest above target even inside its margin, as Ceph's balancer does once only underfull disks remain: that left available + held a median 0.8 to 1.2% under balanced after a disk addition, against 4.3 to 4.6% taking sources only from disks above their margins, for 11 to 17% more moves. Once converged, available + held ≥ balanced ÷ (1 + the pool's largest margin), less the few blocks the figures lose rounding down to whole blocks: it is met with equality when the disk with the largest margin sits a whole margin over its target and sets available. With shards and `max_per_domain` above 1 (phase 10), two shards of a PG never share a disk and a PG's first `replicas` members sit in distinct domains.

## Map

| What | Where |
| --- | --- |
| Data-path protocol, intervals, peering, recovery, moves | `models/epoch/epoch.tla`; [Epoch changes](epochs.md#epoch-changes-and-failure-detection) |
| Per-disk store, merging, settle | `internal/chunkstore` `store.go`, `store_peer.go`, `versions.go` |
| Replica: ordering, sends, commit, admission | `replica.go`, `replica_peer.go`, `fill_view.go` |
| Resend table and watermarks | `resend.go`, `sessiontable.go` |
| Chunk client | `client.go` |
| Placement computation and table deltas | `placement.go`, `table.go` |
| Settings | `CHUNK_SIZE` 4 MiB, `RequestWindow` 4,096, `ResendAfter` 10 ms, per pool `pg_count`, `replicas`, `min_live`, `max_per_domain`; cluster `refill_after`, `degraded_refill_after`, `max_moves` 1, per disk `write_limit` |
| Records and index on disk | [On-disk format](on-disk-format.md#on-disk-format) |
| Open: chunkstore wire compatibility across releases | rolling-upgrade item of [phase 6 testing](../checklist/phase-6-testing.md) |
