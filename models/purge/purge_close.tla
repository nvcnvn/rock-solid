----------------------------- MODULE purge_close -----------------------------
\* purge, with a last close that arrives late: a daemon stalls or dies after it sent one, its
\* successor resumes the session and closes the same handle again, and the first close reaches the
\* owner at any time later. The successor may have opened the file again by then, so the owner tells
\* whose close it is by the incarnation it names, as a MetaStore leader does for a Txn (sessions_txn).
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - The owner's session table lists the successor once inc is "ok". In the code a request of the
\*   successor waits at the owner for that table, whose version it names (sessions_txn's floor), so
\*   the owner registers nothing of the successor before it can tell the two apart.
\* - One daemon's own closes and opens of a file do not overtake each other: it opens a file again
\*   only once its close was answered, and a connection's messages arrive in order, none after the
\*   first of the connection that replaced it (docs/design/modularity.md).
\* - The rule covers every registering read of an older incarnation. A late open would leave an open
\*   nobody closes; a late end of a re-registration or answer to a drain would speak for a successor
\*   that has not. The close stands for them, as it frees a file in use with no other fault.
EXTENDS purge

CONSTANT CloseNamesInc      \* the owner refuses a close of an incarnation its table shows followed

VARIABLE close              \* owed: the closes a successor sends again; late: the closes on their way

cvars == <<vars, close>>

CInit == Init /\ close = [owed |-> {}, late |-> {}]

\* The daemon of n sends its last close of i and stalls or dies before the answer. Its successor finds
\* the handle listed as being closed: no process has it open.
CrashClosing(n, i) ==
    /\ i \in opens[n] /\ inc[n] = "ok" /\ Free(n, i) /\ budget.c > 0 /\ ~Acked(n)
    /\ ~\E w \in writes : w.n = n
    /\ opens' = [opens EXCEPT ![n] = @ \ {i}]
    /\ inc' = [inc EXCEPT ![n] = IF IncarnationFence THEN "fencing" ELSE "ok"]
    /\ budget' = [budget EXCEPT !.c = @ - 1]
    /\ close' = [owed |-> close.owed \cup {<<n, i>>}, late |-> close.late \cup {<<n, i>>}]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opening, reg, grace, rereg, held, fence, ghost, flags>>
    /\ purger' = Forgets(n)

Closed(n, i) ==
    /\ reg' = [reg EXCEPT ![i] = @ \ {n}]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, grace, rereg, held, fence, inc, purger, budget, ghost, flags>>

\* The successor sends the close again.
CloseAgain(n, i) ==
    /\ <<n, i>> \in close.owed /\ Ready(n)
    /\ close' = [close EXCEPT !.owed = @ \ {<<n, i>>}]
    /\ Closed(n, i)

\* The first close arrives.
CloseLate(n, i) ==
    /\ <<n, i>> \in close.late
    /\ close' = [close EXCEPT !.late = @ \ {<<n, i>>}]
    /\ IF CloseNamesInc /\ inc[n] = "ok" THEN UNCHANGED vars ELSE Closed(n, i)

\* An open of the file at the successor waits for the close it owes.
CNext ==
    \/ /\ Next /\ UNCHANGED close
       /\ \A x \in close.owed : opening'[x[1]][x[2]] = "no"
    \/ \E n \in Nodes, i \in Inodes : CrashClosing(n, i) \/ CloseAgain(n, i) \/ CloseLate(n, i)

CSpec == CInit /\ [][CNext]_cvars

=============================================================================
