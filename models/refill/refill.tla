------------------------------- MODULE refill --------------------------------
\* A refill on one disk, and what a restart makes of it. A refill replaces a chunk the disk holds
\* at an older version: many records in the log, its parts, ended by one that says the chunk is whole
\* (docs/design/epochs.md, Restarts). models/epoch takes it in one step,
\* for many disks; this spec is why it may.
\*
\* A restart rebuilds the index from a checkpoint and the records behind its replay point. The
\* checkpoint's index may be newer than those records: an undecided write of another PG holds the
\* replay point back while the index goes on. So a replay meets records whose outcome, and whatever
\* came after it, the index already has. It may judge a record by the log, never by that index.
\*
\* Taken as one step, or left out, and why that is safe:
\* - An ordinary write is one record of one block, and mapped as it is logged. Replay holds one back
\*   until its PG's next decision (models/epoch, MapOnReplay), which is not at issue here.
\* - A give-up is at once in the log and the index, as nothing of the chunk is in flight then.
\* - A decision never lies between a refill's records: the store hands the log all of them at once.
\* - A block never moves. The cleaner's copies name the version they copy.
EXTENDS Integers, Sequences, FiniteSets, TLC

CONSTANTS
    MaxLog,         \* records
    MaxIv,          \* intervals
    MaxRestarts,
    MaxLost,        \* records of refills that go bad in the log
    Bugs

Bug(b) == b \in Bugs

VARIABLES
    log,            \* the disk's records, by LSN
    idx,            \* the index the store runs on
    ck,             \* the newest checkpoint: its index and its replay point
    iv,             \* the PG's interval
    joined,         \* the disk persisted iv's decision since it started, so takes writes and refills
    open,           \* the LSNs of a refill under way, which no map names yet
    pin,            \* the LSN of another PG's undecided write, 0 for none
    other,          \* the records whose block another chunk has by now
    bad,            \* the records that do not read back
    cont,           \* per version, which version wrote each block of it
    starts

vars == <<log, idx, ck, iv, joined, open, pin, other, bad, cont, starts>>

Blk == {1, 2}
Max(S) == CHOOSE x \in S : \A y \in S : y <= x
\* A version packs its interval and a number. The last number of an interval is a version written
\* while this disk was away.
Ver(i, n) == i * 8 + n
IvOf(v) == v \div 8
Away(i) == Ver(i, 7)

Rec(t, v, b, i) == [t |-> t, v |-> v, b |-> b, i |-> i]
V1 == Ver(1, 1)
V2 == Ver(1, 2)
\* Besides the chunk's map, versions and listing, the index keeps what a lost record leaves behind: found, the end of the log at the last start
\* that missed one, 0 for none; lostpg, that the PG decided nothing since, so the disk vouches for nothing; doubt, that the copy may miss what the
\* record held; and told, the interval of the give-up that left the chunk unfound over that doubt, 0 for none.
Index0 == [m |-> [b \in Blk |-> b + 1], ver |-> V2, whole |-> V2, listed |-> 0, lin |-> 0,
           found |-> 0, lostpg |-> FALSE, doubt |-> FALSE, told |-> 0]

Init ==
    /\ log = <<Rec("dec", 0, 0, 1), Rec("write", V1, 1, 1), Rec("write", V2, 2, 1)>>
    /\ idx = Index0 /\ ck = [idx |-> Index0, rp |-> 3]
    /\ iv = 1 /\ joined = TRUE /\ open = {} /\ pin = 0
    /\ other = {} /\ bad = {} /\ starts = 0
    /\ cont = (V1 :> [b \in Blk |-> V1]) @@ (V2 :> (1 :> V1 @@ 2 :> V2))

After(x, i) == IvOf(x.ver) > i \/ x.lin > i \/ IvOf(x.listed) > i
Unlisted(x) == [x EXCEPT !.listed = 0, !.lin = 0]

NoDoubtOf(x) == [x EXCEPT !.doubt = FALSE, !.told = 0]

\* A decision ends lostpg. The doubt stays while the chunk is listed, as the copy is the same one: only a refill ends it. With
\* DecisionEndsDoubt the decision does. One made after an operator gave up the whole PG, disks past a lost record with it, ends it too: the
\* operator was told of such copies then. That is left out here, as is what those disks then offer (models/epoch).
Decided(x, l) ==
    IF ~x.lostpg \/ l <= x.found THEN x
    ELSE IF x.listed = 0 \/ Bug("DecisionEndsDoubt") THEN [NoDoubtOf(x) EXCEPT !.lostpg = FALSE]
    ELSE [x EXCEPT !.lostpg = FALSE]

\* A give-up of interval i clears the listing. Of a copy in doubt that no give-up of an earlier interval told of, it lists the chunk at the version the
\* disk holds, for a refill to replace it: the next peering keeps it unfound, and the next give-up takes it as it is.
GivenUp(x, r, l) ==
    IF x.doubt /\ l > x.found /\ x.told \in {0, r.i} THEN [x EXCEPT !.listed = r.v, !.lin = r.i, !.told = r.i]
    ELSE IF l > x.found THEN Unlisted(NoDoubtOf(x))
    ELSE Unlisted(x)

\* What record r at LSN l makes of index x. A give-up is of its interval or before.
\* One that finds something later in the index is replayed over an index that had it already: with
\* GiveUpSkipped it then does nothing, though replay has just listed the chunk again. What the last start that missed a record left in the index is
\* of the log up to found, so no record replayed from before that ends it.
Applied(x, r, l) ==
    CASE r.t = "dec" -> Decided(IF r.v = 0 THEN x ELSE [x EXCEPT !.listed = r.v, !.lin = r.i], l)
      [] r.t = "part" -> [x EXCEPT !.m[r.b] = l, !.ver = r.v]
      [] r.t = "write" -> [x EXCEPT !.m[r.b] = l, !.ver = r.v, !.whole = r.v]
      [] r.t = "end" -> LET z == [x EXCEPT !.ver = r.v, !.whole = r.v]
                            y == IF l > x.found THEN NoDoubtOf(z) ELSE z
                        IN IF x.lin <= r.i THEN Unlisted(y) ELSE y
      [] r.t = "giveup" -> IF Bug("GiveUpSkipped") /\ After(x, r.i) THEN x
                           ELSE IF After(x, r.i) THEN IF x.lin > r.i THEN x ELSE Unlisted(x)
                           ELSE GivenUp(x, r, l)
      [] OTHER -> x

\* Replay holds a part back until it reads the end of that version. Two bugs: PartAtOnce maps it
\* where it lies, and PartByListing asks the index whether the chunk is listed for it.
Waits(x, r) ==
    /\ r.t = "part"
    /\ ~Bug("PartAtOnce")
    /\ Bug("PartByListing") => x.listed # 0 /\ r.v >= x.listed

RECURSIVE Mapped(_, _, _)
Mapped(x, ls, v) ==
    IF ls = {} THEN x
    ELSE LET l == CHOOSE l \in ls : \A k \in ls : l <= k
         IN Mapped(IF log[l].v = v THEN Applied(x, log[l], l) ELSE x, ls \ {l}, v)

RECURSIVE Replay(_, _, _)
Replay(x, l, parts) ==
    IF l > Len(log) THEN x
    ELSE LET r == log[l] IN
         IF l \in bad THEN Replay(x, l + 1, parts)
         ELSE IF Waits(x, r) THEN Replay(x, l + 1, parts \cup {l})
         ELSE IF r.t = "end" THEN Replay(Applied(Mapped(x, parts, r.v), r, l), l + 1, {k \in parts : log[k].v # r.v})
         ELSE Replay(Applied(x, r, l), l + 1, parts)

Append1(r) == Len(log) < MaxLog /\ log' = Append(log, r)
L == Len(log) + 1

\* What the disk tells its peers of the chunk: it may miss what a lost record held.
InDoubt == idx.lostpg /\ idx.doubt

\* A peering decides the next interval: the chunk is kept as this disk has it, or listed for a version
\* written elsewhere. One listed stays listed, for the same version or a later one. One in doubt is listed, for its own version if no other disk
\* holds a newer one.
Decide ==
    /\ iv < MaxIv /\ open = {}
    /\ iv' = iv + 1 /\ joined' = TRUE
    /\ \E v \in {0, idx.listed, Away(iv)} \cup (IF InDoubt THEN {idx.ver} ELSE {}), b \in Blk :
         /\ v = 0 => idx.listed = 0 /\ ~InDoubt
         /\ v # Away(iv) => b = 1
         /\ Append1(Rec("dec", v, 0, iv + 1))
         /\ idx' = Applied(idx, log'[L], L)
         /\ cont' = IF v # Away(iv) THEN cont
                    ELSE (v :> [cont[IF idx.listed # 0 THEN idx.listed ELSE idx.whole] EXCEPT ![b] = v]) @@ cont
    /\ UNCHANGED <<ck, open, pin, other, bad, starts>>

\* A refill logs its next part, and its end once every block has one. The store maps it all
\* then.
Part ==
    /\ joined /\ idx.listed # 0
    /\ \E b \in Blk : /\ \A l \in open : log[l].b < b
                      /\ b = Cardinality(open) + 1
                      /\ Append1(Rec("part", idx.listed, b, iv))
    /\ open' = open \cup {L}
    /\ UNCHANGED <<idx, ck, iv, joined, pin, other, bad, cont, starts>>

End ==
    /\ Cardinality(open) = Cardinality(Blk)
    /\ Append1(Rec("end", idx.listed, 0, iv))
    /\ idx' = Applied(Mapped(idx, open, idx.listed), log'[L], L)
    /\ open' = {}
    /\ UNCHANGED <<ck, iv, joined, pin, other, bad, cont, starts>>

\* The disk is full: the refill fails and may begin again.
Fail ==
    /\ open # {} /\ open' = {}
    /\ UNCHANGED <<log, idx, ck, iv, joined, pin, other, bad, cont, starts>>

Write(b) ==
    LET v == (IF IvOf(idx.ver) = iv THEN idx.ver ELSE Ver(iv, 0)) + 1 IN
    /\ joined /\ idx.listed = 0 /\ v < Away(iv)
    /\ Append1(Rec("write", v, b, iv))
    /\ idx' = Applied(idx, log'[L], L)
    /\ cont' = (v :> [cont[idx.whole] EXCEPT ![b] = v]) @@ cont
    /\ UNCHANGED <<ck, iv, joined, open, pin, other, bad, starts>>

\* An operator gives the chunk up: it goes back to what the disk holds whole, and the PG peers again. Its record's b is for HoldsWhole alone: 1 if
\* it leaves a copy in doubt listed.
GiveUp ==
    /\ idx.listed # 0 /\ open = {}
    /\ Append1(Rec("giveup", idx.whole, IF idx.doubt /\ idx.told \in {0, iv} THEN 1 ELSE 0, iv))
    /\ idx' = Applied(idx, log'[L], L)
    /\ joined' = FALSE
    /\ UNCHANGED <<ck, iv, open, pin, other, bad, cont, starts>>

\* Another PG logs a write, which holds the replay point until its decision.
Pin ==
    /\ pin = 0 /\ \A l \in 1 .. Len(log) : log[l].t # "other"
    /\ Append1(Rec("other", 0, 0, 0)) /\ pin' = L
    /\ UNCHANGED <<idx, ck, iv, joined, open, other, bad, cont, starts>>
Unpin ==
    /\ pin # 0 /\ pin' = 0
    /\ UNCHANGED <<log, idx, ck, iv, joined, open, other, bad, cont, starts>>

Checkpoint ==
    LET held == open \cup ({pin} \ {0})
        rp == IF held = {} THEN Len(log) ELSE (CHOOSE l \in held : \A k \in held : l <= k) - 1
    IN /\ ck' = [idx |-> idx, rp |-> rp] /\ ck' # ck
       /\ UNCHANGED <<log, idx, iv, joined, open, pin, other, bad, cont, starts>>

\* A block no map names goes to another chunk, once no replay reads its record. A chunk slot waits for
\* the refill that emptied it too (Store.mapUngated), as the log refuses to free one not in use.
Reuse(l) ==
    /\ log[l].t \in {"write", "part"} /\ l \notin other /\ l \notin open
    /\ \A b \in Blk : idx.m[b] # l
    /\ l <= ck.rp
    /\ other' = other \cup {l}
    /\ UNCHANGED <<log, idx, ck, iv, joined, open, pin, bad, cont, starts>>

Lose(l) ==
    /\ log[l].t \in {"part", "end"} /\ l \notin open /\ l \notin bad /\ Cardinality(bad) < MaxLost
    /\ bad' = bad \cup {l}
    /\ UNCHANGED <<log, idx, ck, iv, joined, open, pin, other, cont, starts>>

\* A lost record does not say which chunk it was of, so the disk doubts each chunk with a record after it, until a decision logged
\* since the start that found the loss. NoDoubt takes what replay made of such a chunk at its word.
Missed == \E l \in bad : l > ck.rp
Named == ~Bug("NoDoubt") /\ \E l \in bad, k \in 1 .. Len(log) : ck.rp < l /\ l < k /\ log[k].t # "other"

Restart ==
    /\ starts < MaxRestarts /\ starts' = starts + 1
    /\ idx' = LET x == Replay(ck.idx, ck.rp + 1, {})
                  y == IF Named THEN [x EXCEPT !.doubt = TRUE, !.told = 0] ELSE x
              IN IF Missed THEN [y EXCEPT !.found = Len(log), !.lostpg = TRUE] ELSE y
    /\ joined' = FALSE /\ open' = {}
    /\ UNCHANGED <<log, ck, iv, pin, other, bad, cont>>

Next ==
    \/ Decide \/ Part \/ End \/ Fail \/ GiveUp \/ Pin \/ Unpin \/ Checkpoint \/ Restart
    \/ \E b \in Blk : Write(b)
    \/ \E l \in 1 .. Len(log) : Reuse(l) \/ Lose(l)

Spec == Init /\ [][Next]_vars

\* A restart changes nothing the disk holds or lists, and maps no part of a refill cut short, while
\* every record reads back.
RestartChangesNothing == [][starts' # starts /\ bad = {} => idx' = idx]_vars

\* An operator took a copy in doubt as it is: a second give-up after the one that said so, with no refill since.
Taken == \E i, k \in 1 .. Len(log) :
            /\ i < k /\ log[i].t = "giveup" /\ log[i].b = 1 /\ log[k].t = "giveup" /\ log[i].i < log[k].i
            /\ \A l \in i .. Len(log) : log[l].t # "end"

\* The disk holds its chunk whole, each block the one its whole version has there; or, past a lost record, it says that it may
\* not, by listing the chunk or by its doubt; or an operator was told so and took it.
HoldsWhole ==
    \/ bad # {} /\ (idx.listed # 0 \/ InDoubt \/ Taken)
    \/ idx.ver = idx.whole /\ \A b \in Blk : cont[log[idx.m[b]].v][b] = cont[idx.whole][b]

\* A read returns the chunk's own block or an error, though a refill's lost end takes the chunk back to
\* a version whose blocks went to other chunks: the record of a block names whose it is. With
\* NameUnchecked the block is returned as it is.
Read(b) == IF idx.m[b] \notin other THEN "own" ELSE IF Bug("NameUnchecked") THEN "other" ELSE "error"
ReadsOwn == \A b \in Blk : Read(b) # "other"
=============================================================================
