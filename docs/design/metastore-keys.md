# MetaStore keys and transactions

Continues [Metadata layer: MetaStore](metastore.md#metadata-layer-metastore). This page covers what the MetaStore's keys are, why they are laid out so that almost every operation is one `Txn` in one shard, how the control plane commits its decisions, and the inode owner's in-memory open registry. The byte encoding of every key is `meta.AppendKey` and `meta.DecodeKey`, frozen by `internal/meta/testdata/key_golden.txt`; the ops of every filesystem `Txn` are `meta.FS` (`internal/meta/fsops.go`).

## Happy paths

**A create.** The parent directory's slot holds the new file's entry and inode, so it is one `Txn` on one shard:

1. The daemon takes a sequence number from the batch it reserved in the parent's slot ([Inode IDs](#inode-ids)).
2. It sends one `Txn` to the leader of the parent's shard: the entry checked absent (final), the parent's `P` key checked as read so the directory still exists, the entry and the new inode's attributes put, the parent's `mtime` and `ctime` bumped.
3. The leader group-commits it ([Group commit](metastore-raft.md#metastore-storage-and-raft)), applies it, registers the open in its open registry and answers.

**An open.** The mount sends a lease read of the file's attributes carrying its session and mount (`meta.Read`'s `Reg`) to the inode's owner, the leader of its shard; the owner registers the open while the attributes show a link and the session is live, and answers in one round trip with no disk write. The mount's last close deregisters the same way ([Inode owner](#inode-owner)).

**A control-plane step.** The control-plane leader's `Control` decides a step (placement, membership, a pool change, a format level), commits everything it decided as one `Txn` that first checks the versions it computed from, and only then hands it out: the table as its delta to every node heard from within `node_down_after`, and the shard map, with each group's plan, in the membership answer to each node's report ([`ctl/` keys and commits](#ctl-keys-and-commits), [What the host hands out](metastore-sharding.md#metastore-sharding-and-hosts)).

**A new owner.** A new leadership term of a shard starts a grace period: the owner fetches a session table, asks each live session's node every 100 ms to re-register its open files, refuses new opens meanwhile, and once every session has re-registered or left, scans the shard's orphan list and serves as usual ([Grace period](#grace-period)).

## Promises

- `create`, `mkdir`, `link`, `symlink`, `mknod`, `unlink`, `rmdir`, a rename within a directory, a `setattr`, an xattr change and `readdirplus` each take one shard and are atomic; until phase 13 every operation is.
- No directory entry names a removed inode, no entry is added under a removed directory, and a rename never moves a directory under itself.
- A resent mutating request returns the result of its first send, never runs twice ([Daemon restart](file-frontend-ops.md#daemon-restart-and-upgrade)).
- An unlinked file stays readable while any node holds it open, and is freed once none does ([purge model](../../models/purge/purge.tla)).
- Inode, slot, volume and group IDs are never reused.
- A deposed control-plane leader commits nothing, and nothing the control plane decides is handed out before it commits.
- A retried CSI `CreateVolume` under the same name finds the volume it made.

## Failure classes

| Failure | What handles it | Checked by |
| --- | --- | --- |
| A deposed control-plane leader commits a step | The step's `Txn` checks the table head, shard-map and disk-record versions, format level and pools it computed from | (no spec checks this yet) `TestADeposedLeaderDropsItsControl` |
| A step's commit answer lost, or a control-plane failover | Nothing is handed out uncommitted; the leader hands out every committed entry again | (no spec checks this yet) `TestALostAnswerIsHandedOutAgain` |
| A step past `max_ctl_txn_bytes` (losing every third node, a rack) | The step commits over several tables, each valid alone | epoch model commits each PG's change as its own table (`Refill`) |
| A disk's down mark ahead of its PGs' new intervals | The mark commits with the table that marks its last PG | sessions model `MarkDown` |
| Racing filesystem operations (a `link` and the last `unlink`, a `create` and its directory's `rmdir`, two xattr sets, renames forming a loop) | Non-final checks on what was read; the daemon reads again and retries | (no spec checks this yet) `TestADirectoryRenamedUnderItselfIsRefused` and `meta`'s FS tests |
| A reader mixes two versions of a split value | Checksum and piece lengths; read again up to 16 times, then `EIO` | `TestAPiecedXattrReadAcrossAnotherNodesSetIsNotTorn`, `TestAPiecedReadThatNeverJoinsFailsEIO` |
| A session dies holding a flock | The next lock `Txn` clears its keys | sessions model (`neg-two-holders`, `neg-release-on-commit`) |
| Owner crash or planned transfer | Grace period, re-registration | purge `neg-grace-by-time`, `neg-orphan-in-grace`, `neg-unlink-open`, `neg-handle-on-first-answer`; recall `neg-open-in-grace`, `neg-grace-by-time` |
| A release racing an open, or a re-registration | The mount orders a file's registrations | (no spec checks this yet) `TestAReleaseBehindAnOpenWaitsForItsRegistration`, `TestAFileClosedDuringAReregistrationIsNotRegisteredAfter` |
| A fenced session's opens closed before every storage node refuses its writes | They close only once a session table acknowledges the fence | purge `neg-release-on-commit`; `TestAFencedSessionsOpensCloseOnlyOnceItsFenceIsAcknowledged` |
| An old leader stopped rather than dead, holding what it was sent | The router resends to the leader that asked for re-registration | (no spec checks this yet) soak #35 |
| An owner paused past its lease asks for an eviction | Evictions asked only under its leader lease | (no spec checks this yet) |
| A `Txn` spanning two Raft groups | Refused with `ErrCrossShard` before anything is proposed | `TestTwoShardsRefuseATxnSpanningThem` |

## `ctl/` keys and commits

The control plane's state lives under `ctl/`, in the control-plane group. After its tag, each key names its record by fixed-width big-endian IDs: pools, PGs and nodes 32 bits, groups, sessions and audit entries 64.

| Key | Holds |
| --- | --- |
| `ctl/pool/{pool}` | The pool's settings |
| `ctl/placement/`, `…/{pool}`, `…/{pool}{pg}` | The table epoch and CRC32C; each pool's header as the table holds it; each PG's entry |
| `ctl/membership/`, `…/{disk}` | The disk record's version; each disk's identity, state, `maintenance` mark, refill hold ([Actions](operator-tools.md#actions)) and class |
| `ctl/format/` | The format level |
| `ctl/session/{0}`, `…/{id}` | The [session table](sessions.md#sessions-and-fencing)'s head and versions; each session's node, incarnation and fence |
| `ctl/shardmap/`, `…/top`, `…/{group}` | The shard map's version; the highest group ID a committed map held, never named again; each group's range start, last replica ID and voters |
| `ctl/node/{node}` | Present while the node is [out of service](operator-tools.md#actions) |
| `ctl/audit/{seq}` | One committed operator command ([Audit log](operator-tools.md#actions)) |
| `ctl/export/` | The newest [metadata export](safe-operations.md#metadata-exports) and verification times, and the exporter's interval |

Every PG entry and group is stored as a head, as [large values](#large-values) are.

**One step, one `Txn`.** The leader commits what one step decides as one `Txn` (or several tables, below), one in flight at a time: the pool changes it staged, the table's head with the pool headers and PG entries that changed, the changed groups with a new shard-map version, the changed disks with a new disk-record version, and a raised format level. A step that changes nothing commits nothing, so the table epoch rises only with a change.

- The `Txn` opens with a `Check` that the table head, the shard-map and disk-record versions, the format level and every pool the table is computed from still hold what this leader last committed, so a deposed leader's commit fails and it reads `ctl/` back, as a new leader does; its staged pool changes are checked again there and dropped with their error if the rules refuse them.
- Nothing is handed out before its `Txn` commits, since a plan handed out first could be lost in a failover and its replica ID reused on another node. So a commit whose answer was lost is never handed out by the commit itself: after a failover, or an answer that is an error, the leader hands every group's committed entry to its leader once more, and the whole table once to each node whose heartbeat shows an older epoch.

**The session table** commits in `Txn`s of its own, which take turns with the steps, so a run of fences never holds up a table change, nor a run of table changes a fence. Each holds what the table owes at that moment, and only while the leader holds its lease: every session due, as one new version; the newest version as acknowledged once every node with a disk up holds it, with the sessions it fenced deleted; and the starts staged since the last. It checks the head and the disk-record version, so a deposed leader's fence or start fails, and writes at most 8,192 session keys, the rest in the next. A session's start is a compare-and-set on the counter, enough since sessions start rarely.

**A step past `max_ctl_txn_bytes` commits over several tables.** A node applies a table whole, so each table is one `Txn`, and one step can change more entries than that holds: a `rep3` PG's entry is 40 bytes as created, 61 with a past interval and 87 after a refill, so a `Txn` holds about 10,500 changed `rep3` entries, and losing every third node can change every entry, since placement tends to put a PG's members on neighbouring nodes. Measured with `chunkstore.Next`, that loss on a `rep3` pool of 16,384 PGs (the default from 246 disks) takes about 1 MB of down marks and 1.43 MB of refill, and a rack loss on a 4,096-PG `ec16-2` pool 868 KB and 1.3 MB.

- The leader builds the step's other writes first and `Next` takes what fits in the bytes they leave: each pool whose header changes, whole, since a pool's entry count must match its header and a changed setting starts an interval of every PG, then the other PGs' changes in pool and PG order from where the last table stopped, wrapping round. A PG left out keeps its previous entry, so each table is valid on its own with no bookkeeping across tables, and the next table takes the left PGs first, so none starves. Where a table stopped is kept in the leader's memory only; a new leader starts from the first PG. A table that leaves changes makes no balance moves, and the leader keeps the reports and asks it may have left out.
- A disk's down mark commits in the disk record only with the table that marks the disk's last PG, since the session table's acknowledgment counts a node whose disks are down in the record as holding every version ([Owners release last](sessions.md#sessions-and-fencing)), and a PG still naming the disk live could order a fenced session's write; a detector restarted meanwhile starts such a disk down. This follows the models: `models/epoch` commits each PG's change as its own table, so spread down marks are its `Refill` of one PG at a time, and `models/sessions`'s `MarkDown`, a node's down mark with its PG's new interval in one step, is what holding the record's mark until the last PG's table keeps.
- A pool whose own first table, split or change of `replicas` or `min_live`, beside a record entry of every disk, does not fit one `Txn` could never commit, so `SetPool` refuses it (`ErrTooLarge`): a `rep3` pool of 16,384 PGs is taken and one of 32,768 is not; one of 8,192 can change `replicas` and `min_live` but not double; one of 16,384 can do neither, since every PG would gain a past interval. A step whose staged whole pools do not fit together drops its staged pool changes with `ErrTooLarge`, so the next step commits the rest.

## Key layout

**The design goal is single-shard for almost everything.** A `create` writes a directory entry under the parent and a record for the new inode, so the two keys must fall into one shard without a global transaction service. Rejected: one global transaction across shards (3FS on FoundationDB, JuiceFS on TiKV), inodes stored inside directory entries with a separate path from inode number back to the entry (CephFS, HopsFS), and ordered writes with garbage collection of what a crash leaves (Tectonic).

**Encoding.** Keys are written below as paths. On disk, each `word/` is a one-byte tag, and integers are fixed-width and big-endian, so numeric order is byte order. Only the last component may have variable length (a file name, xattr name or S3 key), so keys need no escaping and a prefix scan is a byte-prefix scan. CockroachDB escapes every byte string in a key because a SQL key holds several variable-length columns; with one variable part last, escaping is unnecessary, and fixed widths keep decoding trivial and make slot boundaries plain prefixes, at about 8 bytes per key over varints, which the runs' prefix compression mostly recovers. The first byte `0x00` is reserved for a state's own mark ([The control-plane host's checkpoint](metastore-sharding.md#metastore-sharding-and-hosts)).

- Tags are ordered so ranges fall out: an inode's attributes and xattrs are adjacent, one range; an inode's tags sort before its slot's, which appear only at sequence 0; the tags of a split value's pieces sort after everything an inode scan reads; and the gaps leave room.
- Replay records have their tag to themselves, so one mount's records share a prefix no other key has, and dropping those below the oldest outstanding request is one range removal. A shard refuses, before proposing, a client `Txn` (one with a replay key) that writes or deletes a replay-tagged key (`ErrReplayTagged`), so a resend never finds a value there that is no record; an internal `Txn`, such as the leader's drop of a departed session's records, may.
- A snapshot's metadata copy at `fs/{snapshot}/` puts a snapshot ID where a volume ID goes, so snapshot IDs come from the volume ID counter.

| Data | Key | Shard rule |
| --- | --- | --- |
| Pools, placement table, membership, sessions, format level, shard map | `ctl/...` | The control-plane Raft group: the shard map pins the `ctl/` range to it and it never splits; small because it maps placement groups, not chunks |
| Inode attributes: nine fixed 8-byte fields, 72 bytes; a device's `size` holds its device number, as a device has no bytes and a tenth field would cost every inode 8 | `fs/{volume}/{inode}/a` | The inode's slot. The volume prefix makes a filesystem one contiguous key range, which a snapshot copies and a deletion drops |
| Directory entries | `fs/{volume}/{dir}/d/{name}` → inode, type (as `readdir`'s `d_type`) | The directory's slot, usually shared with its files, so `readdirplus` is one request to one shard |
| A directory's parent | `fs/{volume}/{dir}/P` → parent | Every directory's but the root's, since a rename's loop check reads it on each ancestor; its own key, so creates in an ancestor never fail that check |
| Extended attributes | `fs/{volume}/{inode}/x/{name}` | Next to the attributes, so one request returns both; the daemon caches small ones with the attributes |
| Symlink target | `fs/{volume}/{inode}/t` | Next to the attributes |
| Case-folded names | `fs/{volume}/{dir}/c/{folded name}` → name | Only with the volume setting `case_index` (off by default) for SMB-shared volumes; turning it on later builds it in the background |
| flock and whole-file locks | `fs/{volume}/{inode}/l/{mode}/{session}` | The inode's slot; the mode in the key lets one `CheckEmpty` find an exclusive holder, and a kind bit (`meta.LockFlock`) keeps a flock's keys and an `fcntl` lock's in ranges of their own |
| Slot counters (next sequence number, bytes used), the shard's bytes used, orphans (unlinked while open), purge list | `fs/{volume}/{slot · 0}/n`, `…/u`, `…/o/{inode}`, `…/p/{inode}`; `fs/{volume}/{0 · 0}/s` | The slot itself, the sum slot 0; `u` counts the bytes of the slot's regular files, a symlink's target nothing; see [Freeing space](freeing-space.md#freeing-space) |
| Replay records of mutating client requests | `fs/{volume}/{slot · 0}/r/{session}/{mount}/{request}` → result | The slot the request changed; see [Daemon restart](file-frontend-ops.md#daemon-restart-and-upgrade) |
| Volume records, the volume ID counter, CSI names, attach and mounts, snapshot records | `volume/{id}/record`, `volume/{0}/record`, `volume/{0}/name/{name}`, `volume/{0}/client/{node}`, `volume/{id}/attach`, `volume/{id}/snap/{epoch}` | Any shard; touched only at create, attach, detach, snapshot and move, and read by a purger for each run of its volume's entries, whose punches name the record's pool. A create writes the record and the counter with the volume's root, one shard while the first data group holds every data key, and two-phase once phase 13's splits leave `volume/` and the root in different shards, when a purger must read the record from its shard too |
| S3 index | `s3/{volume}/{key}` → object ID, size, version | Range sharding, never hash, so `LIST prefix` is a sequential scan. A bucket is a volume, and object IDs come from a slot each shard reserves, as inode numbers are, so a `PUT` stays single-shard |

### A volume's record and its ID

`volume/{id}/record` holds a volume's pool, size and flags (`case_index`, and whether it is being [deleted](freeing-space.md#freeing-space)). `volume/{0}/record` holds the next volume ID, and is absent before the first volume: no volume has ID 0.

- The counter sits beside the records it numbers rather than under `ctl/`, so a volume's creation writes the counter, the record and the root in one `Txn` of one shard; under `ctl/` it would span two groups. That `Txn` cannot raise the counter with an `Update`, since its other keys contain the new ID and no op can use an earlier op's result, so it checks that the counter holds the ID it takes and puts the next; a failed check answers with the counter, so the creator needs no read first ([`rock-solid volume create`](metastore-sharding.md#metastore-sharding-and-hosts)).
- A CSI create also writes `volume/{0}/name/{name}` → the ID in the same `Txn`, behind a check that the name is absent; a failed check answers with the ID, so a retried `CreateVolume`, which Kubernetes sends under the same name, finds its volume instead of making a second. A deleted volume's record goes once its chunks are swept, and its name key stays: a create whose name key names a volume without a record takes the name over under a check of the old ID, so the record alone says whether a volume exists, and a record marked deleting says it no longer does.
- `volume/{0}/client/{node}` → the Kubernetes node and volume whose CSI mount draws that client node ID; `ControllerPublishVolume` puts it behind a check that it is absent, and a failed check answers with the owner, which is either the same mount publishing again or a collision it refuses ([Kubernetes integration](file-frontend-ops.md#kubernetes-integration-for-rwx)).

### Large values

An xattr's value and a symlink target are stored as a head under their own key, holding a value of up to 999 bytes whole; a longer one continues in pieces of 1,000 bytes (`MaxValue`) under the piece tag, all written in one `Txn`, as FoundationDB advises for values over 10 KB, with a CRC-64 of the value in the head. A split value is at most 64 KiB (`meta.MaxSplit`, the largest xattr value), and a reader refuses any other piece count or length.

- A reader that reads the pieces after the head, a daemon's being lease reads apart or the head from its attribute cache, may get another set's pieces; the sum, or a piece of the wrong length, catches the mix, and the daemon reads the head again, at most 16 times before it answers `EIO`, as a corrupt piece never joins. Rejected: a version or `ctime` in the head, which would need a read of it after the pieces, a round trip more; one `Read` over the head and the pieces cannot be had, since the piece tags sort after a directory's entries and the pieces of every other name lie between.
- A 64 KiB xattr, which Samba's `vfs_streams_xattr` writes for macOS resource forks, is about 82 KiB in one `Txn`; a read is one point lookup per piece and the head, about 1 µs each.
- The frontends check sizes before they reach the MetaStore: 255 bytes for names and xattr names, 4,095 for symlink targets, 64 KiB for xattr values (Linux's `XATTR_SIZE_MAX`), 1,024 for S3 keys, whose index key, at 1,029 bytes, sets `MaxKey`.

### Inode IDs

Inode IDs are 64 bits: a 24-bit *slot* and a 40-bit sequence number. Every key of an inode starts with `fs/{volume}/{inode}`, so a slot is one contiguous key range, and shards split only at slot boundaries.

- A new file takes a sequence number in its parent's slot, so its entry and its inode are in one shard. A daemon reserves sequence numbers 64 at a time with a `Txn` of its own, `Update(n, Add, 64)`, and the next batch in the background when 6 are left, as JuiceFS prefetches its batches of 1,024. The reservation cannot ride in the create's `Txn`, since the create's keys contain the new number; it costs one round before a node's first create in a slot, and a repeat after an election only skips numbers.
- A new directory takes a free slot from the same shard's range, so `mkdir` is single-shard too, and a later split can move whole subtrees. Daemons reserve slots 16 at a time from the shard's `f` key, which they read once per shard first, since an `Update` would create it; a shard whose `f` is absent counts as used up. The directory is sequence 1 of its fresh slot, and its `mkdir` sets the slot's `n` to 66, so the creating daemon owns sequences 2 … 65 and "`mkdir`, then create in it" needs no reservation round. The `mkdir` checks, not final, that the slot has no `n` yet, so a slot handed out twice fails the second `mkdir`, which takes another. With no free slot, a directory shares its parent's slot; when a slot's 2^40 IDs run out, new files go to a fresh slot. A split will write the new shard's `f` past every slot the old shard handed out (phase 13).
- IDs are never reused. The root directory is inode 1, and sequence 0 of each slot holds the slot's own keys. A volume starts with one `Txn` that writes the root's attributes, slot 0's `n` = 2 and its `f` = 1, with a final check that `n` is absent, so a repeat fails.

## Transactions

Each filesystem operation is one `Txn` in one shard (`meta.FS` builds each), except a cross-directory rename after phase 13. A check marked *final* is one whose failure the daemon returns as an errno (an entry that exists, a directory not empty); every other failed check means something changed since the daemon read it, so it reads again and retries. Why the transactions take their shapes:

- **A last unlink checks the attributes it read.** A `link` racing it adds an entry to the inode; without that check the unlink's `DeleteRange` would remove the inode and leave that entry naming nothing. The check is not final, so the daemon reads again and finds the second link; a rename over a last link carries it too.
- **An entry is added only under a live directory.** `rmdir` deletes the directory's `P` with its other keys, and nothing else deletes it, so every op that adds an entry, a directory's `setattr` and a directory's xattr check `P` as read, not final; the root, never removed, has none. Without it, a `create` built before an `rmdir` that commits first would put its entry under the removed directory, and its updates of the parent's times would bring back the directory's attributes. Creates never write `P`, and nothing checks a directory's attributes, which every create in it changes, so creates in one directory never conflict. Every directory has `P`, not only one in a fresh slot, since a rename's loop check reads it on each ancestor.
- **A rename across directories checks `P` on each ancestor** of the new parent up to the root, so a directory never moves under itself. A rename whose two entries name one inode changes nothing, as POSIX says.
- **Times are nanoseconds since 1970 plus 2^63**, so `Bump`, which compares unsigned fields, orders a time before 1970 below every later one.
- **A case fold is not a lower-casing.** The Kelvin sign K, the long s ſ and the final sigma ς each match a letter under Unicode's simple case folding (as SMB clients match names) whose lower case they are not. So `case_index` replaces each rune of a name by the least rune of its `unicode.SimpleFold` orbit, and for valid UTF-8 two names collide exactly when `strings.EqualFold` matches them; bytes that are not UTF-8 compare as bytes. A rename between two names that fold alike, as `readme.txt` to `README.txt`, keeps its folded key. The fold comes from Go's Unicode tables, so a Go release that changed one would change stored `c/` keys; `TestCaseFoldIsPinned` fails on any such change ([tech debts](../tech-debts.md)).
- **An xattr set checks the head it read,** so the old pieces past the new count it deletes are exactly the old value's. Without the check, a set built from a short value's head that commits after another node's longer one would leave that value's pieces behind, unread, until the inode's keys go.
- **A flock clears dead holders in the transaction that grants it,** with a check per gap, which saves the round a separate clean-up would cost after every fence; clearing the requesting session's own key too makes a conversion between modes one `Txn`. A dead session is one `Control.Holding` reports false: an ID below the table's next one that has left the table. An ID at or above the next one counts as live, since a session holds a key only once its start commits and a new leader can read the table before the old leader's last start applies; an owner reading a lagging copy of the table counts a session it has not seen as live for the same reason.
- **A resent request whose first send's answer was lost** carries a check that always fails under its replay key: its record answers if its first send applied, and otherwise the daemon answers the errno it found.
- **A size change** (an `alloc_end` raise, `close`, `fsync`, a truncate, O_APPEND) checks the attributes it read and moves the slot's and the shard's bytes used in the same `Txn`; a truncate merges its purge entry there ([Freeing space](freeing-space.md#freeing-space)).

**What the layout costs.** `create`, `mkdir`, `unlink` and `readdirplus` touch one shard, and a split never cuts a directory away from its files. In exchange:

- A cross-directory `rename` keeps the inode in its old slot, so locality decays slowly over time; correctness does not depend on it.
- A directory and all its files live in one slot, so one huge, busy directory is bounded by one shard, as in CephFS without directory fragmentation.
- A slot holds 2^40 IDs, about 3.5 years of creates at 10,000 per second.
- 64-bit `st_ino` values can overflow 32-bit programs built without large-file support.
- A volume shared over SMB needs `case_index` on, which costs one extra key in each create's transaction; small xattrs cached with the attributes answer a gateway's per-entry `user.DOSATTRIB` reads ([Samba spike](spikes.md#appendix-samba-gateway-spike)).
- The hash function and bit layout of chunk IDs and PGs are disk format: changing either moves every chunk.

**Lists consumed in key order.** A list worked through in key order, such as a purge list, removes each consumed run with one `DeleteRange`, not one removal per entry: removals flushed before they were consumed pile up at the list's head, and in the [LSM deletions study](spikes.md#appendix-lsm-deletions-study) a seek to a queue's head stepped over 10,820 point removals against one range removal. RocksDB documents the same pile-up. The purge list is keyed by inode, not a queue, so entries can be added inside a run while it is consumed: the `DeleteRange(K₁, Kₘ + 0x00)` carries a `Check` on each entry it consumed and a `CheckEmpty` over each gap between them ([Freeing space](freeing-space.md#freeing-space)).

## Inode owner

The leader of an inode's shard is that inode's *owner*. Besides serving its keys, it keeps soft, in-memory state for open files: who has the file open, and from phase 7 who it knows has written (a node in Exclusive says so only when a second open recalls it) and the current cache mode ([Cache coherence](cache-coherence.md#cache-coherence-tiers)). None of it goes through the Raft log, so an `open`, and a mount's last close of a file, cost one round trip and no disk write. The contract:

- The owner registers an open only while the attributes show a link, so an orphan takes no new open, and refuses an open from a session its table shows not live. A create registers once its transaction applies.
- An orphan's free is proposed as the owner's device takes the next transaction, Raft message or session table, or at its Raft tick (every 10 ms), not after a read: a group has one round in flight, so a free in a round of its own would hold up the next transaction for its fsync, and an unlink is often followed by a read, as the kernel's lookup. Proposed with a client's transaction, it is gathered ahead of it into one Raft entry, as a free proposed after it would wait for its round.
- The mount orders a file's registrations: an open or create holds the inode until its registration is answered, and the last release until its deregistration is, since the kernel's release can race another `open(2)` and a release answered after an open would deregister it. A re-registration (below) skips a file released before its turn, and a release of the file whose re-registration is in flight waits for that answer, or the file would stay registered after its release and its space never be freed.
- A session's opens close at its fence once a session table acknowledges a version at or above the fence, when every storage node refuses its writes, never at the fence's commit; a handle opened under a session the mount has since replaced fails with `EIO`.

### Grace period

Every new leadership term of a group starts a *grace period*, as in NFS version 4: the registry is in memory, so a new owner, after a crash or a planned transfer alike, knows no open. Meanwhile it takes re-registrations, refuses new opens with `ErrGrace`, which the router holds for its election wait and sends again, and frees no orphan, while I/O on open handles carries on at the chunk primaries. A planned transfer hands nothing over, so the grace period is the one path a crash and a transfer take ([A new owner](cache-coherence.md#cache-coherence-tiers)).

**Whom it waits on.** The new owner learns whom to wait on from a [session table](sessions.md#sessions-and-fencing) its node fetches after the period began, which lists each live session's node: a table read before could miss a session that registered at the old owner after it. It waits on every session live there, and on each the table shows fenced until a table acknowledges that fence, since the old owner may hold such a session's opens and the session cannot re-register them.

**The ask.** Every 100 ms (`ReclaimGap`) the owner asks each session it waits on to re-register, a message to loop 0 of its node, where the FUSE daemon runs. The owner pushes rather than sessions polling each group, so a session's cost stays one heartbeat whatever the number of shards.

- No storage node holds a client's address, so the ask travels only on a connection the client opened. The mount therefore greets each loop hosting a voter of its shard map, once per connection, with a one-key `Read` whose answer it drops: as soon as a map brings the loop, and again an election wait (1 s) after its connection is lost. Greeting loops rather than voters costs a few hundred sends at 10,000 groups over 30 nodes, not 30,000. Without it a new owner the mount had sent nothing to could not reach it, and would evict its session a lease later (#35).
- The router takes the ask's sender as the group's leader in its term and sends the re-registration there, and sends again at once each of the group's Reads in flight to another node or held for an election: an old leader stopped rather than dead answers no `NotLeader` and drops no connection, holding what it was sent, so a router that waited on its cache, or on a step already sent to it, would see its session evicted; and a new leader that refused a step before its lease began would otherwise see it again only an election wait (1 s) later. A Read changes nothing, so its first answer settles it.

**Re-registration.** The mount re-registers each file it has open under its session in the owner's group, then ends with the owner's term; an end for an older owner's term does not count. It starts over when asked again, so a new term never counts re-registrations an older owner answered. An open or create whose registration is in flight at the ask registers again once answered, as the owner that answered may have failed, and hands out its handle only after the second answer (`neg-handle-on-first-answer`). One end per session is right while a daemon hosts one mount; a daemon of several mounts would end once all of them have re-registered. Only a node that mounts holds a session, so a client-role node started without a mount, which nothing would re-register for, costs no grace period a lease.

**The end.** The period ends once every session it waits on has re-registered (an empty re-registration when nothing is open) or left the table, acknowledged. For one still waited on after a session lease the owner asks the control plane to evict it, again each lease since an ask that reaches a voter not leading is dropped, and only under its leader lease: an owner stopped past it (SIGSTOP, a VM pause) resumes with that count run out, and before it hears of a newer term would have its successor's re-registered sessions fenced, since the control plane acts on any owner's ask. So the worst case is about 2 × `session_lease` plus a fence round, plus up to `dead_wait` after a control-plane failover. Rejected: a fixed-time end, which would let the new owner free an orphan a node still reads, and give a file to one node while another still caches it (`neg-grace-by-time` in the [purge](../../models/purge/purge.tla) and [recall](../../models/recall/recall.tla) models).

**The orphan scan.** At the period's end, and once it may serve a lease read, so its state holds every unlink an earlier owner committed, the owner scans its group's orphan list (`o/`), since the orphans whose opens closed under the old owner are listed nowhere else.

- The scan takes one step per loop pass, however many events the pass delivers: a `Scan` of `max_scan_bytes` (256 KiB), the most a client's `Scan` reads in an event and the loop's [read budget](modularity.md#runtime-in-go) per connection, so a group of millions of keys never holds the loop it shares with the chunk store, and the leases that loop renews, for the whole scan; with a replica's tick at least every 10 ms that is 25 MiB of keys a second or more. Each group scanning takes its own step, about 100 µs each on the M4 Pro, so a device that takes over 30 large groups at once spends about 3 ms of each pass scanning.
- A step may see keys a later step changes, which is harmless: the scan only adds candidates, and each free's transaction checks its orphan again; one whose free is in flight is not proposed again. Its cursor lives in the owner's memory, so a new owner starts its own scan from the group's first key at the end of its own grace period.
- Rejected until a scan takes too many events: seeking from slot to slot to the orphan entries, which costs a seek per slot.

**Phase 7.** A re-registration does not yet say whether the node has written the file, or the cache mode it holds the file in. Nothing reads either before phase 7's cache modes, which add both: without the first a new owner could compute ReadShared for a file being written (the recall model's `neg-rereg-no-wrote`), and without the second it could not tell a member still holding a file Exclusive, as one opened before [Tier 2 was turned on](cache-coherence.md#cache-coherence-tiers) does, from one it may share (`neg-rereg-no-mode`).

## Cross-shard transactions

CockroachDB style, no global timestamp service:

1. Coordinator writes a transaction record `{id: T, status: PENDING}` in shard X.
2. Each touched shard gets an "intent": a provisional value tagged T, written in parallel.
3. Flip T's record to COMMITTED. This single key is the atomic commit point.
4. Intents are resolved into real values asynchronously. A reader that meets an intent checks T's record, so anyone can finish or abort T after a coordinator crash.

Cross-directory `rename` is the main file operation that takes this path. Every operation stays in one shard until range splitting makes a second data shard in phase 13: the control-plane group is its own Raft group from phase 4, but no designed operation writes it and a data shard in one `Txn`, and every volume's keys, `volume/{id}/` included, sit on the one data shard, so the [snapshot cut](block-and-snapshots.md#snapshots-and-clones) and a volume's deletion are one-shard transactions until then. Until then a `Txn` whose keys span two Raft groups is refused with `ErrCrossShard{groups}` before anything is proposed, so nothing comes to depend on an unmodelled path.

- The protocol is finished in phase 13, with a TLA+ model as its first precise form, before its code: the four steps leave out what other systems' bugs came from (what a reader or writer that meets a PENDING intent does and how the coordinator learns it lost, when a record may be removed, how a cross-directory rename refuses to make a directory its own ancestor across shards, and how the snapshot cut's markers commit with the snapshot record), and models of CockroachDB's parallel commit and MongoDB's two-shard transactions found exactly such bugs ([protocol models study](../../studies/protocol-models/README.md)).
- Every transaction gets a commit timestamp from a hybrid logical clock on the coordinator, as in CockroachDB, rather than a central oracle, and intents and committed values carry it in their keys, so the [transactional key-value and SQL layer](roadmap.md#roadmap-and-open-questions) can later read at a timestamp without a second commit protocol or key format; filesystem operations read only the newest version.

## Map

- **Code.** `internal/meta`: `ctl.go` and `ctladmin.go` (the `ctl/` keys, steps and commits), `keys.go` (`AppendKey`, `DecodeKey`; `testdata/key_golden.txt` freezes the encoding), `fsops.go` and `fs.go` (`meta.FS`, every filesystem `Txn`), `openreg.go` (the open registry and grace period); `chunkstore.Next` (a step's table within its byte budget).
- **Specs.** [`models/purge`](../../models/purge/purge.tla) (open registry, grace period, orphans), [`models/recall`](../../models/recall/recall.tla) (cache modes, grace), [`models/sessions`](../../models/sessions/sessions.tla) (session table, locks, `MarkDown`), [`models/epoch`](protocol-models.md#protocol-models) (per-PG tables). The filesystem transactions' races and the control-plane commit rule have no model yet.
- **Settings and limits.** `max_ctl_txn_bytes` (896 KiB, a control-plane `Txn`), `max_scan_bytes` (256 KiB), `ReclaimGap` (100 ms), `session_lease`, `dead_wait`, `case_index` (per volume, off by default), `MaxValue` (1,000 bytes), `meta.MaxSplit` (64 KiB), `MaxKey` (1,032 bytes, room for the 1,029-byte S3 index key), 8,192 session keys per `Txn`.
- **Phase 13.** Range splits past the first data shard, cross-shard transactions and their model, two-phase volume creation, a split's `f` key.
