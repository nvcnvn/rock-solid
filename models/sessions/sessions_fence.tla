---------------------------- MODULE sessions_fence ----------------------------
\* sessions, with a fence in two steps: the leader proposes the session Txn that fences every session
\* due at that moment, and the Txn commits at any later one, or never. Between them heartbeats arrive,
\* time passes, as on a slow control-plane disk, the leader stalls, and its lease may end.
\*
\* A leader proposes one session Txn at a time. An entry of its log that commits after its lease ended
\* commits before the next leader's first entry, and so before that leader's lease: Elects settles it.
\* A Txn that is dropped, or fails a check, is known to the leader as such before it proposes again.
EXTENDS sessions

CONSTANT
    FenceHoldsRenewal   \* the leader leaves a heartbeat of a session unanswered while a fence of that
                        \* session is proposed and not settled, and starts its count over

VARIABLE
    fence       \* the sessions the proposed Txn fences, {} while none is proposed

fvars == <<vars, fence>>

FenceInit == Init /\ fence = {}

\* The leader proposes a fence of every session due now.
Propose ==
    /\ Active /\ fence = {}
    /\ \E c \in Clients : Due(c)
    /\ fence' = {c \in Clients : Due(c)}
    /\ UNCHANGED vars

\* FenceDue's commit, of the sessions that were due when the Txn was proposed.
Lands ==
    /\ fence # {}
    /\ tver' = tver + 1
    /\ fencedAt' = [c \in Clients |-> IF c \in fence THEN tver + 1 ELSE fencedAt[c]]
    /\ hist' = [hist EXCEPT !.fenceInLease = @ \/ \E c \in fence : Leased(c) /\ ~cl[c].stopped]
    /\ fence' = {}
    /\ UNCHANGED <<cl, leaderVars, req, rep, acked, incs, fage, storageVars, writes, lockHolder,
                   lockGen, lockFloor, budget, ops>>

Dropped == fence # {} /\ fence' = {} /\ UNCHANGED vars

\* Renew, but for a session whose fence is proposed: its heartbeat gets no answer, so the client sends
\* it again. Its count starts over, so that if the Txn is dropped the client has the time to. One being
\* evicted is answered, as Renew does, with no renewal.
Renews(t, m) ==
    IF FenceHoldsRenewal /\ m.c \in fence /\ t = term /\ ~evicting[m.c]
    THEN /\ m \in req /\ Active
         /\ req' = req \ {m}
         /\ timer' = [timer EXCEPT ![m.c] = 0]
         /\ UNCHANGED <<cl, rate, run, rose, term, lnode, holding, stalled, meas, evicting, rep, tableVars,
                        storageVars, writes, lockHolder, lockGen, lockFloor, budget, hist>>
    ELSE Renew(t, m)

\* Tick while a fence is proposed: sessions' Tick takes no time while a session is due, as its leader
\* fences it at once.
Waits ==
    /\ fence # {} /\ rep' = {[m EXCEPT !.age = Min(@ + 1, CapT)] : m \in rep}
    /\ cl' = [c \in Clients |->
                IF cl[c].stopped THEN cl[c]
                ELSE LET r == ClientRate IN
                     [cl[c] EXCEPT !.age = Sat(@ + r), !.out = IF @ < 0 THEN @ ELSE Sat(@ + r),
                                   !.hs = Sat(@ + r), !.ra = Sat(@ + r), !.gt = Min(@ + 1, CapT)]]
    /\ timer' = [c \in Clients |-> Min(timer[c] + rate[Leader], TCap)]
    /\ UNCHANGED <<rate, run, rose, term, lnode, holding, stalled, meas, evicting, req, tableVars,
                   storageVars, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* A new leader knows whether the last one's Txn committed.
Elects(n) == fence = {} /\ Elect(n)

FenceNext ==
    \/ Propose \/ Lands \/ Dropped
    \/ UNCHANGED fence /\ Waits
    \/ /\ UNCHANGED fence
       /\ \/ fence = {} /\ (Tick \/ AckCommit)
          \/ \E c \in Clients : SendRenewal(c) \/ Stop(c) \/ Resume(c) \/ Evict(c)
          \/ \E c \in Clients, m \in rep : Answer(c, m)
          \/ \E t \in 1 .. MaxTerms, m \in req : Renews(t, m)
          \/ LoseLease \/ Stall \/ Wake \/ Lose
          \/ \E n \in Leaders : Elects(n) \/ Reboot(n) \/ Rise(n)
          \/ \E s \in Storage : ApplyTable(s)

FenceSpec == FenceInit /\ [][FenceNext]_fvars

=============================================================================
