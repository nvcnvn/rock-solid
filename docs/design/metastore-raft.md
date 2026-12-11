# MetaStore storage and Raft

Continues [Metadata layer: MetaStore](metastore.md#metadata-layer-metastore). This page covers one shard's Raft group: where its log and state live, how it commits a write, serves a read and fails over, and how its voters are placed and replaced, the control-plane group's included. The [voter replacement model](../../models/voters/voters.tla) is the protocol; its rules and properties are named in backticks below.

**Storage.** Each shard replica lives on one disk of its node. Its Raft log and its state, an LSM tree, are part of that disk's [log](on-disk-format.md#on-disk-format), so the daemon embeds no key-value engine and SPDK drives hold metadata too.

## Happy paths

**A write.** The leader batches the `Txn`s that arrive while a round is in flight into one entry ([Group commit](#group-commit)); a round is one durable step of the replica's Raft state.

```mermaid
sequenceDiagram
    participant C as Client
    participant L as Leader replica
    participant LD as Leader's disk log
    participant F as Follower replica (x2)
    participant FD as Follower's disk log
    C->>L: Txn
    L->>L: propose at once, or gather until the round in flight is durable
    par same round
        L->>LD: entry + hard state in the next record
        L->>F: append
    end
    F->>FD: entry + hard state in the next record
    FD-->>F: durable
    F-->>L: append accepted
    LD-->>L: durable
    L->>L: quorum holds the entry: commit, apply
    L-->>C: answer (entry of the leader's own term)
    L->>F: commit index with the next append or heartbeat
    F->>F: apply
```

**A read.** A new leader fortifies its term: each follower whose loop's [loop-pair lease](epochs.md#epoch-changes-and-failure-detection) to the leader's loop holds records its support. Once a quorum supports it (in each half of a joint configuration) and it has committed an entry of its term, `LeaseRead` says yes, and the leader serves reads from a point-in-time view of its LSM tree with no round trip, for as long as the loop-pair leases hold.

**A failover.** The leader's node crashes. Its followers' grants to its loop lapse one `primary_lease` after their last renewal; each then campaigns, pre-vote first, after a random `raft_lapse_campaign`. The winner fortifies its term, commits an entry of it and serves again ([Timing](#timing)).

**A voter replacement.**

1. A voter's disk is down for `refill_after`, or its log is gone, or the replica halted, or it never caught up, or its drive moved ([Replica placement and replacement](#replica-placement-and-replacement)).
2. The control-plane leader's `Control` places a replacement with `meta.PlaceVoters` under a replica ID its group never had, and commits the new plan in the shard map.
3. The group's leader takes the plan (`Shard.SetPlan`) and adds the replacement as a learner.
4. The learner catches up, from a snapshot and then appends.
5. The leader proposes one joint change that removes the dropped voter and promotes the learner; etcd-raft leaves the joint configuration on its own ([The swap](#the-swap)).
6. Node heartbeats report each replica's applied configuration; once the plan is complete, the `Control` names the removed replica in its node's heartbeat answer, and the node deletes it ([When a plan is complete](#when-a-plan-is-complete)).

**A control-plane voter's first start.** `rock-solid ctl -format` finds no log, asks every voter it knows in rounds whether any of them heard a log under its ID, and starts once two successive full rounds agree it may ([A control-plane voter whose log is lost](#a-control-plane-voter-whose-log-is-lost)). A new cluster's voters all start a round or two after the last of them runs.

## Promises

- An entry the group committed is never lost and every replica agrees on it, while fewer than a quorum of each configuration lose their log (`CommittedNeverLost`, `CommittedAgree`). A `Txn` is answered only once its leader applied it; a resend under the same replay key returns the result it had.
- At most one leader per term (`AtMostOneLeader`), and at most one replica serves lease reads at a time, seeing every committed entry (`OneLeaseReader`, `LeaseReadsCurrent`).
- A replica's state is deleted only once its group's committed configuration removed it (`DeletesOnlyRemoved`); a replica learns it was removed only when it was (`LearnsOnlyRemoved`); a removed replica is never added back (`NoneReAdded`).
- A control-plane voter whose log was lost never starts a new log under its ID, while fewer than a quorum of the group's logs are lost (`FencedStayDown`, with `AtMostOneLeader` under lost logs); a deleted voter never starts again. Its old log, its disk reattached, runs until a peer or its own applied state stops it, Raft's safety holding meanwhile (`ci-restored`).
- Under fair scheduling a swap commits, the group ends with a leader of the new configuration, every removed replica is deleted and every new voter starts (`SwapCommits`, `NewLeader`, `RemovedDeleted`, `AllStart`, `NewStarts`; the `*-live` configurations).
- A crashed leader is replaced in about 3.2 to 4.3 s ([Timing](#timing)), reasoned and not yet measured over many groups.
- A disk retains at most twice `max_replay_bytes` of Raft entries, so one stuck group never stalls the disk's chunk writes ([Log entries and log room](#log-entries-and-log-room)).

## Failure classes

| Failure | What handles it | Checked by |
| --- | --- | --- |
| Crash mid-round, torn round at the log's tail | A round reaches the shard only once its last blob is durable; replay drops a torn one whole | `TestARoundSpansBlobsAndATornOneChangesNothing` |
| A leader crashes before its own flush, losing a tail it sent | It counts its own copy toward a commit only once durable | voters `synced`; `deep-replace-crash-live` |
| Restart forgets a commit it acted on | Every round writes the newest hard state; a round that commits a configuration change sends nothing before its flush | `NewestHardState`, `DurableConfCommit`; `neg-hard-state-old`, `neg-conf-commit-not-durable`, `neg-restart-commit-at-base` |
| Leader crash or partition | Grants lapse, followers campaign after `raft_lapse_campaign`; a follower whose grant holds drops challengers' votes | voters `AtMostOneLeader`, `OneLeaseReader`; epoch model's lease configurations |
| Clock slew | Leases counted on both clocks by the [lease-time rule](epochs.md#epoch-changes-and-failure-detection) | epoch model (`neg-grantor-faster-clock`, `neg-holder-slower-clock`) |
| Lost or corrupt message, peer connection lost | Dropped and counted, Raft resends; `PeerLost` marks the peer unreachable so the leader probes | `raftshard` wire tests |
| Disk down, or its log gone | Replaced after `refill_after`, or at once, under a new replica ID | `ci-swap`, `ci-live` |
| Disk returns under its old log ID missing acknowledged writes (lying write cache, restored image) | Halted with cause `lost log` at the first heartbeat whose commit index passes its log, then replaced | (no spec checks this yet) `TestAWipedReplicaHaltsAsOneThatLostItsLog`, `TestAVoterHaltedOnALostLogIsReplaced` |
| Committed entry the state machine cannot decode | The replica [halts](metastore.md#metadata-layer-metastore), hands leadership on, is replaced on another node | `ci-halt`, `ci-halt-live`; `neg-halted-keeps-leading`, `neg-halted-silent` |
| Learner that never catches up, replica never started or cut off | Replaced once it has not held its plan for `refill_after` while a majority does | (no spec checks this yet) `TestAFailoverStartsAStuckVotersCountOver` and the stuck-voter tests beside it (`internal/meta/members_test.go`) |
| Drive moved to another node | Placed again under a new ID and swapped out | `ci-live-moved`, `deep-live-moved` |
| Replacement joins as a voter, or is promoted before it caught up | Learner first, promoted only once caught up | `neg-voter-first`, `neg-eager` |
| Two changes in flight, campaign with a committed change unapplied, a joint quorum counting one half | One change at a time; etcd-raft's rules kept | `neg-one-at-a-time`, `neg-campaign-unapplied`, `neg-joint-one-half` |
| Leader acts on a stale plan, or removes a dropped learner before adding the planned replicas | `Shard.stale`: fresh IDs order plans; every planned replica is added first | `PlanVersions`, `AddsFirst`, `NoneReAdded`; `ci-drop-learner`; `neg-stale-plan`, `neg-remove-first` |
| Replica misses its own removal | Asks its peers; a peer answers a non-member's message | `LearnsOnlyRemoved`; `neg-notice-any-index`, `neg-notice-non-member` |
| Dropped voter wins the joint configuration and leads | Followers ask the leader's node; the removed leader serves no lease read | `neg-no-support-ask`, `neg-removed-keeps-lease` |
| Removed replica deleted or silenced too early | It stays a voter until the plan completes | `RemovedStaysVoter`; `neg-removed-deletes-at-once`, `neg-removed-applies-removal`, `neg-delete-on-plan` |
| Plan completion counted on a joint report | Joint reports never count | `neg-joint-report-counts`; `ci-two-plans` for overlapping plans |
| Control-plane voter's log lost | Records, the ask in rounds, the fence | `LostLogFenced`, `FenceCommitted`; `ci-wipe`, `ci-replace`, `deep-replace`, `ci-replace-rounds`; `neg-ask-newest`, `neg-fence-wedge`, `neg-lost-log-rejoins`, `neg-removed-uncounted` |
| Removed control-plane voter's deletion | Deleted only once its records are held elsewhere | `DeleteRecorded`, `DeletedStayDown`; `ci-replace-twice`, `ci-replace-twice-live`, `ci-replace-crash-live`; `neg-delete-unrecorded`, `neg-delete-waits-on-deleted` |
| Removed control-plane voter's deletion when a record holder loses its log | Waits on the fence | (no spec checks this yet: liveness only, needs six replicas) |
| Late `MsgTimeoutNow` after a transfer aborted | The old leader ends its lease for the rest of the term | epoch `ci-transfer`; `neg-transfer-keeps-lease`, `neg-abort-keeps-term` |
| A stuck group fills its disk's retained entries | `Store.RaftFull` back-pressure and checkpoints | `TestAStuckFollowerShardNeverStallsChunkWrites`, `TestAFullMetaShardTakesEveryMessageButAnAppend` (accounting, no model) |

## etcd-raft, pinned and forked

The **Raft shard** (`internal/raftshard`) is etcd-raft itself (`go.etcd.io/raft/v3`, pinned to v3.6.0), which already has the sans-IO shape: the shard wraps its `RawNode` in `OnEvent`, the driver feeds it ticks and messages, and it returns a `Ready` of entries to persist, messages to send and entries to apply. Ticks, messages and persistence all belong to the driver, so it shares flushes, batches messages per connection and quiesces shards across every group on the node.

- Rejected: etcd-raft's `Node` wrapper and hashicorp/raft, which run their own goroutines or own their storage; a Raft written from scratch, which would have to find again the edge cases etcd-raft has fixed over years in etcd and CockroachDB; v3.7.0, whose `google.golang.org/protobuf` messages make 16 allocations per message against 2.7, spend 1.64× the CPU per proposal, and whose `Storage` returns `[]*pb.Entry`, which would allocate on every read of entries kept off-heap ([raft rounds spike](spikes.md#appendix-raft-rounds-spike)).
- A mature library is no guarantee of safety, so etcd-raft's own tests, the simulator and the voters model all cover the shard.
- **The fork.** Upstream draws election timeouts from `crypto/rand` (`globalRand`), which the simulator cannot replay, so a `replace` builds `go.etcd.io/raft/v3` from a fork of v3.6.0 in `third_party/raft` whose `Config.Rand` takes a seeded `math/rand/v2` source per replica. Its only other change is v3.7.0's ReadIndex retry fix (etcd-io/raft#397), without which late acknowledgments of a retried ReadIndex can confirm a read at a deposed leader's stale commit index. `scripts/raft-tests.sh` runs etcd-raft's own tests on the fork in CI and before every tag update; the patches, and what removes the pin and the fork, are in [tech debts](../tech-debts.md#workaround-etcd-raft-fork-in-third_partyraft).
- **Cost.** A group may cost at most 3 allocations per Raft message and 4 KiB of heap while idle, written or not, which `TestCostPerGroup` holds at 1,000 groups per node on every `go test`; the first bar is the [version pin](../tech-debts.md#version-pin-goetcdioraftv3-v360)'s exit condition. Nearly all of a proposal's allocations are etcd-raft's own, so the driver neither recycles messages nor encodes from entries until a profile says otherwise.

## Rounds: synchronous Ready and Advance

A `Ready` that must be durable (etcd-raft's `MustSync`: entries, a new term, a vote or a snapshot) becomes the shard's *round*: the driver flushes it, and only once it is durable does the shard write it to its `raft.Storage`, send the messages it held, hand over committed entries and call `Advance`. A `Ready` that only moves the commit index needs no flush, as in etcd, since Raft's safety does not rest on a durable commit index, with two exceptions, without which a replica can restart in a configuration older than one it knew committed and help elect two leaders of one term:

- every round writes the newest hard state etcd-raft handed out (it hands one out only where it changed): `NewestHardState`, `neg-hard-state-old`;
- a `Ready` that commits a configuration change, or whose committed entries stop short of the commit index its messages carry (entries come in pages of up to 1 MiB), is a round that sends nothing before its flush: `DurableConfCommit`, `neg-conf-commit-not-durable`.

etcd-raft drops a transfer's `MsgTimeoutNow` while a committed configuration change is unapplied, so the shard keeps one that arrives mid-round and steps it after.

Asynchronous storage writes stay off: with them a restored snapshot can overtake committed configuration changes queued for apply, which panics upstream ([study](../../studies/etcd-raft-async-snapshot-apply/README.md)). Turning them on needs two guards: dropping apply work a restored snapshot covers, and never compacting past the durable commit index.

## Ticks and messages

The shard ticks once per 10 ms of `ctx.Now` and credits at most one heartbeat of ticks per event, since a longer gap means the loop stood still with the leader's messages possibly waiting behind the timer. Dropping time only delays elections: nothing counts ticks for safety, as `CheckQuorum` is off and leases count on the clocks.

A message is the group's ID (the control-plane group's carries the sender's log ID instead, [below](#a-control-plane-voter-whose-log-is-lost)) and the encoded `raftpb.Message`, inline up to 256 bytes and otherwise in a pool buffer. One that does not decode, carries a snapshot the state machine refuses, or names another group or replica is dropped and counted, never answered; an append the pool has no buffer for is dropped as lost, for Raft to resend; a lost connection (`PeerLost`) reports the peer's replicas unreachable, so the leader probes them.

## Log entries and log room

**Log entries.** A round's entries, hard state and any restored snapshot join the next record of the [disk log](on-disk-format.md#on-disk-format) through the disk's *host*, which carries every shard's rounds on the disk as blobs of the shard's owner and reports a round durable only once its last blob is, so a torn round never reached the shard and replay drops it whole. A restart replays the shard's rounds in log order; the round's record format and replay rules are in `raftshard/round.go`.

- A leader's appends go out in the same round as its own write, as etcd's server sends them. Every other message waits for the round's flush, since an acknowledged entry, a granted vote and a new term must survive a crash (Figure 2 of the Raft paper), except pre-votes and their answers, which change no hard state. The leader counts its own copy of an entry toward a commit only on the answer it steps at `Advance`, so a crash can take from it an entry a follower holds, never one it counted (`synced` in the voters model).
- etcd-raft reads entries synchronously while it builds appends, so the shard keeps every entry since its last compaction in memory, in pointer-free chunks that serve any range with no allocation per entry and are all freed by a compaction that leaves no payload. They belong in the loop's off-heap slab ([tech debt](../tech-debts.md#workaround-lsm-runs-and-retained-raft-entries-on-the-go-heap)). The shard compacts once the memtable that applied the entries has flushed.

**Log room.** A round's blobs stay live until a later durable round or full rewrite holds everything of them a restart still needs (the rules are `raftshard`'s host). A deleted replica's blobs die at once, and a disk gives a blob owner to no new shard while its blobs can replay. A shard's replay LSN is the older of its oldest live round and its memtable's start.

- So that an idle shard's hard state, a stuck follower's uncommittable entries, or the boot state of a replica its leader never reached cannot hold the replay floor back for good, a checkpoint writes them again once the oldest live round falls behind the last manifest's base, as etcd's write-ahead log carries its hard state into each new file.
- A shard takes no new entries once it retains its share of twice `max_replay_bytes` (`Store.RaftFull`): a follower drops appends, which Raft takes as lost, a leader refuses proposals as overloaded (`ErrOverloaded`), and the disk takes one checkpoint for a full shard per commit it applied. That bounds retained entries by twice `max_replay_bytes` per disk.
- The costs: a stuck shard about doubles its disk's writes while stuck, and a busy shard among idle ones checkpoints once per share of its own writes, which caps its throughput.

## Snapshots

A snapshot is built when the leader needs one, at its applied index, with the configuration there and the state machine's [point-in-time view](lsm-tree.md#the-lsm-tree) as its data. One kept from the last compaction was rejected: it could predate a learner added since, which would refuse it. It goes out whole in one message and is reported finished a heartbeat later, so a lost message does not leave the leader in `StateSnapshot` for good and a refusing follower is not resent one every round. A follower on the round driver writes a restored snapshot's data as sorted runs of its tree ([A MetaStore replica on the round driver](metastore-sharding.md#metastore-sharding-and-hosts)); the control-plane host still carries it in the round ([tech debt](../tech-debts.md#workaround-the-control-plane-hosts-restored-snapshot-in-its-round)). The shard hands restored snapshots and committed entries to its state machine within the call that takes them (`Config.Apply`), since a snapshot can be built later in that same call (`Config.SnapshotData`).

## Shard count

A shard splits, at a slot boundary, once it holds more than `shard_split_size` (default 512 MiB, as CockroachDB's ranges), so a 3 to 10 node cluster runs tens of groups per node. Splitting by load comes with leader balancing. The Raft shard is built to stay cheap at about 1,000 groups per node, so per-group cost never limits splitting:

- **Batching per connection.** The driver sends every group's messages for one peer loop as one batch over their [connection](modularity.md#runtime-in-go). In the spike, 80,000 Raft messages per second fit in 240 batches.
- **Quiescence.** A group with no writes stops ticking and heartbeating. The [multi-Raft spike](spikes.md#appendix-multi-raft-spike) cut the idle cost of 3,000 replicas from 13% of a core at the design's timing, 36% at raft-rs's default 50 ms heartbeat, to 0.07%. Its leader keeps its [lease](#reads-and-leader-leases) and its followers stay loyal through the loop-pair leases, so a quiescent group sends nothing until it writes again or a loop-pair lease lapses, which wakes every group led from that node. TiKV's hibernate regions and CockroachDB's leader leases on store liveness work the same way.

## Timing

`raft_heartbeat` defaults to 100 ms and `raft_election_timeout` to a random 1 to 2 s, on a 10 ms election tick: with only a few distinct timeout values, followers time out together and split the vote.

- A crashed leader's followers stay fortified until its node's grants lapse, `primary_lease` (4 s, up to 5.2 s under a slewed clock); a leader's node restarted in place asks for no lease during its restart wait, so its groups wait the same.
- The lapse shows the follower its leader's node is gone, so it campaigns, pre-vote first, after a random `raft_lapse_campaign` (150 to 300 ms, the range the Raft paper measured, §9.3) rather than a whole election timeout. A failed pre-vote, because another voter's grant has not lapsed on its own clocks, retries at its election timeout.
- So the failover budget is about 3.2 to 4.3 s from crash to new leader (a grant lapses one `primary_lease` after its last renewal, up to a heartbeat before the crash), up to 5.5 s under a slewed clock, and 1 to 2 s more for a group whose campaigns collide. Over many groups that budget is reasoned, not measured: no run has measured many groups campaigning on a lapse ([open question](roadmap.md#roadmap-and-open-questions)).

**Control-plane failover and client leases.** The control-plane group fails over the same way, and meanwhile a client keeps the lease of its last answered renewal. By the [lease-time rule](epochs.md#epoch-changes-and-failure-detection) a client ends that lease `lease_drift` and `ResumeThreshold` (1 s) early, about 7.26 s after the renewal on a clock a time daemon runs 22.6% fast, so a control-plane failover longer than about 6.3 s pauses that client's writes until the new leader answers, and one longer than about 7.9 s pauses every client's ([Sessions and fencing](sessions.md#sessions-and-fencing)). The budget stays within about 6.3 s except where a slewed clock and colliding campaigns meet. `session_lease` stays at 10 s: the pause fences nobody, and a longer lease would hold a dead client's locks longer. A crashed control-plane leader's own disks are marked down about `member_timeout` after a write waits on them under the new leader, and otherwise after the failover, `MoveAfter` and `node_down_after` ([Failure detection](epochs.md#epoch-changes-and-failure-detection)).

## Replica placement and replacement

The control-plane leader places every data group's three voters, one per node on nodes that hold metadata, each on the up disk with the fewest voters of any group (the lower disk ID on a tie), and records them in the shard map under `ctl/`. Placement is a pure function of the shard map, the disk record, the halted and stuck replicas and the time (`meta.PlaceVoters`), counting each voter on the node its disk now reports from. A group obeys its own configuration, in its Raft log; the shard map is the plan its leader drives it toward (`Shard.SetPlan`).

- **Fresh IDs.** A new voter always takes a replica ID its group never handed out, so a replica whose disk lost its log rejoins under a new ID. `PlaceVoters` never reuses an ID or shrinks a group, and `SetShardMap` refuses a map that would.
- **A log that lost acknowledged writes.** A replica that comes back under its old ID on a log missing what it acknowledged, which only a disk that loses acknowledged writes under the same log ID makes (a write cache that lied, an older image restored), is halted for good by the first heartbeat from its leader whose commit index, the leader's match for it, passes its log, where etcd-raft would panic. It reports the halt with cause `lost log` and is replaced as any halted replica. Before that heartbeat, and again after a restart, since the halt is not durable, it may still vote. A leader drops a rejection whose hint is below the sender's match, which etcd-raft would answer with the same append at once, round after round.

A voter is replaced:

- when its disk has been down for `refill_after`, as a PG member is refilled ([Failure detection](epochs.md#epoch-changes-and-failure-detection)), or at once when its disk's log is gone, on the up disk with the fewest voters among other nodes holding none of its group and its own node's other disks. With none it stays, so on three metadata nodes a group with a node down runs on two voters and survives no further failure;
- when it [halted](metastore.md#metadata-layer-metastore), as if its disk went down at the halt, but only on another node, since its own node's disks run the same release; each heartbeat reports halted replicas with each halt's index and age;
- when, planned and on an up disk, it has not held its plan for `refill_after` while a majority of the plan's voters do (a learner that never catches up, a replica never started, one cut off from the leader), on another node. A voter holds its plan once its own report shows a configuration that has it as a voter, at or past the plan's leave once any replica reported it. The majority keeps a gap in the reports, such as a release that sends none, from replacing every voter at once. The count lives in the leader's memory, so a control-plane failover restarts it, and since a report carries no log progress, a group whose snapshot takes longer than `refill_after` to reach a learner needs a larger `refill_after`;
- when its disk reports its log from another node, as after a drive is moved: counting it there could put two voters of a group on one node, so it is placed again under a new ID and swapped out like a dead one.

The control-plane group's entry is left as the map has it: its voters are the `rock-solid ctl` processes, so only a staged map changes them ([Replacing one](#replacing-one)). A plan is never taken back when a dead voter returns, as a refilled PG member is not restored, so a flapping node does not start and drop a snapshot transfer each time.

## The swap

A replacement never joins as an empty voter: with one voter of three down, an empty fourth would raise the quorum to three, and every commit would wait for it to catch up from a snapshot of up to `shard_split_size` (Ongaro and Ousterhout, §6; `neg-voter-first`). So the leader adds it as an etcd-raft *learner*, its node in the change's context, and once it has caught up proposes one `ConfChangeV2` that removes the dead voter and promotes the learner through a joint configuration, which etcd-raft leaves on its own. The two survivors are a majority of both halves, so the swap commits without the dead voter or the newcomer, and the [leader lease](#reads-and-leader-leases) needs a quorum in each half throughout.

**Caught up** means having accepted, since the leader took a heartbeat's commit index as its mark, an append of the leader's term up to that index; the leader probes each learner that holds it, as etcd-raft sends an idle follower that is caught up no append (`neg-eager`). Rejected:

- held to the current commit index, a learner behind a slower link trails it for good under steady writes;
- promoted on a match alone, which etcd-raft never lowers, a learner whose node stopped or lost its log after it caught up would be a voter that is down, leaving three voters one failure from stuck;
- a heartbeat answer shows a learner's log only in that etcd-raft panics on a heartbeat whose commit index passes its log, and a failed disk must not depend on a panic.

The leader proposes one change at a time, only once it has applied an entry of its term (`neg-one-at-a-time`), and never its own removal: a leader the plan drops hands its leadership to a caught-up planned voter whose node it holds a loop-pair lease from, since etcd-raft drops proposals while a transfer waits and a dead target would stall them.

## A stale plan

A leader may hold an older plan than one an earlier leader acted on: its node missed the newer one, across a control-plane failover or while a voter of it had no loop. Acting on it would add back a replica the newer plan's leader removed, one that may have learned its removal and then proposes, votes and hands off nothing. Every plan that changes a group names a replica above every ID before it, so the leader acts on its plan only while no member of its configuration is above every ID the plan names (`Shard.stale`), and waits for a newer plan otherwise. For the configuration to show that before anything is removed, a leader adds every planned replica before it removes a learner the plan dropped. Rejected: a plan version kept in the group's state, which every snapshot and checkpoint would have to carry, and a set of removed IDs, which grows for good. Checked by `PlanVersions`, the order `AddsFirst`, and `NoneReAdded` (`neg-stale-plan`).

## Learning a removal

A replica whose removal commits knows it from its log. One that missed it hears nothing more, so after an election timeout without a leader it asks its peers whether it is still a member; a peer whose applied configuration lacks it answers with its applied index, and an answer at or past the asker's own applied index, while the asker's applied configuration holds it, proves the removal committed. Since IDs are never reused it is final. A peer also answers a Raft message from a replica outside its applied configuration with that notice, which reaches a leader cut off while the others swapped it out. A returning voter asks within its restart wait, so it campaigns in no election. A replica is deleted only once its group's committed configuration shows it removed, never on the shard map's word, which runs ahead of the group.

**A removed leader.** A dropped voter can still lead: if the leader fails while the group is joint, a voter of the outgoing half can win and commit its own removal while its node, still up, renews its followers' grants. So a follower that has heard nothing from the leader it supports for an election timeout asks that leader's node about the leader's replica ID; once that replica has learned its removal the node answers that it left the group, and the follower drops its support and campaigns after `raft_lapse_campaign` (`neg-no-support-ask`). The ask names the replica ID, never the group, so a new replica of the group on that node is not taken for the old one; an ask naming no replica the node holds is answered by `raftshard.Gone`. A replica that has learned its removal serves no lease read (`neg-removed-keeps-lease`), so dropping support for it is safe whenever the answer comes.

## A removed replica stays a voter until its plan is complete

When the leave that drops a replica commits, the replica hands the entry over without applying the change to etcd-raft, which keeps the joint configuration, and its state machine applies nothing from the leave on, so it serves no read and compacts no further. Unlike a [halt](metastore.md#metadata-layer-metastore), Raft runs on: it campaigns, votes, takes appends and fortifies under the joint configuration. Its peers that applied the leave have dropped its node, so a replica answers a Raft message from one outside its configuration at the node the message came from: the removed replica may hold the newest entry, and then only it can win an election. Leading, it re-proposes the leave as an empty change and hands its leadership to a caught-up voter of the plan, taking no proposals and asking no lease. Its node deletes it once the plan is complete.

Two wedges force this (`RemovedStaysVoter`): a removed voter deleted at once can leave the outgoing half without a quorum under a leader that never steps down (`neg-removed-deletes-at-once`), and one that applies its removal and stops campaigning can hold the outgoing half's newest entry, which no other voter's log wins (`neg-removed-applies-removal`). Rejected: letting a replica take a peer's commit index, which breaks the wedges too but needs a patch to the [etcd-raft fork](../tech-debts.md#workaround-etcd-raft-fork-in-third_partyraft), where staying a voter needs none. Staying is safe, since the replica is just a voter whose log holds the leave unapplied, and a quorum of the joint configuration holds a quorum of the new one; deleting it is safe once every voter of the new configuration has applied the leave, provided no restart takes a replica back across a change it knew committed, which the [round rules](#rounds-synchronous-ready-and-advance) guarantee.

## When a plan is complete

Each node's heartbeat reports each metadata replica it holds: group, replica ID, the index its applied configuration holds at, whether it is joint, its voters, and whether the replica has learned its removal. A plan is complete once every voter it names reports an index at or past the lowest at which any replica reports a configuration of the plan's voters alone. Fresh IDs make that sound: no earlier configuration had the plan's voters, so no stale or reordered report completes it early. A joint report never counts, since a voter that applied only the joint configuration can lead it and need the dropped voter's vote (`neg-joint-report-counts`), and a majority is not enough, since the voter left out can be the one leading.

- **Deleting.** The leader that runs `Control` keeps nothing beyond each node's last report: answering a heartbeat while it holds its lease, it names each replica the node reported removed that its group's current plan no longer holds, once that plan is complete, and the node deletes it. Only the current plan counts, whichever plan dropped the replica, which is never looser than waiting for its own and lets a new leader rebuild everything from the shard map and the next heartbeats.
- **Dropped groups.** No replica of a group the map dropped learns its removal, so the leader names every replica a node reports of a group its map no longer holds (a leased leader's map holds every committed one, and no map names a dropped group's ID again). Its node deletes one only while it is still at term 0, placed and then dropped with its group before a leader reached it or, a Boot voter, before the group's first election: it never took an entry, cast a vote or recorded a peer, and its deletion is as if it had never started. One past term 0 is left; one a restart keeps closed, never to run again, is deleted whatever its term ([Metadata exports](safe-operations.md#metadata-exports)).
- **Kept.** A replica its group's plan alone dropped is kept: a report names no learners, so the `Control` cannot tell a joiner never added from a learner still in the committed configuration, and deleting a member breaks `DeletesOnlyRemoved` (`neg-delete-on-plan`). Control-plane voters are left out, as their deletion goes by their records ([below](#fenced-and-deleted-voters)).
- **Overlapping plans.** A plan never waits for the one before it: when a planned voter is down for good, the next plan, replacing it, is what completes. Overlapping plans are safe (`ci-two-plans`), since every entry of the next plan comes from a leader that applied the earlier leave.

## The control-plane group's own voters

They change the same way, driven by the control-plane group's own leader through its own `Control`, which runs only once that leader has applied an entry of its term, so a leader stuck in the joint configuration sends no delete. Each control-plane voter reports its replica every second (`VoterReport`), to its own `Control` or else to every other member of its configuration; those reports count toward nothing a node's do, such as the releases the format level waits for.

A delete stops the voter's replica and writes a round flagged deleted. The host stays up, its replica inert, until an answer shows the group committed it deleted; it records that answer durably, as a record of its own node deleted, then stops (`ErrDeleted`) and the process exits with status 3, as every later start does on replaying that record, whether or not any peer it knows still runs; a service manager should not restart it on that status (systemd's `RestartPreventExitStatus=3`). A deleted voter that stopped before any answer showed the commit starts inert again and waits for one; once every peer it knows was replaced, none comes, and it runs on, sending and writing nothing else, until stopped. That needs a voter down from just after its deletion until every peer it knows was replaced, one replacement at a time. Rejected: stopping once no peer has answered for a while, which can't tell peers replaced since from peers only cut off: a voter cut off that long is never committed deleted, and every later ask waits on its answer for good. The log is kept, since a log holding no round would boot from `-voters` again; a deleted voter's node comes back only as a new voter ([Replacing one](#replacing-one)).

## A control-plane voter whose log is lost

A voter whose log is lost (node reimaged, file gone or zeroed) must not start again under its ID, as `-format` on every start would otherwise let it: it may have voted in a term and would vote again, or help elect a leader missing committed entries (`neg-lost-log-rejoins`). The voters model's `LostLogFenced` and its ask rounds are the protocol, and the code follows them.

**Records.** A voter records, durably and before acting, the log ID of each peer whose group frame it takes, and drops, counted, a frame under another log or none (0, or the group's ID, as a binary that tags no frames sends; `records.Foreign`, the facts' `ctl_voter.foreign_frames`). So the control-plane voters move to this release together.

- Only the control-plane group's frames carry the sender's log ID, where the group's ID would be, since only its voters exchange them; data and metadata groups need none, as `PlaceVoters` never reuses a replica ID. Node-pair lease messages carry none and record nothing: a supporter already exchanged a vote or an append with that term's leader.
- The records are an entry of an owner of their own on the voter's disk log, the whole set at index 1 with its version for term, so each version replaces the one before; their hard state of term 1 and commit 0 makes a checkpoint's full rewrite carry that one entry and leave every older round dead, so the records stay one set's size and the round format and the host are unchanged. A log an older release wrote, one entry per version at increasing indexes, loads its last. Rejected: compacting the owner's storage to the newest entry, as a full rewrite writes no base and a restart could not replay an entry past index 1 on base 0; a field of the round, which every round and rewrite would carry, and raftshard's liveness accounting with it; the log ID in a trailer, as a 246-byte frame has no inline room left.

**The ask.** `-format` that finds no log, a new cluster's first start included, asks every voter of `-voters` and of the newest configuration an answer names, in rounds of one answer per voter, asking again every 500 ms. An answer says whether the voter holds a log, the voters it heard, and the configuration it applied. A voter with a log durably fences the asker before answering; a voter still asking answers that it holds no log, and its first records fence the logs it was asked under (a crash before they are durable forgets them harmlessly, as a lost log's frames went with its process and connections).

**The rule.** The voter starts on a full round whose voters answering with no log are those of the round before. An answer holding a log that names it refuses it for good (`ErrVoterFenced`, naming **Replace a control-plane voter**; the process stays up to report it); one naming a voter that answered with no log, whose records went with its log, makes it wait. A silent voter is waited for, so a new cluster starts once all its voters run, a round or two after the last.

- Why two rounds: an answer can predate its voter's record of a peer that then loses its log, and that lost log can have voted alongside the asker's (`neg-ask-newest`); a logged answer of the second round came after every no-log answer of the first. Keeping the no-log set across rounds also covers a voter an answer adds mid-ask, which never fenced the asker's lost log (the model's voter set is fixed, so no spec checks this yet). Rejected for that reason: deciding on each voter's newest answer, or on a single round (`ci-replace-rounds` checks the rounds).
- **The bound.** It is safe while fewer than a quorum of the group's logs are lost: a voter acted only in a term whose leader heard it and was heard by a quorum, of which some voter still holds its log. Past that, a voter that ran stays down under its ID until it is replaced.

**The fence.** A refused voter would hold back every later start of a voter with no log, its replacement's too: its peers keep naming it, and with no log it is never deleted. So once a voter's report shows that a voter with no log asked it after it had heard that voter, the leader's `Control` commits a fence naming it, and a voter that applied a fence leaves the fenced out of the records it names to any other voter's ask, though not to their own (`FenceCommitted`; without it the replacement never starts, `neg-fence-wedge`). A fenced voter stays refused even once every voter that recorded it lost its log: answers name the fenced, and an asker among them refuses itself.

- Safe because the fenced log never acts again, and the fence commits on a quorum, without any voter still asking, whose terms pass every term in which a lost log helped an election or a commit win (`ci-replace`, `deep-replace`, `ci-wipe`). It needs no change of membership: the replacement's learner starts once its peers applied it and is swapped in as a data group's voter is.
- The control-plane state holds the fences under `ctl/voters`, beside the deleted voters, so snapshots and `meta export` keep both; each voter's report names the voters it recorded that then asked it.
- Rejected: counting out a voter with no log once a committed configuration removed it, the simpler rule, since a removed voter still leads the joint configuration and its lost log's vote can be cast again (`neg-removed-uncounted`); exempting a voter no configuration made a voter, sound too, but it needs each answer's newest configuration with its unapplied entries, which a compacted log cannot give, and leaves every other wait in place.

### Fenced and deleted voters

Answers carry the voters each voter's applied state holds fenced or deleted; the asker takes a fenced voter's answer as one with no log and a deleted voter's as one with a log naming nobody, without waiting on its process. That matches the model under these rules of the code: the asker also asks every voter a logged answer names, as one outside `-voters` and the newest configuration can still hold records; a voter counts as deleted only once its node confirmed the delete and the `Control` committed it; and an asker that an answer holds fenced or deleted refuses itself (`DeletedStayDown`).

**An old log that comes back.** A fenced or deleted voter's original disk can be reattached, as when a volume claim binds again after a new disk was formatted and refused; its log replays, and nothing in it says it was fenced or deleted. A voter answers each frame from a voter its applied state holds fenced or deleted with its applied voter sets and drops it, and the sender stops on the answer (`ErrVoterFenced`, `ErrDeleted`), as a running voter does at its next report once its own applied state holds it so. Until then the old log acts: a peer that neither applied its fence nor answered its ask may take its frames. That window is safe because the old log is the voter's own durable state, its votes and entries ones Raft already counted: with a lost log allowed back while its voter has no log and never stopped, no two leaders share a term, no committed entry is lost and logs match (`Restores` in `models/voters`, `ci-restored`, `deep-restored`, `deep-restored-rounds`). So the stop is for the operator, ending a voter the group replaced, not for safety; `neg-restored-runs` shows the window is reached. Rejected: a durable "I was fenced" mark on the voter's own disk, which the reattached old disk lacks; refusing every restart until a peer answers, which wedges a whole-group restart.

A removed voter is deleted only once, for each voter not deleted that it recorded or holds fenced, a running voter holding a log has it too, as answers to asks made after the decision show, since a report can predate that voter's loss of its log (`DeleteRecorded`). Rejected: deleting once the plan is complete, as a data group does, which lets a voter only the deleted one recorded start again after losing its log and vote twice in a term (`neg-delete-unrecorded`); waiting on deleted voters' records too, which wedges successive replacements, as records are never pruned (`neg-delete-waits-on-deleted`; `ci-replace-twice`, `ci-replace-twice-live`); and a tombstone of each deleted voter's records kept forever, where the wait needs no new state.

**The deletion.** Told to delete itself, the removed voter asks the voters of its applied configuration what each durably recorded or holds fenced (`KindHolds`, a message of its own, as an ask would fence the asker), and deletes itself once one round's answers hold each of its records. A removed voter answers as holding no log, or two removed voters would each count the other and both be deleted; two removed voters holding a voter's only records still both go once its fence commits. Once its deletion is durable it tells its peers every second until an answer holds it deleted; each records the notice durably and reports it, and the `Control` commits the voter deleted, so a leadership change meanwhile loses nothing. A crashed holder is waited for (`ci-replace-crash-live`, and with any replica crashing `deep-replace-crash-live`).

### Replacing one

The operator replaces a fenced voter with `rock-solid meta replace-voter` (`AdminReplaceVoter`). The leader's `Control` stages the control-plane group's entry with the fenced voter swapped for a new one, applied over the committed shard map at each commit so other groups' plans committed meanwhile are kept, and the new voter's address (host:port) in `ctl/voters`; the swap then runs as above. A resend the committed state already holds answers success, as a resent `upgrade --finalize` does. The new voter formats with no configuration (`ctl -join`), as a learner the leader adds; booting from `-voters` would make it a voter of a configuration the group never had.

- **Refused:** a voter that is not fenced (one gone for good is started again on an empty disk under its node ID, where it is refused and fenced); a new node or replica ID the group had, or any ID up to its last one, since records are by node ID; a storage node's ID; a replica ID other than the node ID; an address that is no host:port; a group whose configuration differs from its plan; and a removed voter not yet deleted, since two removed voters each holding the only record of the other's peers would wait on each other for good, and one replacement at a time rules that out with no cross-wait rule.
- **The guard's memory.** The group commits, in `ctl/voters`, each voter that reported its removal, until it is committed deleted or fenced, so a removed voter silent across any number of failovers still holds the guard, and status lists it, a new leader counting it heard when it took office. A report lost with a leader before it commits costs liveness only: the voter reports again while it runs. A fenced removed voter holds no record a deletion could wait on, so a removed voter down for good is started again on an empty disk under its node ID, where it is refused and fenced, as a fenced voter is. Rejected: the leader's reports alone, which a new leader lacks, so a removed voter silent across a failover no longer held the guard; a guard on the committed fences, which would refuse every replacement after the first, as a voter replaced for a lost disk is never committed deleted.
- **Addresses.** Every voter holds each new voter's address in its applied state, snapshots and exports included; its dialer tries it, then the `-voters` one, in turn on each re-dial, so a wrong value in either still reaches the voter and a restart needs no new `-voters`. `rock-solid meta voter-addr` (`AdminVoterAddr`) corrects a planned voter's committed address without waiting for a plan to complete, as a swap stuck on its learner's address is the case it ends; it and a replacement refuse each other while staged. The address leaves the record with the commit that holds the voter deleted. Other daemons find the control plane at their `-ctl` alone, so they are restarted with the new voter named.
- Rejected: either address winning alone (`-voters` first leaves a correction unseen until every voter restarts; the committed one first leaves a wrong committed address unreachable through any restart); the address in the add-learner's context, as etcd's `member add` carries peer URLs, since the leader that proposes the add may not be the one that took the command, so the address must commit first anyway; a shard-map address field, a second source of truth; and the new voter dialing in, which needs its own discovery and authentication.

## Group commit

Each leader batches whatever arrived during the last round into one log entry and one network round: a `Txn` arriving with no round in flight is proposed at once, and those arriving during a round are proposed together as it becomes durable, as one entry of at most `max_group_commit_bytes` (1 MiB). The entry joins the next record of its disk's log, sharing one flush with every other shard and chunk write on that disk.

- The leader answers its `Txn`s as it applies its own entries, which it recognises by its term. A waiting entry of an earlier term than one it applies never committed, so its `Txn`s fail retryably, as do those waiting when the replica restores a snapshot, and a resend under the same replay key returns the result they had. Only the leader answers a client, once applied; a follower may apply an entry a round sooner, but no client is told of it there.
- The batching, not a bound on the round, keeps rounds short: with one entry per proposal, 32,000 proposals in flight on 1,000 groups per node ran at 164,000 proposals/s with a p50 of 178 ms, and with one entry per group per round at 1.6 to 2.0 million/s in rounds of 5 ms ([raft rounds spike](spikes.md#appendix-raft-rounds-spike)).
- The loop collects `Ready` only from the shards it stepped, proposed to or ticked since the last round, never by scanning all of them: a scan of `HasReady` over 250 shards per round took 54% of a loop's CPU once 0.1 ms flushes made rounds frequent.

## Event loop per core

Each core's [event loop](modularity.md#runtime-in-go) owns a set of shards outright, their Raft state and LSM trees, with no locks between them; their records go into their disk's log through its [owner loop](on-disk-format.md#on-disk-format). A commit waits for about three rounds (the leader's append, the follower's append and flush, the leader's apply), each behind its loop's round in flight, so commit latency follows loop utilization, not round size: with each loop under half busy, p50 3 ms and p99 5 ms on a 0.95 ms flush, while one loop holding 1,000 shards at 90% busy sees its p99 reach 10 to 50 ms ([raft rounds spike](spikes.md#appendix-raft-rounds-spike)). So a node spreads its shards over its loops and plans its shard leaders so that no loop runs above about half busy.

## Reads and leader leases

The leader serves reads under a lease, with no round trip. The lease rides on the loop-pair leases that already back [primary read leases](epochs.md#epoch-changes-and-failure-detection), as CockroachDB's leader leases ride on its store liveness: a loop holds a lease from every loop hosting a member of a group one of its shards is in, so loop-pair heartbeats renew every group's lease at once, a quiescent group keeps its lease with no Raft heartbeat, and the cost does not grow with the group count. The contract:

- **Fortification.** Once elected, a leader *fortifies* its term: it asks each follower whose loop it holds a lease from for support, and again each heartbeat while that support does not count. A follower whose loop's grant to the leader's loop holds records the term and the grant's support epoch and answers with them and its loop's run ID; while that grant holds in that epoch and its term has not moved on, it neither campaigns nor grants a (pre-)vote in the group, except a transfer target's vote.
- **The lease.** The leader holds its lease while the configuration, or each half of a joint one, has a quorum of voters, itself included, whose support counts: its loop holds an unexpired lease from the follower's loop under the run ID and support epoch the follower answered with. Its own entry never expires, since it votes for a challenger only after stepping down. Each expiry is the holder's end of a loop-pair lease by the [lease-time rule](epochs.md#epoch-changes-and-failure-detection), and a voter whose grant has no rate bound yet gives none, so a restarted node's groups hold no lease for their first 100 ms or so. A holder that ends its loop-pair leases, on `Resumed` or a tripped step check, ends every lease read on them at once.
- **The lapse.** When a grant lapses on the grantor's clocks, every fortification under it ends and the groups led from that node campaign after `raft_lapse_campaign`. That is safe: a challenger needs a quorum of votes, a follower whose grant still holds drops them, and by the lease-time rule the leader's expiry from each follower passes before that follower's grant lapses. A follower also stops supporting its leader when the leader itself asks for a (pre-)vote in a later term, which it does only once it no longer leads, and when the leader's node answers that the leader's replica left the group ([A removed leader](#learning-a-removal)).
- **Serving.** `LeaseRead` says whether a read may be served now from the entries handed over to apply, which a new leader may not until it is fortified and has committed an entry of its term. `ReadIndex` gives a caller that would rather wait the commit index to see applied; reads over the wire are refused instead ([the router on the wire](metastore-sharding.md#metastore-sharding-and-hosts)). Followers can read with ReadIndex later, if leaders get hot.

Readers never wait for writers, except one that meets a cross-shard intent ([Transactions](metastore-keys.md#metastore-keys-and-transactions)). A reader gets a point-in-time view of the shard's LSM tree without blocking the writer; the view pins the memtable and runs it reads, so a view held open holds back the cleaner, and anything long-lived, such as a [snapshot's metadata](block-and-snapshots.md#snapshots-and-clones), is copied out instead.

**Rejected: etcd-raft's own lease** (`CheckQuorum` with `ReadOnlyLeaseBased`). It counts ticks, which a quiescent group does not take, and checks the quorum once per election timeout, so a leader that lost its quorum just after a check believes it leads for up to two election timeouts while followers refuse votes for one (`raft.go` at v3.6.0, `tickHeartbeat` and `inLease`). So `CheckQuorum` is off and `PreVote` on, and the shard implements fortification around `RawNode` with no change to the fork: it filters (pre-)votes before they reach etcd-raft, ticks no election while it supports a leader or waits out a restart, and campaigns itself after a lapse. CockroachDB's fork of etcd-raft has the same mechanism, but its fortification and store liveness code is under the CockroachDB Software License, so we take the design from it, not the code.

## Leader transfer

A planned transfer ends the old leader's lease, for the rest of its term, the moment it takes the `Ready` that carries `MsgTimeoutNow` to the target: the target may campaign on a late `MsgTimeoutNow` while the term lasts, and win on votes that pass fortification (`neg-transfer-keeps-lease`). etcd-raft keeps the old leader in office until it sees the new term, and aborts a transfer that has not taken within an election timeout, leaving it leader. So:

- a leader with no transfer pending in a term a `MsgTimeoutNow` of its left in ends that term at once: it steps to the next term and campaigns, its followers passing its vote as the supported leader's own;
- whenever the transfer's reason goes away before it takes, as a plan changed back, a data shard answers every `Txn` `NotLeader`, and the control-plane group renews and fences no session, for the rest of the term;
- it serves lease reads again only in a term won by a quorum past the one a late `MsgTimeoutNow`'s target campaigns in, which no such quorum votes in, so its outage is about an election timeout and an election, up to two election timeouts when a committed configuration change is not yet applied, as etcd-raft refuses to campaign then. Rejected: serving again in the aborted term, which lets the late `MsgTimeoutNow` elect a second lease reader (`neg-abort-keeps-term`).

A halted or removed leader serves no lease read either way and keeps handing its leadership on. The target campaigns with etcd-raft's transfer context, which followers let through even while they support the old leader. The new leader fortifies its own term before it serves lease reads. The open registry does not move with the transfer: the new owner starts a grace period as after a crash ([Inode owner](metastore-keys.md#metastore-keys-and-transactions)), and handing it over is rejected ([A new owner](cache-coherence.md#cache-coherence-tiers)).

**Deferred:** leaderless consensus (Egalitarian Paxos, Accord). Leader-per-shard already removes the single-leader bottleneck.

## Map

- **Specs.** [`models/voters`](../../models/voters/voters.tla): placement-free voter replacement, removal, plan completion, leader leases under joint configurations, and the control-plane voters' lost logs; each `neg-*` configuration's Go plant and test are in `scripts/model-rules.tsv`. The loop-pair leases and leader transfer are in [`models/epoch`](protocol-models.md#protocol-models).
- **Packages.** `internal/raftshard` (the shard, rounds, storage, host, plan and fortification), `internal/meta` (`PlaceVoters`, `Control`, the replica on the round driver, the control-plane voters' records, ask, fence and deletion), `third_party/raft` (the fork), `internal/lease` (loop-pair leases).
- **Settings.**

| Setting | Default | Meaning |
| --- | --- | --- |
| `raft_heartbeat` | 100 ms | Leader heartbeat while the group is not quiescent |
| `raft_election_timeout` | random 1 to 2 s | Election timeout, on a 10 ms tick |
| `raft_lapse_campaign` | random 150 to 300 ms | Wait before campaigning once the leader's grant lapsed |
| `primary_lease` | 4 s | Loop-pair grant length, which bounds failover |
| `shard_split_size` | 512 MiB | A shard splits past it |
| `max_replay_bytes` | see [on-disk format](on-disk-format.md#on-disk-format) | A disk retains at most twice it of Raft entries |
| `max_group_commit_bytes` | 1 MiB | Largest group-commit entry |
| `refill_after` | see [failure detection](epochs.md#epoch-changes-and-failure-detection) | How long a voter may be down or behind its plan before it is replaced |
| `session_lease` | 10 s | Client session lease, against control-plane failover |

- **Operating facts.** `scripts/raft-tests.sh` runs etcd-raft's tests on the fork. A control-plane voter exits with status 3 once deleted: configure the service manager not to restart it. A fenced voter is replaced with `rock-solid meta replace-voter`; a wrong voter address is fixed with `rock-solid meta voter-addr`. A removed control-plane voter down for good blocks the next replacement until it is started again on an empty disk under its node ID, which fences it.
- **Tech debt.** [The etcd-raft fork](../tech-debts.md#workaround-etcd-raft-fork-in-third_partyraft), [the v3.6.0 pin](../tech-debts.md#version-pin-goetcdioraftv3-v360), [retained entries on the Go heap](../tech-debts.md#workaround-lsm-runs-and-retained-raft-entries-on-the-go-heap), [the control-plane host's restored snapshot in its round](../tech-debts.md#workaround-the-control-plane-hosts-restored-snapshot-in-its-round).
- **Open questions.** Failover over many groups campaigning on one lapse is unmeasured ([roadmap](roadmap.md#roadmap-and-open-questions)).
