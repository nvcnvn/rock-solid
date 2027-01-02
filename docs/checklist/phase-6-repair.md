# Phase 6: metadata repair, automation and overrides

Continues [Phase 6: operating the cluster](phase-6-operating.md#phase-6-operating-the-cluster).

**Metadata repair**

- [x] **Replicas compared** (component, `internal/meta`, `internal/raftshard`, `internal/node`)
- [x] **Halted replica stays put, audited** (component, `internal/node`, `internal/ops`, `cmd/rock-solid`)
- [x] **Metadata export and restore** (component, `internal/meta`, `internal/ops`, `cmd/rock-solid`, the Helm chart)
- [x] **A restored group never reuses a dropped group's ID** (component, `internal/meta`, `internal/node`)
- [x] **Free a dropped group's replicas** (component, `internal/node`, `internal/meta`)
- [x] **Delete a replica no leader reached** (component, `internal/meta`, `internal/node`)
- [x] **A mount heartbeat in a new session** (component, `internal/node`)
- [ ] **A replica its plan dropped before it learned its removal** (component, `internal/meta`, `internal/raftshard`). A joiner or learner the plan dropped, its group still in the map, never learns its removal and stays on its disk for good, a round every other checkpoint. One a leader reached (its term past 0) and then removed is no longer sent to, so the removal notice never reaches it. One no leader reached is not deleted as one of a dropped group is: a report names no learners, so the Control cannot tell a joiner never added from a learner still in the committed configuration, and deleting a member breaks `DeletesOnlyRemoved` in models/voters; the group's reports need its learners first, or the leader's own word that it removed the replica. Tests: such a replica is deleted once the configuration that drops it commits, never before, named when built.
- [ ] **Recover a halted group** (component, `internal/meta`, `cmd/rock-solid`). Needs **Metadata export and restore**. A group whose every voter a replica comparison or an undecodable entry halted is never replaced and stays down ([Replicas are compared](../design/metastore.md#metadata-layer-metastore)). `rock-solid inspect --keys <group>` on a halted replica's disk lists its keys and values, offline, so the operator can see which key differs before choosing; `rock-solid meta recover <group> --from <replica>` restarts the group from the chosen replica's state as its only voter, which then gains new voters as placement plans, or the group is restored from a metadata export. A minority replica keeps the same `inspect --keys` until its replacement deletes it. Tests must show: a group halted whole by a comparison recovered from a chosen replica serving every key that replica held and taking writes; the other halted replicas removed and deleted only after the recovered group committed their removal; `inspect --keys` of a halted replica matching its state at the halt; a recover naming a replica that is not halted, or a group with a running voter, refused.

**Automation and overrides**

What a walk of the [install guide](../operator/how-to/install.md) and the day-two tasks on two k3s nodes (`scripts/k8s-lima.sh`) met, as items under [Automation and overrides](../design/automation.md#automation-and-overrides), in the order an operator meets them. Items elsewhere carry the rest: **Mount daemons in status and explain** (the first PVC), **Maintenance ends when the node is back** (a reboot), **Node safe to stop**, **Rolling upgrade** and **Daemon restart by descriptor handoff** ([restarts](phase-6-restarts.md#phase-6-restarts-kubernetes-and-smb)), **Recover a halted group**.

- [x] **The chart installs where the default class waits for a consumer** (component, the Helm chart, `scripts/k8s-lima.sh`)
- [x] **A voter restarts with `-format`** (component, `cmd/rock-solid`)
- [ ] **The export claim after a rollback** (docs, `docs/operator/how-to/install.md`). `helm rollback` runs no install or upgrade hook, so an export claim deleted by hand is made again only at the next upgrade, and the CronJob's pods stay Pending until then. install.md says so beside the uninstall. Tests: none, a line of the guide.
- [x] **A voter whose log is gone rejoins without its vote** (test, `models`, then component, `internal/meta`, `cmd/rock-solid`; [#93](https://github.com/nvcnvn/rock-solid/issues/93))
- [x] **A voter's records shrink** (component, `internal/meta`)
- [x] **A learner is promoted only on an answer since the mark** (component, `internal/raftshard`)
- [x] **A voter refuses a log that is not a control plane's** (component, `internal/meta`, `internal/chunkstore`)
- [ ] **A log says at format which daemon it is for** (component, `internal/disklog`, `internal/meta`, `internal/chunkstore`). The open checks go by what a log holds, so either daemon takes an empty one. Format marks the kind; each refuses the other's. Tests: `TestCtlRefusesAnEmptyStorageDrive`; a storage node refuses a voter's log cut short before its boot round.
- [x] **A wiped replica under its old ID is fenced** (component, `internal/raftshard`, `internal/meta`, `internal/ops`)
- [x] **A replica that lost acknowledged writes under its log ID votes in no election** (component, `internal/meta`, `internal/raftshard`, `internal/chunkstore`, `docs/operator`)
- [ ] **A replica's newest round that rots is not forgotten unseen** (component, `internal/disklog`, `internal/meta`, `internal/chunkstore`; maybe `models`). A data block of a round no later header vouches for (the newest record's, or one fewer than `commit_depth` LSNs before it) that fails its checksum, or a header longer than a sector with two sectors damaged, or one whose first sector no longer names its place, reads as a round torn in flight and is dropped with the tail ([Recovery](../design/disk-recovery.md#disk-recovery)), though it may have been acknowledged and rotted since: a metadata or control-plane replica then restarts short of what it acknowledged, on a drive that keeps every flush, with no error, and may vote again in a term ([A log that lost acknowledged writes](../design/metastore-raft.md#replica-placement-and-replacement)). The window lasts until a later record vouches for it, which on an idle control-plane disk can be long. Design open: the parity of a round's data in its header's padding, which would rebuild one damaged sector of it as the header's own is; a small record after each vote or round so the newest one is always vouched for; reading the tail again on start; or treating a checksum-failed last header as lost on a disk hosting Raft, which stops the replica on a torn multi-sector header too. Tests must show: a follower whose newest record, an acknowledged round with commits after it, has its data block rot (`sim.DamageRead`) restarts with an error or with the round, never short with no error, and so does one whose vote round is followed by a single record before its whole header block reads damaged (`TestACtlVoterWhoseNewestRoundRotsStops`, failing today: the voterlane3 review's `TestReviewACtlVoterWhoseNewestRoundRotsComesBackShort`); a storage disk hosting a shard likewise.
- [x] **Builds and outdated pods in status** (component, `internal/ops`, `cmd/rock-solid`)
- [x] **Daemons learn storage nodes' addresses from the cluster map** (component, `internal/meta`, `internal/node`, `cmd/rock-solid`, the Helm chart)
- [x] **A rebuild with nowhere to go says so** (component, `internal/ops`)
- [x] **A rebuild's nowhere comes from placement** (component, `internal/node`, `internal/ops`)
- [x] **A group's voters count as up only while they follow** (component, `internal/ops`, `cmd/rock-solid`; [#92](https://github.com/nvcnvn/rock-solid/issues/92))
- [x] **Volumes in their class's pool** (test, `cmd/rock-solid`)
- [x] **Replace a control-plane voter** (test, `models`, then component, `internal/meta`, `cmd/rock-solid`, the Helm chart)
- [x] **Correct a control-plane voter's address** (component, `internal/meta`, `cmd/rock-solid`)
- [x] **A silent removed voter still awaits its deletion** (component, `internal/meta`)
- [x] **A failover forgets a silent removed voter** (component, `internal/meta`)
- [x] **Daemons learn the control plane's voters from it** (component, `internal/meta`, `internal/node`, `cmd/rock-solid`, the Helm chart)
- [x] **A deleted voter that reaches no peer stops** (component, `internal/meta`)
- [x] **A fenced or deleted voter's old log comes back** (test, `models`, then component, `internal/meta`)
- [x] **A group's majority lost for good names a restore** (component, `internal/ops`, `internal/meta`)
