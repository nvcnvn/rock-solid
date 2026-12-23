# Missing steps: what other systems' bugs say our models leave out

**Status:** read from source, commit messages, public bug trackers and published specs on 2026-12-24, against rock-solid `5ef4e293c`. Four of the ten gaps, and one way they are reached, were run as throwaway tests; the rest was only read. The worst became issue #482. Nothing here has changed the design, a model or the code.

**Question:** four bugs found on 2026-12-23 were of one kind: the code takes a step that the model of the protocol does not have. A restart brought back a decision that peering had dropped (#426), a damaged log record came back (#405), a call was sent again under a new session (#439), and a late answer to an earlier flush counted for the next one (#480). Reading our own specs cannot show such a gap, because the step is not there to read. Every bug that another system fixed names a step that somebody there had left out. Which of those steps can also happen in rock-solid, and which of them do our models, random runs and code cover?

## Summary

The table has 66 steps and faults that other systems met and whose place exists in our design. **For 35 of them a model of ours has the step.** The other 31 are in no model on main, whole or in part. Of those, 20 cannot do harm because of a check in the code, one costs only space, one was known (#480), and **nine rows hold the ten gaps that the code allows today** ([The ten gaps](#the-ten-gaps)).

Six of the ten are one mistake: **a copy of a request arrives after the record that would recognise it is gone, and the receiver takes it for a new one.** In the worst case an old copy of "create this file" empties a file that was written, renamed and synced since. Three small rules may close all six ([The class](#the-class-a-copy-that-outlives-its-record)). The random runs cannot find it, because our simulated network never lets an old connection's message arrive after a newer connection's.

The models of placement, peering, leases and voters hold up well: of the 15 rows that Ceph's peering and recovery fixes gave (15 to 29), 12 are steps in `epoch.tla`, and the code holds the other three. The gaps are at the edges of the models: metadata requests, the clock faults of virtual machines, and operator commands.

### Terms

- **Model:** a short precise description of a protocol in TLA+, which the checker TLC walks through every order of steps. It only finds bugs made of steps it has. A **negative** is a configuration with one rule removed, which must fail, so we know that the rule is checked.
- **Placement group (PG):** a set of chunks stored on the same few disks, its **members**. One member, the **primary**, orders the writes. When a member dies or returns, the members compare what they hold before they serve again: that is **peering**. The time between two peerings is an **interval**. Copying what a member missed is **recovery**; the chunks it still lacks are its **missing list**.
- **Acknowledged:** the client was told the write is safe. Losing an acknowledged write is the worst a storage system can do.
- **MetaStore:** the replicated database of names, sizes and locks. A change to it is a **transaction (Txn)**: a list of checks, then changes, all or nothing. A **leader** decides the order.
- **Replay record:** the stored answer to a request, kept so that a second copy of the request gets the same answer instead of running twice. It is deleted once the client says it needs no older answers. A **watermark** is the number that remains: "everything below this was handled, refuse it".
- **Session:** one client node's membership of the cluster. The **daemon** is our process on that node, and an **incarnation** is one run of it. **Fencing** makes storage refuse a client that was declared dead.
- **Lease:** permission to serve reads without asking, for a limited time. It is safe only if both sides measure that time.
- **Purge:** deleting a file's chunks after the file is gone. A file that was unlinked but is still open is an **orphan**: its data must stay until the last close.

## What the design says now

- [Protocol models](../../docs/design/protocol-models.md) lists the properties each model checks, where the simulator checks the same, and what no model checks. It names no replay record of a metadata request.
- Chunk writes carry the daemon's incarnation and are refused below a watermark ([ChunkStore](../../docs/design/chunkstore.md#every-write-applied-once)); `epoch.tla` has those steps. Metadata requests carry a replay key and the oldest request still awaited, and nothing else on main ([File frontend operations](../../docs/design/file-frontend-ops.md)).
- Two clock faults are open questions in the [roadmap](../../docs/design/roadmap.md): a virtual machine stopped where no clock shows it, and a grantor whose clock speeds up. Rows 44 and 45.
- Branch `lateclose` (`dff9b675a`, not on main) has the leader of a metadata shard refuse a Txn, open or close of an older incarnation or a fenced session. It closes part of several rows below; each says which.

## The table

*Elsewhere* names a commit or an issue; the pinned revisions are under [Sources](#sources). *Model* names the spec and its action or configuration; **NONE** means that no spec on main has the step. *Runs and tests* names what exercises it in Go: a negative's Go twin (listed in `scripts/model-rules.tsv`), a seeded run, or a scripted test. *Possible here?* answers for main. Code paths are under `internal/`.

| # | Step or fault | Elsewhere | What went wrong there | Our counterpart | Model | Runs and tests | Possible here? |
| --- | --- | --- | --- | --- | --- | --- | --- |
| | **Requests that arrive again** | | | | | | |
| 1 | A create arrives again after its answer was forgotten | Lustre LU-11952 | A resent open-with-create made a file again after its unlink | `create`, `mkdir` as a Txn | NONE | No: `TestReplayedRequestsReturnTheirFirstFinalResult` sends no copy below the oldest awaited | **Yes, loses data (#482):** `meta/fsops.go:157` writes the attributes unconditionally; `meta/state.go:113` keeps no watermark |
| 2 | A copy is handled after a later change that conflicts | Lustre LU-11444 | The old write overwrote the newer one | Chunk writes | epoch: `Trim`, `Stale`, `Refuse`; `neg-resend-no-watermark` | `TestATrimmedWriteSentAgainIsStale` | No: watermark, `chunkstore/resend.go:83` |
| 3 | The same, for a rename or a directory's attributes | Lustre LU-11444 | As above | Txns that do not compare what they replace | NONE | No | **Yes:** `meta/fsops.go:596`, `:693`. Setattr, extend, unlink and xattr compare the old value |
| 4 | A lock request is handled twice | Lustre LU-12828 | The second handling came after the unlock and was wrong | File locks | sessions: `Grant`, `Find`, `LateUnlock`; a late grant **NONE** | `TestTheLockRunKeepsItsInvariants`, without a late copy | **Yes:** `meta/fsops.go:830` checks only that nobody holds the lock. A late unlock is refused, `:923` |
| 5 | A message is delivered again after its sender was marked down | Ceph `b5ed9812f3f` | The receiver took it twice and stopped on an assertion | Connections between nodes | epoch: `Deliver`, for chunk writes only | No | **Yes:** `driver/tcp/driver.go:314` lets an older run's late hello replace the newer connection. This is how rows 1, 3, 4, 61 and 64 are reached |
| 6 | A retried write runs again because a rollback removed its record | MongoDB SERVER-55305 | A write marked retryable ran twice | Request IDs of a dropped version | epoch: `ci-resend*`, `neg-resend-dropped` | `TestAResendOfADroppedVersionIsOrderedAgain` | No: IDs go with their version |
| 7 | A recovered copy lacks the records of handled requests | Ceph `00f279db37f` | The client saw results out of order | Request IDs sent with recovery | epoch: `neg-resend-recovery-ids` | `TestARecoveredMemberAnswersResendsFromItsCopy` | No: `chunkstore/resend.go:247` |
| 8 | A copy arrives while the first is still being handled | Lustre LU-15190 | The duplicate was missed and handled as new | A write whose version is pending | epoch: `Reanswer`, `neg-resend-at-once` | `TestAResendWaitsForItsPendingVersion` | No: it waits |
| 9 | The answer to a copy differs from the first answer | Ceph `61357571919` | The retry's answer lacked a field | Replay records of Txns | NONE | `TestResentFSOpsReturnTheirFirstFinalResult` | No: the stored result is returned, `meta/state.go:119` |
| 10 | Request numbers are not in the order of sending | Ceph `eb7be6fdd81` | Resends went out in the wrong order | The oldest request awaited, after a restart | NONE | `TestResendsOutOfIDOrderKeepEachOthersRecords` | No: `fsclient/fsclient.go:656` |
| 11 | A request number is used again after a failover | MongoDB SERVER-126125 | A new write was dropped as a duplicate | Replay keys | NONE | `TestReplayedRequestsReturnTheirFirstFinalResult` | No: the key names session, mount and the kernel's request |
| 12 | Records of handled requests are never removed | Ceph `0cff6d5d487` | The list grew without bound | Replay records of a session that left | NONE | No | Space only: the design has the leader remove them, and no code does |
| 13 | A finished proposal is proposed again | CockroachDB `15b1c6ae605`, `af5b0de8f26` | A command could apply twice, or a retry was unsafe | Txns proposed to Raft | NONE | None looked up | No: entries of an older term are settled as lost, `meta/shard.go:439`; forwarding is off, `raftshard/shard.go:240` |
| 14 | Requests that waited are put back in the wrong order | Ceph `37ca0e0f773` | Older requests passed newer ones | Writes held while peering or recovering | epoch: `HeldWritesOrdered`, `ci-held*` | `TestAResentWriteIsAppliedOnce`, `TestReplicatedWritesSurviveFaults` | No: `chunkstore/replica_recover.go:860` |
| | **Peering and recovery** | | | | | | |
| 15 | A rollback of the log is not made durable | Ceph `d8f78adf85f` | A crash brought the old state back | Drops decided by peering (#426) | epoch: `Persist`, `RestartAsk`, `neg-activate-before-durable` | `TestPlantedPeeringBugsBreakTheFaultRun` | Not in this form: `chunkstore/replica_peer.go:409`. #426 is a variant, its fix still on a branch |
| 16 | An old summary record looks valid after the state went back | Ceph `3266786527a` | A restarted node believed it was newer than it was | What a member that left dropped | epoch: `neg-left-drop-in-memory` | `TestALeftDropInMemoryRevivesTheDroppedWrite` | No |
| 17 | The log is trimmed past what is durable | Ceph `eef1928e015` | An unfinished write could no longer be undone | The cleaner beside a write not yet settled | NONE | `TestTheCleanerKeepsWhatAGatedWriteOverwroteUntilTheFloorPassesIt` | No: `chunkstore/live.go:63` |
| 18 | The minimum of live copies counts empty places | Ceph `642a1c16549` | Writes went on with too few copies | `min_live` | epoch: `AckedOnMinLive`, `neg-current-min-live` | `TestPlantedBugsBreakTheirTraces` | No |
| 19 | Moving data takes a group below its minimum | Ceph `2fc5486ea2f` | Too few complete copies | Moves and drains | epoch: `RemovalKeepsCopies`, `ci-moves*` | `TestPlantedPeeringBugsBreakTheOracle` | No |
| 20 | An empty log is read as "nothing is missing" | Ceph `00fb37d3775` | An incomplete copy counted as complete | A member whose disk is new or reformatted | epoch: `ci-image-restart`, `ci-refills-back` | `TestForgetImageLeavesTheChunkUnfound` | No |
| 21 | A recovering member leaves and returns looking complete | Ceph `3b024c54e59` | Its missing chunks were forgotten | The missing list, kept on disk | epoch: `ci-twice-back` | `TestReplicatedWritesSurviveFaults` | No |
| 22 | The missing list names the wrong version | Ceph `7967f28c774` | Recovery asked for a version that was not there | Missing lists after a drop | epoch: `ci-recovery-dropped` | None looked up | No |
| 23 | A former member returns and is not asked | Ceph `e152d092f7b` | Data stayed degraded although a copy was there | Former disks as sources | epoch: `ci-former-source`, `neg-former-no-source` | `TestAWriteAFormerMemberAloneHoldsWholeIsRecoveredFromIt` | No |
| 24 | A former member is asked after it deleted its copy | Ceph `4960f579a23` | The asked node crashed | Former disks that let go | epoch: `ci-former-left` | `TestALeftMemberSettledEarlyLosesAnAcknowledgedWrite` | No |
| 25 | A group splits or merges from an unexpected state | Ceph `fb915c4805c` | An empty group made an incomplete one look complete | Splits; we have no merge | epoch: `ci-split*` | `TestPlantedReportAcrossSplitRecordsAnActivationThatNeverCame` | No, for the one split modelled |
| 26 | A node judges history by its own old map, or misses maps | Ceph `0c611b362fb`, `791614e6eb0` | Wrong bounds, and a restart taken for a first start | Placement tables that arrive late | epoch: `ci-late-ask*`, `ci-restart-gap` | `TestTablesAreAppliedAsDeltasAndFetchedWholeAfterAGap` | No |
| 27 | A table's change fails its checksum | Ceph `99463cb5239` | The fallback to the whole map crashed | Table changes sent as deltas | NONE | The same test | No: the whole table is fetched, `chunkstore/replica.go:577` |
| 28 | Knowledge of a bad copy is lost when the primary changes | Ceph `202606c26da` | The bad copy could be used again | Blocks found unreadable | NONE | `TestRotAmongFaultsIsRepairedOrTrulyLost` | Harmless: the next read or scrub finds it again |
| 29 | An answer from an earlier round is taken for this one | Ceph `230962e8781`, `6ff3a8274a7`, `7559a6c0d11` | A stale scrub answer was accepted | The answer to a read repair | epoch: `Fetch`, `Mend`, `neg-repair-late` | `TestRepairPlantsBreakTheirChecks` | No: `chunkstore/repair.go:250` |
| 30 | One version number names two contents | Vitastor `a7929931eb2` | Two halves each wrote "the next version" | Versions carry the interval | epoch: `OneWritePerVersion` | `TestReplicatedWritesSurviveFaults` | No |
| 31 | The counter in a version runs out | Vitastor `79b0ec5d79a` | The step that starts a new range was reported twice | 32-bit counter in an interval | epoch: `CounterOut` | `TestASpentCounterAsksForTheNextInterval` | No: `chunkstore/versions.go:16` asks for a new interval |
| 32 | A deletion marker is removed too early | Vitastor `5e41c652142`, `44656fbf67e` | Deleted data could return; low versions after a delete were mishandled | Emptied chunks | NONE | `TestPunchWholeChunkLeavesTombstone` | No: the entry stays, `chunkstore/index.go:493` |
| 33 | An older version overrides a newer one | Vitastor `8398ad01173` | A partial overlap was cut in the wrong place | Extents of a chunk, applied in log order | epoch: `neg-log-out-of-order` | `TestPlantedPeeringBugsBreakTheFaultRun` | No |
| 34 | The control plane acts on a change that did not commit | Vitastor `5b9031fecca` | The wrong history was stored | Placement tables | NONE | `TestADeposedLeaderDropsItsControl`, `TestALeaderLeftBehindSendsNoOlderTable` | No: the Txn checks the table it follows |
| 35 | A node still copying counts as a full copy | MongoDB SERVER-17934; `BufferedInitialSync.tla` | A node in its first copy reported progress as if it held the data | New members, new voters | epoch: missing lists; voters: `neg-voter-first`, `neg-eager` | `TestPromotingALearnerBeforeItCaughtUpBreaksTheInvariant` | No |
| 36 | Copies differ and nobody compares them | Ceph deep scrub, `src/osd/scrubber/scrub_backend.cc` | It exists because copies do differ | Chunk copies | NONE; MetaStore replicas: compare | None for chunks | **Yes, never found:** `chunkstore/scrub.go:87` checks each copy against its own checksum only |
| | **Leases and clocks** | | | | | | |
| 37 | "No old lease is left" is shared before it is certain | Ceph `96d6bf22a5d` | The next primary could skip a wait it needed | The wait before a new primary serves | epoch: `OneReader`, `ci-leases` | `TestPlantedLeaseBugsBreakThePair` | No |
| 38 | A lease is renewed before the group is active | Ceph `71b5b39220b` | Replicas crashed | Grants between pairs of nodes | epoch: `OpenGrant`, `LeaseForms` | `TestPlantedLeaseBugsBreakThePair` | No |
| 39 | A lease's state carries into the next interval | Ceph `7bbc724d99e` | Requests stalled or ran out of order | State of one interval | epoch: `Adopt` | `TestReplicatedWritesSurviveFaults` | No |
| 40 | Waiting reads are not looked at when the lease returns | Ceph `caeca396e8b` | Reads waited too long | Parked reads | sessions: `neg-read-settle-skipped`, for the order only | `TestPlantedReadUnsettledBreaksTheLockRead` | No: `chunkstore/replica_park.go:192` |
| 41 | A leader's support goes backwards at a new term, step-down or voter change | CockroachDB `231aba1977f`, `52a10036973`, `8105ddbf232` | Two lease holders were possible | Leader leases of metadata shards | epoch: `Fortify`, `StepDown`, `EndTransfer`, `neg-transfer-keeps-lease`, `neg-abort-keeps-term` | `TestALateMsgTimeoutNowElectsNoSecondLeaseReader` | No: `raftshard/handoff.go:48` |
| 42 | A lease of a new kind ends before the one it replaces | CockroachDB `6dd54b46cc5`, `b2ac52a4e60` | Lease intervals overlapped | Grants under a new epoch | epoch: `neg-no-epoch-bump` | `TestPlantedLeaseBugsBreakTheLeaseReaderInvariant` | No |
| 43 | After a restart "not heard yet" is read as "dead" | CockroachDB `f69fce23bba` | Healthy stores were marked dead | A new control-plane leader | NONE | `TestANewLeaderWaitsItsGraceOnTheSlowerClock` | No: `chunkstore/detector.go:103` |
| 44 | A machine is stopped and no clock shows it | CockroachDB `StoreLiveness.tla`: a clock that goes back at a restart is a modelled fault | None reported; the model asks | A lease holder in a stopped virtual machine | epoch: `Freeze`, `Suspend` assume a message queued meanwhile survives; that it is lost, **NONE** | No | **Yes, stale reads:** open in the roadmap |
| 45 | A clock changes speed after it was measured | Ceph `983b10506dc` used the wrong clock; [lease margins](../lease-margins/README.md) | A deadline depended on wall time | The grantor's raw clock | epoch: `neg-grantor-faster-clock` has one fixed speed; a rise, **NONE** | The runs step a clock's rate, within the margin only (`sim/scheduler.go:68`) | **Yes, for a short time:** open in the roadmap |
| 46 | A new leader serves a read before it knows what committed | etcd-raft `3189a66afb3` | The answer could be old | Lease reads of a shard | voters: `LeaseReadsCurrent` | `TestLeaseReadsBeforeAnEntryOfTheTermCommitsBreakTheInvariant` | No: `raftshard/shard.go:405` |
| | **Raft groups** | | | | | | |
| 47 | An entry is reported committed before it is durable | etcd-raft `437bcb8e9a0` | A lone voter could lose what it acknowledged | Flush, then apply | voters: `synced`, `neg-conf-commit-not-durable`, `ci-lone-live` | `TestSendingBeforeTheFlushBreaksTheDurabilityInvariant` | No |
| 48 | A late "written" answer matches a newer entry | etcd-raft `897e1cfe965` | The log could count an entry that was replaced | Raft's writes to our log | NONE | `raftshard/shard_test.go:358` refuses that mode | No: the asynchronous mode is off |
| 49 | A snapshot arrives beside an election or a voter change | etcd-raft `f1f74e0d551`, `2f28e8aa16a` | A campaign with an old configuration; a node cut off for good | Snapshots to a slow follower | NONE: voters never shortens its log | Three tests in `raftshard/snapshot_test.go` | No |
| 50 | A snapshot replaces the log and leaves parts behind | CockroachDB `19e1155730e` | Old files leaked | Snapshot, vote and log in one round | NONE | `TestRoundsKeepTheVoteASnapshotRoundTheRunsDoNotHoldWouldDrop` | No |
| 51 | A voter removed or silenced returns without the later writes | MongoDB SERVER-55376; `MongoReplReconfig.tla`; etcd-raft `abb533c2704` | It was elected and rolled back committed writes | Replaced voters | voters: `Swap`, `Wipe`, `neg-lost-log-rejoins` | `TestAVoterThatSkipsTheAskAfterItVotedElectsTwoLeaders` | No: a returning replica has a new ID |
| 52 | A client waits forever for one server | Lustre LU-18154 | A race in recovery left the client hanging | A Txn at a leader that is frozen but keeps its connections | NONE | The open run freezes a leader for 5 s only | **Yes, no loss:** after a new election only reads are sent again, `meta/route.go`, `Led` |
| | **One disk** | | | | | | |
| 53 | A flush is credited with a write that came after it | Vitastor `7784df8bcf3`; Ceph `2499b4a572b` | Synced metadata was lost | Flushes of the log and its checkpoint | NONE on main; checkpoint.tla on branch `flushfail` | None on main for #480 | Known: #480, its fix on that branch |
| 54 | Writes finish out of order | MongoDB `PipelinedOplog.tla` | None: the model is the design | Log writes in flight | NONE | `TestRandomCrashesKeepAcknowledgedRecords` | No: durable is always a prefix, `disklog/groupcommit.go:1385` |
| 55 | A write put off is replayed over space used again | Ceph `2afb951a490`, `f2b33bc9719` | The database was corrupted at start | Chunk slots after a restart | NONE | `TestRandomCrashesOverChunkSlotsOpen` | No |
| 56 | A discard in flight meets the allocator | Ceph `3aa891dbf6d` | Freed space was lost at shutdown; the order matters both ways | TRIM of a segment used again | NONE | `TestAnIssuedTrimHoldsItsSegment` | No: `disklog/trim.go:92` |
| 57 | The same space is freed twice | Ceph `e5f8892a124` | A truncate and an unlink both freed it | Slots freed around a restart | NONE | `TestSlotsFreedOnceTheFloorPassedThemStayFreeAfterARestart` | No: recounted at open |
| 58 | After a damaged entry, new entries land in the part skipped | Vitastor `d1bbb4578f7` | The next restart read wrong entries | The torn end of our log | NONE | `TestRecoverOverwritesATornTail` | No |
| 59 | Space is used again while a read of it is running | Vitastor `238037ae31c`; MongoDB `RangeDeletionsSecondaryNodes.tla` | The read could return other data | The cleaner's victims | NONE | `TestAReadIssuedBeforeACopyNeverReadsTheReusedVictim` | No |
| | **Sessions and files** | | | | | | |
| 60 | An old session is not fenced when its successor takes over | Ceph `c3ee87cff64` | The old one kept its place | A daemon's restart | sessions: `RestartClient`, `RaiseInc`; purge: `neg-no-incarnation-fence` | `TestAResumedMountPlantedWithNoIncarnationFenceClosesAtOnce` | No for chunk writes. For metadata it was known (#434), its fix on branch `lateclose` |
| 61 | A release meets a newer grant of the same thing | Ceph `9fbde6da076` | Each side dropped the other's message | A late close of a file that is open again | purge: `Close` is one step; late, **NONE** on main | No | **Yes, loses an open orphan's data:** `meta/openreg.go:473` has no order. Closed on `lateclose` |
| 62 | Deletion starts in the middle of a recovery | Ceph `2e72738592a` | Files still open were deleted | Freeing orphans under a new owner | purge: `neg-orphan-in-grace`, `neg-drain-in-grace` | `TestPlantedRegistryBugsFreeAnOpenOrphan` | No |
| 63 | A healthy client is evicted because of a race or slow disks | Lustre LU-20907; Ceph `31a8d03a2ea` | Clients lost their mounts | Eviction of a silent client | asks: `NoHealthyEviction`, `neg-evict-barred` | `TestNoOwnerEvictsARunningClientWhileTheOldOwnerIsCutOff` | No |
| 64 | An old heartbeat or command is taken for the newest | Ceph `6ff3a8274a7`; `230962e8781` | A stale event acted on a new round | A client's buffer grant; an operator's command | NONE | `TestAShrinkCountsUntilEchoed`, in order only | **Yes, two gaps:** `meta/grants.go:393`; `meta/ctladmin.go:55` |
| 65 | A file number is handed out twice after recovery | Ceph `a8c63c7919a` | The new file met the old one | Inode numbers | NONE | `TestNoIDIsHandedOutTwiceAcrossRestores` | No: `meta/alloc.go:74` |
| 66 | A sync reports success after changes were dropped | Ceph `7182fc60302` | The program was not told of the loss | `fsync` after a failed flush | recall: `CommitLost` | `TestAFailedFlushReachesEachHandleOnce` | No |

"None looked up" says that this study did not search for the test, not that there is none. "No" under *Possible here?* is a reading of the code or a model that has the rule, not a proof.

## The ten gaps

Worst first. Each is NONE in the models on main and possible in the code. *Settled by* says what would show the gap and keep it closed.

### 1. An old copy of a create empties a file (#482)

Row 1. A test ran steps 3 to 5: the size went from 4,096 to 0.

1. A daemon sends "create `tmp`". The connection's first packets are lost, and the kernel keeps sending them again.
2. The daemon is killed. Its successor connects, resends the create, and gets the answer.
3. The program writes 4,096 bytes, renames `tmp` to `final`, and syncs. The file is acknowledged as safe. This is how most programs replace a file.
4. The client's later requests say that they await no answer that old, so the leader deletes the create's replay record.
5. The old packets arrive. No record matches, and the name `tmp` is free again, so the create runs. It writes the inode's first attributes over the present ones: size 0. `tmp` and `final` now both name an empty file.

*Settled by:* a spec step that delivers a copy below the oldest awaited, a rule that refuses it (a watermark), and a negative without the rule; in Go, a random run that keeps old copies and delivers them at any later time. Independent of the rule, a create can check that its inode number is unused.

### 2. An old close frees a file that is open again

Row 61. A test ran steps 2 to 4 on the owner's list of open files. Branch `lateclose` closes it between two runs of the daemon, with a model (`purge_close.tla`).

1. A daemon sends "closed" for file F, and the message is delayed as above.
2. The program opens F again. The owner (the leader that keeps the list of open files) registers it.
3. The program unlinks F and keeps using it, as programs do with temporary files.
4. The old "closed" arrives. The owner takes the mount off the list.
5. No mount has F open and no name is left, so F's chunks are purged under the running program.

*Settled by:* the `lateclose` model and tests; what is left for them is a late close of the same run of a daemon.

### 3. A stopped virtual machine serves old data

Row 44. Known: an open question of the roadmap.

1. Node A holds a read lease in a virtual machine. The host stops the machine, and no clock inside shows it.
2. The lease ends for everyone else. Another primary takes over and accepts a write.
3. The host resumes A. Its clocks say that no time passed, so it serves a read from its old copy.
4. The model assumes that a message queued during the stop reaches A first and gives the stop away. A full queue drops it, and nothing does.

*Settled by:* a step in `epoch.tla` that resumes a frozen holder with its queued messages lost, and then a decision: which virtual machines are supported, or a check of the host's clock before a lease read. A measurement of how much a paused guest's network queue holds comes first.

### 4. An old rename or directory change applies again

Row 3. A test ran the rename; the directory change was only read.

1. "Rename `a` to `b`" is sent, and one copy is delayed.
2. The rename is answered. The user moves `b` back to `a`, for instance to undo a release.
3. The old copy arrives. `a` is the same file and `b` is free, so every check passes, and the file moves again.

With a directory's mode, the old copy sets old permissions again, for instance after an administrator took access away.

*Settled by:* the same step, rule and run as gap 1.

### 5. An old lock request takes a lock that nobody holds

Row 4. A test ran it.

1. A process asks for a file lock, and one copy is delayed. It gets the lock, works, and unlocks.
2. The old copy arrives and takes the lock for that mount.
3. No process there knows of it. Every other node waits until the mount ends.

*Settled by:* a late grant in `sessions.tla` beside `LateUnlock`, with a negative. The lock Txn has no replay record at all, so the rule of gap 1 must cover it by request number and not by record.

### 6. A change waits as long as its leader is frozen

Row 52. No data is lost; calls hang. Read, not run.

1. A client sends a Txn to leader A. A's process freezes, for instance on a stuck disk or in a debugger. Its kernel still answers for the connection.
2. The other voters elect B. The client hears of B and sends its waiting *reads* there.
3. The Txn stays with A. The client moves it only when the connection to A is lost, which does not happen while A's kernel answers.

*Settled by:* a scripted simulator test: freeze the leader for a minute with its connections kept, and require every call to end. The fix is to send the Txn to B too, **after** gap 1's rule, since it creates exactly the late copies of gap 1.

### 7. A lease outlives its grant when a clock speeds up

Row 45. Known: an open question of the roadmap.

1. A grantor's clock is measured against the holder's. The lease lengths follow from that.
2. The grantor's machine moves to another host or changes its clock source, and its clock now runs faster than the margin allows.
3. Its next heartbeats, which would show the change, are lost.
4. The grantor counts the lease as over a little before the holder does. In between, a new primary can accept a write that the holder does not show.

*Settled by:* a step in `epoch.tla` that raises a grantor's rate once, and the rule the roadmap proposes: count a full lease again after such a change.

### 8. An old heartbeat makes the leader forget a promise

Row 64. Read, not run.

Each client may buffer a certain number of bytes that the cluster keeps free for it. To take some back, the leader sends a smaller number and counts the larger one until the client's heartbeat repeats the smaller. The leader compares only the number.

1. A client is granted 32 MiB. A heartbeat that says "I hold 32" is delayed.
2. The grant grows to 64 MiB, then shrinks to 32. That last answer is lost, so the client still uses 64.
3. The old heartbeat arrives and says 32. The leader counts 32 and gives the rest away. (If the client flushed in between, the old heartbeat's lower total makes the leader reserve extra room for a while. If not, nothing hides the mistake.)
4. On a nearly full cluster the client's flush finds no room. Bytes that `write` accepted end in an error at `fsync`.

*Settled by:* a test beside `TestAShrinkCountsUntilEchoed` that delivers a heartbeat with a lower request number. The leader already receives that number; the rule is to ignore the echo of an older one.

### 9. An old operator command runs after a newer one

Row 64. Read, not run.

1. An operator puts node A into maintenance. The command hangs, and they press Ctrl-C.
2. They end the maintenance with a second command, which works.
3. The first command arrives and applies. The node is in maintenance for the time the command named, and nobody expects it: writes stop waiting for its disks, so they are acknowledged on fewer copies.

Each run of the CLI has a new random address (`cmd/rock-solid/admin.go:469`), so nothing connects the two commands. Only "give up lost data", the one command that discards data, names the state that the operator saw.

*Settled by:* a scripted test with the two commands in the wrong order. The rule is the one that command has: a command names what it saw, and the leader refuses it if that has changed.

### 10. Copies that differ are never noticed

Row 36. This is a missing check, not a wrong step. It decides whether any *other* bug is found before the last good copy is gone.

1. A bug of any kind leaves one member without an acknowledged version, and its missing list does not say so.
2. Each member's scrub finds its own copy in order, since every checksum matches.
3. The good copies fail or move away, and the bad one serves.

*Settled by:* a test that plants such a member and requires `status` to name it within one scrub period. The members could compare a digest of their chunks and versions, as MetaStore replicas do already.

## The class: a copy that outlives its record

Gaps 1, 2, 4, 5, 8 and 9 are one class. A receiver recognises an old message by a record, or by a value that must match. When the record is gone, or the value has come round again, it takes the old message for a new one.

| Message | How an old copy is recognised on main | |
| --- | --- | --- |
| Create, mkdir | Replay record, deleted later | Open (#482) |
| Rename, a directory's attributes | Replay record, deleted later; checks can pass again | Open |
| Lock | Checks only | Open |
| Open, close | Nothing | Open; closed between daemon runs on `lateclose` |
| Heartbeat's echo of a grant | The number of bytes | Open |
| Operator's commands | Nothing; giving up data names an interval | Open |
| Chunk write | Incarnation and watermark | Closed |
| Unlock | The lock's own value | Closed |
| Setattr, extend, unlink, xattr, volume records | They compare what they read | Closed |
| Placement and session tables | Version number | Closed |
| Answers to grants, drains, repairs | The request's number | Closed |

**How a copy gets old.** TCP keeps order within a connection, not between two. There are two ways:

- *An older connection arrives last.* The kernel of a machine keeps sending a killed process's data for up to 10 s. If its successor connects first, the old connection's hello arrives later and replaces the newer one: incarnations are random numbers, and `driver/tcp/driver.go:314` cannot tell which is older. A test showed the old message delivered after the new.
- *A leader comes back.* A request waits at leader A, unread for up to 8 s (`driver/tcp/hold.go:171`), while the client gets its answer from B. Then A leads again and reads it.

**Why no random run finds it.** The simulator delivers messages between two loops in the order they were sent, *across connections* (`sim/network.go:268`), and a duplicate follows right behind the first. So a dead daemon's last message always arrives before its successor's first. The replay test (`meta/oracle_test.go:229`) sends copies with an honest "oldest awaited", which never has a copy below it. Both would need one change: keep a sent message, and deliver it at any later time.

**A rule that may close all of them,** not modelled:

1. A hello carries a number that grows with each run and each dial, and a receiver refuses a hello older than the last it took from that sender.
2. A metadata request names its session, incarnation and number, and the group remembers the highest "oldest awaited" as a watermark after the records are gone.
3. A command from outside a session names what it saw.

Rule 1 ends the first way for every message at once, also for those not listed here. Rule 2 is needed for the second way. On `lateclose` a request already names its session and incarnation, which covers a dead run's Txns and closes but not a live run's own old copies.

## How this fits the review of our own specs

A second review read the same specs from the inside on the same day. Where the two touch:

- It judged that a create or rename answered from a replay record needs no model, since nothing acknowledged rests on it. That holds while the record exists. Row 1 is what happens afterwards, and there acknowledged data does rest on it.
- It found the open and close modelled on `lateclose`, and sound. Agreed; main has neither yet.
- It found the lock's grant sound, by a restarted daemon that finds its own lock. That is another case than gap 5, where the lock was already given back.
- Its first finding, a truncate answered from its record after a restart (#443), is of the same family from the other side: the answer is old, not the request. No bug read here showed it.

## Unverified

- **Run:** the late create, rename, lock and close against the MetaStore's state and the owner's list, and the late hello against the TCP driver, each alone. **Not run:** the whole path through a real kernel, from a lost packet to an empty file. How often it happens is unknown; it needs packet loss and a daemon's crash within seconds.
- **Only read:** the directory change of gap 4, and gaps 6, 8, 9 and 10. Gaps 3 and 7 repeat the roadmap; no virtual machine was stopped here.
- **Gap 6** holds while the frozen process's receive buffer has room. A connection full of unread data may be cut by the kernel's own timeout.
- **Not read:** GFS2. CCF only through what [protocol models](../protocol-models/README.md) says of it. MongoDB's *Extreme Modelling in Practice* was not read again. From Lustre only bug reports were read, not patches.
- **Selection:** the Ceph fixes come from searches of the log since 2019 for commits that close a tracker issue in peering, log, recovery, scrub, BlueStore, MDS and client code. Rows were kept where our design has the step. A fix whose message names no issue may be missing.
- Rows of branches (`lateclose`, `flushfail`) describe them on 2026-12-24.

## Reproduce

`./fetch.sh` downloads the cited commits' patches and specs at the pinned revisions into `./work`, and prints each commit's title. Lustre's and MongoDB's issues are public pages and are only listed. The throwaway tests are not kept here; the scripted tests of #482 are to replace them.

## Sources

- **Ceph** (LGPL-2.1 and 3.0), revision `b7e6787889ed` (2026-10-18): the commits in the table; `src/osd/scrubber/scrub_backend.cc`.
- **Vitastor** (VNPL-1.1), revision `df593badb5df` (2026-09-27): the commits in the table.
- **CockroachDB** (CockroachDB Software License), revision `d30c905fff79` (2026-09-23): the commits in the table; `docs/tla-plus/StoreLiveness/StoreLiveness.tla`.
- **etcd-raft** (Apache-2.0), v3.6.0, `f35a02212416`: the commits in the table.
- **MongoDB** (SSPL-1.0; some specs CC BY 3.0), revision `a387e4c984c6` (2026-11-23), `src/mongo/tla_plus`: `BufferedInitialSync.tla`, `PipelinedOplog.tla`, `RangeDeletionsSecondaryNodes.tla`, `MongoReplReconfig.tla`. Issues SERVER-17934, 55305, 55376 and 126125 at jira.mongodb.org.
- **Lustre:** issues LU-11444, 11952, 12828, 15190, 18154 and 20907 at jira.whamcloud.com.

Behaviour is described in our own words. No code was copied.
