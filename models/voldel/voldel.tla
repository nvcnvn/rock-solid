------------------------------- MODULE voldel -------------------------------
\* Volume deletion (docs/design/freeing-space.md): the chunks of one filesystem volume on the
\* disks of its pool, the volume's record going from live to deleting to gone, and each disk's
\* sweep of its chunk index for the volume, with disks that go down and come back, sweepers that
\* crash mid-pass and punches lost on the way to their primary.
\*
\* A chunk's copies are versions: the primary orders each write and punch above every version of
\* the chunk, and recovery copies a newer version from one disk to another (Sync), so the newest
\* version of a chunk is what every disk converges to. Placement groups, peering and the term
\* fence are taken as given (the epoch and purge models check them); a write lands on one up disk
\* and reaches the others by Sync. Each rule the design states is a BOOLEAN constant: the ci
\* configurations set every rule TRUE, and each negative configuration changes one.

EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    Disks,          \* the disks of the volume's pool
    Chunks,         \* the volume's chunk IDs
    MaxWrites, MaxPunches, MaxDowns, MaxCrashes, MaxLosses

CONSTANTS
    WritersStopped, \* no write of the volume's chunks once its record says deleting
    PunchOrdered,   \* a sweep punches through the primary, never deletes its own copy
    EmptyPass,      \* a disk reports swept only after a pass that found no live chunk
    EveryDisk       \* the record goes only once every disk of the pool reported, down ones too

VARIABLES
    ver, live,      \* per disk and chunk: the version held (0 none) and whether it holds data
    nv,             \* the newest version any primary ordered
    up,             \* the disks that are up
    record,         \* the volume's record: "live", "deleting" or "gone"
    swept,          \* the disks whose report the record holds
    active,         \* the disks whose sweeper is in a pass
    pending,        \* per disk, the chunks its pass found and has not punched yet
    found,          \* per disk, whether its pass found any chunk
    msgs,           \* punches on their way to a primary
    writes, punches, downs, crashes, losses

vars == <<ver, live, nv, up, record, swept, active, pending, found, msgs, writes, punches, downs, crashes, losses>>

Init ==
    /\ ver = [d \in Disks |-> [c \in Chunks |-> 0]]
    /\ live = [d \in Disks |-> [c \in Chunks |-> FALSE]]
    /\ nv = 0
    /\ up = Disks
    /\ record = "live"
    /\ swept = {}
    /\ active = {}
    /\ pending = [d \in Disks |-> {}]
    /\ found = [d \in Disks |-> FALSE]
    /\ msgs = {}
    /\ writes = 0 /\ punches = 0 /\ downs = 0 /\ crashes = 0 /\ losses = 0

Counters == <<writes, punches, downs, crashes, losses>>

\* A primary orders a version of c above every other and stores it on up disk d.
Order(d, c, data) ==
    /\ ver' = [ver EXCEPT ![d][c] = nv + 1]
    /\ live' = [live EXCEPT ![d][c] = data]
    /\ nv' = nv + 1

Write(d, c) ==
    /\ record = "live" \/ (~WritersStopped /\ record = "deleting")
    /\ d \in up /\ writes < MaxWrites
    /\ Order(d, c, TRUE)
    /\ writes' = writes + 1
    /\ UNCHANGED <<up, record, swept, active, pending, found, msgs, punches, downs, crashes, losses>>

\* Recovery or replication: up disk d takes e's newer version of c.
Sync(d, e, c) ==
    /\ d \in up /\ e \in up /\ ver[e][c] > ver[d][c]
    /\ ver' = [ver EXCEPT ![d][c] = ver[e][c]]
    /\ live' = [live EXCEPT ![d][c] = live[e][c]]
    /\ UNCHANGED <<nv, up, record, swept, active, pending, found, msgs, writes, punches, downs, crashes, losses>>

\* DeleteVolume: the record says deleting, in the Txn that removes the volume's key range.
Delete ==
    /\ record = "live"
    /\ record' = "deleting"
    /\ UNCHANGED <<ver, live, nv, up, swept, active, pending, found, msgs, Counters>>

Down(d) ==
    /\ d \in up /\ downs < MaxDowns
    /\ up' = up \ {d}
    /\ active' = active \ {d}
    /\ pending' = [pending EXCEPT ![d] = {}]
    /\ downs' = downs + 1
    /\ UNCHANGED <<ver, live, nv, record, swept, found, msgs, writes, punches, crashes, losses>>

Up(d) ==
    /\ d \notin up
    /\ up' = up \cup {d}
    /\ UNCHANGED <<ver, live, nv, record, swept, active, pending, found, msgs, Counters>>

\* A pass scans the disk's index for the volume's live chunks.
StartPass(d) ==
    /\ record = "deleting" /\ d \in up /\ d \notin active /\ d \notin swept
    /\ active' = active \cup {d}
    /\ pending' = [pending EXCEPT ![d] = {c \in Chunks : live[d][c]}]
    /\ found' = [found EXCEPT ![d] = \E c \in Chunks : live[d][c]]
    /\ UNCHANGED <<ver, live, nv, up, record, swept, msgs, Counters>>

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
    /\ UNCHANGED <<up, record, swept, active, found, writes, downs, crashes, losses>>

\* The primary, on up disk p, orders the punch.
Arrive(p, c) ==
    /\ c \in msgs /\ p \in up
    /\ msgs' = msgs \ {c}
    /\ Order(p, c, FALSE)
    /\ UNCHANGED <<up, record, swept, active, pending, found, Counters>>

\* The primary fails with the punch unordered.
Lose(c) ==
    /\ c \in msgs /\ losses < MaxLosses
    /\ msgs' = msgs \ {c}
    /\ losses' = losses + 1
    /\ UNCHANGED <<ver, live, nv, up, record, swept, active, pending, found, writes, punches, downs, crashes>>

Crash(d) ==
    /\ d \in active /\ crashes < MaxCrashes
    /\ active' = active \ {d}
    /\ pending' = [pending EXCEPT ![d] = {}]
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<ver, live, nv, up, record, swept, found, msgs, writes, punches, downs, losses>>

\* A pass that punched what it found ends; one that found nothing reports the disk swept.
EndPass(d) ==
    /\ d \in active /\ pending[d] = {}
    /\ active' = active \ {d}
    /\ swept' = IF ~found[d] \/ ~EmptyPass THEN swept \cup {d} ELSE swept
    /\ UNCHANGED <<ver, live, nv, up, record, pending, found, msgs, Counters>>

Gone ==
    /\ record = "deleting"
    /\ IF EveryDisk THEN swept = Disks ELSE up \subseteq swept
    /\ record' = "gone"
    /\ UNCHANGED <<ver, live, nv, up, swept, active, pending, found, msgs, Counters>>

Next ==
    \/ Delete \/ Gone
    \/ \E d \in Disks : Down(d) \/ Up(d) \/ StartPass(d) \/ Crash(d) \/ EndPass(d)
    \/ \E d \in Disks, c \in Chunks : Write(d, c) \/ Punch(d, c) \/ Arrive(d, c)
    \/ \E c \in Chunks : Lose(c)
    \/ \E d, e \in Disks, c \in Chunks : Sync(d, e, c)

Spec == Init /\ [][Next]_vars

DiskSymmetry == Permutations(Disks)

TypeOK ==
    /\ record \in {"live", "deleting", "gone"}
    /\ swept \subseteq Disks /\ active \subseteq up /\ msgs \subseteq Chunks
    /\ \A d \in Disks : pending[d] \subseteq Chunks

\* The newest version of c on any disk, and whether it holds data.
Newest(c) == CHOOSE d \in Disks : \A e \in Disks : ver[d][c] >= ver[e][c]
NewestLive(c) == live[Newest(c)][c]

\* Once the record is gone, no chunk of the volume holds data in its newest version, so no
\* recovery brings one back and every older copy is one recovery replaces.
NoChunkOfDeletedVolume == record = "gone" => \A c \in Chunks : ~NewestLive(c)

\* Nor does any write still to come make one.
StaysGone == [][record = "gone" => \A c \in Chunks : ~NewestLive(c)']_vars
=============================================================================
