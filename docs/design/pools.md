# Pools and redundancy

Redundancy is set per **pool**: a named set of placement groups that share one redundancy scheme, one failure-domain rule and, optionally, one class of disk. Every block volume and RWX filesystem belongs to one pool, named by its StorageClass:

```yaml
kind: StorageClass
metadata: { name: footage }
parameters: { pool: ec4-2 }
```

Pools are cluster objects stored under `ctl/pool/` in the control-plane group, and are to be a `Pool` custom resource (not built yet). Installation creates `rep3` as the default pool. Erasure coding is phase 10 of the [roadmap](roadmap.md#roadmap-and-open-questions): until then a pool holds copies only, and [When chunks are encoded](#when-chunks-are-encoded) and the `ec` presets are its design.

## Happy paths

**Creating a pool.**

1. The operator names a preset or sets the settings below; every unset one takes its default.
2. The rules (below) are checked against the disks that have joined, and a refused setting is named in the error. With no `pg_count` given, a new pool is refused while a node heard from has drives that have yet to join ([Sizing a pool on new drives](#sizing-a-pool-on-new-drives)).
3. Creating it through the CLI prints (not wired yet), for every failure domain, its capacity, its load at balance and the room it strands, and how many node failures the pool's copies and shards survive, and asks for confirmation when a domain would strand more than half its capacity ([Confirmation](capacity.md#volume-size-and-capacity)).
4. The control plane places the pool's PGs on its disks.

**A write.** The write goes to its chunk's PG primary, which sends it to the other members and acknowledges it once every live member holds it ([The primary's write path](chunkstore.md#data-layer-chunkstore)). A PG with fewer than `min_live` live members accepts nothing until a member returns or a refill adds one.

**A planned reboot.**

1. `rock-solid node maintenance <node> --for <duration>` ([Actions](operator-tools.md#actions)) marks the node's members in maintenance.
2. Writes stop waiting for them, and the node's PGs accept writes on the copies left, the marked members counting toward `min_live`.
3. The node reboots. Its disk's first heartbeat that shows nothing wrong after `node_down_after` of silence ends the mark, and its members peer and recover what they missed.

**A chunk's life in an erasure-coded pool.** It is written as copies, or encoded at once when written whole; it is encoded once idle for `seal_after`; an overwrite turns it back into copies first ([When chunks are encoded](#when-chunks-are-encoded)).

## Promises

- **Defaults never lower how many failures data survives.** Every pool setting is the user's choice; the defaults suit a small team that wants its data protected but watches cost, and otherwise pick the option that uses less space.
- **An acknowledged write is on at least `min_live` clean copies** in the interval that acknowledged it, members in maintenance counting toward that number, so a write taken under a maintenance mark is on fewer copies until the node returns (`AckedOnMinLive` in `models/epoch`).
- **A PG below `min_live` serves nothing**, reads included, so no write lands on too few copies and no primary left alone reads on after the PG moved on (`OneReader`).
- **A chunk survives the same number of failures in either form** (phase 10): an erasure-coded pool keeps `parity + 1` copies by default, and an encoding commits only once every shard is durable.
- **A layout's limits are stated, not raised as alarms** (not wired yet): the CLI and `rock-solid pool status` say how many node failures each pool survives and which single losses leave its PGs degraded.

## Failure classes

| Failure | Mechanism | Property | Configurations |
| --- | --- | --- | --- |
| Members down below `min_live` | The PG refuses writes and reads; down members refilled after `degraded_refill_after` | `OneReader`, `NothingCommittedDropped` (`models/epoch`) | `neg-read-below-min-live`, `neg-current-min-live` |
| A maintenance mark whose node never returns | The mark ends at its deadline as down, in a new interval, and `refill_after` counts from there | `AckedOnMinLive` | `neg-expiry-keeps-interval` |
| A write acknowledged under a mark, then the marked node back after a reboot | The mark ends at the node's return in a new interval, which peers and recovers what the node missed | `NothingCommittedDropped`, `ReadsAcked`, `ReturnedRecovers` | `ci-maint-return`, `ci-maint-return-primary`, `ci-maint-return-primary-live`, `ci-maint-return-then-other` |
| A write while a member in maintenance lists its chunk | The write waits for the chunk's recovery | `PrimarySource` | `ci-lone-clean-maint` |
| A control-plane failover during a mark | Deadline kept as time left, rewritten each minute; a marked disk's silence committed when it is found | None (no spec checks this yet) | `TestDeadlinesSurviveFailover`, `TestMaintenanceReturnSurvivesFailover` |
| A member down when a chunk is encoded, or a crash mid-encoding (phase 10) | Copies kept until every shard is durable; encoding deferred until recovery | None (phase 10 model) | None |
| A disk lost in a one-copy pool | Its chunks read `EIO`; the pool lists the volumes affected; `locality: node` keeps the loss to one node's volumes | None (no redundancy to check) | None |
| More node failures than a layout survives | Stated at creation and in `pool status` | None (a fact of the layout) | None |

## Settings

Settings, defaults and creation rules are `internal/chunkstore/pool.go`.

| Setting | Default | Meaning |
| --- | --- | --- |
| `replicas` | 3; `parity + 1` in an erasure-coded pool | Copies of a mutable chunk, 1 to 3 |
| `sealed` | `replicated` | Layout of a chunk that is no longer being written: copies, or `ec` with `data` and `parity` shards |
| `encode_on_write` | On | Encode whole new chunks as they are written, skipping the copies stage |
| `seal_after` | 1 hour for files, 24 hours for block | Idle time before a chunk held as copies is encoded |
| `min_live` | `min(replicas, 2)` | Live PG members needed to serve reads and writes, 1 to `replicas` |
| `failure_domain` | `node` | `node` or `disk` |
| `max_per_domain` | 1 | Shards of one PG allowed in one failure domain |
| `locality` | `node` with one copy, `spread` otherwise | Keep each volume on one node, or spread it over every disk |
| `overcommit` | On | Let volume sizes add up to more than the pool holds |
| `write_limit` | Per disk by segment size: 90% on disks of 128 GiB and up, 85% from 64 GiB, 80% from 32 GiB, 65% from 16 GiB, lower below, always under the disk's room | Disk fill past which writes that add data are refused; see [Volume size and capacity](capacity.md#volume-size-and-capacity) |
| `disk_class` | Any | Only disks of one class, such as NVMe. A disk's class is the one its node reports when the disk joins the [disk record](epochs.md#epoch-changes-and-failure-detection), committed with its entry. A change drains the disks of other classes that hold the pool's members: each member moves off as a [drain](chunkstore.md) moves it, never swapped out in one table. An emptied disk of a class no pool takes is removed with no drain, as no placement can use it |
| `pg_count` | The smallest power of two that gives each disk at least 100 members | Power of two; see [placement groups](chunkstore.md#data-layer-chunkstore) |

### Sizing a pool on new drives

The default `pg_count` goes by the disks there are as the pool is made, and nothing raises it later but an operator, who can only double it. A new drive becomes a disk once its node has read its start and its [format](disk-recovery.md) is on it, seconds to minutes after the node starts, and one that [something else holds](operating.md#node-facts) only after that lets go. So a pool made meanwhile would keep too few placement groups for good: 128 rather than 512 with one of four drives ready on each of three nodes.

Each node's report to the control plane therefore tells, from its first one on, of every drive its command line names that is neither opened nor failed: a count of those under format, and by device those it has yet to read, with the path and the holder of one that is held. `pool` with no `-pg-count` for a pool that does not exist yet is refused while there is any, except a drive whose disk the record holds: the size counts that one already, and a node that restarts cannot tell its old disks from new drives until it has read them. The refusal names the nodes, how many drives each formats or reads, each held drive with what holds it, up to 8 of each kind and the rest as a count, and both ways on: run it again, or give `-pg-count`. A pool no wait can make valid is refused for that instead: a reserved ID, a setting out of range, or fewer failure domains than its width, those with only drives yet to join counted. Every voter keeps what the reports it hears say, so a new leader that nodes reported to while it followed has it at once. A drive that such a report calls open, but the record has no disk of, ended its format while no voter led: it is waited for too, until its node reports to the leader, which records it or refuses its log. One that has not heard from a node with a disk in the record, as after a restart of every daemon, knows nothing of new drives beside that disk, so it waits for the node's first report, for `node_down_after` from its lead at most. The same goes for a node it last heard from longer ago than that, while it followed. A leader that was [cut off itself](failure-detection.md#a-leader-that-was-cut-off-itself), or stood still, heard nothing though its nodes spoke, so the wait starts again from the end of that. Past the wait, a silent node no longer counts.

A node whose first drives still format has no disk, so the record does not name it, and an install is when nodes are like that. So the promise names no node: a leader makes a pool without `-pg-count` only once every running node it can reach has had the time to tell it of its drives (`nodeWait` in `internal/meta/poolwait.go`). It waits after it started, after its loop stood still, and after it lost most of the nodes, which is when it hears none, or fewer than half of those that spoke within `node_down_after`, for two heartbeats. The loss lasts until one of them is back, however long that takes, and one that begins before the wait after another is over counts from the start of the first, as a node may have been back in neither gap. A lone voter cut off from the storage network, three voters that hear each other but no node, and a voter that still hears the node of its own machine all count as such. The last of these goes by its own node alone once the others have been silent for `node_down_after` and the wait is over: it can't tell them from dead ones, and would otherwise refuse for ever.

| When | How long a pool without `-pg-count` waits |
| --- | --- |
| No node is heard | Until one is. Nothing tells a dead network from dead nodes, and the refusal says so |
| A node is back after a loss, or is the first one heard since the voter started | As long as the loss was, 2 s at least and 8.5 s at most |
| The machine was suspended, or moved to another host, which its clocks may not show | 8.5 s |
| Losses that follow each other before the wait is over | Until the leader heard its nodes for 17 s in all (`DoubtMost`), from when on it waits for none until it has gone one wait with no loss. Up to 75 s in the simulated cases |
| A change of leader | Not at all: every node reports to every voter each second, so one that followed heard them all |
| One node that comes and goes while the others stay | Not at all, but as after a loss when another node died for good just before the last loss |

The wait is as long as the loss because that is how far apart live nodes come back: TCP doubles the pause before each new try, so a connection that was dead for some seconds may sleep as long again. 8.5 s is what a live node may take at most, [as after any cut](failure-detection.md#a-leader-that-was-cut-off-itself), and 17 s is twice that. An install whose nodes start seconds after its voters waits as well, up to 8.5 s from the first node's report, which is when the others are most likely still to come.

A drive that hangs, or a held one that is not the cluster's, holds the pool back until the operator gives `-pg-count` or takes it off the node. That is the price of not telling a wrong drive from a late one, so the refusal names it. The node looks for the holder once, as it starts: a mount, a RAID or device-mapper volume, or a process that has the drive open. The search goes through the host's processes once for all held drives, and beside the node's loops: with thousands of open files it takes long enough that a node silent meanwhile would have its disks marked down, so the first reports name the drive alone. From a container the node sees no process or mount of the host, unless they are shared with it, and nowhere does it see swap or a killed daemon's last I/O, so it then says that it cannot see the holder and what that may be.

What it does not see, and sizes the pool without:

- **A node with no disk yet that has not started, or that the leader cannot hear** while it hears others. Nothing names it.
- **A node whose connection still fails when the 17 s are over,** in a cluster whose connections fail again and again.
- **A node whose try falls into a break of under 2 s just after a longer loss.** It tries again only seconds later, and the leader can't tell so short a break from late reports, so it waits no longer for it.
- **A node silent for `node_down_after` or longer,** once the leader has led, and been in touch, for as long.
- **A node that died less than `node_down_after` ago.** Its last report still counts, and names no drive it will come back with. Until its next report the leader cannot tell it from a live one, whose reports are a second apart. A new leader heard the same reports while it followed, so it knows no more.

Give `-pg-count` when more of the cluster is still to come, and start a node that gets new drives before the pool is made.

An upgrade changes no field's meaning: a leader of an older build ignores the list at the report's end and waits for drives under format alone, or for none, as it did, and a node of an older build sends none.

Rejected: ending the wait once every node known has spoken, as a voter that started again knows of no node but those in the record, and one may have started during a cut; 2 s after every loss, as nodes come back up to 4 s apart after a long one; 8.5 s after every loss, as a leader that stood still for 1.6 s would hold back a cluster that lost nothing for as long; starting the wait again with each node that comes back, as one flapping node would hold every pool back; no end to the wait, for the same reason; refusing for a node whose last report is more than a second old, as one late report would then refuse a pool on a healthy cluster, and a node that died within the second would still slip through; counting held and unread drives among those under format, with no list, as the leader could then neither name a held drive nor leave out the disks it knows, and a disk held after its node restarted would block every new pool; counting drives yet to join as disks, since one may fail its format, and a pool's layout is checked against disks with a size; holding the command until they have joined, as the command line gives up after 30 s and the operator would see nothing; and raising `pg_count` as disks join, which splits every placement group of the pool, a decision of the operator's.

**Presets.** Names follow `rep<copies>` and `ec<data>-<parity>`; any combination within the rules below is allowed. A preset sets `min_live` to its default with the copies, so a pool changes from any preset to any other, and one set to a preset again loses a `min_live` set by hand.

| Pool | Copies | Shards | Survives | Failure domains needed | Usable / raw, encoded | Suits |
| --- | --- | --- | --- | --- | --- | --- |
| `none` | 1 | None | Nothing | 1 | 1 | Caches, CI scratch, apps that replicate themselves |
| `rep2` | 2 | None | 1 failure | 2 | 1/2 | Two storage nodes plus a [metadata-only node](#one-copy-pools-and-locality); re-creatable data |
| `rep3` (default) | 3 | None | 2 failures | 3 | 1/3 | Block volumes, databases |
| `ec2-1` | 2 | 2 + 1 | 1 failure | 3 | 2/3 | Media, photos and backups on a 3-node cluster |
| `ec4-2` | 3 | 4 + 2 | 2 failures | 6, or 3 at 2 per node (then 1 node) | 2/3 | Media, backups and S3 |
| `ec16-2` | 3 | 16 + 2 | 2 failures | 18, or 9 at 2 per node (then 1 node) | 8/9 | Archives on a large cluster |

"Usable / raw" counts encoded data; data held as copies (being edited, or idle for less than `seal_after`) costs `replicas` times its size.

**Rules checked when a pool is created.**

- **Width fits.** Copies always sit in distinct failure domains. Shards may share one up to `max_per_domain`, but never a disk, so a domain takes at most min(`max_per_domain`, its disks) shards of a PG, and the sum over the domains must reach `data + parity`, counting only disks of the pool's class.
- **Node tolerance is printed** (not wired yet). With `max_per_domain` above 1, one node failure takes out several shards of a PG, so an encoded chunk survives `⌊parity ÷ max_per_domain⌋` node failures: `ec4-2` at 2 per node fits on 3 nodes and survives one (as Ceph's `crush-osds-per-failure-domain` does), `ec16-2` at 3 per node fits on 6 and survives none. The CLI and `rock-solid pool status` state, for every pool, how many node failures its copies and its shards survive (none under `failure_domain: disk`, which keeps no PG's members on distinct nodes), and name each single loss after which the survivors cannot hold a PG's width, such as any node of `rep3` on three nodes: "losing node A leaves its PGs degraded until it returns". Such a loss is a fact of the layout, not a [condition](capacity.md#volume-size-and-capacity).
- **Settings in range.** `replicas` 1 to 3; `min_live` 1 to `replicas`, as Ceph bounds `min_size` by `size`; `pg_count` a non-zero power of two, which later only doubles; `write_limit` above 10%, so that `NearFull` has a range below it, and at most 100%. Until erasure coding arrives in phase 10, `sealed: ec`, `data`, `parity` and `encode_on_write` are refused.
- **Shape is fixed, the rest is not.** `data` and `parity` are fixed at creation, as in Ceph; to change them, [move the volumes](#moving-a-volume-to-another-pool) to another pool. Every other setting can change later; a change to `replicas` or `min_live` starts a new [interval](epochs.md#epoch-changes-and-failure-detection) of each of the pool's PGs.

## Overwrites only ever hit copies

A 4K overwrite in a 4 data + 2 parity stripe reads the old block and both parity shards, then writes the block and two new parity shards, which must land together on three nodes or leave a write hole after a crash: 3 reads and 3 cross-node writes, where three copies cost 3 writes and no read. So a chunk in an erasure-coded pool takes one of two forms, `replicas` copies or `data + parity` shards, and is only overwritten as copies. It is encoded when it is written whole or once it goes idle, as [Windows Azure Storage](https://www.usenix.org/system/files/conference/atc12/atc12-final181_0.pdf) does with its extents.

**Encoded chunks need no write quorum.** An encoding commits only once all `data + parity` shards are durable, and only then are any copies dropped; a PG with a member down writes copies and defers encoding until recovery. An encoded chunk stays readable while any `data` of its shards survive. Ceph recommends `min_size = k + 1` for erasure-coded pools because it accepts writes to a stripe while only `min_size` shards are live; an encoding here waits for every shard, so the rule does not arise.

## Writes and `min_live`

A PG with fewer than `min_live` live members rejects writes rather than accept them onto too few copies, and reads too, since peering skips such an interval and a primary left alone in it could read on after the PG moved on ([Reads](epochs.md#epoch-changes-and-failure-detection)). A member that joined after a write's interval holds no copy of it until recovery reaches the chunk, so a write to a chunk an up member lists waits for that recovery ([A write to a chunk a member lists](epochs.md#epoch-changes-and-failure-detection)). A stopped PG waits for a member to return or a refill to add one, which counts as live while it still recovers; its down members are refilled after `degraded_refill_after` (1 minute) rather than `refill_after` ([Failure detection](failure-detection.md#failure-detection)). So under `rep2`'s default of 2 a PG serves nothing while either of its disks is down, for up to a minute plus a peering.

**Maintenance trades copies for availability, for a while.** The mark takes the node's members out of the live set, so writes stop waiting for them, but they still count toward `min_live`, so the node's PGs accept writes on one copy until it returns and resyncs. The operator chose that exposure until the mark's deadline, and [peering](epochs.md#epoch-changes-and-failure-detection) counts members in `maintenance` the same way, so it never skips an interval that accepted writes under the mark. Setting `min_live: 1` permanently takes the same exposure for unplanned failures, the setting Ceph users most often report losing data with.

**How a mark ends.** At `-end`, at its deadline, or when its node is back, whichever comes first. A node is back at its disk's first heartbeat that shows nothing wrong after `node_down_after` of silence, the heartbeat that would mark a down member up ([Failure detection](failure-detection.md#failure-detection)), so a rebooted node recovers at once, with no operator there to end the mark; a node that never goes silent keeps its mark until `-end` or the deadline. At `-end` or the deadline each member is marked up if its disk heartbeats and down otherwise, from which `refill_after` counts: a mark that never ended would keep a lost node's PGs on fewer copies with no refill. The deadline is kept in the disk record as the time left, rounded down to a minute and rewritten each minute, as a down mark's age is ([Failure detection](failure-detection.md#failure-detection)), so a control-plane failover moves it by at most a minute plus the failover.

**Only an up member enters maintenance.** The epoch change model allows a mark from up to `maintenance`, from there back to up, and to down as an expired mark on a node that does not return. A down member has already missed writes, so the mark would save it no copying, while counting it toward `min_live` would reopen a stopped PG on fewer copies, a choice `min_live` exists to make, and would hold off its refill.

**The mark ends when the node is back, not when a command says so.** A forgotten mark would leave a healthy node's PGs writing to fewer copies until the deadline, so the operator's deadline can be generous. Only `node_down_after` of silence counts as having been away: a mark on a node still up must last until the operator stops it, and neither a stalled disk nor a probe left unanswered is a reboot. A daemon restarted within that time therefore keeps its mark, as does a node whose return fell in the first seconds of a new control-plane leader that had not seen it silent; both end at `--end` or the deadline. Rejected: ending the mark at a new run ID or boot ID, which would catch those two but end the mark at a first restart when the operator planned several. Each disk of the node ends its own mark, so a drive that did not survive the reboot stays marked, and is not refilled, until the deadline.

## When chunks are encoded

In an erasure-coded pool, a chunk's copies sit on the first `replicas` members of its PG and its shards on all `data + parity` members, so changing form moves no data between PGs. Shard `i` is the chunk's `i`-th contiguous byte range, so a 4K read of an encoded chunk touches one disk; a read whose shard is lost fetches `data` other shards and decodes. A chunk is encoded only if its shards, each rounded up to a 4 KiB block, take less space than its copies, so a small file's only chunk stays as copies: in `ec4-2` every file up to 8 KiB (a 1.5 KiB file costs 8.1 times its size, 5.4 times what the pool promises), in `ec16-2` every file up to 24 KiB. Encoding is Reed-Solomon (`klauspost/reedsolomon`, pure Go with SIMD assembly).

1. **On write** (`encode_on_write`). The daemon's [write-back buffer](file-frontend.md#client-design) collects a file's writes chunk by chunk. A chunk that held no data when the file was opened is encoded by the daemon once it fills, each shard sent straight to its member, and the primary commits the encoded version once every member holds its shard. In `ec4-2` the data then crosses the network once, at 1.5× its size, where copies-then-encode costs 3× and then 1.5× more. Chunk 0 waits in the buffer until `close`, because many writers patch the file's header last (the `mdat` size in MP4 and MOV, WAV sizes, zip local headers), and a patch to an encoded chunk would send it back to copies; at `close` it and the file's last partial chunk are encoded the same way. S3 objects take this path too. Chunk 0 flushed early by buffer pressure is written as copies and encoded once idle. This is the path for write-once data such as a studio's footage and photos.
2. **When idle** (`seal_after`). Everything else is written as copies: overwrites, files several nodes are writing, chunks flushed early by `fsync` or a full buffer, and block volumes. Each primary encodes the chunks not written for `seal_after`, every [frozen version](block-and-snapshots.md#snapshots-and-clones) of a chunk along with its live one, and commits the encoded version once every shard is durable; each member then replaces its copy with its shard.
3. **Back to copies on overwrite.** A write to an encoded chunk first turns it back into copies: the primary reads `data` shards, writes the copies, then applies the write, and the chunk is encoded again once idle. That costs a full chunk read and a replicated chunk write. Editors write new files rather than patch footage, so media rarely pays it; a database on a block volume pays it on the first write to each idle chunk, which is why block chunks wait 24 hours before encoding.

## One-copy pools and locality

`none` keeps one copy of everything. With `locality: node`, its default, each node has its own PGs, and a volume is placed on one node (the node of its first pod, through CSI's `WaitForFirstConsumer`) with its chunks hashed over that node's PGs only. Losing a disk then loses part of that node's volumes only; reads of the lost chunks return `EIO`, and the pool lists the volumes affected. Pods on other nodes still reach the volume over the network. With `locality: spread`, a volume uses every disk, and any disk loss takes part of every volume in the pool.

**Metadata is not pooled.** Pools set the redundancy of data only. MetaStore shards and the control plane are always 3-voter Raft groups, whatever pool their files use: metadata is small, and losing a directory loses every file under it. A cluster therefore needs three nodes that hold metadata. Every node holds metadata, and a node can hold metadata without data disks (`rock-solid node -role meta`, which its heartbeat reports, so the leader drains its disks for as long as it does and places no member on them). A two-node cluster adds a small third machine, such as a single-board computer with an SSD, and runs `rep2` or `none` pools on the other two.

## Moving a volume to another pool

A pool's `data` and `parity` are fixed, so changing them means moving each volume to another pool. Snapshot and restore could do that, but the result is a new PVC, and Kubernetes does not let a PVC change its StorageClass, so the application would have to stop and rebind its claim. Instead a volume moves in place, keeping its `volume_id`, PVC and inode numbers, by reusing the [snapshot](block-and-snapshots.md#snapshots-and-clones) machinery:

1. A [cut](snapshots.md#the-cut-is-taken-at-the-storage-nodes) at snapshot epoch E holds the volume's writes at their primaries.
2. One transaction points the volume record at the new pool, with the old pool at E as its source.
3. Writes go to the new pool's PGs, while a read of a block not yet written there falls through to the old pool at E.
4. A background copy finishes the rest, as a flatten does.
5. The source pointer is dropped and the old pool swept.

Chunk IDs are the same in both pools; only the PG changes, so a chunk's [versions](chunkstore.md#data-layer-chunkstore) in the new pool follow its new PG's intervals and are never compared with the old pool's: reads fall through by snapshot epoch, and an `expect_ver` from before the move fails. Snapshots taken before the move stay in the old pool, since each snapshot record names its pool, and keep their space there until deleted. Until the copy finishes, the volume uses space in both pools, and reads of uncopied blocks take an extra hop. Moves reuse the cut, read-through and flatten code and its simulation coverage, so they ship with snapshots, in phase 11.

In Kubernetes, a move starts when a `VolumeAttributesClass` with a different `pool` parameter is applied to the PVC: the driver advertises the CSI `MODIFY_VOLUME` capability and starts the move in `ControllerModifyVolume`. The CLI can start one too.

## Map

| What | Where |
| --- | --- |
| Settings, defaults, presets, creation and change rules | `internal/chunkstore/pool.go` (`NewPool`, `Check`, `Change`, `CheckLayout`, `PGCountFor`, `DefaultWriteLimit`) |
| Pool records | `ctl/pool/` keys, `internal/meta/ctl.go` |
| `min_live`, maintenance marks, refill timers | `models/epoch/epoch.tla`; `internal/chunkstore/placement.go` (`DegradedRefillAfter`) |
| Pool commands | `rock-solid pool <pool>` creates or changes a pool today; `pool create`, `pool confirm` and `pool status`, with the stranding prompt (`chunkstore.Figures.Asks`, `Conditions.Confirm`) and the printed node tolerance, are not wired yet; `rock-solid explain pool` shows the figures |
| Maintenance command | `rock-solid node maintenance` (`cmd/rock-solid/nodeact.go`) |
| Metadata-only nodes | `rock-solid node -role meta` (`cmd/rock-solid/main.go`) |
| Erasure coding, pool moves | Phases 10 and 11; no package yet |
| Capacity figures and conditions | [Volume size and capacity](capacity.md#volume-size-and-capacity) |
