----------------------------- MODULE sessions_late -----------------------------
\* sessions, with a grant of the lock in two steps, as the code takes it: a scan reads the lock's keys and its
\* floor key, and a Txn built from them lands later, however late, and checks them. sessions' Grant is one step.
\*
\* A Txn held up on its way may land once another holder took the lock, was fenced with a write still on its way,
\* and had its key freed by a third client, which then unlocked: the lock's keys read as they did at the scan, and
\* only the floor key tells of the fence. A client granted so writes with the floor it scanned, which a storage node
\* that missed the fence meets, and that node then orders the fenced holder's late write after its.
\*
\* Early are the clients whose lock requests take the two steps, each with a scan that went before the first client
\* took the lock and its Txn still on the way: sessions starts with the lock taken. The others take the lock in
\* one step, by sessions' Grant: one late Txn at a time is enough to lose the order.
EXTENDS sessions

CONSTANTS
    Early

CONSTANTS
    GrantChecksFloor    \* a grant's Txn checks the floor key as it was scanned (FALSE: only one that raises it does)

VARIABLE
    scan        \* per client, what its lock request read: the holder and the incarnation its key names, the floor
                \* key, and the acknowledged version its node held

latevars == <<vars, scan>>

LateInit ==
    /\ Init
    /\ scan = [c \in Clients |-> IF c \in Early THEN [holder |-> 0, kinc |-> 0, floor |-> 0, v |-> 0] ELSE None]

KeyInc(h) == IF h = 0 THEN 0 ELSE cl[h].kinc

Scan(c) ==
    /\ c \in Early /\ scan[c] = None /\ lockHolder # c /\ Acting(c) /\ Live(c)
    /\ lockGen < 2 + MaxRestarts + MaxUnlocks
    /\ \E v \in cl[c].floor .. acked :
       /\ lockHolder # 0 => FencedIn(v, lockHolder)
       /\ scan' = [scan EXCEPT ![c] = [holder |-> lockHolder, kinc |-> KeyInc(lockHolder), floor |-> lockFloor, v |-> v]]
    /\ UNCHANGED vars

\* The Txn lands, or a check fails and the client scans again.
Lands(c) ==
    LET s == scan[c]
        raises == s.holder # 0 /\ s.v > s.floor
        holds == /\ lockHolder = s.holder /\ KeyInc(lockHolder) = s.kinc
                 /\ GrantChecksFloor \/ raises => lockFloor = s.floor
    IN /\ s # None /\ Acting(c) /\ Live(c)
       /\ scan' = [scan EXCEPT ![c] = None]
       /\ IF holds /\ lockGen < 2 + MaxRestarts + MaxUnlocks
          THEN /\ cl' = [cl EXCEPT ![c].holds = lockGen + 1, ![c].kinc = cl[c].inc, ![c].heir = 0,
                                   ![c].floor = Max(s.v, s.floor)]
               /\ lockFloor' = IF raises THEN s.v ELSE lockFloor
               /\ lockHolder' = c
               /\ lockGen' = lockGen + 1
               /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, budget, hist>>
          ELSE UNCHANGED vars

\* Left out, to fit the budget: writes of the clients between, which the order needs none of, and the intervals that
\* start once a storage node is marked up or adopts a down mark's, where ci-unlock checks the floor. A storage node that missed
\* the fence serves in the interval it had.
LateNext ==
    \/ \E c \in Early : Scan(c) \/ Lands(c)
    \/ /\ UNCHANGED scan
       /\ \/ \E c \in Clients \ Early : Grant(c)
          \/ Tick \/ FenceDue \/ AckCommit
          \/ \E c \in Early \cup {FirstClient} : Write(c)
          \/ \E c \in Clients : RenewNow(c) \/ StageStart(c) \/ Unlock(c) \/ LetGo(c)
          \/ \E x \in ops.starts : CommitStart(x)
          \/ \E s \in Storage : ApplyTable(s) \/ Partition(s) \/ Heal(s) \/ MarkDown(s)
          \/ \E w \in writes : Arrive(w) \/ Order(w) \/ Answered(w)

LateSpec == LateInit /\ [][LateNext]_latevars

=============================================================================
