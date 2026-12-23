------------------------------ MODULE checkpoint ------------------------------
\* What a metadata replica may claim of its checkpoints (docs/design/metastore-sharding.md, "Shards on
\* a disk's chunk store"): how far it compacts its Raft log, and when it acknowledges a snapshot, while
\* checkpoints fail on a full disk and the process crashes.
\*
\* One replica, on one disk. Its state is a memtable, an older memtable a flush froze, and the runs the
\* disk's manifests name. A due checkpoint freezes the memtable, unless a failed one left one frozen,
\* and writes the frozen one alone. A step checkpoint names the same runs again with the log as it is
\* now. A restart loads the newest manifest a segment header names, which may be older than the newest
\* durable one, and reads the entries after it from the log. A snapshot is no part of the log: it goes
\* to the memtable, and the log keeps only its index, which a restart on older runs drops.
\*
\* An index stands for the state up to it. The leader is given: it appends committed entries, or sends
\* a snapshot of a later index. An entry is acknowledged in the step that appends it, as its round is
\* durable first. A round that fails for room appends nothing, and the replica starts again in place: the
\* state stays, and Raft applies the log again from its base. Elections and what the group does without
\* this replica are the voters model's.
\*
\* Taken as one step, though the code takes several, and why that is safe:
\* - Step: no other checkpoint runs beside it, so no manifest and no compaction comes between its
\*   begin and its end; a snapshot acknowledged in between only raises the log's base.
\* - AckSnap: the round that ends a snapshot goes to a segment whose header names the newest manifest,
\*   so it is durable only with that name.
\* - TakeLate: of the replies on their way when a checkpoint fails, only the replica's word that it has
\*   nothing more to write matters: it ends its part. One that carries a run is of a memtable the next
\*   flush writes too, and the disk refuses the second as malformed.
\* - Restart: a crash while it replays changes nothing on the disk. Raft restarts at the index the runs
\*   hold, though a memtable marked while Raft caught up (InPlace) records a lower one: in between it
\*   only applies again what the state holds.
\* - Frees: the disk's log uses a block again at the first moment it may, once no restart needs the
\*   entries in it, so Replayed leaves those entries out and no variable keeps what is freed.

EXTENDS Integers, FiniteSets

CONSTANTS
    MaxIndex,           \* the last index of the group's log
    MaxFails,           \* checkpoints that fail for room
    MaxCrashes

CONSTANTS
    MarkOfFrozen,       \* the log compacts to the mark of the memtable written, not to the newest applied index
    SnapOfFrozen,       \* a checkpoint saves a snapshot only if the memtable it writes was frozen after it
    ForgetsMark,        \* a replica started again in place forgets the index a checkpoint was to compact to
    OwnNumbers,         \* each checkpoint has a number of its own, not the durable LSN it begins at
    FreedByNamed        \* the log's blocks are freed by the manifest a restart loads, not by the newest durable one

NoMem == [mark |-> 0, cut |-> 0, snap |-> 0]
NoFlush == [on |-> FALSE, from |-> 0, mark |-> 0, snap |-> FALSE]
Max(a, b) == IF a >= b THEN a ELSE b

VARIABLES
    applied,    \* the index the state holds, in runs and memtables
    raft,       \* the index Raft applied, below the state's while it applies the log again
    last,       \* the last index of the log
    base,       \* the index the log compacted to: it keeps the entries after it
    disk,       \* the entries written to the disk's log
    commit,     \* the commit index the log's last round recorded; a restart that drops a snapshot's round
                \* drops the one in it too, so an acknowledged snapshot does not move it
    frozen,     \* the frozen memtable: the index it holds up to, the one the log compacts to once it is
                \* durable, 0 for none, and the snapshot it holds, 0 for none
    flush,      \* the due checkpoint running: the log's base at its begin, the index to compact to once
                \* it ends, 0 for none, and whether it saves the snapshot
    newest,     \* the newest durable manifest: the index its runs hold up to, and the log's base in it
    named,      \* the newest manifest a segment header names, which a restart loads
    snap,       \* the snapshot restored and not acknowledged, 0 for none
    saved,      \* a durable manifest is taken to hold snap
    acked,      \* the highest index acknowledged to the leader
    refused,    \* the replica did not start, its log having a gap, or stopped, and is no voter any more
    whole,      \* the index that a run written whole for a failed checkpoint holds, 0 for none: no manifest
                \* names it yet
    late,       \* the replica's word that it wrote all it has, for a checkpoint that failed, is on its way,
                \* and nothing is durable since that one began, so one begun now begins at the same LSN
    fails, crashes

vars == <<applied, raft, last, base, disk, commit, frozen, flush, newest, named, snap, saved, acked, refused, whole, late, fails, crashes>>

Init ==
    /\ applied = 0 /\ raft = 0 /\ last = 0 /\ base = 0 /\ disk = {} /\ commit = 0
    /\ frozen = NoMem /\ flush = NoFlush
    /\ newest = [mark |-> 0, from |-> 0] /\ named = newest
    /\ snap = 0 /\ saved = FALSE
    /\ acked = 0 /\ refused = FALSE
    /\ whole = 0 /\ late = FALSE
    /\ fails = 0 /\ crashes = 0

-----------------------------------------------------------------------------
\* What a restart from the disk as it is now finds.

\* The entries up to it lie in blocks that may be used again.
Freed == IF FreedByNamed THEN named.from ELSE newest.from
Replayed == {i \in disk : i > named.from /\ i > named.mark /\ i > Freed}
\* The last index held with none missing before it.
Holds == CHOOSE n \in named.mark..MaxIndex :
            /\ \A i \in named.mark + 1..n : i \in Replayed
            /\ n + 1 \notin Replayed
Refuses == commit > Holds \/ \E i \in Replayed : i > Holds

-----------------------------------------------------------------------------
\* A round is durable: a checkpoint begun after it begins at another LSN than one that failed before.
Landed == late' = (late /\ flush.on)

\* Raft's side: one round at a time, so nothing is appended while a snapshot waits for its checkpoint.

Append ==
    /\ snap = 0 /\ last < MaxIndex
    /\ last' = last + 1
    /\ disk' = disk \cup {last + 1}
    /\ commit' = Max(commit, raft)
    /\ acked' = last + 1
    /\ Landed
    /\ UNCHANGED <<raft, applied, base, frozen, flush, newest, named, snap, saved, refused, whole, fails, crashes>>

\* What the state holds already, Raft applies again without changing it.
Apply ==
    /\ snap = 0 /\ raft < last
    /\ raft' = raft + 1
    /\ applied' = Max(applied, raft + 1)
    /\ UNCHANGED <<last, base, disk, commit, frozen, flush, newest, named, snap, saved, acked, refused, whole, late, fails, crashes>>

\* The snapshot's round is durable, and the state restores it into the memtable.
Install ==
    /\ snap = 0
    /\ \E s \in last + 1..MaxIndex : snap' = s /\ applied' = s /\ raft' = s
    /\ saved' = FALSE
    /\ Landed
    /\ UNCHANGED <<last, base, disk, commit, frozen, flush, newest, named, acked, refused, whole, fails, crashes>>

AckSnap ==
    /\ snap # 0 /\ saved
    /\ named' = newest
    /\ last' = snap /\ base' = snap
    /\ acked' = snap
    /\ snap' = 0 /\ saved' = FALSE
    /\ Landed
    /\ UNCHANGED <<raft, applied, disk, commit, frozen, flush, newest, refused, whole, fails, crashes>>

\* A round fails for room, and the replica starts again in place, a checkpoint running or not. Not once the
\* state restored a snapshot.
InPlace ==
    /\ snap = 0
    /\ raft' = base
    /\ IF ForgetsMark THEN frozen' = [frozen EXCEPT !.cut = 0] /\ flush' = [flush EXCEPT !.mark = 0]
                      ELSE UNCHANGED <<frozen, flush>>
    /\ UNCHANGED <<applied, last, base, disk, commit, newest, named, snap, saved, acked, refused, whole, late, fails, crashes>>

-----------------------------------------------------------------------------
\* The disk's side: checkpoints, one at a time.

\* A memtable that holds a snapshot has no index to compact to: the log's base moves once it is
\* acknowledged.
Begin ==
    /\ ~flush.on
    /\ LET now == IF snap # 0 THEN 0 ELSE raft
           f == IF frozen # NoMem THEN frozen ELSE [mark |-> applied, cut |-> now, snap |-> snap]
       IN /\ applied > 0
          /\ frozen' = f
          /\ flush' = [on |-> TRUE, from |-> base,
                       mark |-> IF MarkOfFrozen THEN f.cut ELSE now,
                       snap |-> snap # 0 /\ ~saved /\ (SnapOfFrozen => f.snap = snap)]
    /\ UNCHANGED <<raft, applied, last, base, disk, commit, newest, named, snap, saved, acked, refused, whole, late, fails, crashes>>

End ==
    /\ flush.on
    /\ newest' = [mark |-> frozen.mark, from |-> flush.from]
    /\ base' = Max(base, flush.mark)
    /\ saved' = (saved \/ flush.snap)
    /\ frozen' = NoMem /\ flush' = NoFlush
    /\ whole' = 0 /\ late' = FALSE
    /\ UNCHANGED <<raft, applied, last, disk, commit, named, snap, acked, refused, fails, crashes>>

\* The flush has nothing to write: a run written whole before, or the newest manifest, holds it all.
Idle == frozen.mark \in {whole, newest.mark}

\* The disk has no room. The memtable stays frozen, or, its run written whole, joins the runs the next
\* manifest names, which holds a newer memtable too.
Fail ==
    /\ flush.on /\ fails < MaxFails
    /\ fails' = fails + 1
    /\ flush' = NoFlush
    /\ \/ /\ Idle
          /\ frozen' = NoMem /\ whole' = whole
          /\ late' \in {late, TRUE}
       \/ /\ ~Idle
          /\ frozen' = frozen /\ whole' = whole /\ late' = late
       \/ /\ ~Idle
          /\ frozen' = NoMem /\ whole' = frozen.mark /\ late' = FALSE
    /\ UNCHANGED <<raft, applied, last, base, disk, commit, newest, named, snap, saved, acked, refused, crashes>>

\* The replica's word for a checkpoint that failed arrives. Under the running one's number it ends the
\* replica's part of that one, whose manifest then names the runs the one before named. The replica
\* takes it for its own flush's, or, with something left to write, stops.
TakeLate ==
    /\ late /\ late' = FALSE
    /\ IF OwnNumbers \/ ~flush.on
       THEN UNCHANGED <<base, frozen, flush, newest, saved, refused>>
       ELSE /\ newest' = [newest EXCEPT !.from = flush.from]
            /\ frozen' = NoMem /\ flush' = NoFlush
            /\ refused' = ~Idle
            /\ base' = IF Idle THEN Max(base, flush.mark) ELSE base
            /\ saved' = (saved \/ (Idle /\ flush.snap))
    /\ UNCHANGED <<raft, applied, last, disk, commit, named, snap, acked, whole, fails, crashes>>

Step ==
    /\ ~flush.on
    /\ newest' = [newest EXCEPT !.from = base]
    /\ UNCHANGED <<raft, applied, last, base, disk, commit, frozen, flush, named, snap, saved, acked, refused, whole, late, fails, crashes>>

\* A segment is opened, and its header names the newest manifest.
Name ==
    /\ named' = newest
    /\ Landed
    /\ UNCHANGED <<raft, applied, last, base, disk, commit, frozen, flush, newest, snap, saved, acked, refused, whole, fails, crashes>>

-----------------------------------------------------------------------------

Restart ==
    /\ crashes < MaxCrashes
    /\ crashes' = crashes + 1
    /\ frozen' = NoMem /\ flush' = NoFlush /\ snap' = 0 /\ saved' = FALSE
    /\ newest' = named
    /\ applied' = named.mark /\ raft' = named.mark /\ base' = named.mark
    /\ last' = Holds
    /\ disk' = {i \in disk : i <= Holds}
    /\ refused' = Refuses
    /\ whole' = 0 /\ late' = FALSE
    /\ UNCHANGED <<commit, named, acked, fails>>

Next ==
    /\ ~refused
    /\ \/ Append \/ Apply \/ Install \/ AckSnap \/ InPlace
       \/ Begin \/ End \/ Fail \/ TakeLate \/ Step \/ Name
       \/ Restart

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Properties.

Index == 0..MaxIndex
TypeOK ==
    /\ applied \in Index /\ raft \in Index /\ last \in Index /\ base \in Index /\ commit \in Index /\ acked \in Index
    /\ disk \subseteq 1..MaxIndex
    /\ frozen \in [mark : Index, cut : Index, snap : Index]
    /\ flush \in [on : BOOLEAN, from : Index, mark : Index, snap : BOOLEAN]
    /\ newest \in [mark : Index, from : Index] /\ named \in [mark : Index, from : Index]
    /\ snap \in Index /\ saved \in BOOLEAN /\ refused \in BOOLEAN
    /\ whole \in Index /\ late \in BOOLEAN
    /\ fails \in 0..MaxFails /\ crashes \in 0..MaxCrashes

\* 1. A crash now loses nothing the replica acknowledged: the leader counted it toward a commit.
HoldsAcked == ~refused => Holds >= acked

\* 2. A replica that lost something it acknowledged refuses to run: as a voter it would help elect a
\* leader without entries it committed.
RunsWhole == ~refused => (Holds >= acked \/ Refuses)

\* 3. A full disk and a crash alone never cost the group a voter.
NeverRefuses == ~refused

\* 4. The log keeps every entry Raft has yet to apply, again or for the first time: it panics on one gone.
KeepsUnapplied == base <= raft
=============================================================================
