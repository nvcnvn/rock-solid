# Volume size and capacity

A volume, block or file, can be larger than any single drive. Its chunks are spread across every disk of its pool through placement groups, so the limit is the pool's capacity, and a pool is full when its first disk is: every volume hashes over every PG, so once one disk refuses writes, some of every volume's writes are refused. The spread has a cost too: a volume spread over every disk is hit by any failure, anywhere in its pool, that takes out more members of one PG than the pool survives. Recovery must restore a degraded PG before a second failure arrives, so it starts with the PGs that have lost the most members.

## Happy paths

**The figures.**

1. Each storage node's heartbeat reports its disks' fills and each pool's data on them.
2. The control-plane leader computes each pool's figures at each step (`chunkstore.Pool.Capacity`), per node too for `locality: node`, and raises or clears its conditions (`chunkstore.Conditions`).
3. It sends each pool's available figure in its answer to every node's report, which `statfs`, CSI's `GetCapacity` and the CLI read.

**Creating or expanding a volume.** A chunk exists only after its first write, so creating a volume allocates nothing. With `overcommit` on, the default, volume sizes may add up to more than the pool holds. With it off (not wired yet: CSI checks no reservation today), `CreateVolume` and `ControllerExpandVolume` succeed only while the pool's reservations plus what snapshots hold stay within balanced ([Reservations](#thin-provisioning-and-what-kubernetes-sees)), and otherwise fail with `RESOURCE_EXHAUSTED`.

**A write on a filling pool.** Each check, from the top, and what the writer sees:

| Check | Where | What the writer sees |
| --- | --- | --- |
| PVC size (file volumes) | Daemon, at `write()` | `ENOSPC` |
| Space grant (buffered file writes) | Daemon, at `write()` | The write goes through to the primary instead of the buffer |
| `write_limit`, for writes that add data | Primary | A wait, while only [mounts not heard from](#write-limit) fill the pool; else `ENOSPC` from `write()` on a file volume; on a block volume the write is held until the pool has room ([Block frontend](block-and-snapshots.md#block-frontend)) |
| Cleaner behind | Disk log | Slower writes, then waiting ([Writers slow down](log-cleaning.md#log-space-and-cleaning)) |
| Only the reserve free, nothing to clean | Disk log | `NoSpace`, which reaches a file's writer late, at its next `fsync` or `close` ([Client design](file-frontend.md#client-design)) |

**`statfs` on a filesystem volume.**

1. The mount reads the volume's usage, the shard's sum of its files' sizes, in one lease read, and the volume's record, at most every `statfs_cache` (5 s).
2. It adds its own writes past their files' committed sizes and what its writes extended files by since.
3. It reports the PVC size as total, that as used, and as available the smaller of the rest and the pool's available figure.

## Promises

- **No write fails for space while the pool has room**: one that only the grants of mounts not heard from make too much waits for them.
- **`Full`, an available figure of 0 and the first write refused for space coincide**: the condition, the figure and the primary's admission use one predicate.
- **A full pool keeps writes that add no data working**, so a filesystem's journal and preallocated database files go on: a flush under a space grant, an overwrite of blocks a chunk holds live as copies since its latest freeze, and punches.
- **A disk at its `write_limit` still cleans, checkpoints and merges**: the log's reserve and the cleaner's free segments sit below the limit.
- **A node reboot changes no figure**: a down disk counts at its last reported fill. A disk of unknown size, after a control-plane failover, is the exception (below).
- **A node never overshoots a volume's quota by its own writes**; the volume overshoots by about one `statfs_cache` period's writes from other nodes.
- **With `overcommit` off, a volume is to be created or grown only while reservations plus what snapshots hold stay within balanced** (not wired yet).

## Failure classes

Capacity has no TLA+ model; the Go tests named here check each class (no spec checks these yet).

| Failure | Mechanism | Tests |
| --- | --- | --- |
| A disk reaches `write_limit` | The primary refuses writes that add data; `Full` | `TestWriteLimitAdmission`, `TestWritesPassTheWriteLimitOnlyWhereAdmitted`, `TestFillConditions` |
| Grants outstanding as a disk fills | Counted in the admission predicate and `Full` | `TestGrantsMakeAPoolFull` |
| A new control-plane leader counts mounts it has not heard from at a whole buffer | Writes past the limit only by those wait; `writes_wait` in `status`, not `Full` | `TestNoWriteFailsForSpaceWhileAPoolWithRoomCountsMountsNotHeardFrom`, `TestAWriteWaitsWhileOnlyMountsNotHeardFromFillThePool`, `TestTheLeaderSaysWhichGrantsAreForMountsItHasNotHeardFrom` |
| Recovery onto a disk near its limit | Recovery checks the room; the default limit sits under it | `TestRecoveryWritesPassWriteLimit`, `TestARefillNearingWriteLimitTakesTheGrantsToZeroAndCompletes`, `TestTheDefaultWriteLimitSitsUnderTheRoom` |
| A node reboots | Its disks count at their last reported fills | `TestRebootChangesNoFigure` |
| A control-plane failover: a disk of unknown size | Left out of available and grants; layout conditions not evaluated | `TestAnUnsizedDiskRaisesNoFill`, `TestAnUnsizedDiskDecidesNothing` |
| A control-plane failover: copy times lost | `Stuck` can show up to `stuck_after` late | None for the failover; `TestStuck` covers the `stuck_after` timer |
| Copying stops: a full disk, the grants' room, a stopped PG | `Stuck`, `Blocked` with its candidates | `TestStuck`, `TestMaintenanceIsNotStuckButDownIs`, `TestStaleIntervalReports` |
| A refill or move under way while data grows | `CannotReprotect` keeps its last value while copies run | `TestCannotReprotectHoldsWhileARefillRuns`, `TestCannotReprotectRisesOnANewLeaderWhileADiskIsDown` |
| Several nodes fill one volume at once | Each checks the last sum plus its own writes; overshoot of one cache period | `TestAVolumeFilledFromTwoNodesOvershootsByAtMostOneCachePeriod`, `TestAFirstWriteToAVolumeAnotherNodeFilledIsRefused`, `TestTheMountsSizedRunKeepsItsInvariants` |
| A volume grown while mounted, its daemons crashing and fenced | Each start and each sum reads the record; a sum never lowers the size | `TestAMountTakesItsVolumesNewSize`, `TestTheMountsSizedRunKeepsItsInvariants` |
| The volume's sum cannot be read | `statfs` answers from the last sum, `EIO` before any; a first write waits for it | `TestAFirstWriteWhoseSumFailsAnswersEIO` |

## Figures

**Definitions.** A disk's *fill* is its live blocks, from its segment usage table, with each [slot segment](on-disk-format.md#on-disk-format), and each segment holding the header of a live slot write, counted at its whole size since the cleaner never frees one, over its size; a pool's *data* on it is the blocks of the pool's live and frozen maps, which the chunk index counts by pool. A disk's *capacity* for a pool is what `write_limit` leaves of it after other pools' data, and its *room* that capacity less the pool's own data, never below 0. A disk's *share* of the pool's new data is its member slots over the PG count, a shard counting `1 ÷ data`. A pool's *held* data is what applications stored: each chunk's raw bytes over the overhead of its form.

| Figure | Definition | Used for |
| --- | --- | --- |
| Available | The smallest room ÷ share over the pool's disks, less the [space grants](file-frontend.md#client-design) outstanding on the pool, but for those of [mounts not heard from](#write-limit) | `statfs`, CSI capacity, the CLI |
| Balanced | The most the pool could hold in all under its failure-domain rule: min over j of S₍>ⱼ₎ ÷ (b − j·a) | Admitting volumes with `overcommit` off, `Unbalanced` |
| Stranded fraction | Σᵢ max(0, cᵢ − a × balanced) ÷ Σᵢ cᵢ, and 0 when Σᵢ cᵢ is 0 | `Stranded`, and the confirmation when a pool or its disks change |
| Reprotectable | The least balanced over the survivors of any single loss listed below | `CannotReprotect` |

Here cᵢ is failure domain i's capacity; b is the pool's overhead (`replicas`, or `(data + parity) ÷ data`); a is the most of each byte one domain may hold, 1 for copies and `max_per_domain ÷ data` for shards. Domains are sorted largest first, S₍>ⱼ₎ is the capacity of all but the j largest, and j runs while j·a < b. Balanced is the largest D with Σᵢ min(cᵢ, a·D) ≥ b·D: no domain holds more than its capacity, nor more than `max_per_domain` members of a chunk, and McNaughton's wrap-around rule reaches it, so placement can approach it to within PG granularity. With shards and `max_per_domain` above 1 (phase 10), a domain also holds at most one member of a PG per disk, and balanced is found by bisection. A domain's *stranded room*, max(0, cᵢ − a × balanced), is what it leaves unused at balance.

**Why balanced, not capacity ÷ b.** Capacity ÷ b, balanced's j = 0 term, is what Ceph's `MAX AVAIL` and MinIO's usable capacity report, and it holds only while every domain can take a share proportional to its capacity: an empty `rep2` pool on nodes of 0.7 and 2 GB has 1.215 GB by that measure, but every chunk needs a copy on the small disk, so balanced is 0.63 GB. Available is what Vitastor reports: in the [capacity model spike](spikes.md#appendix-capacity-model-spike), uniformly hashed fills reached it within 0.3% in every layout ([capacity and ENOSPC study](../../studies/capacity-and-enospc/README.md)). Available and balanced assume new data is encoded; data held as copies counts at its size. Pools sharing disks draw on the same capacity, so their figures overlap. The CLI lists each disk's fill, capacity, room, share and room ÷ share, which names the disk that sets available.

**Why capacity, not room.** Everything but available is measured against capacity, because room shrinks with every byte the pool writes even when nothing is wrong, while available + held, balanced and the stranded fraction stay put as the pool fills. `rep3` on nodes of 4, 4, 2 and 1 TB (the spike's C2) strands 18.2% of its capacity at any fill, but against room 26% at 1 TB held and 75% at 2.5 TB, so a condition on room would rise on every healthy pool near full ([capacity conditions study](../../studies/capacity-conditions/README.md)).

**The losses reprotectable considers.** It says whether the survivors of a likely loss could restore full redundancy:

- **With a spare domain**, one whose loss still leaves enough domains for a PG's width: the domain with the largest capacity, since balanced never falls when a domain grows and losing a domain is worse than losing one of its disks. By capacity, not size, so a disk another pool filled counts as smaller.
- **Without a spare domain**, as `rep3` on three nodes: each disk that shares its domain with another, its capacity taken out of the domain, since the disk is the likely failure and recovery refills within the node.
- **Shards with `max_per_domain` above 1** (phase 10): each domain, then each disk, since with a member per disk the largest domain was not the worst loss in 367 of 3,000 random layouts.

A loss whose survivors cannot hold a PG's width is a fact of the layout, stated when the pool is created and in `rock-solid pool status` ([Pools and redundancy](pools.md#pools-and-redundancy)), and not counted here. A one-copy pool has nothing to re-protect.

**Which disks count.** The figures cover every disk with a share in the current table, a down disk at its last reported fill, so a node reboot changes none of them; a disk leaves them only when it is removed or marked out. The exception is a disk of unknown size, whose node has not reported to the leader since a failover. No figure can treat it as full: it takes no part in available or ungranted, and so in no grant, and raises no fill condition. Capacity, held and balanced count it as empty, which only refuses more. `Stranded`, `Unbalanced` and `CannotReprotect` are not evaluated, so a new leader holds them false, and balancing waits ([Pins and drains](chunkstore.md#data-layer-chunkstore)), until its node reports or the disk sheds its members. `rock-solid status` names it, since the figures are partial until then, and names a pool whose figures stay not ready for 10 s, a failover's report, `fill_cover` and `node_down_after` past, with the disks whose size it waits on. Fill comparisons are in whole 4 KiB blocks: a disk's limit is ⌊its size in blocks × `write_limit`⌋, and balanced is rounded down to whole blocks.

## Conditions

A pool raises conditions on its `Pool` resource, as events and as metrics (the resource, events and metrics are not built yet; `rock-solid status` and `explain pool` show the conditions today):

| Condition | Raised when | Cleared when |
| --- | --- | --- |
| `Full` | A member disk's live blocks plus ⌈grants × its share⌉ reach its limit: the primary's admission predicate ([Write limit](#write-limit)), the grants of [mounts not heard from](#write-limit) left out, so `Full`, an available figure of 0 and the first write refused for space coincide | Every member disk is 1 point below its limit, grants counted |
| `NearFull` | Not `Full`, and a member disk's live blocks plus ⌈grants × its share⌉ reach `write_limit` less 10 points | Every member disk is 1 point below that |
| `Stranded` | The stranded fraction exceeds 10%, and the confirmed fraction (below) by more than 5 points. It names each domain with stranded room, and how much | The fraction falls 1 point below the threshold that raised it, or the operator confirms the current layout |
| `Unbalanced` | Evaluated only when placement proposes no move for the pool and every PG of it records a recovered report for its current interval; it keeps its value otherwise. Raised when available + held < 0.9 × balanced, available taken before grants. It names the disk that sets available, with its share and target | The same evaluation finds available + held ≥ 0.91 × balanced |
| `CannotReprotect` | Pools of 2 or more copies only: held > reprotectable, evaluated while no PG of the pool copies to a member, and keeping its value while one does. It names the domain or disk whose loss it is | The same evaluation finds held ≤ reprotectable |
| `Stuck` | A PG of the pool needs copying and has copied nothing for `stuck_after` (60 s) on `ctx.Now`. A PG needs copying while it has a leaving member, a member down for `stuck_after`, or, with no member in `maintenance`, no recovered report for its current interval or copies its primary reports lacking. Maintenance is planned, so neither a member in it nor the copying it causes counts. It names the PGs | The PG copies again, or needs no copying |
| `Blocked` | A PG is `Stuck`, or its primary's last peering left chunks unfound. It names the PG, how many chunks, and its candidates: the members down, in `maintenance` or leaving, which [refill keeps](epochs.md#epoch-changes-and-failure-detection) so that any surviving copy is on one. They are candidates, not holders, since peering cannot ask a down disk what it holds. A stopped PG, whose current interval no active primary reports, has an unknown count, not 0 | Neither holds any more |

What sets these boundaries:

- **`Full` and `NearFull` count grants and use `≥`**, where Ceph's per-disk states compare strictly and ignore pending writes, because the [block frontend](block-and-snapshots.md#block-frontend) reports a pool holding writes as `Full`, and a window in which admission refuses but the pool is not `Full` would hide it. The 1-point clearing gap keeps a full pool holding block writes from emitting an event pair at every discard.
- **`Stranded` waits for stranding nobody accepted.** On a mismatched layout stranding is permanent (`rep3` on nodes of 2, 2 and 4 TB strands 25% from the first day) and only new hardware clears it, so a standing condition would teach operators to ignore conditions. The prompt at creation is where it is accepted; the condition reports what changes later, such as C2 confirmed at 18.2% rising to 40% when its 1 TB disk is marked out.
- **`Unbalanced` has no timer.** A move lasts as long as its data takes to copy, and the leader knows when placement is done, so the condition is a state predicate, as Ceph's balancer gates on states. Its 10% is twice the fill margin's 5%: in the study's model, 400 random disk additions to converged tables never raised it, the worst leaving 9.4%. So it reports placement stopped well short: pinned PGs, a drain, a `pg_count` too small for a disk.
- **`Stuck` is the one timer.** A copy blocked by a full disk, or by the room [space grants](file-frontend.md#client-design) hold, keeps its PG's leaving member, so `Unbalanced` is never evaluated and no state shows that copying stopped. `stuck_after` is Ceph's `mon_pg_stuck_threshold`.
- **`status` says stuck only when nothing explains it.** A PG with a down member copies nothing until refill places a new one, so the leader's `Stuck` names it from `stuck_after` on, though its rebuild is merely not due: `refill_after` (10 min) from the disk's down mark, a maintenance mark or a hold. The collector reads each named PG against its down members' disks: one whose every down member waits for a rebuild not yet due is no item, and `explain pool` lists it as waiting with the rebuild's start; one whose due rebuild the leader's placement finds no disk for, as with three nodes under `rep3` and one down, is a `stuck` item saying it cannot rebuild, with where placement looked and the action to bring the node back or add one; the rest are stuck as the condition says. The condition itself stays the leader's plain fact, copied nothing for `stuck_after`, on which `Blocked` builds; the reading belongs to the view, which already holds each disk's rebuild forecast (`rebuild_pending`).
- **`Stuck` and `Blocked` come from the primaries' heartbeats.** Each names, per PG the node leads, the interval, whether it leads it active, the chunks its last peering left unfound, and a bit per member lacking copies, which tells placement which member to [park off a full disk](epochs.md#epoch-changes-and-failure-detection). The leader keeps when each PG last copied in memory only, so after a failover `Stuck` can show up to `stuck_after` late, which is cheaper than committing a timestamp per PG per copy through Raft.
- **`CannotReprotect` fires only when data is the problem.** Counting losses whose survivors cannot hold the width would raise it from the first byte on the default `rep3` with three nodes. One-copy pools have no redundancy to restore, which Ceph reports as a separate warning, `POOL_NO_REDUNDANCY`.
- **`CannotReprotect` keeps its value while copies run.** Held is the pool's data on its disks over its overhead, which is what applications stored only while every member of a PG holds the same: a member being refilled holds less, and a moving PG's leaving and new members both count. `rep3` on four disks of capacity 1000 blocks holding 1050, against 1000 reprotectable, reads 987 while one member refills at 600, so the condition, and status's `fits_after_losing_largest`, would clear until the refill ends. So while a PG of the pool copies to an up member (its table records no recovered report and its primary does not report every up member whole), the condition keeps the value last evaluated while no PG copied, and `explain pool` and `status` say it is held while so many PGs copy, in the condition's item while raised and on a line of the pool's own while clear; `explain pool` also gives each failure domain's own data beside held and reprotectable. A member down or in maintenance takes no copies and counts at its last report, so held stays right and the condition is evaluated through an outage, by a new leader on its first step after the primaries report. What is left is that data written while copies run raises it only when they end, and a new leader, whose conditions start clear, holds it clear while copies run under it. A copy stopped by a full disk or by the grants' room never ends on its own, so it holds the condition, and a new leader's clear value with `fits_after_losing_largest` true, for as long as it stays stopped: until space is freed or added. `Stuck` and `Blocked` are raised meanwhile, and `explain pool` and the facts' `cannot_reprotect_copying_pgs` show the hold. Holding it until the pool settles, as `Unbalanced` does, was rejected: a pool with a member down and nowhere to refill never settles, which is when a second loss matters. Taking the most any member of each PG holds, which would keep it evaluated through copies too, was rejected: heartbeats report data per disk and pool, and it needs a figure per PG in every one.

No system read warns about stranded space or predicts whether losing a domain leaves room to recover: Vitastor reports space efficiency, stranding and imbalance together with no threshold, and Ceph leaves both to planning and reports the failure when recovery runs out of room. The 10%, 5 points, 1 point and 60 s are judgments checked against the capacity conditions study's model, not against operators.

**Confirmation.** Placement never refuses a layout, because another pool on the same disks, such as `none` with `locality: node`, can use the room one pool strands. `rock-solid pool create` and disk changes print (not wired yet), per domain, its capacity, its load at balance and its stranded room, ask for confirmation when a domain would strand more than half its capacity, and record the stranded fraction as the pool's *confirmed fraction*. `rock-solid pool confirm` does the same for the current layout, for a `Pool` created without the CLI among others, whose confirmed fraction is 0 until then. `rock-solid pool status` shows the stranded fraction, its domains, the confirmed fraction and the losses the layout cannot recover from.

## Write limit

A write that adds live data is refused once a disk holding one of its PG's members reaches the pool's `write_limit`: its live blocks plus the pool's outstanding grants times its share, rounded up, reach ⌊size in blocks × `write_limit`⌋, the predicate `Full` uses, judged by the primary from members' reported fills and a grant total at most one report (1 s) old. Three kinds of write pass, so a filesystem's journal and preallocated database files keep working on a full pool: a flush under a space grant, promised when the daemon acknowledged it; an overwrite of blocks the chunk holds live as copies since its latest freeze, which kills as many blocks as it writes, as dm-thin keeps writing provisioned, unshared blocks; and punches, as Ceph lets every operation that adds no bytes through.

**Mounts not heard from.** A control-plane leader that is new, or has its lease back after its own disk held a write for a second, counts each mount at a whole write-back buffer, 256 MiB, until it echoes a grant of this lease ([Leader changes](file-frontend.md#space-grants)): 100 mounts hold back 25 GiB that nobody may want. The leader's answer to a node's report says how much of the total stands for them. A primary whose disks reach the limit only with that part refuses the write for its client to send again, not for space; every other check, recovery's room among them, keeps the whole total, so nothing more is admitted. `Full`, available and so `statfs` leave the part out, and `status` says that the writes wait, and for how many mounts.

The wait ends with each mount's second heartbeat to the leader and the storage nodes' next reports, 1 to 4 s after the old leader stopped, the client's last pause between two sends (at most 3.2 s) included. A mount that died with the old leader counts until its session is fenced and every storage node up acknowledged that, `dead_wait` (20 s) after the new leader's lease began: 35 s at most from the old leader's stop (7.5 s to replace it, 20 s, two reports, the client's pause), 28.5 s the longest seen in 80 simulated failovers. A leader that keeps losing its lease starts the count over each time, and the writes wait as long as that lasts. The program sees a slow `write()`; its other calls and other PGs' writes go on, since a write that waits gives its room on the link back. Rejected: counting a mount not heard from at nothing, which can fail a flush already acknowledged; holding the write at the primary, which keeps a buffer of its pool for up to 35 s; and a retry in the mount alone, which cannot tell this from a full pool.

- **Per disk, not a pool average**, because one full disk stalls every PG on it; CockroachDB likewise stops placing replicas on a store over 95% full. Pools sharing a disk each check their own limit against its total fill.
- **Below it, the log keeps working.** The log's reserve and the cleaner's free segments sit below the limit, so a disk at its limit still cleans, checkpoints and merges ([Free space](log-cleaning.md#log-space-and-cleaning)).
- **Large files can go higher.** Chunks written whole go to [chunk slots](on-disk-format.md#on-disk-format) and cost no cleaning, so a pool of large files, such as backups, can raise its limit to just under its disks' [room](file-frontend.md#client-design), 94% on disks of 256 GiB and up.
- **Snapshots use space.** Versions pinned by [snapshots](block-and-snapshots.md#snapshots-and-clones) count toward the pool, and an overwrite of a block a snapshot shares needs new space, so past `write_limit` it is refused like a new write.

**Small disks fill less.** A pool that leaves `write_limit` unset gives each disk the default for its [segment size](on-disk-format.md#on-disk-format), which follows the disk's size. The cleaner's [net-gain guard](log-cleaning.md#log-space-and-cleaning) charges a victim's copies in whole 1 MiB records plus a record's tail, a large share of a small segment, so it caps a victim's live share lower there, and a disk's *room*, the live blocks its log holds while its cleaner can still free a segment ([the disk cap](file-frontend.md#client-design)), falls with it. Each default is the highest 5-point step at least 2 points under the room, at the default log settings scaled to the disk ([Free space](log-cleaning.md#log-space-and-cleaning)), of every disk of its segment size (`TestTheDefaultWriteLimitSitsUnderTheRoom`):

| Segment size (disk size) | Room | Default `write_limit` |
| --- | --- | --- |
| 32 to 64 MiB (128 GiB and up) | 92.3 to 94.2% | 90% |
| 16 MiB (64 to 127 GiB) | 89.1 to 89.4% | 85% |
| 8 MiB (32 to 63 GiB) | 82.8 to 83.2% | 80% |
| 4 MiB (16 to 31 GiB) | 70.5 to 71.0% | 65% |
| 512 KiB to 2 MiB (2 to 15 GiB) | 42.4 to 47.6% | 40% |
| 128 to 256 KiB (512 MiB to 2 GiB) | 32.9 to 41.0% | 30% |
| 64 KiB (256 to 511 MiB) | 25.3% | 20% |

The limit sits under the room because the grants' disk cap and recovery's check count against the room: at a limit past it a pool grants nothing, and a disk at its limit takes no refill copy, so a lost disk's PGs go `Stuck` instead of refilling. Rejected: the highest fill at which a simulated disk ran a disk capacity of uniform 4 KiB overwrites with no `NoSpace` (`TestDefaultWriteLimitBySegmentSize`, which still passes at these defaults), the defaults' earlier source, which sat 2 to 13 points above the room on disks under 64 GiB; the room is a bound on any write pattern, the simulation one pattern's average. Rejected for now: a per-disk effective limit, the lower of `write_limit` and the room less some headroom, wherever `Full` is judged, which would also cover log settings that lower the room (more merge workers, a larger replay bound and so a larger reserve) without the pool knowing; it is worth its code once those settings are supported in production. A node refuses disks under 256 MiB, whose room is under what a `write_limit` above 10% needs; the test disks under it keep 45%. A cheaper guard would let through victims that cost as much as they free; smaller records would raise the cap but cost group commit a third of its throughput at 256 KiB ([raft rounds spike](spikes.md#appendix-raft-rounds-spike)).

**Fill sets drive wear.** A block volume's random overwrites cost each disk its cleaner's write amplification, which climbs with fill. Under uniform overwrites the [cleaner spike](spikes.md#appendix-cleaner-write-amplification-spike), which writes no index, gives 2 at 66% full and 3 at 77%; the store, with its index's runs, reserve and admission pacing, writes about 4.5 at 80% and 11.4 at 90% on 64 MiB segments, estimated from its simulation (`TestCleanerWriteAmplification`), and about 30 at 95% in the [cleaner streams spike](spikes.md#appendix-cleaner-streams-spike). Skewed overwrites cost less (4.2 at 90% for Zipf), and file data deleted in write order 1.0 at any fill. The drive's own garbage collection is not measured yet ([open question](roadmap.md#roadmap-and-open-questions)). Over five years, a drive's rated endurance allows this many bytes a day of overwrites landing on one disk held at each fill:

| Fill (write amplification) | 1 TB TLC, 600 TBW (Samsung 990 PRO) | 1 TB QLC, 220 TBW (Crucial P3) | 960 GB, 1,700 TBW (Micron 7450 PRO) |
| --- | --- | --- | --- |
| 66% (2) | 164 GB | 60 GB | 465 GB |
| 77% (3) | 110 GB | 40 GB | 310 GB |
| 80% (4.5) | 73 GB | 27 GB | 207 GB |
| 90% (11.4) | 29 GB | 11 GB | 82 GB |

Each overwrite lands on `replicas` disks, so `rep3` on three single-disk nodes puts every byte on every disk: 50 GB of database overwrites a day held at 90% reaches the TLC drives' rating in 2.9 years and the QLC drives' in 1.1. The fill that matters is the one a disk sits at, not the limit. `write_limit` still defaults to 90%, since pool defaults pick the option that uses less space ([Pools and redundancy](pools.md#pools-and-redundancy)); 80% cuts writes by three fifths for a ninth of the pool, and is what a pool of randomly overwritten block volumes on consumer drives should set, QLC lower still. Each disk exports its write amplification as two counters (`explain` shows it today) and is to export, on NVMe, the SMART log's Percentage Used and Data Units Written, with `rock-solid pool status` showing Percentage Used and writes per day over the last week (not built yet: nothing reads SMART).

## Thin provisioning and what Kubernetes sees

**Reservations.** With `overcommit` off, the pool keeps a reservation, the sum of its volumes' sizes, at the copies' overhead for block volumes in an erasure-coded pool since they stay copies for at least `seal_after`; a volume is admitted only while reservations plus what snapshots hold stay within balanced. Balanced, not available, because a reservation outlives every rebalance; over capacity, not room, because reservations count data already written (C2 holding 2 TB with 2.5 TB reserved admits a 0.1 TB volume within its 2.7 TB, where balanced over room, 0.7 TB, would refuse it).

**`GetCapacity`** answers the pool's available figure today; the rest of this paragraph is not wired yet. It answers for the class's pool and the node's topology segment, per node for `locality: node` pools. With `overcommit` off, `available_capacity` and `maximum_volume_size` are balanced minus reservations. With it on, `available_capacity` is available, and `maximum_volume_size` is 0 when available is 0 and otherwise the largest volume the pool accepts, so the scheduler keeps `WaitForFirstConsumer` pods off a node whose node-local pool is full but still places thin volumes larger than what is free. The check is advisory: a refused `CreateVolume` returns `RESOURCE_EXHAUSTED`, and Kubernetes reschedules.

## A filesystem volume's size is a quota

The PVC size, from the volume's record, caps the sum of its files' sizes. A mount reads the record when it starts and again with each sum, taking a larger size and never a smaller one, as a volume only grows ([Kubernetes integration](file-frontend-ops.md#kubernetes-integration-for-rwx)): a grown volume reaches its running mounts at their next sum. Each sum starts a read of the record beside it, a read of its own, since the record may sit in another metadata group than the sum: a `statfs` answers once its sum does, and a failed read leaves the size as it was. A mount that neither writes past its files' ends nor asks `statfs` reads neither.

**One counter per slot, one sum per shard.** Each inode slot keeps a byte counter (`u`, in the [key layout](metastore-keys.md#metastore-keys-and-transactions)), and the shard keeps their sum (`s`, at slot 0, the lowest of a volume's one shard until phase 13 splits it): the transaction that changes a file's size carries `Update(u, Add, delta)` and `Update(s, Add, delta)`, which never conflict with other writers. A mount reads the sum on demand, never in the background, in one lease read (`internal/fsclient/statfs.go`). Summing the slots' counters on the read side instead was rejected: slots are never reused, so a sum read one counter per slot ever handed out, every removed directory's included, and in the soak each writing mount's sums grew until they took most of its metadata reads and slowed its requests twentyfold ([#106](https://github.com/nvcnvn/rock-solid/issues/106)). The per-slot counters stay: the export check verifies each against its files and the sum against them, and a shard split would add up its new shards' sums from them.

**`statfs`.** Before the first answer from the control-plane leader names the pool, available is the rest of the PVC size. The sum serves `statfs` and the size check for `statfs_cache` (5 s); a `statfs` past it waits for a new sum, and a failed one answers from the last, `EIO` before any.

**The size check.** A write or `SETATTR` that extends a file past the size fails `ENOSPC` before the daemon looks at its grant, unless it goes past the largest file, 2³² chunks, which is `EFBIG` whatever room is left. One past the cache starts a sum and is checked against the last, with everything the mount extended files by since that sum began, until the new one ends. One those figures refuse waits for the sum and record read in flight and is checked again once they end, so a near-full mount whose volume grew takes the new size rather than failing on the old. One before the mount's first sum waits for it and fails `EIO` if it fails: with no sum the mount knows nothing of the volume's usage. One of a file open since before the daemon restarted waits until the file's size was read: a new daemon holds none, and would count the whole file as growth. A node never overshoots by its own writes, then, but misses what other nodes committed since its last sum and what they extended files by without a commit, which an `alloc_end` raise, of at most 16 chunks a file, commits, a direct write's one raise late ([Failed direct writes](failed-direct-writes.md#what-the-kernels-truncate-does)): the volume overshoots by about one cache period's writes.

**Logical size, not allocated.** The counters count logical size, so a sparse extension, by `truncate -s` or a write past the end, counts in full, as in CephFS's quotas, where ext4 and NFS count allocated blocks and let a sparse file outgrow free space. Counting allocated bytes instead was rejected: `alloc_end` is a high-water mark with holes below it, so it would need a count of each file's written chunks kept in every write's commit. So was leaving a truncate unchecked while the counters still count it: one sparse truncate would take the room every later write needs. A suite that makes huge sparse files, such as pjdfstest's, runs on a volume sized past them (`scripts/posix.sh`).

**No inode count.** `f_files` and `f_ffree` report 2⁴⁰, one slot's sequence numbers, since nothing counts inodes: a count would put a second counter in every create and unlink for a figure only `df -i` shows.

**Largest file.** A file can't grow past the volume setting `max_file_size` (default 16 TiB, ext4's limit), which bounds a [purge](freeing-space.md#freeing-space) to 4 million chunk IDs.

## Map

| What | Where |
| --- | --- |
| Figures, reservations, conditions, `stuck_after` | `internal/chunkstore/capacity.go` (`Pool.Capacity`, `Pool.Reserves`, `Conditions`, `StuckAfter`) |
| Default `write_limit` by disk size, the room | `internal/chunkstore/pool.go` (`DefaultWriteLimit`, `DefaultRoom`) |
| Admission at the primary | `internal/chunkstore/replica.go` (`full`); why the last write was refused, `fill_view.go` |
| Quota counters, `statfs`, `statfs_cache` | `internal/fsclient/statfs.go` (`StatfsCache`) |
| CSI `GetCapacity` | `internal/csi/controller.go`: answers the pool's available figure today; `maximum_volume_size`, per-node segments and reservation checks at `CreateVolume` are not wired yet |
| `pool create`, `pool confirm`, `pool status` | Not wired to the CLI yet (`chunkstore.Figures.Asks`, `Conditions.Confirm` hold the logic); `rock-solid explain pool` and `rock-solid status` show the figures and conditions |
| Held block writes on a full pool | [Block frontend](block-and-snapshots.md#block-frontend), phase 8 |
| Studies behind the thresholds | [capacity and ENOSPC](../../studies/capacity-and-enospc/README.md), [capacity conditions](../../studies/capacity-conditions/README.md) |
