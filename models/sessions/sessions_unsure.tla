---------------------------- MODULE sessions_unsure ----------------------------
\* sessions, with what a mount knows of its lock key once a change of it landed and was answered with an
\* error, or was not known to land: an unlock, a lock or a downgrade.
\*
\* A mount keeps one key of a file for its processes and answers from memory a lock the key covers. It counts
\* the key as unsure from the send of a change until one succeeds, and reads it before it answers. A process
\* told that its unlock or downgrade failed still holds its lock as far as the mount remembers (owner), so a
\* write through a later session is refused until it lets go, and no other process of the node gets the lock. The
\* store may have let go of it all the same: read so, the key stays unsure until it covers the owner again.
\*
\* The lock is this module's own (WithLock = FALSE), as sessions' has one mode: one process to a client, which
\* is enough for a mount that forgets nothing between two of them. What sessions gives is the session: its
\* lease, its fence, and a restarted daemon.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - Lands: the keys are read, then the Txn checks each one read, so it lands as if both were one step.
\* - A change answered with an error lands before the answer or never: only a shard's leader proposes, nothing
\*   forwards, and a group that halted answers nothing before a replacement applied what it had committed.
\* - LockRestarts: a dead daemon's unlock that lands later names the dead daemon in the key it frees
\*   (sessions' LateUnlock).
\* - A successor's incarnation is never raised: sessions checks what waits for it, the lock's floor.
EXTENDS sessions

CONSTANTS
    MaxAsks, MaxErrs    \* lock calls the processes make, and changes answered with an error, in all

CONSTANTS
    UnsureIsRead,       \* an unsure key is read before a lock call is answered (FALSE: memory answers)
    UnsureNotCovered,   \* a downgrade another node's key refuses is granted only while the key is not unsure
                        \* (FALSE: granted always, as its owner relies on less than before)
    UnsureIsSettled     \* a lock call that failed once its change was sent has the mount set the key to what its
                        \* processes hold

VARIABLE
    lk          \* c: per client, key: the store's; mem: the mount's; owner: what the mount remembers its process to
                \* hold; told: what the process may rely on; unsure; owed: a settle to start; op: the change on
                \* its way. asks, errs: left. Modes: 0 none, 1 shared, 2 exclusive.

lkvars == <<vars, lk>>

LockInit ==
    /\ Init
    /\ lk = [c |-> [c \in Clients |-> [key |-> 0, mem |-> 0, owner |-> 0, told |-> 0, unsure |-> FALSE,
                                       owed |-> FALSE, op |-> None]],
             asks |-> MaxAsks, errs |-> MaxErrs]

\* A mount holds lock calls, their Txns and their answers while its lease has lapsed.
Serves(c) == Acting(c) /\ Leased(c)

Barred(c, m) ==
    \E d \in Clients \ {c} : /\ m # 0 /\ lk.c[d].key # 0 /\ (m = 2 \/ lk.c[d].key = 2)
                             /\ ~FencedIn(acked, d)

\* A process asks for mode m, relying on no more than that from then on.
Ask(c, m) ==
    LET k == lk.c[c] IN
    /\ Serves(c) /\ k.op = None /\ lk.asks > 0
    /\ lk' = [lk EXCEPT !.asks = @ - 1,
                 !.c[c] = IF m = k.mem /\ (~k.unsure \/ ~UnsureIsRead)
                          THEN [k EXCEPT !.owner = m, !.told = m]
                          ELSE [k EXCEPT !.told = Min(@, m), !.op = [m |-> m, own |-> FALSE, landed |-> FALSE]]]
    /\ UNCHANGED vars

\* The mount sets the key to what its process holds.
SettleKey(c) ==
    LET k == lk.c[c] IN
    /\ Serves(c) /\ k.op = None /\ k.owed
    /\ lk' = [lk EXCEPT !.c[c].owed = FALSE, !.c[c].op = [m |-> k.owner, own |-> TRUE, landed |-> FALSE]]
    /\ UNCHANGED vars

\* The change lands, and frees the keys of sessions fenced for good that stand in its way.
Lands(c) ==
    LET k == lk.c[c] IN
    /\ k.op # None /\ Live(c) /\ ~k.op.landed /\ ~Barred(c, k.op.m)
    /\ lk' = [lk EXCEPT !.c = [d \in Clients |->
                 IF d = c THEN [k EXCEPT !.key = k.op.m, !.op.landed = TRUE]
                 ELSE IF k.op.m # 0 /\ FencedIn(acked, d) THEN [lk.c[d] EXCEPT !.key = 0] ELSE lk.c[d]]]
    /\ UNCHANGED vars

Succeeds(c) ==
    LET k == lk.c[c] IN
    /\ Serves(c) /\ k.op # None /\ k.op.landed
    /\ lk' = [lk EXCEPT !.c[c] = [k EXCEPT !.mem = k.op.m, !.unsure = FALSE, !.op = None,
                                           !.owner = IF k.op.own THEN @ ELSE k.op.m,
                                           !.told = IF k.op.own THEN @ ELSE k.op.m]]
    /\ UNCHANGED vars

\* The keys read show another node's in the way, and the mount's own as it is. A process that asks for less than the mount
\* remembers it to hold gets it if only a fence can have freed the key: the session is over then, and
\* its lease with it. A lock call refused otherwise answers EAGAIN, or waits and asks again, and the mount remembers no more
\* of its process than it asked for.
KeyRefuses(c) ==
    LET k == lk.c[c]
        unsure == k.unsure /\ k.key < k.owner
        grants == ~k.op.own /\ k.op.m = 1 /\ k.owner >= 1 /\ (~unsure \/ ~UnsureNotCovered)
    IN /\ Serves(c) /\ k.op # None /\ ~k.op.landed /\ Barred(c, k.op.m)
       /\ lk' = [lk EXCEPT !.c[c] = [k EXCEPT !.mem = k.key, !.unsure = unsure, !.op = None,
                                              !.owner = IF k.op.own THEN @ ELSE Min(@, k.op.m), !.told = IF grants THEN 1 ELSE @]]
       /\ UNCHANGED vars

\* The change is answered with an error, landed or not. A close lets go all the same, and has the key settled; a
\* settle goes again.
Fails(c) ==
    LET k == lk.c[c] IN
    /\ Serves(c) /\ k.op # None /\ lk.errs > 0
    /\ \E close \in IF k.op.m = 0 /\ ~k.op.own THEN BOOLEAN ELSE {FALSE} :
         lk' = [lk EXCEPT !.errs = @ - 1,
                  !.c[c] = [k EXCEPT !.op = None, !.unsure = TRUE, !.owner = IF close THEN 0 ELSE @,
                                     !.owed = @ \/ k.op.own \/ close \/ (UnsureIsSettled /\ k.op.m > k.owner)]]
    /\ UNCHANGED vars

\* A successor knows what the process holds from its predecessor's state, and nothing of the key: it reads it
\* first. The kernel sends the call cut short again, which is an Ask here.
LockRestarts(c) ==
    /\ RestartClient(c)
    /\ lk' = [lk EXCEPT !.c[c] = [@ EXCEPT !.mem = 0, !.unsure = TRUE, !.owed = TRUE, !.op = None]]

LockNext ==
    \/ \E c \in Clients : \/ \E m \in 0 .. 2 : Ask(c, m)
                          \/ SettleKey(c) \/ Lands(c) \/ Succeeds(c) \/ KeyRefuses(c) \/ Fails(c)
                          \/ LockRestarts(c)
    \/ /\ UNCHANGED lk
       /\ \/ Tick \/ FenceDue \/ AckCommit
          \/ \E c \in Clients : RenewNow(c)
          \/ \E s \in Storage : ApplyTable(s)

LockSpec == LockInit /\ [][LockNext]_lkvars

\* No process relies on a lock beside another node's exclusive one.
NoLockBesideExclusive ==
    \A c, d \in Clients : c # d /\ Serves(c) /\ Serves(d) /\ lk.c[c].told = 2 => lk.c[d].told = 0

\* A mount with no change on its way and none to start holds no key stronger than its process's lock needs.
NoKeyLeft ==
    \A c \in Clients : Serves(c) /\ lk.c[c].op = None /\ ~lk.c[c].owed => lk.c[c].key <= lk.c[c].owner

=============================================================================
