# rock-solid design

rock-solid is distributed storage in Go for small Kubernetes clusters, with ReadWriteMany shared filesystems first and block volumes and S3 after. Its core is two parts, the ChunkStore for data and the MetaStore for metadata, under protocol frontends and over pluggable I/O drivers. This directory is its design: how each part works, every decision with what forced it and what it costs, and the alternatives weighed. Each file holds one topic, and each fact lives in the one file that owns it; the others link there. A page gives, for its topic, the happy path of each operation, the promises in plain words, each failure class with the spec property that checks it, the decisions with the alternatives rejected, and a map into specs, code and settings; fault interleavings live in the TLA+ specs and Go tests, not in prose ([the standard](../../.claude/skills/design-doc/SKILL.md#what-docs-hold)).

Read [Overview](overview.md) first: the goals, where rock-solid sits among other systems, and the architecture in one picture. Then the layers bottom up: the data layer from [Data layer: ChunkStore](chunkstore.md) to [Freeing space](freeing-space.md), the metadata layer from [Metadata layer: MetaStore](metastore.md), and the frontends from [File frontend: RWX filesystem](file-frontend.md). [Operating the cluster](operating.md), [Metadata exports and safe operations](safe-operations.md) and [Operator tools](operator-tools.md) are the operator's view (the [install guide](../operator/how-to/install.md) sets a cluster up), [Modularity](modularity.md) the shape of the code, and [Testing strategy](testing.md) to [Consistency checks, real clusters and CI](testing-clusters.md) how it is tested. The [alternatives](alternatives.md) tables gather every decision in one place, the [roadmap](roadmap.md) orders the work into phases with its open questions, and [Spikes and studies](spikes.md) lists what each experiment decided. The [build checklist](../checklist/README.md) breaks the roadmap's phases 1 to 7 into reviewable items.

Terms such as primary, placement group, epoch or fencing are explained in the [glossary](../glossary.md).

## Map

The files in reading order, each with its sections:

- [Overview](overview.md)
  - [Goals](overview.md#goals): Target user · Product goals, in priority order · Performance targets · Learning goals · Non-goals for v1
  - [Landscape and positioning](overview.md#landscape-and-positioning): Takeaways
  - [Strategy](overview.md#strategy): Principles
  - [Architecture overview](overview.md#architecture-overview): A file write, end to end · What holds when something fails
- [Data layer: ChunkStore](chunkstore.md)
  - Deterministic chunk IDs · Versions · Reads see only acknowledged writes · Single order per chunk, and every write applied once · Byte ranges become whole blocks at the primary · Punch · The primary's write path · A failed version ends the interval · Admission against `write_limit` · Sends, reconnects and held writes · The chunk client · Tables reach a primary as deltas · Operations on one disk · Fencing · Integrity · Placement groups · Placement table · A move adds the new member before it removes the old one · Pins and drains · Targets and margins
- [Epoch changes and failure detection](epochs.md)
  - Happy paths · Promises · Intervals · Peering · Recovery · Writes to a listed chunk · Restarts · A disk is its log · Read leases · Lease time · A disk whose log is full · Failure classes · Map
- [Recovery's pace](recovery-pace.md)
  - A copy the target has no room for · That disk comes back to be given room
- [An operator's give-up](give-up.md)
  - A stopped PG waits for every disk left · Reverting an unfound chunk
- [Failure detection](failure-detection.md)
  - Heartbeats · After a failover · What a new leader knows · Flap damping · A disk that keeps flickering · Hung disks · Fail-slow
- [Down is not gone](down-members.md)
- [Wire messages](wire-messages.md)
- [On-disk format](on-disk-format.md)
  - [Disk recovery](disk-recovery.md)
- [The LSM tree](lsm-tree.md)
- [Log space and cleaning](log-cleaning.md)
  - Why one log
  - [Superblock repair](log-cleaning.md#superblock-repair)
- [Pools and redundancy](pools.md)
  - Overwrites only ever hit copies · Presets · Rules checked when a pool is created · Writes and `min_live` · Encoded chunks need no write quorum
  - [When chunks are encoded](pools.md#when-chunks-are-encoded)
  - [One-copy pools and locality](pools.md#one-copy-pools-and-locality): Metadata is not pooled
  - [Moving a volume to another pool](pools.md#moving-a-volume-to-another-pool)
- [Volume size and capacity](capacity.md)
  - What a pool reports · Conditions · Confirmation · How a full pool reaches a writer
- [Freeing space](freeing-space.md)
- [Metadata layer: MetaStore](metastore.md)
  - Why consensus is unavoidable · How a `Txn` applies · A replica that cannot decode a committed entry halts · Replicas are compared · Why `Update`: keys many writers share · Limits, checked before proposing, as errors, never panics · `Scan` · Internal transactions are guarded
- [MetaStore sharding and hosts](metastore-sharding.md)
  - Sharding (multi-Raft) · Routing · The router on the wire · `ctl/` uses the same API · The control-plane host · The control-plane host's checkpoint · Shards on a disk's chunk store · A MetaStore replica on the round driver · MetaStore replicas on a storage node · How a storage node learns its MetaStore replicas · The storage node process · The operator's commands · `rock-solid volume create`
- [MetaStore keys and transactions](metastore-keys.md)
  - `ctl/` keys and commits · A step past `max_ctl_txn_bytes` commits over several tables · Key layout: the design goal is single-shard for almost everything · A volume's record and its ID · Large values are split into pieces · Inode IDs · The transactions · What the layout costs · Inode owner · Cross-shard transactions (CockroachDB style, no global timestamp service) · Lists consumed in key order
- [MetaStore storage and Raft](metastore-raft.md)
  - Storage · Raft shard · Shard count · Replica placement and replacement · The swap · Learning a removal · A removed replica stays a voter until its group's plan is complete · When a plan is complete · The control-plane group's own voters · Group commit · Event loop per core · Reads and leader leases · Leader transfer · Deferred
- [A control-plane voter whose log is lost](ctl-lost-log.md)
  - Records · The ask · The rule · The fence · Fenced and deleted voters · Replacing one
- [File frontend: RWX filesystem](file-frontend.md)
  - [Client design](file-frontend.md#client-design): Write path · Modification time · Late answers · Space grants · Errors after acknowledgment · Read path · Namespace operations
- [Cache coherence tiers](cache-coherence.md)
  - Tiers · Happy paths · Promises · Tier 1: close-to-open (The kernel rules · Locks · Unlink and rename of open files) · Tier 2: the per-file cache mode switch (Entering WriteShared · While WriteShared · Leaving WriteShared · Restarts, drains and new owners · Turning Tier 2 on) · Failure classes · Map
- [The fill window of a cached write](fill-window.md)
  - A new mtime at a write over read-back bytes · What Tier 1 leaves open · sendfile and splice
- [Old handles in a write-shared file](old-handles.md)
  - What step 4 leaves open · Kernel fixes narrow windows, and nothing waits for them · Uncached volumes
- [Sessions and fencing](sessions.md)
  - Happy paths · Promises · The control plane owns every session · Counting the lease · How a session ends · Why it is safe, and how long it takes · Failure classes · Map
- [Lost writes](lost-writes.md): who is told of an acknowledged write the mount lost, what reads return, and the file's size
  - What the rules leave open
- [What a crash keeps](kept-buffers.md): write-back buffers that outlive the daemon in the holder's memory
  - The rule · Promises · The memory · What it costs · Decisions · Failure classes · Map
- [Kubernetes, restarts and costs of the file frontend](file-frontend-ops.md)
  - [Kubernetes integration for RWX](file-frontend-ops.md#kubernetes-integration-for-rwx)
  - [Daemon restart and upgrade](file-frontend-ops.md#daemon-restart-and-upgrade)
  - [What is not free](file-frontend-ops.md#what-is-not-free)
- [Block frontend, snapshots and S3](block-and-snapshots.md)
  - [Block frontend](block-and-snapshots.md#block-frontend): Block 4K write · RWO · Logical block size · RWX block (Tier 0) · A full pool pauses a volume's new writes; it never fails them · A hold must not take the node with it · Remote clients · Discard is on, and restart is invisible
  - [Snapshots and clones](block-and-snapshots.md#snapshots-and-clones): CSI side · A snapshot is a crash-consistent cut · A paused node resumes only once it knows the cut's outcome · Data: copy-on-write per block · Metadata · Restore and clone · Deletion
  - [S3 frontend (later)](block-and-snapshots.md#s3-frontend-later): Request handling is ordinary Go
  - [Frontend comparison](block-and-snapshots.md#frontend-comparison)
- [Operating the cluster](operating.md)
  - One word per thing
  - [Node facts](operating.md#node-facts): Answered by each loop, off the data path · A versioned schema
  - [The collector](operating.md#the-collector): Running off the cluster · Finding the nodes · Kubernetes through `kubectl` · No authentication in v1 · Which cluster map · Disagreements
  - [Health states](operating.md#health-states)
  - [Alerts and capacity](operating.md#alerts-and-capacity): One rule set · No automatic drain · Capacity in usable terms · Rebuilds
- [Metadata exports and safe operations](safe-operations.md)
  - [Metadata exports](safe-operations.md#metadata-exports): Happy paths · Promises · One index per group, read in steps · Its own format · An export counts only once verified · Restore replaces the data groups and keeps the control plane · Nothing of the old groups' replicas runs again · Chunks need no list in the export
  - [Safe operations](safe-operations.md#safe-operations): Happy path · Promises · Rolling upgrade · Planned maintenance · Safe to stop · Advisory, with a recorded override
  - [Failure classes](safe-operations.md#failure-classes) · [Map](safe-operations.md#map)
- [Automation and overrides](automation.md)
- [Operator tools](operator-tools.md)
  - [The auditor](operator-tools.md#the-auditor)
  - [Offline inspect](operator-tools.md#offline-inspect)
  - [Flight recorder and support bundle](operator-tools.md#flight-recorder-and-support-bundle): What a node keeps · The support bundle · Reading a bundle, and for developers
  - [Actions](operator-tools.md#actions): Audit log
  - [The web UI and Learn](operator-tools.md#the-web-ui-and-learn): Only the operator's browser · Learn
- [Modularity: sans-IO core, pluggable drivers](modularity.md)
  - Rules for state machines · Driver contract · Transport negotiation
  - [Runtime in Go](modularity.md#runtime-in-go): Event loops · The kernel seam · Disk I/O goes through io_uring · A FUSE mount's device is read and written one request at a time · Network I/O goes through the TCP driver · Memory · Concurrency outside the loops · Libraries and build
  - [Package layout](modularity.md#package-layout)
- [Testing strategy](testing.md)
  - 1. Deterministic simulation · Planted bugs · Metamorphic runs · Kernel transcripts · Faults each area's runs inject · Invariants · Crash oracle · Driver tests
  - [Simulated kernels](testing-kernels.md): Releases · Older lines · The adversarial kernel
- [Protocol models](protocol-models.md)
  - 2. Protocol models · Model-to-simulator map · From spec to code · Model gate · Spec conformance check · Where conformance runs
- [Consistency checks, real clusters and CI](testing-clusters.md)
  - 3. Consistency checking · 4. Real cluster · 5. Test matrix · 7. Performance · Continuous integration · Starting hardware
  - [Testing the design decisions](testing-clusters.md#testing-the-design-decisions): Traces, not logs
- [Home cluster: three unlike machines under load](testing-home-cluster.md)
  - A run · Decisions · What it cannot tell
- [The testing fleet](testing-fleet.md)
  - How it works · Operating it · Next: the gate on the fleet
- [Alternatives considered](alternatives.md)
  - Product and architecture · File frontend · Cache coherence and open files · Sessions and fencing · Block, snapshots and S3 · MetaStore and Raft
- [Alternatives considered: placement, recovery and the disk log](alternatives-storage.md)
  - Placement and capacity · Writes, versions and peering · Recovery and give-ups · Failure detection and disks · The disk log · The cleaner · The LSM tree and the chunk index
- [Alternatives considered: runtime, leases, testing and operations](alternatives-runtime.md)
  - Runtime and network · Leases and clocks · Testing · Operations and upgrades
- [Roadmap and open questions](roadmap.md)
  - Phases · Open questions: Safety and availability · Performance and defaults · Operating
- [Learning project](learning-project.md)
  - Done-when checkpoints
- [Spikes and studies](spikes.md)
