------------------------------- MODULE voldel -------------------------------
\* Volume deletion (docs/design/volume-deletion.md): the chunks of one filesystem volume on the
\* disks of its pool, the volume's record going from live to deleting to gone, and each disk's
\* sweep of its chunk index for the volume, with disks that go down and come back or are declared
\* lost, sweepers that crash mid-pass, punches lost on the way to their primary and writes that
\* land after they are ordered or fail with their copy still on its way.
\*
\* A chunk's copies are versions: the primary orders each write and punch above every version of
\* the chunk, and recovery copies a newer version from one disk to another (Sync), so the newest
\* version of a chunk is what every disk converges to. Placement groups, peering and the term
\* fence are taken as given (the epoch and purge models check them); a write lands on one up disk
\* and reaches the others by Sync, or by Take and a later CopyLand for up to MaxLateCopies copies.
\* Delete is the moment the session table listing the volume is acknowledged, by every store but
\* those marked down, and Lost the moment the listing again that drops a disk is; that listing
\* waits until no PG that named the disk can still take a copy read from it, so no copy is taken
\* from a lost disk. A metadata restore may bring the volume back while it is swept: the nodes were
\* stopped for it, but some disks' nodes may only have stood still, and come back holding the table
\* and the metadata replicas of before. A placement group has a member that took the newer table, and
\* this model takes what a disk that stood still orders by itself for dropped (SessionsFirst, and the epoch
\* model's intervals). The code drops it only if a member that lacks it answers its peering: with each of
\* those away, peering completes it (#541, which this model does not show). A restore brings back single files deleted since the export too, whose purger may have
\* stood still with its punches unanswered (Purges). Each rule the design states is a BOOLEAN constant: the ci configurations set
\* every rule TRUE, and each negative configuration changes one.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - Delete: the record's Txn, the listing, and each store's acknowledgment. Until a store holds the
\*   listing it takes writes as before, and it sweeps only once the table and it acknowledged it.
\* - StartPass: the pass reads the index in many turns. Only a recovery copy can land behind it, whose
\*   source punches the chunk through the PG's primary on this disk too.
\* - EndPass: the report travels in a heartbeat and names its round, so one from before a disk was
\*   lost counts for nothing.
\* - Gone: the reports are judged in the control plane's Txn; a shard's leader drops the record in
\*   one of its own, once a session table marks the volume swept.

EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    Disks,          \* the disks of the volume's pool
    Chunks,         \* the volume's chunk IDs
    MaxWrites, MaxPunches, MaxDowns, MaxCrashes, MaxLosses, MaxLost,
    MaxLateCopies,  \* how many recovery copies may land after they are taken
    MaxRestores     \* how many metadata restores bring the volume back

CONSTANTS
    WritersStopped, \* no write of the volume's chunks is ordered once its record says deleting
    AckAfterWrites, \* a store acknowledges the listing only once every write it took before is answered
    OwnAck,         \* a disk sweeps only once its own store acknowledged the listing
    StraysRefused,  \* a store holding the listing refuses a failed write's copy that reaches it late
    PunchOrdered,   \* a sweep punches through the primary, never deletes its own copy
    EmptyPass,      \* a disk reports swept only after a pass that found no live chunk
    EveryDisk,      \* the record goes only once every disk of the pool reported, down ones too
    LostResets,     \* a disk declared lost voids every report, so each disk sweeps again
    AckAfterCopies, \* a store acknowledges a listing only once the copies it took before are durable
    RestoreEnds,    \* a metadata restore ends the deletion of every volume the table lists
    SweepListed,    \* a primary orders a sweep's punch only while its own table lists the volume
    OldNamesNothing \* a node that holds a replica of a group a restore dropped lists no volume

\* The purger of the volume's metadata group frees chunks of files unlinked since the export the restore
\* loads. A configuration replaces Purges with Purging to have it; the rest leave it out to stay within
\* their budgets. Its lease does not end it here: a purger whose machine stood still with every clock
\* stopped still counts on the lease it had. So a primary orders the punches of no group a restore
\* dropped (DroppedRefused); a negative configuration replaces that with Not. A store that restarted
\* and holds no table yet orders no purger's punch either, which Go tests check.
\* The control plane sends a node a placement table only behind a session table as new as its own
\* (SessionsFirst), so a disk that stood still leads no placement group's new interval before it heard of
\* the restore; what it orders in an old one is taken for dropped, as above. A negative configuration replaces it with Not.
Purges == FALSE
Purging == TRUE
DroppedRefused == TRUE
SessionsFirst == TRUE
Not == FALSE

VARIABLES
    ver, live,      \* per disk and chunk: the version held (0 none) and whether it holds data
    nv,             \* the newest version any primary ordered
    up,             \* the disks that are up
    lost,           \* the disks declared lost or removed
    record,         \* the volume's record: "live", "deleting" or "gone"
    swept,          \* the disks whose report the record holds
    active,         \* the disks whose sweeper is in a pass
    pending,        \* per disk, the chunks its pass found and has not punched yet
    found,          \* per disk, whether its pass found any chunk
    msgs,           \* punches on their way to a primary
    wq,             \* writes ordered and not answered, as <<disk, chunk, version>>
    strays,         \* writes answered failed whose copy is still on its way to its disk
    rq,             \* recovery copies taken and not durable, as <<disk, chunk, version, data, source>>
    lates,          \* how many copies were taken to land later
    writes, punches, downs, crashes, losses,
    restores,
    old,            \* the disks whose store holds the table of before the last restore
    kept,           \* the chunks the last restore brought back holding data
    purges          \* punches on their way from the purger of the group from before any restore

vars == <<ver, live, nv, up, lost, record, swept, active, pending, found, msgs, wq, strays, rq, lates,
          writes, punches, downs, crashes, losses, restores, old, kept, purges>>

Init ==
    /\ ver = [d \in Disks |-> [c \in Chunks |-> 0]]
    /\ live = [d \in Disks |-> [c \in Chunks |-> FALSE]]
    /\ nv = 0
    /\ up = Disks
    /\ lost = {}
    /\ record = "live"
    /\ swept = {}
    /\ active = {}
    /\ pending = [d \in Disks |-> {}]
    /\ found = [d \in Disks |-> FALSE]
    /\ msgs = {}
    /\ wq = {} /\ strays = {} /\ rq = {} /\ lates = 0
    /\ writes = 0 /\ punches = 0 /\ downs = 0 /\ crashes = 0 /\ losses = 0
    /\ restores = 0 /\ old = {} /\ kept = {} /\ purges = {}

Counters == <<writes, punches, downs, crashes, losses>>
Sweep == <<swept, active, pending, found>>
Writes == <<wq, strays, rq, lates>>
Restored == <<restores, old, kept, purges>>

\* The newest version of c on any disk, and whether it holds data.
Newest(c) == CHOOSE d \in Disks : \A e \in Disks : ver[d][c] >= ver[e][c]
NewestLive(c) == live[Newest(c)][c]

\* Disk d stores version v of c, unless it holds a newer one.
Store(d, c, v, data) ==
    IF v > ver[d][c]
    THEN /\ ver' = [ver EXCEPT ![d][c] = v]
         /\ live' = [live EXCEPT ![d][c] = data]
    ELSE UNCHANGED <<ver, live>>

\* A primary on up disk d orders a write of c above every version; it lands later.
Write(d, c) ==
    /\ record = "live" \/ (~WritersStopped /\ record = "deleting")
    /\ d \in up \ old /\ writes < MaxWrites
    /\ wq' = wq \cup {<<d, c, nv + 1>>}
    /\ nv' = nv + 1
    /\ writes' = writes + 1
    /\ UNCHANGED <<ver, live, up, lost, record, Sweep, msgs, strays, rq, lates, punches, downs, crashes, losses, Restored>>

\* The write is durable in d's index, and answered.
Land(d, c, v) ==
    /\ <<d, c, v>> \in wq /\ d \in up
    /\ wq' = wq \ {<<d, c, v>>}
    /\ Store(d, c, v, TRUE)
    /\ UNCHANGED <<nv, up, lost, record, Sweep, msgs, strays, rq, lates, Counters, Restored>>

\* The write is answered failed, its primary gone, while its copy may still reach d.
Fail(d, c, v) ==
    /\ <<d, c, v>> \in wq
    /\ wq' = wq \ {<<d, c, v>>}
    /\ strays' = strays \cup {<<d, c, v>>}
    /\ UNCHANGED <<ver, live, nv, up, lost, record, Sweep, msgs, rq, lates, Counters, Restored>>

LandStray(d, c, v) ==
    /\ <<d, c, v>> \in strays /\ d \in up
    /\ record = "live" \/ ~StraysRefused
    /\ strays' = strays \ {<<d, c, v>>}
    /\ Store(d, c, v, TRUE)
    /\ UNCHANGED <<nv, up, lost, record, Sweep, msgs, wq, rq, lates, Counters, Restored>>

\* Recovery or replication: up disk d takes e's newer version of c.
Sync(d, e, c) ==
    /\ d \in up /\ e \in up /\ ver[e][c] > ver[d][c]
    /\ ver' = [ver EXCEPT ![d][c] = ver[e][c]]
    /\ live' = [live EXCEPT ![d][c] = live[e][c]]
    /\ UNCHANGED <<nv, up, lost, record, Sweep, msgs, Writes, Counters, Restored>>

\* Up disk d takes a copy of e's newer version of c, which reaches its index later, whatever
\* becomes of e meanwhile.
Take(d, e, c) ==
    /\ d \in up /\ e \in up /\ ver[e][c] > ver[d][c] /\ lates < MaxLateCopies
    /\ rq' = rq \cup {<<d, c, ver[e][c], live[e][c], e>>}
    /\ lates' = lates + 1
    /\ UNCHANGED <<ver, live, nv, up, lost, record, Sweep, msgs, wq, strays, Counters, Restored>>

CopyLand(d, c, v, l, e) ==
    /\ <<d, c, v, l, e>> \in rq /\ d \in up
    /\ rq' = rq \ {<<d, c, v, l, e>>}
    /\ Store(d, c, v, l)
    /\ UNCHANGED <<nv, up, lost, record, Sweep, msgs, wq, strays, lates, Counters, Restored>>

\* Acked(d): d's store acknowledged the table listing the volume. A copy on its way from a lost
\* disk was taken before the listing that dropped it.
Acked(d) ==
    /\ AckAfterWrites => \A w \in wq : w[1] # d
    /\ AckAfterCopies => \A r \in rq : r[1] # d \/ r[5] \notin lost

\* DeleteVolume: the record says deleting, in the Txn that removes the volume's key range, and
\* the table listing the volume is acknowledged: every store acknowledged it but those marked down.
Delete ==
    /\ record = "live"
    /\ \A d \in up \ old : Acked(d)
    /\ record' = "deleting"
    /\ kept' = {}
    /\ UNCHANGED <<ver, live, nv, up, lost, Sweep, msgs, Writes, Counters, restores, old, purges>>

\* A metadata restore brings the volume back, under a new table. The nodes were stopped, so their
\* sweepers are gone, but for those of still, which stood still and hold the table of before.
Restore(still) ==
    /\ record = "deleting" \/ (Purges /\ record = "live")
    /\ restores < MaxRestores
    /\ still \subseteq up /\ still # Disks \ lost
    /\ restores' = restores + 1
    /\ old' = still
    /\ record' = IF RestoreEnds THEN "live" ELSE record
    /\ kept' = {c \in Chunks : NewestLive(c)}
    /\ swept' = {}
    /\ active' = active \cap still
    /\ pending' = [d \in Disks |-> IF d \in still THEN pending[d] ELSE {}]
    /\ UNCHANGED <<ver, live, nv, up, lost, found, msgs, Writes, Counters, purges>>

\* A disk that stood still hears the newer table, and drops the sweep it no longer lists.
Adopt(d) ==
    /\ d \in old
    /\ old' = old \ {d}
    /\ active' = active \ {d}
    /\ pending' = [pending EXCEPT ![d] = {}]
    /\ UNCHANGED <<ver, live, nv, up, lost, record, swept, found, msgs, Writes, Counters, restores, kept, purges>>

\* The node of a disk that stood still led the metadata, and names the volume from its old replica.
NameAgain ==
    /\ ~OldNamesNothing /\ old # {} /\ record = "live"
    /\ record' = "deleting"
    /\ UNCHANGED <<ver, live, nv, up, lost, Sweep, msgs, Writes, Counters, Restored>>

Down(d) ==
    /\ d \in up /\ downs < MaxDowns
    /\ up' = up \ {d}
    /\ active' = active \ {d}
    /\ pending' = [pending EXCEPT ![d] = {}]
    /\ downs' = downs + 1
    /\ old' = old \ {d}
    /\ UNCHANGED <<ver, live, nv, lost, record, swept, found, msgs, Writes, writes, punches, crashes, losses, restores, kept, purges>>

Up(d) ==
    /\ d \notin up /\ d \notin lost
    /\ up' = up \cup {d}
    /\ UNCHANGED <<ver, live, nv, lost, record, Sweep, msgs, Writes, Counters, Restored>>

\* Disk d is declared lost, or removed once recovery copied its chunks off: its copies and the
\* writes on their way to it are gone, and it counts as swept. Once the record is gone no disk
\* sweeps again, and a later loss leaves the punches' versions on the PG's other members, which
\* this model's one disk per version does not show. What a lost disk leaves of a restored chunk is
\* the epoch model's to say.
Lost(d) ==
    /\ kept = {} /\ d \notin lost /\ record # "gone" /\ Cardinality(lost) < MaxLost
    /\ lost' = lost \cup {d}
    /\ up' = up \ {d}
    /\ ver' = [ver EXCEPT ![d] = [c \in Chunks |-> 0]]
    /\ live' = [live EXCEPT ![d] = [c \in Chunks |-> FALSE]]
    /\ wq' = {w \in wq : w[1] # d}
    /\ strays' = {w \in strays : w[1] # d}
    /\ rq' = {r \in rq : r[1] # d}
    /\ IF LostResets
       THEN /\ swept' = {} /\ active' = {} /\ pending' = [e \in Disks |-> {}]
       ELSE /\ active' = active \ {d} /\ pending' = [pending EXCEPT ![d] = {}]
            /\ UNCHANGED swept
    /\ UNCHANGED <<nv, record, found, msgs, lates, Counters, Restored>>

\* A pass scans the disk's index for the volume's live chunks.
StartPass(d) ==
    /\ d \in up /\ d \notin active
    /\ d \in old \/ (record = "deleting" /\ d \notin swept)
    /\ OwnAck => Acked(d)
    /\ active' = active \cup {d}
    /\ pending' = [pending EXCEPT ![d] = {c \in Chunks : live[d][c]}]
    /\ found' = [found EXCEPT ![d] = \E c \in Chunks : live[d][c]]
    /\ UNCHANGED <<ver, live, nv, up, lost, record, swept, msgs, Writes, Counters, Restored>>

Punch(d, c) ==
    /\ d \in active /\ c \in pending[d] /\ punches < MaxPunches
    /\ pending' = [pending EXCEPT ![d] = @ \ {c}]
    /\ punches' = punches + 1
    /\ IF PunchOrdered
       THEN /\ msgs' = msgs \cup {c}
            /\ UNCHANGED <<ver, live, nv>>
       ELSE /\ ver' = [ver EXCEPT ![d][c] = 0]
            /\ live' = [live EXCEPT ![d][c] = FALSE]
            /\ UNCHANGED <<nv, msgs>>
    /\ UNCHANGED <<up, lost, record, swept, active, found, Writes, writes, downs, crashes, losses, Restored>>

\* Disk p may order punches as a primary.
Orders(p) == p \in up /\ (SessionsFirst => p \notin old)

\* The primary, on up disk p, refuses a punch of a volume its table does not list.
Refuse(p, c) ==
    /\ c \in msgs /\ p \in up \ old /\ SweepListed /\ record # "deleting"
    /\ msgs' = msgs \ {c}
    /\ UNCHANGED <<ver, live, nv, up, lost, record, Sweep, Writes, Counters, Restored>>

\* The primary, on up disk p, orders the punch above every version of c.
Arrive(p, c) ==
    /\ c \in msgs /\ Orders(p) /\ (SweepListed => record # "live" \/ p \in old)
    /\ msgs' = msgs \ {c}
    /\ ver' = [ver EXCEPT ![p][c] = nv + 1]
    /\ live' = [live EXCEPT ![p][c] = FALSE]
    /\ nv' = nv + 1
    /\ UNCHANGED <<up, lost, record, Sweep, Writes, Counters, Restored>>

\* The purger sends a punch, before the restore or, on a node that stood still through it, until that
\* node hears the newer table.
Purge(c) ==
    /\ Purges /\ (restores = 0 \/ old # {}) /\ record = "live"
    /\ c \notin purges /\ punches < MaxPunches
    /\ purges' = purges \cup {c}
    /\ punches' = punches + 1
    /\ UNCHANGED <<ver, live, nv, up, lost, record, Sweep, msgs, Writes, writes, downs, crashes, losses, restores, old, kept>>

\* The primary, on up disk p, takes the purger's punch: it orders it, or refuses that of a group its
\* table says a restore dropped.
PurgeArrive(p, c) ==
    /\ c \in purges /\ Orders(p)
    /\ purges' = purges \ {c}
    /\ IF restores > 0 /\ DroppedRefused /\ p \notin old
       THEN UNCHANGED <<ver, live, nv>>
       ELSE /\ ver' = [ver EXCEPT ![p][c] = nv + 1]
            /\ live' = [live EXCEPT ![p][c] = FALSE]
            /\ nv' = nv + 1
    /\ UNCHANGED <<up, lost, record, Sweep, msgs, Writes, Counters, restores, old, kept>>

\* The primary fails with the punch unordered.
Lose(c) ==
    /\ c \in msgs /\ losses < MaxLosses
    /\ msgs' = msgs \ {c}
    /\ losses' = losses + 1
    /\ UNCHANGED <<ver, live, nv, up, lost, record, Sweep, Writes, writes, punches, downs, crashes, Restored>>

Crash(d) ==
    /\ d \in active /\ crashes < MaxCrashes
    /\ active' = active \ {d}
    /\ pending' = [pending EXCEPT ![d] = {}]
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<ver, live, nv, up, lost, record, swept, found, msgs, Writes, writes, punches, downs, losses, Restored>>

\* A pass that punched what it found ends; one that found nothing reports the disk swept.
EndPass(d) ==
    /\ d \in active /\ pending[d] = {}
    /\ active' = active \ {d}
    /\ swept' = IF d \notin old /\ (~found[d] \/ ~EmptyPass) THEN swept \cup {d} ELSE swept
    /\ UNCHANGED <<ver, live, nv, up, lost, record, pending, found, msgs, Writes, Counters, Restored>>

Gone ==
    /\ record = "deleting"
    /\ IF EveryDisk THEN swept \cup lost = Disks ELSE up \subseteq swept
    /\ record' = "gone"
    /\ UNCHANGED <<ver, live, nv, up, lost, Sweep, msgs, Writes, Counters, Restored>>

Next ==
    \/ Delete \/ Gone \/ NameAgain
    \/ \E still \in SUBSET up : Restore(still)
    \/ \E d \in Disks : Down(d) \/ Up(d) \/ Lost(d) \/ StartPass(d) \/ Crash(d) \/ EndPass(d) \/ Adopt(d)
    \/ \E d \in Disks, c \in Chunks : Write(d, c) \/ Punch(d, c) \/ Arrive(d, c) \/ Refuse(d, c)
    \/ \E w \in wq : Land(w[1], w[2], w[3]) \/ Fail(w[1], w[2], w[3])
    \/ \E w \in strays : LandStray(w[1], w[2], w[3])
    \/ \E c \in Chunks : Lose(c) \/ Purge(c)
    \/ \E d \in Disks, c \in Chunks : PurgeArrive(d, c)
    \/ \E d, e \in Disks, c \in Chunks : Sync(d, e, c) \/ Take(d, e, c)
    \/ \E r \in rq : CopyLand(r[1], r[2], r[3], r[4], r[5])

Spec == Init /\ [][Next]_vars

DiskSymmetry == Permutations(Disks)

TypeOK ==
    /\ record \in {"live", "deleting", "gone"}
    /\ swept \subseteq Disks /\ active \subseteq up /\ msgs \subseteq Chunks
    /\ lost \subseteq Disks /\ up \cap lost = {}
    /\ \A d \in Disks : pending[d] \subseteq Chunks
    /\ old \subseteq up /\ kept \subseteq Chunks /\ purges \subseteq Chunks

\* Once the record is gone, no chunk of the volume holds data in its newest version, so no
\* recovery brings one back and every older copy is one recovery replaces.
NoChunkOfDeletedVolume == record = "gone" => \A c \in Chunks : ~NewestLive(c)

\* A chunk that held data when a restore brought its volume back holds data until the volume is
\* deleted again.
RestoredKept == \A c \in kept : NewestLive(c)
=============================================================================
