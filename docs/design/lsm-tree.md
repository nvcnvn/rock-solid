# The LSM tree

Continues [On-disk format](on-disk-format.md#on-disk-format). Every index on a disk, the chunk index and each MetaStore shard's state, is a log-structured merge (LSM) tree inside the disk's log: a memtable, immutable sorted runs and compaction, behind one interface (`internal/lsm`). The whole tree lives in memory; the log holds its runs only so a restart can load them.

## Happy paths

**A write** goes into the memtable, a copy-on-write B+-tree. A removal is an entry that hides the key in older runs; a *range removal* hides every key from one key up to another, as RocksDB's and Pebble's `DeleteRange` do.

**A get** looks in the memtable, then in the runs newest first, probing each run's Bloom filter and searching only the runs the filter lets through whose bounds bracket the key; it stops at the first layer holding the key or a range removal over it. A scan merges its layers with a min-heap by key then age, as Pebble's and RocksDB's merging iterators do.

**A flush**, part of every [checkpoint](on-disk-format.md#checkpoints-and-manifests):

1. Freeze the memtable and start an empty one.
2. Stream the frozen tree into the log as a sorted run, one piece at a time, each built at its final size and handed over once the one before is durable.
3. Write the run's last piece, its *root*, which lists the others; the checkpoint's manifest names the run by its root.
4. Check that the run and what it dropped hold as many entries and fragments as the frozen tree.

**A merge**, in steps:

1. Once an index holds four runs, the picker chooses a span of runs adjacent in age.
2. A worker goroutine merges up to `compaction_step_bytes` of them.
3. The owner appends the step to the output and raises each input's *bound* to the step's last key.
4. The next checkpoint writes the step's pieces to the worker's lane, a new root and a manifest holding the bounds; input pieces wholly at or below the bound die once that manifest is durable.
5. The next step runs once that manifest is durable; the last puts the output in the inputs' place.

## Promises

- **A lookup never touches the disk.** Runs stay in memory, where a cold lookup on disk would cost 0.15 to 1.4 ms ([KV engines spike](spikes.md#appendix-kv-engines-spike)).
- **A removed key never comes back.** Range removals are checked in every run whatever its filter says, and dropped only when no older run holds a key they hide.
- **No corruption in memory reaches the log under a fresh checksum**, and a flush or merge that lost or reordered an entry is caught before its output is used.
- **A merge's space and memory peak is one step**, whatever the index's size.
- **A reader sees a point in time.** A reader or a Raft snapshot takes a view, the memtable's root page plus the current runs, read on the owner's loop; while it is open, a write copies each page it changes that the view can reach.

## Failure classes

No TLA+ spec covers the tree, only what a shard may claim once its flush ends; its Go tests, metamorphic ones included, check each class.

| Failure | Mechanism | Checked by |
| --- | --- | --- |
| A bit flips in a run in memory | Each piece keeps its CRC32C, verified before a merge reads it and as a flush writes it | (no spec checks this yet) `TestMergeVerifiesPieceChecksums` |
| A flush or merge loses, adds or misorders entries | Run checks fail it; the index is rebuilt | (no spec checks this yet) `TestFlushCountCheck`, `TestMergeCountCheck`, `TestMergeOrderCheck`, `TestRunCheckRebuilds` |
| A piece on disk fails its CRC32C during a rebuild | The rebuild fails `Corrupt`, for repair from a replica | (no spec checks this yet) `TestRebuildFromADamagedRunIsCorrupt` |
| A check fails again before a checkpoint completes after a rebuild | The store stops: the fault is not in the log | (no spec checks this yet) `TestARunCheckFailingAfterARebuildStopsTheStore` |
| A checkpoint fails | The frozen memtable and each merge step written whole are kept for the next, which compacts a shard's log only to the frozen memtable's mark, and saves a snapshot only if that memtable was frozen after it; each checkpoint has its own number, so a shard's late reply to the failed one is not taken for the next, which may begin at the same LSN; the tree alone says which pieces are dead, and the log drops one that lands later | [checkpoint model](../../models/checkpoint/checkpoint.tla) `HoldsAcked` and `RunsWhole`, for the mark, the snapshot and the late reply; `TestFlushFailedKeepsFrozen`, `TestFailedCheckpointDuringSteps`, `TestALateReplyToAFailedCheckpointLosesNothing`, `TestAFailedCheckpointKeepsTheRunsAShardsTreeKeeps`, `TestAPieceThatLandsAfterItsCheckpointFailedIsDead`, `TestACheckpointAfterAFailedOneKeepsTheEntriesItDoesNotWrite`, `TestASnapshotAfterAFailedCheckpointIsAcknowledgedOnlyOnceSaved`, `TestMetaReplicasOnADiskThatFillsRecover` |
| A crash between merge steps | A restart resumes past the bound | (no spec checks this yet) `TestRestartBetweenSteps` |
| A filter skips the run holding a range removal | Filters hold no fragments; fragments are checked regardless | (no spec checks this yet) `TestFilterHoldsNoFragments` |
| Merges stop: a worker never returns its step, or no worker takes one | `status` raises `disk_work_stuck` once a step has been out a minute, or the runs have stayed over the most the tree keeps that long with no step of its merges installed ([Runtime in Go](modularity.md#runtime-in-go)) | (no spec checks this yet) `TestHeldJobsAndAnIndexOverItsLimitShowInTheFacts`, `TestAMergeInstallingStepsKeepsTheIndexClockDown`, `TestAShardsMergeStepsLeaveTheIndexClockRunning`, `TestAStuckMergeOrCleanerIsNamed` |
| The indexes outgrow memory | Each node reports index memory against its limit | (no spec checks this yet) |

## The memtable

The memtable is a copy-on-write B+-tree of 4 KiB pages that refer to each other by `uint32` page number and sit in slabs outside the Go heap, so the garbage collector neither scans nor counts them ([Runtime in Go](modularity.md#runtime-in-go)): a tree of one heap allocation per entry cost a quarter to a third of the CPU in collection at 10 to 20 million files, the page tree under 3 ms per collection with pauses under 1 ms ([Go memtable spike](spikes.md#appendix-go-memtable-spike)). A full leaf hands entries to a neighbour before it splits, since pages filled in create order are otherwise 63% full; with it, leaves filled in random order are 80% full.

**Sizes.** A split needs each entry within half a page, so a key is at most 1,032 bytes (`MaxKey`, an S3 key's 1,024 bytes plus its 5-byte prefix, rounded to 8) and a value 1,000 (`MaxValue`); the MetaStore refuses a range bound over 1,000 bytes and stores a larger value as [pieces](metastore.md#metadata-layer-metastore). An entry that would not fit a run piece alone is refused when written.

**Range removals.** A memtable keeps its range removals as non-overlapping fragments in a second page tree, as both RocksDB and Pebble keep theirs in a second skiplist, and removing an empty range (`lo ≥ hi`) is an error. Without sequence numbers, a fragment hides every older layer and none of its own layer's entries, Pebble's rule for an ingested table. A floor moves every older layer below a covering fragment in one search; an iterator's floors inside one prefix step a layer forward from its last candidate instead of searching it again, unless it is more than 16 entries ahead (Pebble's `TrySeekUsingNext`). Without range removals, a chunk rewritten whole over 1,024 one-block extents cost 200 to 730 µs per lookup until a merge reached the old extents' run, which size tiering had not done after 192 GiB of further writes; with them, about two searches ([LSM runs spike](spikes.md#appendix-lsm-runs-spike)). A write that cuts its key out of a fragment can leave a bound one byte too long; the memtable then keeps the fragment whole and lets its own entries win over its fragments from then on, as a run's do.

## Runs

A piece is one block in LevelDB's format, which Pebble keeps (prefix-compressed entries, a restart every 16), then a trailer; a run holds up to about 57 GiB. A run's range removals follow its entries in blocks of their own, and its own entries win over its fragments. A flush's peak is the frozen tree, one piece and the run. A checkpoint names again the runs already durable and writes only the frozen memtable and new merge output.

Runs stay in memory, pointer-free, as the blocks of their pieces, each block's first and restart keys its fence pointers. A run takes 133 B per file of the spike's file model, against 199 B in the memtable ([MetaStore memory spike](spikes.md#appendix-metastore-memory-spike), F4), plus about 3.5 B of filter, so a 16 GiB budget holds roughly 120 million file replicas, 40 million distinct files per node at three replicas, plus about 125 B per xattr.

**Run checks** are always on, as RocksDB's `flush_verify_memtable_count` and `compaction_verify_record_count` are: a flush's run and drops must hold as many entries and fragments as the frozen memtable, and a merge's output and drops must add up to its inputs. Runs are never read back from disk, so each piece in memory keeps its CRC32C, for 4 bytes a piece and 12% of a merge's CPU on arm64. A failed check fails the flush or merge, and the index is rebuilt from the pieces on disk, checksummed when written, and the log after them, while the disk's other indexes serve; a piece that fails its CRC32C fails the rebuild with `Corrupt` for repair from a replica, and a check that fails again before a checkpoint completes stops the store, since the fault is then not in the log.

**Rebuilds need the log the runs stand on.** Rebuilding by replaying the whole log stops working once the cleaner frees segments, which takes away LSNs, punches and freezes surviving writes still need, so the cleaner frees only segments whose records all precede the replay points of the oldest manifest recovery may load ([What is live](log-cleaning.md#log-space-and-cleaning)). Until a disk holds a second index, the chunk store rebuilds by refusing operations and recovering its log again (a [tech debt](../tech-debts.md#workaround-an-index-rebuild-restarts-the-whole-log)). A MetaStore shard replica's log is truncated behind its flushes, so it rebuilds by catching up from a Raft snapshot.

## Filters

A 16 GiB shard keeps up to about 16 runs, so, as in every RocksDB and Pebble table, each run carries a Bloom filter that rules out most runs that cannot hold a key. A filter never holds fragments, and a run's bounds include its fragments', so a lookup checks each run's fragments whatever its filter says: RocksDB twice returned keys a `DeleteRange` had removed because a prefix filter skipped the table holding it.

- **Format.** The filter is RocksDB's full-filter format, probes in one 64-byte cache line, ported from Pebble's `bloom` package with its tests, about 1.2% false positives at 10 bits per key, and partitioned as RocksDB's partitioned filters are: one partition per merge step, fenced by the step's bound and holding the fence's prefix so a prefix straddling a fence is found, or one for a flush. A restore loads partitions rather than rehashing keys, and refuses a filter holding other keys than its index's configuration names.
- **What each index's filter holds.** Each index names it, as RocksDB's prefix extractor does, and its prefix must be closed (every key that starts with a prefix has it), or a prefix lookup would skip runs holding its keys. The chunk index's filter holds each chunk's 28-byte prefix, which its floors probe, as RocksDB's `SeekForPrev` does in prefix mode; the MetaStore's holds whole keys and each inode prefix `fs/{volume}/{inode}`, for gets and one inode's scans such as `readdir`.
- **Why filters, and on every run.** Over 24 runs, a MetaStore lookup of an absent name cost 1.9 µs instead of 13 µs and a chunk-index read of a chunk written whole 5 µs instead of 32 µs, for filters of 0.8% and 2.9% of the run bytes ([LSM read path spike](spikes.md#appendix-lsm-read-path-spike)); fewer, larger runs would not do as well, since six unfiltered runs already cost 4.3 µs for the miss and capping runs needs leveled merges that rewrite entries several times as often. Filters stay on the oldest run too, unlike RocksDB's `optimize_filters_for_hits`, because they are in memory and misses (a `create`'s name check, a read of unwritten blocks) are common.

## Compaction

Compaction follows RocksDB's universal compaction, whose sorted runs are this tree's: each spans the whole key range, they are ordered newest first, and a merge takes only runs adjacent in age and puts its output in their place, so entries carry no sequence number; a run's sequence number orders the runs a tree holds at once, and a manifest names a run by its root, never by its number. Once an index holds four runs, counting those a running merge holds, the picker tries three rules in order, as RocksDB's `UniversalCompactionBuilder::PickCompaction` does:

- **Size amplification** merges every run once the runs newer than the oldest hold 200% of its bytes.
- **Size ratio** walks from the newest run, takes the next one while it is at most 1% larger than the runs taken so far, and merges the first span of two or more.
- **Run limit.** If neither rule applies and the index holds more runs than its limit, the newest runs beyond the limit merge whatever their sizes.

Each rule considers only runs no merge holds, and a rule whose span would make a run larger than a root can list picks nothing, so the picker tries the next rule; that limit leaves room for each step's filter partition and short pieces.

The limit is RocksDB's auto-tuned `max_read_amp`, the runs a size-ratio tree needs from 1 MiB up to the largest run, about 2 + log2(largest run ÷ 1 MiB): 8 for a 44 MB chunk index, 13 for a 1.6 GB shard, 16 for 16 GiB. A fixed limit costs bytes rewritten: four runs cost 100 times the flushed bytes on a 1.6 GB index under steady flushes, since the second-oldest run absorbs every flush. Cassandra's size-tiered buckets merged only while flushes were steady, and left one run per flush when checkpoint flushes alternated, came in bursts or spread over sizes; universal compaction kept 2.3 to 6.7 runs on average under all of these, rewrote 2.3 to 6.3 times the flushed bytes, and its runs took 1.3 to 1.7 times the live index ([LSM compaction study](spikes.md#appendix-lsm-compaction-study)).

**Dropping removals.** A flush or merge drops a removal or fragment unless a run older than what it writes holds a key it hides, checking older runs with cursors that only move forward, since removals arrive in key order. RocksDB keeps every removal through a flush and Pebble drops one only where no deeper file overlaps it; these runs span the whole key space, so only an exact check drops anything before the oldest run is merged. A range removal over a large range, such as a dropped volume's `fs/{volume}/` keys, frees nothing until a merge reaches the runs holding them. Pebble's delete-only compactions were weighed: dropping the blocks a fragment covers whole freed 22 of a dropped volume's 28 MB at the first checkpoint ([LSM deletions study](spikes.md#appendix-lsm-deletions-study)), but pays only if a root could name pieces shared with the run it replaces, and no piece is ever named by two roots ([What is live](log-cleaning.md#log-space-and-cleaning)), so a range removal frees its keys through ordinary merges.

## Merges run in steps

A merge reads only its immutable inputs, so it runs on a worker goroutine like the cleaner, and the owner installs its output. One scheduler per disk runs its indexes' merges, `merge_workers` at once (default 1), the index whose free runs most exceed its limit first, as RocksDB scores universal compaction.

A merge installs its output in *steps*, as ScyllaDB's incremental compaction does, each up to `compaction_step_bytes` (default 64 MiB). Installed whole, a merge held all its output until the next manifest, up to the whole index, which ran the [cleaner streams spike](spikes.md#appendix-cleaner-streams-spike)'s disk out of its 8-segment reserve; in steps, 2 segments, for at most 0.6% more manifest bytes ([LSM space spike](spikes.md#appendix-lsm-space-spike)). Pebble and RocksDB free a compaction's inputs only when it ends and bound its size instead, which suits levels cut into files but would leave whole-key-space runs unmerged.

- **A run holds only its keys above its bound**, so output and inputs never hold one key; the piece across the bound stays whole, as a Pebble virtual sstable keeps its backing file. A restart resumes a merge past its bound.
- **A step needs a manifest, not a flush.** When no checkpoint is due the owner writes one for the step alone, which leaves the replay floor where it was, so the records to replay still count toward the next checkpoint. Flushing the memtable at every step would add a small run per step for merges to take again, and restarting the count at a manifest that flushed nothing would let the memtable and the records to replay outgrow `max_replay_bytes`.
- **A step waits for the manifest naming the one before** ([Free space and the reserve](log-cleaning.md#log-space-and-cleaning)), so its space and memory peaks are a step.
- **Each worker writes its own lane** (`MergePiece`), which lets later steps free whole segments: in the shared metadata segment, 30 to 57 stayed stranded instead of 8 to 10. It also puts one merge's tail and the next one's head in one segment, which is not yet measured (an [open question](roadmap.md#roadmap-and-open-questions)).

## When indexes outgrow memory

A block cache that reads runs from the log instead of memory comes when an index outgrows memory: a block volume's fragmented index does, so the cache lands before the block frontend at the latest, and a MetaStore shard does past about 40 million distinct files per 16 GiB at three replicas. Until then every index lives in memory whole, each node reports its indexes' memory against its limit, and `rock-solid node status` warns from 80%. Those runs will cut each piece into data blocks of 4 to 32 KiB, so a miss reads one block, with fence pointers and filters kept in memory outside the cache, as RocksDB does by default (`cache_index_and_filter_blocks = false`). The cache is one CLOCK cache over off-heap buffers owned by the index's loop, so it needs neither Pebble's sharded Clock-PRO nor RocksDB's lock-free HyperClockCache, which exist to serve many threads.

## Map

| What | Where |
| --- | --- |
| Memtable and pages | `internal/lsm` `memtable.go`, `page.go` |
| Runs, pieces, run checks | `run.go`, `block.go` |
| Filters | `filter.go` |
| Picker, merges, steps | `compact.go` |
| Gets, scans, views | `tree.go`, `iter.go` |
| Settings | `merge_workers` 1, `compaction_step_bytes` 64 MiB, `max_replay_bytes` 64 MiB |
| Tech debt | [an index rebuild restarts the whole log](../tech-debts.md#workaround-an-index-rebuild-restarts-the-whole-log) |
| Open question | a merge's tail and the next one's head in one segment ([Roadmap](roadmap.md#roadmap-and-open-questions)) |
