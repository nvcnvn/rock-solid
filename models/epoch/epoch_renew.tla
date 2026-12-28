---------------------------- MODULE epoch_renew ----------------------------
\* epoch, with a client that gives a refused write a new request ID, so that a write refused for long does not hold the
\* window of its PG's request IDs back (#547).
EXTENDS epoch

\* dead is the writes whose ID the client gave up, and untaken how many copies of each it heard refused as not taken. Write
\* j with inc 0 and re i is write i under a new ID: the client sends it once it gave i up, and i no more.
VARIABLES dead, untaken
Renews(j) == IF Writes[j].inc = 0 THEN Writes[j].re ELSE 0

\* The primary has a copy of write x.w and refuses it as not taken: it ordered nothing for this copy and dropped it, as when the
\* pool has room but for mounts not heard from. The client may not hear the refusal, and may send the write again under its ID.
RefuseUntaken(n, x) ==
    /\ Running(n)
    /\ x \in pin[n]
    /\ pin' = [pin EXCEPT ![n] = @ \ {x}]
    /\ \/ UNCHANGED untaken
       \/ untaken' = [untaken EXCEPT ![x.w] = @ + 1]
    /\ UNCHANGED <<dead, ctlVars, nodeVars, pr, pv, known, sf, cf, dec, act, dataVars, leaseVars, clockVars, raftVars>>

\* The client gives the ID up once it heard every copy it sent under it refused as not taken, so none is on its way, held by a
\* primary, or taken before. It does so when another write needs the window (#557), at any time here. RenewResent takes one
\* refused copy for all.
\* A watermark that passes a dead ID is left out: no copy is left for it to answer (DeadNeverTaken).
GiveUpID(w) ==
    /\ untaken[w] > 0
    /\ untaken[w] = sends[w] \/ Bug("RenewResent")
    /\ wst[w] = 1
    /\ w \notin dead
    /\ dead' = dead \cup {w}
    /\ UNCHANGED <<vars, untaken>>

\* RenewTaken: the client gives up the ID at the refusal of a version the primary ordered and a member did not take, which
\* peering may keep.
RenewTaken(r) ==
    /\ Bug("RenewTaken")
    /\ r \in refd
    /\ wst[r.w] = 1
    /\ r.w \notin dead
    /\ dead' = dead \cup {r.w}
    /\ UNCHANGED <<vars, untaken>>

Sends == \A i \in 1..Len(Writes) : sends'[i] > sends[i] => i \notin dead /\ (Renews(i) # 0 => Renews(i) \in dead)
RenewNext ==
    \/ Next /\ Sends /\ UNCHANGED <<dead, untaken>>
    \/ \E n \in Node : \E x \in pin[n] : RefuseUntaken(n, x)
    \/ \E w \in 1..Len(Writes) : GiveUpID(w)
    \/ \E r \in refd : RenewTaken(r)
SpecRenew == Init /\ dead = {} /\ untaken = [i \in 1..Len(Writes) |-> 0] /\ [][RenewNext]_<<vars, dead, untaken>>

\* A write takes effect once under all its IDs together: no two committed versions of a chunk carry it.
Root(w) == IF Renews(w) = 0 THEN w ELSE Renews(w)
RenewedOnce ==
    \A c \in Chunk : \A u, u2 \in CommitAt(c) : Root(WOf(c, u.v)) = Root(WOf(c, u2.v)) => u.v = u2.v
\* Nothing took a write under an ID given up, and no copy under it is left.
DeadNeverTaken == dead \cap ({r.w : r \in vers} \cup {x.w : x \in UNION {pin[n] : n \in Node}}) = {}

\* X, and X under a new ID: beside a primary that moves or restarts, and beside a member's refusal, which ends the interval
\* with the version kept or dropped. RenewBesidePlans has another client's write Y to the same block beside that refusal; with
\* Y, the plans of a primary that moves or restarts do not end in the ci budget.
RenewWrites == <<Resend[1], [Resend[1] EXCEPT !.re = 1]>>
RenewMovePlans == {Plan(<<Rot(1)>>, RenewWrites, {"lose"}), Plan(<<>>, RenewWrites, {"lose", "restart"})}
RenewFailPlans == WithFlags({Plan(<<>>, RenewWrites, {"lose", "mfail"})}, {"past", "late"})
RenewBesidePlans == WithFlags({Plan(<<>>, <<Resend[1], Resend[2], [Resend[1] EXCEPT !.re = 1]>>, {"lose", "mfail"})}, {"past", "late"})
=============================================================================
