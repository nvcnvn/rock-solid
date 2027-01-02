------------------------------ MODULE snapshot ------------------------------
\* The cut of a volume's snapshot (docs/design/snapshots.md, "Taking a snapshot"): at which moment the
\* chunk writes and metadata Txns of a volume fall into a snapshot, while mounts go on writing, primaries
\* fail over, a mount or an old primary stands still, and the control plane gives a snapshot up. What a
\* chunk then keeps, shares and frees is share.tla's.
\*
\* An op is one chunk write, one punch or one metadata Txn. Each knows the ops that were answered before it was
\* sent, by any mount: a program may have learned of them over its own network, so a snapshot that holds an op must
\* hold all of those. A purge's punch is an op sent after its unlink was answered, so the same rule
\* says that a snapshot which still shows a file holds its bytes.
\*
\* Each chunk stands for a placement group. Its primary orders ops and stamps them with the epoch of the
\* session table it holds. Mark is the placement table naming a new primary: the old one may not have
\* heard, so it orders and answers on until Activate, when its group's members have moved on. Then each op
\* it ordered and did not answer is kept by peering, so in the chunk though nobody was told, or dropped and
\* sent again (the epoch model's to check). Fail is a group that peers again under the same primary.
\*
\* Taken as one step, and why that is safe:
\* - A metadata Txn is sent and answered at once: the volume's keys are one Raft group's, which orders it
\*   against the marker.
\* - The control plane's leader changes: its state is the table and the record, both replicated, but for acks, which a
\*   new leader hears again, and a marker on its way, which outlives it here (marker).
\* - Order and the stamp: one loop turn of the store.

EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    Chunks, MaxOps,
    MaxSnaps,       \* how many snapshots are begun, those given up included
    MaxMarks        \* how often a primary is replaced

CONSTANTS
    Held,           \* a primary orders no op of the volume while its table says held
    StoreStamps,    \* the primary stamps an op when it orders it, not the mount when it sends it
    EveryPrimary,   \* a group counts as held only by the word of its active primary, never by a down mark
    Drained,        \* a primary says held only once every op it ordered itself is answered
    SessionsFirst,  \* a new primary holds a session table at least as new as the placement table naming it
    DecidedFirst,   \* writes go on only once the record says taken or failed, which no marker then changes
    GiveUpChecked,  \* a give-up is checked on the record, so it changes none that is decided
    MarkerNamed     \* a marker names its snapshot, so a late one decides no later snapshot

VARIABLES
    ops,            \* the ops in the order they were sent: [c, st, stamp, before], c 0 for a Txn
    tabs,           \* the session tables so far: [held, epoch]
    prim,           \* per chunk, the table its active primary holds
    next,           \* per chunk, the table a named and not yet active primary holds, 0 for none
    mount,          \* the table the mounts hold, read only where StoreStamps is FALSE
    n,              \* the newest snapshot begun
    rec,            \* per snapshot, its record: "taking", "taken" or "failed"
    acks,           \* the chunks whose primary said held to the snapshot at hand
    marker,         \* the snapshots a marker Txn is on its way for
    must,           \* per snapshot, the ops answered when it was asked for
    then,           \* per snapshot, what it held when it was taken
    marks

vars == <<ops, tabs, prim, next, mount, n, rec, acks, marker, must, then, marks>>

Init ==
    /\ ops = <<>>
    /\ tabs = <<[held |-> FALSE, epoch |-> 0]>>
    /\ prim = [c \in Chunks |-> 1]
    /\ next = [c \in Chunks |-> 0]
    /\ mount = 1 /\ n = 0
    /\ rec = <<>> /\ must = <<>> /\ then = <<>>
    /\ acks = {} /\ marker = {} /\ marks = 0

Cur == tabs[Len(tabs)]
Answered == {i \in DOMAIN ops : ops[i].st = "answered"}
\* The ops whose effect is there: a kept one before its sender hears.
Done == {i \in DOMAIN ops : ops[i].st \in {"answered", "kept"}}
Open(c) == {i \in DOMAIN ops : ops[i].c = c /\ ops[i].st = "ordered"}
Taken == {s \in DOMAIN rec : rec[s] = "taken"}
Max(S) == CHOOSE x \in S \cup {0} : \A y \in S : x >= y

\* What snapshot s holds: an op stamped before it.
In(s) == {i \in Done : ops[i].stamp < s}

Send(c) ==
    /\ Len(ops) < MaxOps
    /\ ops' = Append(ops, [c |-> c, st |-> "sent", stamp |-> tabs[mount].epoch, before |-> Answered])
    /\ UNCHANGED <<tabs, prim, next, mount, n, rec, acks, marker, must, then, marks>>

\* A metadata Txn, which the shard applies before or after the marker.
Txn ==
    /\ Len(ops) < MaxOps
    /\ ops' = Append(ops, [c |-> 0, st |-> "answered", stamp |-> Max(Taken), before |-> Answered])
    /\ UNCHANGED <<tabs, prim, next, mount, n, rec, acks, marker, must, then, marks>>

Order(i) ==
    LET c == ops[i].c
        t == tabs[prim[c]]
    IN /\ ops[i].st = "sent"
       /\ Held => ~t.held
       /\ ops' = [ops EXCEPT ![i].st = "ordered", ![i].stamp = IF StoreStamps THEN t.epoch ELSE @]
       /\ UNCHANGED <<tabs, prim, next, mount, n, rec, acks, marker, must, then, marks>>

Answer(i) ==
    /\ ops[i].st \in {"ordered", "kept"}
    /\ ops' = [ops EXCEPT ![i].st = "answered"]
    /\ UNCHANGED <<tabs, prim, next, mount, n, rec, acks, marker, must, then, marks>>

\* The control plane marks c's primary down and names another, which has the table it sent before.
Mark(c) ==
    /\ next[c] = 0 /\ marks < MaxMarks
    /\ \E t \in (IF SessionsFirst THEN {Len(tabs)} ELSE 1..Len(tabs)) : next' = [next EXCEPT ![c] = t]
    /\ marks' = marks + 1
    /\ UNCHANGED <<ops, tabs, prim, mount, n, rec, acks, marker, must, then>>

Fail(c) ==
    /\ next[c] = 0 /\ marks < MaxMarks /\ Open(c) # {}
    /\ next' = [next EXCEPT ![c] = prim[c]]
    /\ marks' = marks + 1
    /\ UNCHANGED <<ops, tabs, prim, mount, n, rec, acks, marker, must, then>>

Activate(c) ==
    /\ next[c] # 0
    /\ prim' = [prim EXCEPT ![c] = next[c]]
    /\ next' = [next EXCEPT ![c] = 0]
    /\ \E drop \in SUBSET Open(c) :
        ops' = [i \in DOMAIN ops |-> IF i \in drop THEN [ops[i] EXCEPT !.st = "sent"]
                                      ELSE IF i \in Open(c) THEN [ops[i] EXCEPT !.st = "kept"] ELSE ops[i]]
    /\ UNCHANGED <<tabs, mount, n, rec, acks, marker, must, then, marks>>

Adopt(c) ==
    \/ /\ prim[c] < Len(tabs)
       /\ \E t \in (prim[c] + 1)..Len(tabs) : prim' = [prim EXCEPT ![c] = t]
       /\ UNCHANGED <<ops, tabs, next, mount, n, rec, acks, marker, must, then, marks>>
    \/ /\ next[c] # 0 /\ next[c] < Len(tabs)
       /\ \E t \in (next[c] + 1)..Len(tabs) : next' = [next EXCEPT ![c] = t]
       /\ UNCHANGED <<ops, tabs, prim, mount, n, rec, acks, marker, must, then, marks>>

MountAdopts ==
    /\ ~StoreStamps /\ mount < Len(tabs)
    /\ mount' = Len(tabs)
    /\ UNCHANGED <<ops, tabs, prim, next, n, rec, acks, marker, must, then, marks>>

\* The record says taking, and the session table says held.
Begin ==
    /\ ~Cur.held /\ n < MaxSnaps
    /\ n' = n + 1
    /\ rec' = Append(rec, "taking")
    /\ must' = Append(must, Answered)
    /\ then' = Append(then, {})
    /\ tabs' = Append(tabs, [Cur EXCEPT !.held = TRUE])
    /\ acks' = {}
    /\ UNCHANGED <<ops, prim, next, mount, marker, marks>>

SayHeld(c) ==
    /\ Cur.held /\ c \notin acks
    /\ \/ next[c] = 0 /\ prim[c] = Len(tabs) /\ (Drained => Open(c) = {})
       \/ ~EveryPrimary /\ next[c] # 0
    /\ acks' = acks \cup {c}
    /\ UNCHANGED <<ops, tabs, prim, next, mount, n, rec, marker, must, then, marks>>

SendMarker ==
    /\ Cur.held /\ acks = Chunks /\ n \notin marker /\ rec[n] = "taking"
    /\ marker' = marker \cup {n}
    /\ UNCHANGED <<ops, tabs, prim, next, mount, n, rec, acks, must, then, marks>>

\* The shard applies the marker, checked on the record: taken, or nothing once it says failed.
ApplyMarker(m) ==
    LET s == IF MarkerNamed THEN m ELSE n
    IN /\ m \in marker
       /\ marker' = marker \ {m}
       /\ IF rec[s] = "taking"
          THEN /\ rec' = [rec EXCEPT ![s] = "taken"]
               /\ then' = [then EXCEPT ![s] = In(s)]
          ELSE UNCHANGED <<rec, then>>
       /\ UNCHANGED <<ops, tabs, prim, next, mount, n, acks, must, marks>>

\* The control plane gives the snapshot up, a Txn of the same record.
GiveUp ==
    /\ n > 0 /\ rec[n] # "failed"
    /\ GiveUpChecked => rec[n] = "taking"
    /\ rec' = [rec EXCEPT ![n] = "failed"]
    /\ UNCHANGED <<ops, tabs, prim, next, mount, n, acks, marker, must, then, marks>>

Release ==
    /\ Cur.held
    /\ DecidedFirst => rec[n] # "taking"
    /\ tabs' = Append(tabs, [held |-> FALSE, epoch |-> Max(Taken)])
    /\ UNCHANGED <<ops, prim, next, mount, n, rec, acks, marker, must, then, marks>>

Next ==
    \/ Txn \/ Begin \/ SendMarker \/ GiveUp \/ Release \/ MountAdopts
    \/ \E m \in marker : ApplyMarker(m)
    \/ \E c \in Chunks : Send(c) \/ Mark(c) \/ Fail(c) \/ Activate(c) \/ Adopt(c) \/ SayHeld(c)
    \/ \E i \in DOMAIN ops : Order(i) \/ Answer(i)

Spec == Init /\ [][Next]_vars

ChunkSymmetry == Permutations(Chunks)

TypeOK ==
    /\ \A i \in DOMAIN ops : ops[i].c \in Chunks \cup {0} /\ ops[i].st \in {"sent", "ordered", "kept", "answered"}
    /\ \A c \in Chunks : prim[c] \in DOMAIN tabs /\ next[c] \in DOMAIN tabs \cup {0}
    /\ \A s \in DOMAIN rec : rec[s] \in {"taking", "taken", "failed"}
    /\ acks \subseteq Chunks /\ Len(rec) = n

\* A snapshot holds no effect without its cause: with an op, every op answered before it was sent.
CutIsOneMoment == \A s \in Taken : \A i \in In(s) : ops[i].before \subseteq In(s)

\* A snapshot holds every op answered before it was asked for, so what an fsync before it covered.
HoldsWhatWasAnswered == \A s \in Taken : must[s] \subseteq In(s)

\* What a snapshot holds never changes once it is taken.
NeverChanges == \A s \in Taken : In(s) = then[s]

\* A record that says taken or failed says so for good.
DecisionStands == [][\A s \in DOMAIN rec : rec[s] # "taking" => rec'[s] = rec[s]]_vars

\* Reached, so the properties above do not hold for want of states: a snapshot with chunk ops on both sides,
\* one of them kept by peering, after a snapshot that was given up.
NoCutBetween ==
    ~\E s \in Taken : /\ s > 1 /\ rec[1] = "failed"
                      /\ \E i \in In(s) : ops[i].c # 0 /\ ops[i].st = "kept"
                      /\ \E j \in Done \ In(s) : ops[j].c # 0
=============================================================================
