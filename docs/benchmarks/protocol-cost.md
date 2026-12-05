# Protocol cost

**What this is.** Two measures of each protocol model under `models/`, made by the tools of [Spec mutation and
happy-path cost](../design/protocol-models.md#protocol-models). The first is the shortest behavior of the spec
that reaches a goal with no fault, and across the one crash of its main recovery path (`scripts/pathcost.sh`),
with its steps classified and set beside the textbook floor and Ceph or Vitastor where they do the same thing.
The second is which guards of each action a `ci` configuration needs (`scripts/specmut.sh`). It is kept to compare
a later change to a protocol against, and as the list of simplifications worth proposing.

**What it is not.** No latency or throughput: a step is a spec action, and one action may stand for several
messages or writes, which the classification reads from the spec. A floor is a lower bound for the problem as the
cited source states it, not a claim that rock-solid could reach it under its other constraints. A survivor is a
finding to read, not a bug: it is a redundant guard or a property the model does not state, and the
configurations a model ran bound what it shows.

## Happy-path cost

2026-12-05, branch `specmut-lane` on main `cf556878`. A message delay is one hop; a commit is a Raft commit of
the control plane or MetaStore (one round trip from its leader and a durable write on a majority); a durable
write is one store write and sync, in parallel across the copies named.

| Model | Path (configuration) | Spec steps | Cost | Floor and its source | Gap | Ceph / Vitastor |
| --- | --- | --- | --- | --- | --- | --- |
| epoch | Client write acknowledged, rep 3 (`pathcost-write`) | 6: `Send`, `Order`, `Deliver` x2, `OwnLogged`, `Answer` | 4 delays (client, primary to members, back, client); 1 durable write on every member at once | 4 delays and 1 durable write per copy: primary-backup (Budhiraja et al., *The primary-backup approach*, 1993); 2 delays from the leader is Lamport's bound for a leader's commit (*Lower bounds for asynchronous consensus*, 2006) | None in delays or writes. Waits for every member of the interval, not a majority, so the slowest member sets the latency | Same as Ceph (primary waits for every acting replica) and Vitastor with `immediate_commit`; Vitastor without it adds a sync round trip |
| epoch | Primary marked down, next interval active (`pathcost-down`) | 4: the table (`Choice`), `Adopt` x2, `Peer` | 1 commit, 1 delay to adopt, 1 round trip to the members and a durable missing list on each, then active | A view change learns a majority's state in 1 round trip and makes the view durable once (Viewstamped Replication Revisited, 2012: 3 delays; Raft: a vote round trip and a persisted vote); a centrally managed membership adds its commit | None | Ceph's peering takes GetInfo, GetLog and GetMissing, up to 3 round trips, then Activate; Vitastor locks the PG on each peer and lists it (2 round trips) and writes the PG state to etcd |
| sessions | Write under a held lock (`pathcost-write`) | 5: `RenewNow`, `Write`, `Arrive`, `Order`, `Answered` | No lock round trip on the write | The write's own path | None | Ceph's RADOS locks are object attributes checked by the OSD; no comparison |
| sessions | Lock holder crashes, the other client takes the lock (`pathcost-takeover`) | 9: `Tick` x3, `RenewNow`, `FenceDue`, `ApplyTable` x2, `AckCommit`, `Grant` | The lease, then 3 commits (fence, its acknowledgment, the grant) and 1 round trip to every storage node | The lease's wait, a fence every node holds (1 round trip) and a grant after it (Gray and Cheriton, *Leases*, 1989; Kleppmann's fencing token): 2 commits | 1 commit: the acknowledgment and the grant commit apart | Ceph blocklists a client in the OSD map (one Paxos commit, then every OSD's map epoch), then the lock is broken by a second operation |
| recall | Second node opens a file the first holds cached (`pathcost-open`) | 5: `OpenFirst` x2, `Recalled`, `AckRecv`, `Complete` | 2 round trips: the open to the owner, the recall to the holder | 2 round trips: a callback or delegation recall (AFS callbacks; NFSv4 delegation recall, RFC 8881) | None | CephFS caps: the MDS revokes the holder's caps, one round trip, before granting |
| recall | Owner fails over under an open file (`pathcost-failover`) | 8: `OpenFirst`, `OwnerFailover`, `Reregister`, `EndGrace`, then the open | 1 round trip per holder to re-register; grace ends when every holder has | NFSv4 reclaim in a grace period (RFC 8881), which ends on a timer | None; ends sooner than a timed grace | CephFS clients reconnect to the new MDS within `mds_reconnect_timeout` |
| purge | File unlinked and purged, no node holding it (`pathcost-unlink`) | 7: `Unlink`, `FreeOrphan`, `Scan`, `PurgeSend` x2, `PunchLand`, `RemoveRun` | 3 commits (unlink, free, remove), 1 round trip of punches | 2 commits and 1 round trip: the unlink and the list entry's removal, with the punches between | 1 commit: `FreeOrphan`, which the spec keeps apart because the unlink's transaction cannot read the owner's unreplicated registry | CephFS moves an unlinked inode to the stray directory and purges it later: the same shape |
| purge | The same across a purger crash (`pathcost-unlink-crash`) | 9: the above, `CrashPurger` and a second `Scan` | One more scan; punches repeat harmlessly | Idempotent rerun | None | |
| compare | Replicas agree at a check (`pathcost-check`) | 11: `Mark`, `Apply` x3, `Hash` x3, `Report` x2, `Receive` x2 | 1 commit, then 1 delay for the reports | A consistent cut needs a point in the log (1 commit) and one report from each replica | None | Ceph's deep scrub compares replicas' digests per PG through the primary: a round trip per chunk of objects |
| compare | One replica diverged and is halted (`pathcost-flip`) | 13: the above, `Flip`, `Decide` | One more commit, the verdict | The halt must be in the log: 1 commit | None | |
| voldel | Volume deleted and swept, empty volume (`pathcost-delete`) | 8: `Delete`, `StartPass` and `EndPass` per disk, `Gone` | 2 commits and a sweep on every disk at once | 2 commits around one parallel sweep | None | Ceph removes a pool through the OSD map and each OSD deletes its PGs |
| voldel | The same across a sweeper crash (`pathcost-delete-crash`) | 10: the above, `Crash` and one more `StartPass` | The crashed disk's pass repeats | Idempotent rerun | None | |
| voters | Voter replaced (`pathcost-swap`) | 16: an election (`Run`), its entry, `AddLearner`, catch-up, `Swap` (enter joint), `Leave` | 3 configuration commits after the leader's own entry | 2 commits: Raft's single-server changes catch the new server up before its change without an entry (Ongaro, thesis, 2014, §4.2) | 1 commit, as etcd-raft tracks a catching-up server only as a learner in a committed configuration | etcd's own member replacement takes the same 3 |
| voters | The same across a crash (`pathcost-swap-crash`) | 18: the above, `Crash`, a second election | One more election | An election: 1 round trip and a persisted vote | None | |

## Spec mutation

2026-12-05, branch `specmut-lane` on main `cf556878`; per model, the configurations run and the counts. A guard
that keeps the spec defined (ERROR) counts as needed. A TIMEOUT is a guard whose removal makes the state space
unbounded: a budget, or a rule that stops a step repeating forever.

### compare

`ci-release`, `ci`, `ci-split`, `ci-five`: 36 mutants, KILLED 6, ERROR 1, TIMEOUT 6, SURVIVED 23.

- **Missing property: a halted replica takes no step.** `Live(...)` survives in `Write`, `Mark`, `Flip`, `Install`
  (on either side), `Hash`, `Report`, `Receive`, `Elect` and `Decide`: a halted replica that keeps hashing,
  reporting, leading, deciding verdicts or serving its state to an installing replica breaks no property, since
  `VerdictsJust` and `NamedHalted` look only at the log and the halt flags. The design relies on a halted replica
  being still, and `raftshard` checks it in the code (`invHaltedStill`), but the spec states it nowhere. An action
  property that a halted replica's state, check and reports stay unchanged, and that it never becomes or acts as
  leader, would kill the nine. `Install`'s `Live(ldr)` is the one worth a look first: a replica installing a halted leader's diverged state.
- **Missing property: a marker is checked.** `Apply`'s `e.t = "w"` -> TRUE takes every entry as a write, so no
  check ever runs and every property holds vacuously. Nothing states that a marker leads to a check: `Settled` holds
  when no replica applied the marker. A bound liveness invariant (once nothing is enabled, every live replica that
  applied the last marker reported it) would kill it.
- **Redundant.** `Apply`'s `e.t = "v"` (the last `CASE` arm, the only kind left); `Hash`'s `~chk[r].done` (a second
  hash of the same view changes nothing); `Report`'s `\notin msgs` and `Receive`'s `reps[x.from] # ...` (a repeat
  is a stutter); `Receive`'s `x.from # ldr` (`Held` skips the leader's own entry); `Elect`'s `r # ldr` (a leader
  elected again only drops its reports); `Hash`, `Report` and `Decide`'s `chk[..].m # 0` (one is enough: `Held`
  drops reports of marker 0); `Decide`'s `maj = {}`, which `NoMajority(H)` implies.
- **Bound or property scaffolding.** `Install`'s `budget.i > 0` (installs are bounded by `app[r] < app[ldr]`
  anyway); `Progress`'s `halted[ldr]`, which only shapes `Settled`'s `ENABLED Progress`.
- **Negatives.** Every rule constant is a bare flag inside an expression, not a guard, except `HaltGroup`, which
  `neg-no-group-halt` turns off and kills.

## Candidates

The four findings above most worth a proposal, as of 2026-12-06. None changes a spec here; each would go through
the model-first process. Two add a property, which makes a spec stronger rather than the protocol simpler; two
remove a commit, and neither is worth its risk today.

- **compare: a halted replica is still.** *Change:* an action property that a halted replica's applied index,
  state, check and reports stay unchanged, and that while the leader is halted no verdict is appended and nothing is
  received, only a new leader elected. Nine `Live` guards that survive today would then either die or be shown
  redundant. *Risk:* none to the protocol; the property may be too strong where the code lets a halted replica act,
  and then the code, not the property, decides. `raftshard`'s `invHaltedStill` checks less (votes and appends
  after a restart). *Check first:* whether a halted leader in `raftshard` can still send a snapshot before it hands
  its leadership on. `Install`'s `Live(ldr)` survives, so if it can, the spec should drop that guard to match the
  code, and the ci configurations already say that is safe.
- **compare: every marker gets checked.** *Change:* an invariant that once nothing is enabled, every live replica
  that applied the last marker, and did not skip it by a snapshot, has reported its hash to the leader, or a
  verdict for that marker exists. `Apply`'s `e.t = "w"` -> `TRUE`, which turns every marker into a write so that
  every property holds vacuously, would die. *Risk:* the quiescent states `Settled` already reasons about may hold
  cases the wording misses (a leader elected after the reports, which drops them); the unmutated spec must pass it
  first. *Check first:* the invariant on `ci` and `ci-five` unmutated, then the mutant.
- **sessions: the takeover's acknowledgment commit.** *Change:* the owner grants the lock once the leader has seen
  every storage node apply the fencing version (or a committed down mark), which it sends with the table, instead of
  once the acknowledgment commits; the acknowledgment commits later, off the takeover path. Merging it into the
  grant's transaction is not possible: the lock key lives in the inode owner's MetaStore shard, the session table
  in the control-plane group. That takes the path from 3 commits to the floor's 2. *Risk:* the observation must be
  monotone across a leader failover and a storage node's restart: a new leader that has not seen the acks treats the
  session as fenced, not gone, which is harmless only if no step reads `acked` to undo a grant; `IncAfterAck` and
  the out-of-service fact's head check read `acked` and would need their own reasoning. `neg-release-on-commit`
  (a grant on the fence's commit) breaks `LockOrder`; this is the step between. *Gain:* one commit, a few
  milliseconds, on a path the 10 s lease dominates. *Check first:* `Grant` with `LeftTable(holder)` replaced by the
  observed condition, on `ci-fence`, `ci-restart`, `ci-faults` and the `ReleaseOnAck` negatives.
- **voters: the replacement's third commit.** *Change:* swap the new replica in directly, without the learner
  step, when every voter is up, as Ongaro's single-server change adds a caught-up server. *Risk:* etcd-raft catches
  a replica up only once a committed configuration names it, so a new voter would join every quorum holding
  nothing; `neg-voter-first` and `neg-eager` break `VotersCaughtUp`, the invariant that states that availability
  rule. Raft's two single-server steps instead of the joint change keep 3 commits and add a 4-voter window.
  *Gain:* one commit in a replacement that waits minutes for the copy. *Check first:* nothing; keep the learner.
