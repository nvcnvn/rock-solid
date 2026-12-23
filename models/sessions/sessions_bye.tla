----------------------------- MODULE sessions_bye -----------------------------
\* sessions_txn, with a daemon that stops for good: it ends its own lease, then says goodbye, and the
\* leader fences its session at once instead of waiting for the lease. What it left on the wire,
\* chunk writes and Txns alike, meets the fence as a crashed daemon's does.
\*
\* A goodbye names the session, the daemon's incarnation and the leader lease the daemon last heard
\* from. It is never taken off the network, so the leader may process it at any later time, and any
\* number of times; one that is lost is one no leader processes. Session IDs are never used again, so
\* one that arrives after the node started its next session names a session that is gone.
\*
\* The daemon that said goodbye is a crashed one here: it sends nothing more and takes no answer but
\* the one to its goodbye. A successor may still start on what the descriptor holder kept.
\*
\* Renewals are one step (Windows = FALSE), so how a lease is measured is left to sessions; a
\* goodbye waits for no lease.
EXTENDS sessions_txn

CONSTANTS
    MaxByes         \* daemons that stop for good and say goodbye

CONSTANTS
    ByeEndsLease,   \* the daemon ends its lease before its goodbye, and takes none after
    ByeUnadoptable, \* it says goodbye only once no successor can take over a mount that lives
    ByeChecksInc,   \* the leader takes no goodbye of an incarnation older than the newest it heard
    ByeChecksTerm   \* nor one that names another leader lease than its own

VARIABLE
    bye         \* msgs: goodbyes sent; left: per client, whether its daemon waits for an answer to
                \* one; heard: per client, the leader lease its daemon last heard; known: per client,
                \* the newest incarnation this leader renewed; n: goodbyes left; cut: a goodbye ended
                \* the session of a mount that lives, under a running daemon

ballvars == <<tallvars, bye>>

ByeInit ==
    /\ TxnInit
    /\ bye = [msgs |-> {}, left |-> [c \in Clients |-> FALSE], heard |-> [c \in Clients |-> 0],
              known |-> [c \in Clients |-> 0], n |-> MaxByes, cut |-> FALSE]

Farewell(c, t) == [c |-> c, inc |-> cl[c].inc, term |-> t, dead |-> ByeUnadoptable]

\* The daemon stops for good, whatever it still has on the wire. dead: its mount's connection has
\* ended; otherwise it leaves a mount that lives with the descriptor holder, as for an upgrade.
Goodbye(c) ==
    /\ bye.n > 0 /\ Acting(c) /\ ~bye.left[c]
    /\ cl' = IF ByeEndsLease THEN [cl EXCEPT ![c].crashed = TRUE, ![c].on = FALSE] ELSE cl
    /\ bye' = [bye EXCEPT !.n = @ - 1, !.left[c] = TRUE, !.msgs = @ \cup {Farewell(c, bye.heard[c])}]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor,
                   budget, hist, tvars>>

\* A leader that did not take the goodbye answers, and the daemon sends it again naming that lease.
AskAgain(c) ==
    /\ bye.left[c] /\ Active /\ Live(c) /\ bye.heard[c] # term
    /\ bye' = [bye EXCEPT !.heard[c] = term, !.msgs = @ \cup {Farewell(c, term)}]
    /\ UNCHANGED tallvars

\* The leader takes a goodbye, and commits the fence as FenceDue does.
FenceBye(m) ==
    /\ m \in bye.msgs /\ Active /\ Live(m.c)
    /\ ByeChecksInc => m.inc >= Max(incs[m.c].inc, bye.known[m.c])
    /\ ByeChecksTerm => m.term = term
    /\ tver' = tver + 1
    /\ fencedAt' = [fencedAt EXCEPT ![m.c] = tver + 1]
    /\ hist' = [hist EXCEPT !.fenceInLease = @ \/ (Leased(m.c) /\ ~cl[m.c].stopped)]
    /\ bye' = [bye EXCEPT !.cut = @ \/ (~m.dead /\ ~cl[m.c].crashed)]
    /\ UNCHANGED <<cl, leaderVars, req, rep, acked, incs, fage, storageVars, writes, lockHolder,
                   lockGen, lockFloor, budget, ops, tvars>>

\* A successor resumes the session of a daemon that said goodbye, as RestartClient does with StateLags
\* FALSE.
Adopt(c) ==
    /\ bye.left[c] /\ cl[c].crashed /\ Live(c) /\ budget.restart > 0
    /\ cl' = [cl EXCEPT ![c].inc = @ + 1, ![c].settled = FALSE, ![c].on = FALSE, ![c].crashed = FALSE,
                        ![c].heir = IF lockHolder = c THEN 1 ELSE 0]
    /\ budget' = [budget EXCEPT !.restart = @ - 1]
    /\ bye' = [bye EXCEPT !.left[c] = FALSE, !.heard[c] = 0]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor,
                   hist, tvars>>

\* The steps of sessions that a goodbye reads: a renewal tells the daemon the leader's lease and the
\* leader the daemon's incarnation, and a new leader has heard nobody.
Renews(c) == RenewNow(c) /\ bye' = [bye EXCEPT !.heard[c] = term, !.known[c] = Max(@, cl[c].inc)]
Restarts(c) == RestartClient(c) /\ bye' = [bye EXCEPT !.left[c] = FALSE, !.heard[c] = 0]
Elects(n) == Elect(n) /\ bye' = [bye EXCEPT !.known = [c \in Clients |-> 0]]

ByeSessionNext ==
    \/ \E c \in Clients : Renews(c) \/ (Restarts(c) /\ (cl'[c].late # 0 => ~Unanswered(c)))
    \/ \E n \in Leaders : Elects(n)
    \/ /\ UNCHANGED bye
       /\ \/ Tick
          \/ \E c \in Clients : \/ Grant(c) \/ Write(c) \/ Settle(c) \/ RaiseInc(c) \/ StageStart(c)
                                \/ LateUnlock(c) \/ LetGo(c)
                                \/ ~Unanswered(c) /\ (Release(c) \/ Unlock(c))
          \/ FenceDue \/ AckCommit \/ LoseLease \/ Activate
          \/ \E x \in ops.starts : CommitStart(x)
          \/ \E s \in Storage : \/ ApplyTable(s) \/ AdoptInterval(s) \/ Partition(s) \/ Heal(s)
                                \/ MarkDown(s) \/ MarkUp(s)
          \/ \E w \in writes : \/ Arrive(w) \/ Order(w) \/ Commit(w) \/ Answered(w)
                               \/ \E s \in Storage : Replicate(w, s)

ByeNext ==
    \/ ByeSessionNext /\ UNCHANGED tvars
    \/ /\ UNCHANGED bye
       /\ \/ \E c \in Clients : TxnSend(c) \/ FloorPropose(c) \/ TxnRead(c)
          \/ \E t \in txns : TxnPropose(t)
          \/ TxnApply
          \/ \E s \in Storage : ShardElect(s)
    \/ \E c \in Clients : Goodbye(c) \/ AskAgain(c) \/ Adopt(c)
    \/ \E m \in bye.msgs : FenceBye(m)

ByeSpec == ByeInit /\ [][ByeNext]_ballvars

\* A goodbye never ends the session of a mount that lives while a daemon serves it: every program on
\* the mount would get EIO.
NoLiveMountCutOff == ~bye.cut

=============================================================================
