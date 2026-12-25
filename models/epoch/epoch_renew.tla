---------------------------- MODULE epoch_renew ----------------------------
\* epoch, with a client that gives a refused write a new request ID, so that a write refused for long does not hold the
\* window of its PG's request IDs back (#547).
EXTENDS epoch

\* dead is the writes whose ID the client gave up. Write j with inc 0 and re i is write i under a new ID: the client
\* sends it once it gave i up, and i no more.
VARIABLE dead
Renews(j) == IF Writes[j].inc = 0 THEN Writes[j].re ELSE 0

\* The primary has a copy of write x.w and refuses it as not taken: it ordered nothing for this copy and dropped it, as when the
\* pool has room but for mounts not heard from. The client gives the ID up only if it sent the write once under
\* it, so no other copy is on its way, held by a primary, or taken before; else, or when it does not hear the refusal, it
\* may send it again under the same ID. RenewResent gives up the ID of a write sent more than once.
\* A watermark that passes a dead ID is left out: no copy is left for it to answer (DeadNeverTaken).
RefuseUntaken(n, x) ==
    /\ Running(n)
    /\ x \in pin[n]
    /\ pin' = [pin EXCEPT ![n] = @ \ {x}]
    /\ \/ UNCHANGED dead
       \/ /\ sends[x.w] = 1 \/ Bug("RenewResent")
          /\ wst[x.w] = 1
          /\ dead' = dead \cup {x.w}
    /\ UNCHANGED <<ctlVars, nodeVars, pr, pv, known, sf, cf, dec, act, dataVars, leaseVars, clockVars, raftVars>>

\* RenewTaken: the client gives up the ID at the refusal of a version the primary ordered and a member did not take, which
\* peering may keep.
RenewTaken(r) ==
    /\ Bug("RenewTaken")
    /\ r \in refd
    /\ wst[r.w] = 1
    /\ r.w \notin dead
    /\ dead' = dead \cup {r.w}
    /\ UNCHANGED vars

Sends == \A i \in 1..Len(Writes) : sends'[i] > sends[i] => i \notin dead /\ (Renews(i) # 0 => Renews(i) \in dead)
RenewNext ==
    \/ Next /\ Sends /\ UNCHANGED dead
    \/ \E n \in Node : \E x \in pin[n] : RefuseUntaken(n, x)
    \/ \E r \in refd : RenewTaken(r)
SpecRenew == Init /\ dead = {} /\ [][RenewNext]_<<vars, dead>>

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
