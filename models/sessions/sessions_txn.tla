----------------------------- MODULE sessions_txn -----------------------------
\* sessions, with the metadata a lock guards: Txns and reads of one MetaStore shard, whose
\* replicas run on the storage nodes and whose lock key lies in another shard, so that the
\* shard hears of a new holder only from the holder's own messages.
\*
\* A client's Txn names its session, incarnation and floor, a read its floor, as chunk writes and
\* reads do. The shard's leader checks a Txn as it proposes it; it applies later, in log order.
\* Nothing at the apply checks the session, and no fence waits for a shard. The first message with
\* a floor above the shard's has the leader propose that floor: once it applied, every Txn
\* proposed before it has too, and every leader from then on holds a table that refuses the
\* sessions it fenced.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - ShardElect: the new leader applies the entries it kept as it is elected. It serves nobody
\*   before it applied an entry of its own term, which lies after them.
\* - ShardElect: the old leader stops as the new one starts. An entry it still proposes never
\*   commits, and its reads ended with its leader lease.
\* - The Txn's own checks (size, ctime) are left out: a late Txn is counted as if they passed.
\* - An open under no lock is a grant of a free lock: the opener relies on its node's table alike.
\* - Unlock and Release wait for the Txns of their daemon (UnlockWaitsTxns). In the code nothing at the
\*   unlock does: its process has no call on its way. Linux returns a call a daemon has read only with
\*   that daemon's answer, or its successor's, whatever the signal (request_wait_answer in 6.1, 6.12
\*   and 6.18), and the daemon answers one only once its Txn was, an INTERRUPT ending no call but a lock
\*   request (fsclient's TestAnInterruptedTruncateReturnsOnceItsTxnLanded). The commits of acknowledged
\*   writes, which no call may wait for, go before the unlock (its carry). A lost session does answer
\*   its calls at once, with EIO: its lock ends by the fence and by no unlock. Another process or thread
\*   that unlocks beside a call races with it on a local file system too. One Txn belongs to no call: the
\*   raise of the allocation for a mapped page the kernel writes back, which the unlock does not wait for,
\*   so it may land under the next holder. It moves no size, as a mapping writes inside the file, and a
\*   program that let go before its msync was promised nothing of the page.
EXTENDS sessions, Sequences

CONSTANTS
    MaxTxns, MaxTxnReads,   \* Txns and metadata reads the clients send in all
    MaxElects               \* elections of the shard's leader

CONSTANTS
    TxnRefused,         \* the leader refuses a Txn its table shows fenced or of an older incarnation
    TxnFloor,           \* the leader takes a Txn, and serves a read, only once its table is at
                        \* least the message's floor
    TxnFloorLogged,     \* and it logs that floor: a leader takes a Txn only once its table is at
                        \* least the shard's (FALSE: the floor is the leader's own check alone)
    TxnReadSettles,     \* the leader serves a read only once the read's floor applied, and with
                        \* it every Txn proposed before
    TxnFloorListsInc,   \* a restarted daemon's floor is at least the version that lists its
                        \* incarnation
    UnlockWaitsTxns     \* a live holder lets go of the lock with none of its Txns on its way

VARIABLES
    shard,      \* the shard: its leader, its floor as applied, the Txns and floors proposed and
                \* not applied, in log order, and elections left
    txns,       \* Txns sent and not yet at a leader
    txleft,     \* Txns and reads the clients may still send
    seen,       \* the newest holder whose Txn applied or read was answered, as <<lock
                \* generation, incarnation>>
    lateTxn     \* a Txn of an older holder applied after that

tvars == <<shard, txns, txleft, seen, lateTxn>>
tallvars == <<vars, tvars>>

TxnInit ==
    /\ Init
    /\ shard = [lead |-> SetMin(Storage), floor |-> 0, log |-> <<>>, elects |-> MaxElects]
    /\ txns = {} /\ txleft = [t |-> MaxTxns, r |-> MaxTxnReads]
    /\ seen = <<0, 0>> /\ lateTxn = FALSE

SetMax(S) == CHOOSE x \in S : \A y \in S : x >= y
Before(a, b) == a[1] < b[1] \/ (a[1] = b[1] /\ a[2] < b[2])
Newest(a, b) == IF Before(a, b) THEN b ELSE a
Holds(c) == <<cl[c].holds, cl[c].inc>>

\* The floor a client's messages name. A resumed daemon serves nothing before it settled.
Floor(c) == IF TxnFloorListsInc /\ cl[c].inc > 1 THEN Max(cl[c].floor, incs[c].at) ELSE cl[c].floor
Serves(c) == Acting(c) /\ Leased(c) /\ cl[c].settled /\ cl[c].holds # 0

\* The Txns of c's running daemon with no answer yet.
Unanswered(c) ==
    \/ \E t \in txns : t.c = c /\ t.inc = cl[c].inc
    \/ \E i \in DOMAIN shard.log : shard.log[i].c = c /\ shard.log[i].inc = cl[c].inc

\* The lock's holder sends a Txn. Its router holds one through an election, and the network one
\* through a cut, for any time: nothing at the sender ends it with the lease.
TxnSend(c) ==
    /\ Serves(c) /\ txleft.t > 0
    /\ txns' = txns \cup {[c |-> c, inc |-> cl[c].inc, at |-> Holds(c), floor |-> Floor(c)]}
    /\ txleft' = [txleft EXCEPT !.t = @ - 1]
    /\ UNCHANGED <<vars, shard, seen, lateTxn>>

\* An entry of the log is a Txn, its floor 0, or a floor.
IsTxn(e) == e.floor = 0
\* The shard's floor once every entry proposed applied.
Logged == SetMax({shard.floor} \cup {shard.log[i].floor : i \in DOMAIN shard.log})
FloorEntry(f) == [c |-> 0, inc |-> 0, at |-> <<0, 0>>, floor |-> f]
\* The entries that go before a message of floor f. A floor the leader's table does not reach is
\* never logged, so that one no table ever reaches stops its own message alone.
Raise(f) == IF TxnFloor /\ TxnFloorLogged /\ f > Logged THEN <<FloorEntry(f)>> ELSE <<>>
Holding(f) == TxnFloor => nver[shard.lead] >= f

\* The leader takes a Txn: it refuses it, or proposes it after its floor.
TxnPropose(t) ==
    /\ t \in txns /\ Holding(t.floor) /\ Holding(Logged)
    /\ txns' = txns \ {t}
    /\ shard' = IF TxnRefused /\ Refused(nver[shard.lead], t) THEN shard
                ELSE [shard EXCEPT !.log = @ \o Raise(t.floor)
                                             \o <<[c |-> t.c, inc |-> t.inc, at |-> t.at, floor |-> 0]>>]
    /\ UNCHANGED <<vars, txleft, seen, lateTxn>>

\* The leader proposes the floor of a read it holds.
FloorPropose(c) ==
    /\ Serves(c) /\ txleft.r > 0 /\ Holding(Floor(c)) /\ Raise(Floor(c)) # <<>>
    /\ shard' = [shard EXCEPT !.log = @ \o Raise(Floor(c))]
    /\ UNCHANGED <<vars, txns, txleft, seen, lateTxn>>

\* The oldest entry proposed commits and applies.
TxnApply ==
    /\ shard.log # <<>>
    /\ LET e == shard.log[1] IN
       /\ lateTxn' = (lateTxn \/ (IsTxn(e) /\ Before(e.at, seen)))
       /\ seen' = Newest(seen, e.at)
       /\ shard' = [shard EXCEPT !.log = Tail(@), !.floor = Max(@, e.floor)]
    /\ UNCHANGED <<vars, txns, txleft>>

\* The leader answers a read of the lock's holder from its applied state.
TxnRead(c) ==
    /\ Serves(c) /\ txleft.r > 0 /\ Holding(Floor(c))
    /\ TxnFloor /\ TxnFloorLogged /\ TxnReadSettles => shard.floor >= Floor(c)
    /\ seen' = Newest(seen, Holds(c))
    /\ txleft' = [txleft EXCEPT !.r = @ - 1]
    /\ UNCHANGED <<vars, shard, txns, lateTxn>>

\* Another replica leads the shard. It has the first k entries the old leader proposed; the rest
\* never commit.
ShardElect(s) ==
    /\ s # shard.lead /\ shard.elects > 0
    /\ \E k \in 0 .. Len(shard.log) :
       LET kept == SubSeq(shard.log, 1, k)
           \* seen after the first i of kept applied.
           After[i \in 0 .. k] == IF i = 0 THEN seen ELSE Newest(After[i - 1], kept[i].at)
       IN /\ seen' = After[k]
          /\ lateTxn' = (lateTxn \/ \E i \in 1 .. k : IsTxn(kept[i]) /\ Before(kept[i].at, After[i - 1]))
          /\ shard' = [lead |-> s, log |-> <<>>, elects |-> shard.elects - 1,
                       floor |-> SetMax({shard.floor} \cup {kept[i].floor : i \in 1 .. k})]
    /\ UNCHANGED <<vars, txns, txleft>>

\* The steps of sessions a lock and a session's end take, with no chunk write or read.
SessionNext ==
    \/ Tick
    \/ \E c \in Clients : \/ RenewNow(c) \/ CrashClient(c) \/ Evict(c) \/ Grant(c)
                          \/ StageStart(c) \/ Settle(c) \/ RaiseInc(c) \/ LateUnlock(c) \/ LetGo(c)
                          \/ (UnlockWaitsTxns => ~Unanswered(c)) /\ (Release(c) \/ Unlock(c))
                          \/ RestartClient(c) /\ (cl'[c].late # 0 => ~Unanswered(c))
    \/ FenceDue \/ AckCommit \/ LoseLease
    \/ \E x \in ops.starts : CommitStart(x)
    \/ \E n \in Leaders : Elect(n)
    \/ \E s \in Storage : ApplyTable(s) \/ Partition(s) \/ Heal(s) \/ MarkDown(s) \/ MarkUp(s)

TxnNext ==
    \/ SessionNext /\ UNCHANGED tvars
    \/ \E c \in Clients : TxnSend(c) \/ FloorPropose(c) \/ TxnRead(c)
    \/ \E t \in txns : TxnPropose(t)
    \/ TxnApply
    \/ \E s \in Storage : ShardElect(s)

TxnSpec == TxnInit /\ [][TxnNext]_tallvars

\* No Txn of a lock's earlier holder, or of a dead daemon before its successor, applies after a
\* later one's Txn applied or its read was answered: the metadata a holder saw changes only by its
\* own Txns.
TxnLockOrder == ~lateTxn

=============================================================================
