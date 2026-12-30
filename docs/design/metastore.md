# Metadata layer: MetaStore

The MetaStore is an ordered, transactional key-value store, sharded into many small Raft groups, each with its own leader. Consensus is needed per key, not globally. The API, the state machine, the router and the key encoding are `internal/meta`; the Raft shard under it is `internal/raftshard`. This page is the API and its contract; the rest of the MetaStore is in:

| Page | Holds |
| --- | --- |
| [MetaStore storage and Raft](metastore-raft.md#metastore-storage-and-raft) | One group's Raft: storage, rounds, group commit, leader leases, failover timing, voter placement and replacement |
| [MetaStore keys and transactions](metastore-keys.md#metastore-keys-and-transactions) | The key layout, the control plane's commits, each filesystem operation's `Txn`, the inode owner's open registry |
| [MetaStore sharding and hosts](metastore-sharding.md#metastore-sharding-and-hosts) | Routing, the control-plane host, replicas on a storage disk, the operator's commands |
| [Wire messages](wire-messages.md#wire-messages) | How messages are framed and why |

```go
type MetaStore interface {
	Txn(t Txn) (Result, error)
	Scan(start, end []byte, limit int) (kvs []KV, more bool, err error)
}

type Txn struct {
	Ops    []Op
	Replay []byte // the replay record's key, fs/{volume}/{slot · 0}/r/{session}/{mount}/{request}, or nil for an internal transaction
	Oldest uint64 // the mount's oldest outstanding request; its records below it are dropped
}

// The op kinds, the whole set:
//   Put(key, value)
//   Delete(key)                          succeeds if the key is absent
//   DeleteRange(start, end)              removes every key in [start, end)
//   Update(key, off, Set|Add|Bump, n)    changes the 8-byte big-endian field at off; an absent key
//                                        or short value reads as zeros; Add wraps; Bump stores
//                                        max(n, field + 1), so the field always moves forward,
//                                        saturating at 2^64 - 1
//   Check(key, value | absent, final)    the key holds exactly value, or is absent
//   CheckEmpty(start, end, final)        no key in [start, end)
//   CheckField(key, off, n)              the key is present and its 8-byte field at off holds n

type Result struct {
	FailedCheck int      // index of the first failed check, or -1
	Actual      []byte   // that check's key's current value; nil if absent, a CheckEmpty or replayed
	Updated     []uint64 // each Update's new field value, in op order
}
```

## Happy path

**A `Txn`.**

1. The caller's router sends the `Txn` to the leader of the one group all its keys fall in ([Routing](metastore-sharding.md#metastore-sharding-and-hosts)).
2. The leader checks its limits, batches it with the others of the round into one log entry and commits that entry through Raft ([Group commit](metastore-raft.md#metastore-storage-and-raft)).
3. Every replica applies the entry in log order: all of the `Txn`'s checks against the state before it, then, if all pass, its writes in order.
4. The leader answers once it has applied the entry: the `Result`, or the first failed check with its key's current value. A `Txn` with a replay key also writes its result as the replay record, so a resend returns it, and is refused (`ErrForgotten`) below the mark its mount's removed records left.

**A replica comparison.** Every `consistency_interval` the leader commits a check marker; each replica hashes its state as of that index; the leader collects the voters' hashes and commits a verdict naming any voter whose hash differs from a majority's, and the named replicas halt ([Replicas are compared](#replicas-are-compared)).

## Promises

- A `Txn` is all-or-nothing and serializable within its group: its checks see the state before it, and if one fails nothing of it applies.
- Every replica of a group ends with the same state for the same log, or the comparison halts the ones that differ; a replica that cannot decode a committed entry halts rather than skip it.
- A client `Txn` resent under its replay key returns its first result and applies once, however late a copy arrives; an internal `Txn` repeated after an election fails its checks rather than doing harm.
- A `Txn` or `Scan` past a limit is refused with an error before it is proposed, never split and never a panic.
- Writers sharing a key through `Update` never fail each other's `Txn`s.

## Failure classes

| Failure | What handles it | Checked by |
| --- | --- | --- |
| A committed entry a replica's release cannot decode | The replica halts and acts as a down one; it is replaced on another node | voters `ci-halt`, `ci-halt-live`; `neg-halted-keeps-leading`, `neg-halted-silent` |
| Two releases apply one entry differently, or a replica's state is corrupted | The comparison's verdict halts the minority, or the whole group when no majority agrees | [compare model](../../models/compare/compare.tla) `VerdictsJust`, `NamedHalted`, `HaltedStill`; `neg-own-hash`, `neg-majority-of-reports`, `neg-no-minority-halt`, `neg-no-group-halt`, `neg-hash-now`, `neg-install-runs`, `neg-marker-unchecked` |
| A release that writes wrong `Txn`s every replica applies alike | Not caught here: the [auditor](operating.md#operating-the-cluster) and [metadata exports](safe-operations.md#metadata-exports) | none by design |
| A replay key holding a value that is no record | Every replica answers `ErrMalformed` and changes nothing | `TestAReplayKeyHoldingNoRecordIsMalformed` |
| An internal `Txn` repeated after an election, or racing a write | Checks on everything it read | (no spec checks this yet) `TestInternalTxnsRepeatedAfterAnElectionFailTheirChecks` |
| A new op kind or entry format during a rolling upgrade | Used only once the operator raises the [format level](log-cleaning.md#log-space-and-cleaning) | format model |

## How a `Txn` applies

Every replica evaluates a `Txn` when it applies the log entry, in log order: every `Check`, `CheckEmpty` and `CheckField` against the state before the `Txn`, then, if all pass, every write in list order, each seeing the ones before it. Nothing is ever undone, since no write can fail once the checks pass. A failed check applies nothing and returns its index and its key's current value, so the caller can retry without another read. This is etcd's rule (compares before ops) and CockroachDB's order within a batch; etcd refuses two writes to one key in one `Txn`, but here they are common (`mtime` and `ctime`, size and `alloc_end`).

Evaluating at apply time costs each replica the checks' reads, about 1 µs each from the memtable, and makes the ops' meaning disk format: a new op kind or entry format needs a raised [format level](log-cleaning.md#log-space-and-cleaning), which the operator raises only once every node runs a release that decodes it, as CockroachDB gates new behavior on its cluster version. Rejected: CockroachDB's evaluation at the proposer, which would make a write that depends on a key wait until the write before it on that key applied, or make the leader track every proposal in flight.

**Why consensus is unavoidable.** Leases, atomic rename and S3 `if-not-exists` are compare-and-set (CAS) operations, and agreeing on one CAS winner among replicas that can crash is consensus. Rejected: Dynamo-style quorums and conflict-free replicated data types (CRDTs), which scale without a leader but cannot do CAS: two racing lock grabs would both succeed.

## A replica that cannot decode a committed entry halts

It applies nothing of that entry or after it, refuses `Txn`s and reads with `ErrHalted`, answers its waiting `Txn`s as dropped, reports the entry's index and when it halted, and halts there again after a restart. Skipping was rejected: it would let replicas on different releases hold different states under one log. Since the entry came from the network and the disk, this is an event, never a panic.

- The halted replica acts as a down one so the group commits on the others: it takes no appends and restores no snapshot, since its log can never compact past its applied state, votes, campaigns and fortifies in no election, serves no lease read, and sends snapshots without data.
- While it leads it hands its leadership on, at most once an election timeout so a group whose every replica halted does not spin new terms; once it no longer leads it answers an ask about it as gone, so its followers stop supporting it (`neg-halted-silent`).
- The control plane replaces it after `refill_after`, on another node only, so on three metadata nodes not until one is free ([Replica placement and replacement](metastore-raft.md#metastore-storage-and-raft)).
- A `Txn` whose replay key holds a value that is not a record is different: every replica holds the same value, so each answers `ErrMalformed`, changes nothing, and none diverges.

## Replicas are compared

A halt catches an entry a replica cannot read, not one two releases apply differently, and Raft replicates commands, not their results: a release whose apply step differs would leave replicas that agree on the log and disagree on the state, with no error anywhere. So every group checks its replicas against each other, as CockroachDB's consistency checker does.

- **The marker.** Every `consistency_interval` (default 1 h) the leader commits a check marker, the first one a random part of an interval early so the groups of a node started together do not hash together. It commits one early too once a voter restarted, since a restart is how another release comes to a voter, and [the upgrade's walk](file-frontend-ops.md#rolling-upgrades) waits for that check. Every voter sees a restart by itself: the grants of its lease from that node carry another run ID. The leader waits first until every voter fortifies it and takes its appends, as one handed the marker inside a snapshot hashes nothing. Each voter keeps the marker owed until one applies past the end of the log it held as it saw the restart, so a leader's stop does not lose it, and a marker already under way, which the restarted voter's log may hold, does not pay for it. A voter that never comes back grants nothing and owes nothing; a new group or a replaced voter compares once, as its first grants are a new run too. Rejected: an operator's command to compare now, a new kind on the wire for what the run ID already tells every voter; and the end of the node's `maintenance` mark, which storage nodes read once a second, so one shorter than that passes unseen. Each replica, on applying it, opens a point-in-time view of its tree and hashes its state as of that index in bounded steps, the replicas of a loop together at most `MaxScanBytes` of keys and values a loop pass, as the [orphan scan](metastore-keys.md#grace-period) reads, so writes applied meanwhile change nothing.
- **Byte-identical state.** The hash covers raw key and value bytes, so two releases at one format level must write byte-identical state, not merely state that behaves the same: a release that re-encodes a record would have its replicas halted as the minority during a rolling upgrade.
- **The verdict.** The leader asks each voter for its hash once a heartbeat until it has it, compares each time a hash arrives, and when a hash is held by a majority of the voters, commits a verdict naming each voter whose hash differs. The majority counts the voters, never the reports so far, and the leader compares with the majority, never with its own hash, so a leader that diverged halts itself. A named replica halts as on an entry it cannot decode, at the verdict's index, whether it applies the verdict, installs a snapshot taken past it or restarts from a base past it: each replica a verdict halted is kept in the state, with the verdict's index, and so in its snapshots, and a replica whose own ID is there never runs.
- **No majority.** When no hash can reach a majority, counting the voters not yet heard from with each and none an earlier verdict halted, the verdict names none and halts every replica, raising Unavailable: no replica can be trusted to lead, and halting only some would split the group. The halted replicas keep their state, since a replica is deleted only once a committed configuration removes it, and a group whose every voter halted commits none, so the group stays down until an operator recovers it from a chosen replica or a metadata export (**Recover a halted group** in the phase 6 checklist).
- **Replacement.** A minority the verdict named is replaced after `refill_after` on another node, from the voters still running, but only when a metadata node holds none of the group's voters: on three metadata nodes it is not replaced until one is free, so the group runs on two voters and a later difference between them halts it.
- **Upgrades.** During a [rolling upgrade](file-frontend-ops.md#daemon-restart-and-upgrade) the check runs at each node's upgrade, so a replica on the new release is compared with replicas still on the old one before a second node moves.
- It catches replicas that diverge; it cannot catch a release that writes wrong `Txn`s every replica applies alike, which the [auditor](operating.md#operating-the-cluster) and [metadata exports](safe-operations.md#metadata-exports) are for.

## Why `Update`: keys many writers share

Of the concurrent writers in one round that compare one key, only one commits and the rest retry. Some keys are written by many clients at once: a slot's counters (`n`, `u`), and a directory's attributes, whose `mtime` and `ctime` every `create`, `mkdir`, `unlink` and `rename` in it moves (POSIX, checked by `pjdfstest`), as `mkdir` and `rmdir` move its link count. With compare-and-set only, 64 parallel creators in one directory (`make -j`, a parallel copy, many pods writing one upload directory) would get one create per commit, 333 to 1,667 per second; with an `Update` that cannot fail, the shard's loop is the bound, about 60,000 proposals per second at 90% busy ([raft rounds spike](spikes.md#appendix-raft-rounds-spike)).

- So keys many clients write change only through `Update`. Every node writing one file closes and `fsync`s it, so a commit of it that compared the whole attributes would fail on each of the others' and retry without bound. A `close` or `fsync` that leaves the size as it is `Bump`s `mtime` alone under a `CheckField` of the size alone; a node shows `ctime` as at least `mtime`. A commit that moves the size or `alloc_end` (an extension, a raise) checks by `CheckField` only the size, `alloc_end`, the hole and `ctime` it read, sets them by `Update` and `Bump`s the times, so another node's `fsync` never fails it ([why that check is enough](freeing-space.md#truncate)). The size checks keep the `u` delta consistent. A `setattr` replaces the attributes by `Check`-and-`Put`, as does a raise that fills the hole, since an `Update` cannot shorten the value. The `CheckField` also fails once the file is gone, so a commit landing after its session's fence and the file's free recreates no attributes, which an `Update` alone would.
- A parent's times move by `Bump`, so a create from a node whose clock is behind still moves the directory's `mtime` by at least 1 ns ([Modification time](file-frontend.md#client-design)).
- FoundationDB's atomic `add` and `max` at "a known offset in the value" are the precedent, CockroachDB's `Increment` the single-key form. `CheckEmpty` is etcd's `Compare` over a `range_end`: `rmdir` and rename over a directory need it for `ENOTEMPTY`, flock for "no other holder", and the purger for the gaps in what it consumes ([MetaStore API study](../../studies/metastore-api/README.md)).

## Internal transactions are guarded

A client request is safe to resend because of its replay record ([Daemon restart](file-frontend-ops.md#daemon-restart-and-upgrade)). A `Txn` without one, from the control-plane leader or the purger, carries a `Check` or `CheckEmpty` on every key or range it read, so a repeat after an election, or a write that raced it, fails instead of doing harm; an `Add` whose repetition would matter, such as one to `u`, rides only in a `Txn` with a replay key or a check a repeat would fail. Being idempotent is not enough: a blind delete retried after an election can remove an entry written after its first attempt applied. The exceptions remove keys nobody writes again: replay records below a mount's oldest outstanding request, and a departed session's records.

## Limits

Checked before proposing, as errors, never panics:

- A `Txn` has at least one op and encodes to at most `max_txn_bytes` (256 KiB, a quarter of `max_group_commit_bytes` and three times the largest designed transaction, a 64 KiB xattr in pieces), or `max_ctl_txn_bytes` (896 KiB) when every key it names is under `ctl/`, where whole control-plane tables commit ([`ctl/` keys and commits](metastore-keys.md#metastore-keys-and-transactions)); both leave room for the headers in a 1 MiB log entry. A `Txn` is never split, since splitting breaks all-or-nothing.
- Keys are at most `MaxKey` (1,032 bytes), values `MaxValue` (1,000), and each `DeleteRange` and `CheckEmpty` bound at most 1,000 bytes with its start below its end, so a range removal fits the [LSM tree](on-disk-format.md#on-disk-format)'s page.
- A replay key must lie under the replay tag (`ErrBadReplay`), so the range below `Oldest` that its apply removes holds that mount's records alone, and a `Txn` with one holds at most 124 `Update`s, so its record fits `MaxValue`.
- An op carrying a field its kind does not encode is refused, since an entry decoded differently from what its leader checked would fail on every replica.

**`Scan`** reads `[start, end)` from one point-in-time view, at most `limit` keys and at most `max_scan_bytes` (256 KiB), and sets `more` when it stopped at either bound. A `limit` below 1 is an error, since an unbounded reply would allocate without bound. The caller resumes with `start` = last key + `0x00`, which is also S3's `start-after` and a `readdir` cookie, so a scan bound may be `MaxKey` + 1 bytes; it is never stored. A prefix scan is `Scan(p, PrefixEnd(p), n)`, and a point read such as `getattr` or `lookup` is `Scan(k, k + 0x00, 1)`. CockroachDB bounds a reply by keys and bytes the same way; etcd returns `more`.

## Map

- **Code.** `internal/meta`: `txn.go` (the API and limits), `compare.go` (replica comparison; its asks and answers ride `internal/raftshard`'s messages), the state machine and its halt.
- **Specs.** [`models/compare`](../../models/compare/compare.tla) (comparison and verdicts), [`models/voters`](../../models/voters/voters.tla) (a halted replica in its group). Internal transactions' guards have no model.
- **Settings.** `consistency_interval` (1 h), `max_txn_bytes` (256 KiB), `max_ctl_txn_bytes` (896 KiB), `max_scan_bytes` (256 KiB), `MaxKey` (1,032 bytes), `MaxValue` (1,000 bytes), `refill_after`.
- **Operating facts.** A group whose every voter halted stays down until an operator recovers it (**Recover a halted group**, phase 6 checklist). A release must write byte-identical state at a format level, or a rolling upgrade halts its replicas.
