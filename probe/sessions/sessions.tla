------------------------------- MODULE sessions -------------------------------
\* Sessions and fencing (docs/design/sessions.md): client sessions renewed on heartbeats to the
\* control-plane leader and expired on its clock, leader leases and failover, the client's
\* rate bound per leader node and run and its step check, the leader's measurement of its
\* own rate over each client's, fences batched into session table versions that storage
\* nodes apply and acknowledge, the acknowledged version that releases owners, down marks
\* that start new intervals of a placement group (PG), writes through the PG's primary to
\* its members, a lock an inode owner grants, and a fenced client starting a new session,
\* which the leader refuses from a node an operator marked out of service. A crashed client
\* daemon's successor resumes its session under a new incarnation, which the leader commits in
\* a table version that storage nodes apply as they do a fence. A fenced session's
\* applications go on relying on its lock until they let go of it, writing meanwhile through
\* the node's next session.
\*
\* Time advances in ticks. Each node's raw clock runs at a whole number of units per tick
\* (its rate), fixed per boot except for one rise within the lease margin's headroom; the
\* model carries this one clock per node, the rate bound the design's two clocks give a
\* lease (the epoch change model checks the two-clock rule itself). A client's virtual
\* machine can stop with its clock frozen. Durations are kept as units since an event and
\* saturate at Cap, the leader's count at its largest threshold. Each rule the design
\* states is a BOOLEAN constant: the ci and deep configurations set every one TRUE, and
\* each negative configuration turns one off.

EXTENDS Integers, FiniteSets, TLC
D_(i, p_, q_) == IF TLCGet(5000 + i) = 1 THEN TRUE ELSE IF p_ = q_ THEN TRUE ELSE TLCSet(5000 + i, 1) /\ PrintT(<<"DECIDES", i>>)
ASSUME \A i_ \in 1..18 : TLCSet(5000 + i_, 0)


CONSTANTS
    Clients,        \* client daemons, each with one session
    Leaders,        \* control-plane nodes that can lead
    Storage,        \* storage nodes, numbered: the PG's members in order
    Rates,          \* the raw clock rates a node can boot with, in units per tick
    SessionLease,   \* session_lease, in units
    DriftNum, DriftDen,  \* lease_drift = DriftNum / DriftDen of the lease
    Cap,            \* durations saturate here; it exceeds every lease
    DeadWait,       \* a leader's wait for a session it has not measured, in its units
    DownAfter,      \* node_down_after, in ticks
    Windows,        \* renewals are messages and clients measure leaders' rates (FALSE: one step)
    WithLock,       \* clients contend for one lock
    MaxTerms, MaxReboots, MaxRises, MaxStops, MaxStalls, MaxEvicts, MaxCrashes,
    MaxPartitions, MaxWrites, MaxReads, MaxInFlight, MaxLost, MaxRestarts,
    MaxUnlocks,     \* unlocks a live holder sends once its writes are answered
    NewSessions,    \* sessions a fenced client of the same node may start later, at first absent
    OnNode          \* sessions of the node an operator may mark out of service

CONSTANTS
    CountFromSend,          \* the client counts its lease from the renewal's send
    EndDriftEarly,          \* the client ends its lease lease_drift early
    EndOnResumed,           \* the client ends its leases on Resumed
    AnswerWithLease,        \* only a leader holding its leader lease answers renewals
    FullLeaseOnFailover,    \* a new leader gives every session a full lease from its start
    WindowPerRun,           \* the client keeps its rate bound per leader node and run
    StepAtMargin,           \* the step check trips at 1 / (1 - m), not at 1 + lease_drift / 2
    EvictWaitsLease,        \* an eviction stops renewals and fences once the lease ran out
    ReleaseOnAck,           \* owners release a fenced session's lock at its acknowledgment
    CheckWhenOrdered,       \* a primary checks the fence when it orders a write, not on arrival
    ReplicaChecks,          \* a replica checks the fence on replicated writes
    PeeringStops,           \* a new interval activates only once its earlier ones are stopped
    AckNeedsEveryNode,      \* the acknowledged version waits for every node not marked down
    DownCountsAsAck,        \* a node marked down counts as acknowledged
    CountOnHolder,          \* a leader stretches a session's lease by its measured rate over
                            \* the client's (FALSE: it counts every lease on its own clock)
    UnmeasuredWaitsDeadWait,\* a leader waits DeadWait for a session it has not measured
    RefuseStarts,           \* the leader refuses a start from a node out of service
    StartChecksFact,        \* a start's Txn checks the node's out-of-service key
    FactChecksHead,         \* the out-of-service fact's Txn checks the session table's head
    IncAfterAck,            \* the leader names a raised incarnation only once its version is
                            \* acknowledged (FALSE: once it commits)
    UnlockChecksInc,        \* an unlock deletes the lock key only if the key names the
                            \* incarnation that sent it
    RefuseWhileStale,       \* a node's sessions write nothing while an application relies
                            \* on a lock of a session the node left
    FloorBeforeOrder,       \* a primary orders a write only once it holds the session-table
                            \* version acknowledged when the writer took its lock
    FloorBeforeRead,        \* a primary serves a read only once it holds that version
    SettleBeforeRead,       \* and only once every write it ordered while it held an older
                            \* one has committed or ended
    StopReadsOnFail,        \* nor one naming a floor once a write it ordered in its interval
                            \* failed, until the next interval activates
    LockKeepsFloor,         \* a grant that frees a fenced holder's key raises the lock's floor
                            \* to its own, and every grant's floor is at least the lock's
    HandoffKeepsFloor,      \* a restarted daemon's successor names its predecessor's floor
                            \* (FALSE: its node's version, losing the lock's floor)
    ReleaseKeepsFloor,      \* a successor that gives back its predecessor's lock raises the
                            \* lock's floor
    ReleaseFloorListsInc,   \* to the version of a session table that lists its incarnation
                            \* (FALSE: to its node's acknowledged version, which may predate it)
    DowngradeKeepsFloor     \* a successor that lowers its predecessor's lock to shared raises
                            \* the lock's floor as a release does

Max(a, b) == IF a >= b THEN a ELSE b
Min(a, b) == IF a <= b THEN a ELSE b
Sat(x) == Min(x, Cap)
SetMin(S) == CHOOSE x \in S : \A y \in S : x <= y
None == <<>>
MaxIntv == 1 + 2 * MaxPartitions
Intervals == 1 .. MaxIntv

\* The margin m of a lease taken under a bound B = bg / bh on the leader's rate over the
\* client's: lease_drift plus B's excess over 1 + lease_drift / 2. One minus it is
\* Keep(bg, bh)[1] / Keep(bg, bh)[2]; at 1/2 or less the client takes no lease.
Keep(bg, bh) ==
    LET excess == Max(0, bg * 2 * DriftDen - bh * (2 * DriftDen + DriftNum))
        base == IF EndDriftEarly THEN DriftNum ELSE 0
    IN <<2 * bh * (DriftDen - base) - excess, 2 * DriftDen * bh>>
LeaseLen(B) == LET k == Keep(B[1], B[2]) IN IF 2 * k[1] <= k[2] THEN 0 ELSE (SessionLease * k[1]) \div k[2]
\* The step check: the leader's clock moved g units while the client's moved h since the
\* last grant; it trips past 1 / (1 - m), or past a fixed 1 + lease_drift / 2.
Trips(g, h, B) ==
    IF StepAtMargin THEN LET k == Keep(B[1], B[2]) IN g * k[1] > h * k[2]
    ELSE g * 2 * DriftDen > h * (2 * DriftDen + DriftNum)

VARIABLES
    fage,       \* per client: ticks since its fence committed in which the leader held its
                \* lease and every storage node was reachable or marked down, up to 2
    cl,         \* per client: lease, outstanding renewal, rate window, VM state, lock
    rate, run, rose,    \* per control-plane node: raw rate, run number, rate risen
    term, lnode, holding,   \* current term, each term's leader node, the term holding the lease
    stalled,    \* the leader's loop is stalled
    timer,      \* the leader's per-session count, in its units, since it last renewed it
    meas,       \* per client, the leader's measurement of its rate over the client's: -1 none,
                \* 0 after one renewal, and the rate measured after a second
    evicting,   \* per client: the owner asked for an eviction
    req, rep,   \* renewals and their answers in flight
    tver, fencedAt, acked,  \* the session table: version, fence versions, acknowledged
    incs,       \* per client, the table's incarnation of its session and the version that raised it
    nver, nint, reach, down, unreach,  \* storage nodes: versions held, reachability, down marks
    intv, liveAt, activated, ctr,      \* the PG's intervals, live members, last activated, counters
    actd,       \* per storage node, the interval it last activated as primary
    app,        \* per storage node, the writes it has applied
    writes,     \* client writes in flight, queued, replicating, or held by every member
                \* until their primary commits them
    lockHolder, lockGen,
    lockFloor,  \* the lock's floor key: the newest floor a grant freeing a fenced key named
    budget,
    ops,        \* sessions not yet started, the node's out-of-service fact, and the leader's
                \* staged starts and fact with what their Txns check
    hist        \* history: completed and (with reads) ordered writes, reads, violation flags

vars == <<fage, cl, rate, run, rose, term, lnode, holding, stalled, timer, meas, evicting,
          req, rep, tver, fencedAt, acked, incs, nver, nint, reach, down, unreach, intv, liveAt,
          activated, actd, ctr, app, writes, lockHolder, lockGen, lockFloor, budget, ops, hist>>

leaderVars == <<rate, run, rose, term, lnode, holding, stalled, timer, meas, evicting>>
tableVars == <<tver, fencedAt, acked, incs, fage, ops>>
storageVars == <<nver, nint, reach, down, unreach, intv, liveAt, activated, actd, ctr, app>>

FirstClient == SetMin(Clients)
ClientRate == SetMin(Rates)
\* Ticks a client's rate window lasts: past it the window starts again (rate_window).
CapT == Cap \div ClientRate + 1
\* The leader's count after which a session is due, in its units: the lease, stretched by
\* the leader's rate over the client's once it has measured it from two renewals, and
\* DeadWait before that. The leader's timer saturates there. A stretch past DeadWait counts
\* as DeadWait: DeadWait is safe only while no leader's rate over a client's exceeds
\* DeadWait / SessionLease by more than the client's margin covers, so the configurations
\* that must pass set DeadWait to SessionLease times the fastest rate over the slowest.
Threshold(c) ==
    IF ~CountOnHolder THEN SessionLease
    ELSE IF meas[c] > 0
         THEN Max(SessionLease, Min(DeadWait, (SessionLease * meas[c] + ClientRate - 1) \div ClientRate))
    ELSE IF UnmeasuredWaitsDeadWait THEN DeadWait
    ELSE SessionLease
TCap == IF CountOnHolder THEN Max(SessionLease, DeadWait) ELSE SessionLease
\* The leader's measurement after it processes a renewal from the client.
Measured(c, n) == IF meas[c] < 0 THEN 0 ELSE rate[n]

Init ==
    /\ fage = [c \in Clients |-> 0]
    /\ cl = [c \in Clients |->
               [on |-> FALSE, age |-> 0, len |-> 0, out |-> -1, seq |-> 0,
                wkey |-> None, wn |-> 0, B |-> None, hs |-> 0, ra |-> 0, gt |-> 0,
                stopped |-> FALSE, crashed |-> FALSE, told |-> FALSE,
                holds |-> IF WithLock /\ c = FirstClient THEN 1 ELSE 0, inflight |-> 0,
                inc |-> 1, settled |-> TRUE, kinc |-> 1, late |-> 0, stale |-> 0, rd |-> 0, floor |-> 0, nv |-> 0]]
    /\ rate \in [Leaders -> Rates]
    /\ run = [n \in Leaders |-> 1]
    /\ rose = [n \in Leaders |-> FALSE]
    /\ term = 1
    /\ \E n \in Leaders : lnode = [t \in 1 .. MaxTerms |-> n]
    /\ holding = 1
    /\ stalled = FALSE
    /\ timer = [c \in Clients |-> 0]
    \* (not Windows) the first leader starts out having measured every client.
    /\ meas = [c \in Clients |-> IF Windows THEN -1 ELSE rate[lnode[1]]]
    /\ evicting = [c \in Clients |-> FALSE]
    /\ req = {} /\ rep = {}
    /\ tver = 0 /\ fencedAt = [c \in Clients |-> 0] /\ acked = 0
    /\ incs = [c \in Clients |-> [inc |-> 1, at |-> 0, pinc |-> 1, pat |-> 0]]
    /\ nver = [s \in Storage |-> 0] /\ nint = [s \in Storage |-> 1]
    /\ reach = [s \in Storage |-> TRUE] /\ down = {} /\ unreach = [s \in Storage |-> 0]
    /\ intv = 1 /\ liveAt = [k \in Intervals |-> IF k = 1 THEN Storage ELSE {}]
    /\ activated = 1 /\ actd = [s \in Storage |-> IF s = SetMin(Storage) THEN 1 ELSE 0]
    /\ ctr = [k \in Intervals |-> 0]
    /\ app = [s \in Storage |-> {}]
    /\ writes = {}
    /\ lockHolder = IF WithLock THEN FirstClient ELSE 0
    /\ lockGen = IF WithLock THEN 1 ELSE 0
    /\ lockFloor = 0
    /\ budget = [reboot |-> MaxReboots, rise |-> MaxRises, stop |-> MaxStops,
                 stall |-> MaxStalls, evict |-> MaxEvicts, crash |-> MaxCrashes,
                 part |-> MaxPartitions, w |-> MaxWrites, r |-> MaxReads, lost |-> MaxLost, restart |-> MaxRestarts,
                 unlock |-> MaxUnlocks]
    /\ ops = [fresh |-> NewSessions, fact |-> FALSE, head |-> None, starts |-> {}]
    /\ hist = [done |-> {}, fenceInLease |-> FALSE, fencedApplied |-> FALSE,
               misordered |-> FALSE, trip |-> FALSE, outApplied |-> FALSE,
               ordered |-> {}, kept |-> {}, reads |-> {}, readMissed |-> FALSE]

Leased(c) == cl[c].on /\ cl[c].age < cl[c].len
\* The client can act: its VM runs, its daemon is alive, and it has not learned of a fence.
Acting(c) == ~cl[c].stopped /\ ~cl[c].crashed /\ ~cl[c].told /\ c \notin ops.fresh
Live(c) == fencedAt[c] = 0
LeftTable(c) == fencedAt[c] # 0 /\ fencedAt[c] <= acked
FencedIn(v, c) == fencedAt[c] # 0 /\ fencedAt[c] <= v
\* A storage node holding version v refuses write w: its session is fenced, or w's incarnation
\* is older than the newest one v names, the last raise's or, below it, the one before (pinc,
\* committed at pat), which configurations of at most two restarts make exact.
Refused(v, w) == \/ FencedIn(v, w.c)
                 \/ incs[w.c].at # 0 /\ incs[w.c].at <= v /\ w.inc < incs[w.c].inc
                 \/ incs[w.c].pat # 0 /\ incs[w.c].pat <= v /\ w.inc < incs[w.c].pinc
Leader == lnode[term]
Active == holding = term /\ ~stalled
Primary(k) == IF liveAt[k] = {} THEN 0 ELSE SetMin(liveAt[k])

-----------------------------------------------------------------------------
\* Time.

\* One tick: every running clock advances by its node's rate. Time does not pass while the
\* leader owes a fence it can commit, an acknowledgment it can commit, or a down mark, or
\* while a reachable storage node lags the session table: those take well under a tick.
Due(c) == Live(c) /\ c \notin ops.fresh /\ timer[c] >= Threshold(c)
Urgent ==
    \/ Active /\ \E c \in Clients : Due(c)
    \/ Active /\ \E s \in Storage : reach[s] /\ nver[s] < tver
    \/ Active /\ tver > acked /\ \A s \in Storage : nver[s] >= tver \/ (s \in down /\ DownCountsAsAck)
    \/ Active /\ \E s \in Storage : ~reach[s] /\ s \notin down /\ unreach[s] >= DownAfter

Tick ==
    /\ ~Urgent
    /\ fage' = [c \in Clients |->
                  IF fencedAt[c] # 0 /\ Active /\ \A s \in Storage : reach[s] \/ s \in down
                  THEN Min(fage[c] + 1, 2) ELSE fage[c]]
    /\ cl' = [c \in Clients |->
                IF cl[c].stopped \/ c \in ops.fresh THEN cl[c]
                ELSE LET r == ClientRate IN
                     [cl[c] EXCEPT !.age = Sat(@ + r), !.out = IF @ < 0 THEN @ ELSE Sat(@ + r),
                                   !.hs = IF Windows THEN Sat(@ + r) ELSE @,
                                   !.ra = IF Windows THEN Sat(@ + r) ELSE @,
                                   !.gt = IF Windows THEN Min(@ + 1, CapT) ELSE @]]
    /\ rep' = IF Windows THEN {[m EXCEPT !.age = Min(@ + 1, CapT)] : m \in rep} ELSE rep
    /\ timer' = [c \in Clients |-> IF c \in ops.fresh THEN 0 ELSE Min(timer[c] + rate[Leader], TCap)]
    /\ unreach' = [s \in Storage |-> IF reach[s] THEN 0 ELSE Min(unreach[s] + 1, DownAfter)]
    /\ UNCHANGED <<rate, run, rose, term, lnode, holding, stalled, meas, evicting, req,
                   tver, fencedAt, acked, incs, nver, nint, reach, down, intv, liveAt, activated, actd, ctr, app, writes,
                   lockHolder, lockGen, lockFloor, budget, ops, hist>>

-----------------------------------------------------------------------------
\* The client's side of its session.

\* (not Windows) a renewal in one step, at a leader holding its lease: configurations that
\* check fencing rather than lease timing leave out the messages and the rate windows, so
\* the lease is counted from the leader's processing on equal clocks, and the leader has
\* measured the client.
RenewNow(c) ==
    /\ ~Windows /\ Acting(c) /\ Active /\ ~(evicting[c] /\ EvictWaitsLease)
    /\ IF Live(c)
       THEN /\ timer' = [timer EXCEPT ![c] = 0]
            /\ meas' = [meas EXCEPT ![c] = rate[Leader]]
            /\ cl' = [cl EXCEPT ![c].on = TRUE, ![c].age = 0,
                                ![c].len = LeaseLen(<<rate[Leader], ClientRate>>)]
       ELSE /\ cl' = [cl EXCEPT ![c].told = TRUE, ![c].on = FALSE, ![c].holds = 0,
                                   ![c].stale = cl[c].holds]
            /\ UNCHANGED <<timer, meas>>
    /\ UNCHANGED <<rate, run, rose, term, lnode, holding, stalled, evicting, req, rep,
                   tableVars, storageVars, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* The client sends a heartbeat naming its session; it keeps one renewal outstanding,
\* sending it again once both it and its answer are lost, and sends the next once a tick
\* has passed since its last grant arrived (rate_gap).
SendRenewal(c) ==
    /\ Windows /\ Acting(c)
    /\ cl[c].out < 0 \/ ~\E m \in req \cup rep : m.c = c
    /\ cl[c].wn = 0 \/ cl[c].ra >= ClientRate
    /\ cl' = [cl EXCEPT ![c].out = 0, ![c].seq = 1 - @]
    \* Requests carry unique numbers, so the client ignores any answer to an older one; the
    \* model drops those answers here and numbers requests with one bit.
    /\ req' = {m \in req : (D_(1,
                           m.c # c
                           ,
                           TRUE   
                           ) /\ (
                           m.c # c
                           ))
                                  } \cup {[c |-> c, seq |-> 1 - cl[c].seq]}
    /\ rep' = {m \in rep : (D_(2,
                           m.c # c
                           ,
                           TRUE   
                           ) /\ (
                           m.c # c
                           ))
                                  }
    /\ UNCHANGED <<leaderVars, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor,
                   budget, hist>>

\* An answer to the outstanding renewal arrives. A fenced session learns it and starts
\* over. Otherwise the answer is a grant from one leader node and run: the first grant of
\* a window gives no lease; later ones bound the leader's rate, pass the step check, and
\* give a lease counted from the renewal's send, lease_drift and the bound's excess early.
Answer(c, m) ==
    /\ m \in rep /\ m.c = c /\ Acting(c)
    /\ rep' = rep \ {m}
    /\ IF m.seq # cl[c].seq \/ cl[c].out < 0
       THEN UNCHANGED <<cl, hist>>
       ELSE IF m.fenced
       THEN cl' = [cl EXCEPT ![c].told = TRUE, ![c].on = FALSE, ![c].holds = 0,
                                   ![c].stale = cl[c].holds]
            /\ UNCHANGED hist
       ELSE IF ~m.ok
       THEN cl' = [cl EXCEPT ![c].out = -1] /\ UNCHANGED hist
       ELSE LET key == IF WindowPerRun THEN <<m.node, m.run>> ELSE <<"any">>
                from == IF CountFromSend THEN cl[c].out ELSE 0
                first == [cl[c] EXCEPT !.out = -1, !.wkey = key, !.wn = 1, !.B = None,
                                       !.hs = cl[c].out, !.ra = 0, !.gt = m.age]
                \* Units the leader's clock ran between the last grant taken and this one.
                g == Max(0, cl[c].gt - m.age) * m.rate
                bound == IF ~Windows THEN <<m.rate, ClientRate>>
                         ELSE IF cl[c].B # None THEN cl[c].B
                         ELSE <<g, cl[c].ra - cl[c].out>>
                tripped == Windows /\ cl[c].B # None /\ Trips(g, cl[c].hs, cl[c].B)
            IN IF Windows /\ (cl[c].wkey # key \/ cl[c].wn = 0 \/ cl[c].hs >= Cap
                              \/ cl[c].gt >= CapT
                              \/ (cl[c].B = None /\ cl[c].ra <= cl[c].out))
               THEN cl' = [cl EXCEPT ![c] = first] /\ UNCHANGED hist
               ELSE IF tripped
               THEN /\ cl' = [cl EXCEPT ![c] = [first EXCEPT !.on = FALSE]]
                    /\ hist' = [hist EXCEPT !.trip = TRUE]
               ELSE /\ cl' = [cl EXCEPT ![c].out = -1, ![c].wn = 2, ![c].B = bound,
                                        ![c].hs = cl[c].out, ![c].ra = 0, ![c].gt = m.age,
                                        ![c].on = LeaseLen(bound) > 0,
                                        ![c].age = from, ![c].len = LeaseLen(bound)]
                    /\ UNCHANGED hist
    /\ UNCHANGED <<leaderVars, req, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor,
                   budget>>

\* The client's virtual machine stops with every clock frozen, or continues. On Resumed
\* the client ends its leases and restarts its rate windows.
Stop(c) ==
    /\ ~cl[c].stopped /\ ~cl[c].crashed /\ budget.stop > 0
    /\ cl' = [cl EXCEPT ![c].stopped = TRUE]
    /\ budget' = [budget EXCEPT !.stop = @ - 1]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockHolder,
                   lockGen, lockFloor, hist>>

Resume(c) ==
    /\ cl[c].stopped
    /\ cl' = [cl EXCEPT ![c].stopped = FALSE,
                        ![c].on = IF EndOnResumed THEN FALSE ELSE @,
                        ![c].out = IF EndOnResumed THEN -1 ELSE @,
                        ![c].wn = IF EndOnResumed THEN 0 ELSE @,
                        ![c].B = IF EndOnResumed THEN None ELSE @]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockHolder,
                   lockGen, lockFloor, budget, hist>>

\* The client daemon dies for good and stops renewing.
CrashClient(c) ==
    /\ ~cl[c].crashed /\ budget.crash > 0
    /\ cl' = [cl EXCEPT ![c].crashed = TRUE, ![c].on = FALSE]
    /\ budget' = [budget EXCEPT !.crash = @ - 1]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockHolder,
                   lockGen, lockFloor, hist>>

\* The client daemon dies and a successor resumes its session, and its lock, under a new
\* incarnation, with no lease until a renewal; the dead daemon's writes in flight can still land.
\* The successor's floor is its predecessor's, handed over with the lock (with the rule off, its
\* node's version as of the last grant, nv: the lock's floor is lost).
\* A daemon that dies releasing the lock, its writes answered, as a release commits them first,
\* leaves its unlock in flight, to land at any later step; the successor holds the lock no more
\* and serves the unlock again (Release).
RestartClient(c) ==
    /\ Acting(c) /\ Live(c) /\ budget.restart > 0
    /\ \E releasing \in IF lockHolder = c /\ ~\E w \in writes : w.c = c THEN BOOLEAN ELSE {FALSE} :
        cl' = [cl EXCEPT ![c].inc = @ + 1, ![c].settled = FALSE, ![c].on = FALSE, ![c].out = -1,
                         ![c].wn = 0, ![c].B = None,
                         ![c].floor = IF HandoffKeepsFloor THEN @ ELSE cl[c].nv,
                         ![c].late = IF releasing THEN cl[c].inc ELSE 0,
                         ![c].holds = IF releasing THEN 0 ELSE @]
    /\ budget' = [budget EXCEPT !.restart = @ - 1]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor,
                   hist>>

\* An answer names the successor's incarnation, once its version is acknowledged. The successor
\* rewrites the lock key it holds to name its own incarnation.
Settle(c) ==
    /\ Acting(c) /\ Active /\ ~cl[c].settled /\ incs[c].inc = cl[c].inc
    /\ IncAfterAck => incs[c].at <= acked
    /\ cl' = [cl EXCEPT ![c].settled = TRUE,
                        ![c].kinc = IF lockHolder = c THEN cl[c].inc ELSE @]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor,
                   budget, hist>>

\* A settled successor gives back the lock its predecessor held, as it closes the
\* predecessor's files, once its own writes are answered. The predecessor's writes may still
\* land on a storage node counted as acknowledging its incarnation through a down mark, so the
\* release raises the lock's floor to a version that such a node must hold before it orders the
\* next holder's write, and then refuses the older incarnation's: the version of a table the
\* successor's node holds that lists its incarnation, at least the one that committed it, at
\* most the newest. The node's acknowledged version, read as the release's scan returns, may lag
\* it: that scan may return before the successor settles, and its node's table lag the leader's.
Release(c) ==
    /\ WithLock /\ lockHolder = c /\ Acting(c) /\ cl[c].settled /\ cl[c].inc > 1
    /\ ~\E w \in writes : w.c = c /\ w.inc = cl[c].inc
    /\ lockHolder' = 0
    /\ cl' = [cl EXCEPT ![c].holds = 0]
    /\ \E v \in IF ReleaseFloorListsInc THEN incs[c].at .. tver ELSE cl[c].floor .. acked :
          lockFloor' = IF ReleaseKeepsFloor THEN Max(lockFloor, v) ELSE lockFloor
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockGen, budget, hist>>

\* A settled successor lowers the lock its predecessor held to shared (SQLite's commit, a
\* flock from exclusive to shared): it keeps reading under it, and the next client may take
\* it, as after a release. The predecessor's writes may still land, so the downgrade raises
\* the lock's floor as the release does. Only reads tell a downgrade from a release.
Downgrade(c) ==
    /\ MaxReads > 0 /\ WithLock /\ lockHolder = c /\ Acting(c) /\ cl[c].settled /\ cl[c].inc > 1
    /\ ~\E w \in writes : w.c = c /\ w.inc = cl[c].inc
    /\ lockHolder' = 0
    /\ cl' = [cl EXCEPT ![c].holds = 0, ![c].rd = cl[c].holds]
    /\ \E v \in incs[c].at .. tver :
          lockFloor' = IF DowngradeKeepsFloor THEN Max(lockFloor, v) ELSE lockFloor
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockGen, budget, hist>>

\* The dead daemon's unlock lands, and frees the key if it is still the session's.
LateUnlock(c) ==
    /\ WithLock /\ cl[c].late # 0 /\ lockHolder = c
    /\ UnlockChecksInc => cl[c].kinc = cl[c].late
    /\ lockHolder' = 0
    /\ cl' = [cl EXCEPT ![c].late = 0]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockGen, lockFloor, budget, hist>>

-----------------------------------------------------------------------------
\* The control plane.

\* The successor's heartbeat names its incarnation, above the table's: the leader commits it
\* as a new session-table version.
RaiseInc(c) ==
    /\ Active /\ Acting(c) /\ Live(c) /\ cl[c].inc > incs[c].inc
    /\ tver' = tver + 1
    /\ incs' = [incs EXCEPT ![c] = [inc |-> cl[c].inc, at |-> tver + 1, pinc |-> incs[c].inc, pat |-> incs[c].at]]
    /\ UNCHANGED <<cl, leaderVars, req, rep, fencedAt, acked, fage, ops, storageVars, writes,
                   lockHolder, lockGen, lockFloor, budget, hist>>

\* The leader of term t processes a renewal: a fenced session hears so; a session being
\* evicted is not renewed; any other has its timer restarted. The answer carries the
\* node's run; its age in flight stands for the leader's raw clock reading it carries.
Renew(t, m) ==
    /\ m \in req /\ t <= term
    /\ ~stalled \/ t # term
    /\ IF AnswerWithLease THEN holding = t /\ t = term ELSE TRUE
    /\ LET n == lnode[t] IN
       /\ req' = req \ {m}
       /\ rep' = rep \cup {[c |-> m.c, seq |-> m.seq, node |-> n, run |-> run[n],
                            age |-> 0, rate |-> rate[n], fenced |-> ~Live(m.c),
                            ok |-> Live(m.c) /\ ~(evicting[m.c] /\ EvictWaitsLease)]}
       /\ IF Live(m.c) /\ ~(evicting[m.c] /\ EvictWaitsLease) /\ t = term
          THEN /\ timer' = [timer EXCEPT ![m.c] = 0]
               /\ meas' = [meas EXCEPT ![m.c] = Measured(m.c, n)]
          ELSE UNCHANGED <<timer, meas>>
    /\ UNCHANGED <<cl, rate, run, rose, term, lnode, holding, stalled, evicting, tableVars,
                   storageVars, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* The leader commits every session due at this moment as one new session-table version.
\* No client may still hold its lease when its fence commits.
FenceDue ==
    /\ Active
    /\ \E c \in Clients : Due(c)
    /\ LET due == {c \in Clients : (D_(16,
                                   Due(c)
                                   ,
                                   TRUE  
                                   ) /\ (
                                   Due(c)
                                   ))
                                         } IN
       /\ tver' = tver + 1
       /\ fencedAt' = [c \in Clients |-> IF c \in due THEN tver + 1 ELSE fencedAt[c]]
       /\ hist' = [hist EXCEPT !.fenceInLease = @ \/ \E c \in due : Leased(c) /\ ~cl[c].stopped]
    /\ UNCHANGED <<cl, leaderVars, req, rep, acked, incs, fage, storageVars, writes, lockHolder,
                   lockGen, lockFloor, budget, ops>>

\* An owner asks the control plane to evict a session that left a recall unanswered. The
\* leader stops renewing it and fences it once its lease has run out; with the rule off,
\* it fences it at once.
Evict(c) ==
    /\ Active /\ Live(c) /\ c \notin ops.fresh /\ ~evicting[c] /\ budget.evict > 0
    /\ budget' = [budget EXCEPT !.evict = @ - 1]
    /\ evicting' = [evicting EXCEPT ![c] = TRUE]
    /\ IF EvictWaitsLease
       THEN UNCHANGED <<tver, fencedAt, hist>>
       ELSE /\ tver' = tver + 1
            /\ fencedAt' = [fencedAt EXCEPT ![c] = tver + 1]
            /\ hist' = [hist EXCEPT !.fenceInLease = @ \/ (Leased(c) /\ ~cl[c].stopped)]
    /\ UNCHANGED <<cl, rate, run, rose, term, lnode, holding, stalled, timer, meas,
                   req, rep, acked, incs, fage, storageVars, writes, lockHolder, lockGen, lockFloor, ops>>

\* Once every storage node holds the version, or is marked down, it is committed as
\* acknowledged and its fenced sessions leave the table.
AckCommit ==
    /\ Active /\ tver > acked
    /\ \A s \in Storage :
         \/ nver[s] >= tver
         \/ s \in down /\ DownCountsAsAck
         \/ ~AckNeedsEveryNode /\ ~reach[s]
    /\ acked' = tver
    /\ UNCHANGED <<cl, leaderVars, req, rep, tver, fencedAt, incs, fage, storageVars, writes,
                   lockHolder, lockGen, lockFloor, budget, ops, hist>>

\* The leader's lease ends: it crashed, was partitioned from the voters, or stalled.
LoseLease ==
    /\ holding = term /\ term < MaxTerms
    /\ holding' = 0
    /\ UNCHANGED <<cl, rate, run, rose, term, lnode, stalled, timer, meas, evicting,
                   req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* A new leader is elected once no leader lease runs, and holds its lease. It gives every
\* live session a full lease from now, with no measurement yet; with the rule off, it counts
\* each from the last renewal it can see, which is none, since renewals live only in the
\* old leader's memory.
Elect(n) ==
    /\ holding = 0 /\ term < MaxTerms
    /\ term' = term + 1
    /\ lnode' = [lnode EXCEPT ![term + 1] = n]
    /\ holding' = term + 1
    /\ stalled' = FALSE
    /\ timer' = IF FullLeaseOnFailover THEN [c \in Clients |-> 0]
                ELSE [c \in Clients |-> TCap]
    /\ meas' = [c \in Clients |-> -1]
    /\ evicting' = [c \in Clients |-> FALSE]
    /\ UNCHANGED <<cl, rate, run, rose, req, rep, tableVars, storageVars, writes,
                   lockHolder, lockGen, lockFloor, budget, hist>>

\* A control-plane node reboots: a new boot, and so a new run, possibly at another raw rate.
\* If it led, its leader lease is gone with it.
Reboot(n) ==
    /\ budget.reboot > 0 /\ (Leader = n => term < MaxTerms)
    /\ budget' = [budget EXCEPT !.reboot = @ - 1]
    /\ run' = [run EXCEPT ![n] = @ + 1]
    /\ \E r \in Rates : rate' = [rate EXCEPT ![n] = r]
    /\ rose' = [rose EXCEPT ![n] = FALSE]
    /\ holding' = IF Leader = n THEN 0 ELSE holding
    /\ UNCHANGED <<cl, term, lnode, stalled, timer, meas, evicting, req, rep, tableVars,
                   storageVars, writes, lockHolder, lockGen, lockFloor, hist>>

\* A node's raw rate rises within the lease margin's headroom, as a clocksource switch or
\* a migration does, once per boot.
Rise(n) ==
    /\ budget.rise > 0 /\ ~rose[n]
    /\ (rate[n] + 1) * 2 * DriftDen <= rate[n] * (2 * DriftDen + DriftNum)
    /\ budget' = [budget EXCEPT !.rise = @ - 1]
    /\ rate' = [rate EXCEPT ![n] = @ + 1]
    /\ rose' = [rose EXCEPT ![n] = TRUE]
    /\ UNCHANGED <<cl, run, term, lnode, holding, stalled, timer, meas, evicting,
                   req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor, hist>>

\* The leader's loop stalls; when it runs again it restarts every session's timer rather
\* than expire sessions it could not hear.
Stall ==
    /\ ~stalled /\ budget.stall > 0
    /\ stalled' = TRUE
    /\ budget' = [budget EXCEPT !.stall = @ - 1]
    /\ UNCHANGED <<cl, rate, run, rose, term, lnode, holding, timer, meas, evicting,
                   req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor, hist>>

Wake ==
    /\ stalled
    /\ stalled' = FALSE
    /\ timer' = [c \in Clients |-> 0]
    /\ UNCHANGED <<cl, rate, run, rose, term, lnode, holding, meas, evicting, req, rep,
                   tableVars, storageVars, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* A renewal or an answer is lost.
Lose ==
    /\ budget.lost > 0
    /\ budget' = [budget EXCEPT !.lost = @ - 1]
    /\ \/ \E m \in req : req' = req \ {m} /\ UNCHANGED rep
       \/ \E m \in rep : rep' = rep \ {m} /\ UNCHANGED req
    /\ UNCHANGED <<cl, leaderVars, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor, hist>>

-----------------------------------------------------------------------------
\* Storage nodes and the PG.

\* A storage node the control plane reaches applies the newest session-table version, and
\* from then on rejects the fenced sessions' writes; its heartbeat acknowledges it.
ApplyTable(s) ==
    /\ reach[s] /\ nver[s] < tver
    /\ nver' = [nver EXCEPT ![s] = tver]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nint, reach, down, unreach, intv,
                   liveAt, activated, actd, ctr, app, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* A storage node the control plane reaches adopts the PG's current interval.
AdoptInterval(s) ==
    /\ reach[s] /\ nint[s] < intv
    /\ nint' = [nint EXCEPT ![s] = intv]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nver, reach, down, unreach, intv,
                   liveAt, activated, actd, ctr, app, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* A storage node is partitioned from the control plane, but not from clients or the
\* other storage nodes; or the partition heals.
Partition(s) ==
    /\ reach[s] /\ budget.part > 0
    /\ reach' = [reach EXCEPT ![s] = FALSE]
    /\ budget' = [budget EXCEPT !.part = @ - 1]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nver, nint, down, unreach, intv,
                   liveAt, activated, actd, ctr, app, writes, lockHolder, lockGen, lockFloor, hist>>

Heal(s) ==
    /\ ~reach[s]
    /\ reach' = [reach EXCEPT ![s] = TRUE]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nver, nint, down, unreach, intv,
                   liveAt, activated, actd, ctr, app, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* After node_down_after without a heartbeat, the leader commits a down mark, which starts
\* a new interval of the PG.
MarkDown(s) ==
    /\ Active /\ ~reach[s] /\ s \notin down /\ unreach[s] >= DownAfter /\ intv < MaxIntv
    /\ down' = down \cup {s}
    /\ intv' = intv + 1
    /\ liveAt' = [liveAt EXCEPT ![intv + 1] = Storage \ (down \cup {s})]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nver, nint, reach, unreach,
                   activated, actd, ctr, app, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* A down node heard from again is marked up, in a new interval, whatever session-table
\* version it holds: FloorBeforeOrder keeps a next lock holder's writes from being ordered
\* there before it holds the version that freed the lock.
MarkUp(s) ==
    /\ Active /\ reach[s] /\ s \in down /\ intv < MaxIntv
    /\ down' = down \ {s}
    /\ intv' = intv + 1
    /\ liveAt' = [liveAt EXCEPT ![intv + 1] = Storage \ (down \ {s})]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nver, nint, reach, unreach,
                   activated, actd, ctr, app, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* The interval's primary activates it once it has peered: every interval since the last
\* activated one had a live member adopt this one, so none of their writes can complete.
\* Its peering may keep any write ordered in the interval activated before, a failed one
\* included, since the primary that ordered it holds it; one ordered in an older interval
\* than that was left out of that interval's peering already.
Activate ==
    /\ activated < intv /\ Primary(intv) # 0 /\ nint[Primary(intv)] = intv
    /\ PeeringStops =>
         \A j \in activated .. intv - 1 : liveAt[j] = {} \/ \E s \in liveAt[j] : nint[s] > j
    /\ activated' = intv
    /\ actd' = [actd EXCEPT ![Primary(intv)] = intv]
    /\ LET kept == {o \in hist.ordered : (D_(17,
                                         o.tag >= activated
                                         ,
                                         TRUE              
                                         ) /\ (
                                         o.tag >= activated
                                         ))
                                                           }
       IN hist' = [hist EXCEPT !.kept = @ \cup {o.id : o \in kept},
                               !.readMissed = @ \/ \E r \in hist.reads, o \in kept :
                                                         o.gen < r.gen /\ o.id \notin r.base]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nver, nint, reach, down, unreach,
                   intv, liveAt, ctr, app, writes, lockHolder, lockGen, lockFloor, budget>>

-----------------------------------------------------------------------------
\* Writes and the lock.

SameNode(c, d) == c \in OnNode <=> d \in OnNode

\* The lock generations an application of c's node relies on after the session that held
\* the lock learned of its fence; it writes under one through c until it lets go.
Stale(c) == {cl[d].stale : d \in {d \in Clients : (D_(18,
                                                  SameNode(c, d)
                                                  ,
                                                  TRUE          
                                                  ) /\ (
                                                  SameNode(c, d)
                                                  ))
                                                                }} \ {0}

\* A client holding the lock, or the node's application still relying on a fenced session's
\* lock, under the client's lease writes through the primary of whichever interval since the
\* last activated one its placement table shows, tagged with that interval and with the
\* session-table floor of its lock, and late if its node is out of service. While such an
\* application relies on one the client writes nothing.
Write(c) ==
    /\ Acting(c) /\ Leased(c) /\ cl[c].inflight < MaxInFlight
    /\ budget.w > 0
    /\ ~(RefuseWhileStale /\ Stale(c) # {})
    /\ \E g \in ({cl[c].holds} \cup Stale(c)) \ {0}, j \in activated .. intv :
       /\ Primary(j) # 0
       /\ budget' = [budget EXCEPT !.w = @ - 1]
       /\ writes' = writes \cup {[id |-> budget.w, c |-> c, gen |-> g, tag |-> j,
                                  at |-> Primary(j), st |-> "net", v |-> <<0, 0>>, acks |-> {},
                                  base |-> {}, inc |-> cl[c].inc, floor |-> cl[c].floor, ov |-> 0,
                                  late |-> ops.fact /\ c \in OnNode]}
    /\ cl' = [cl EXCEPT ![c].inflight = @ + 1]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, lockHolder, lockGen, lockFloor, hist>>

\* A write reaches its primary, which refuses one tagged with an older interval, fetches a
\* newer table first, and otherwise queues it (checking the fence here too).
Arrive(w) ==
    /\ w \in writes /\ w.st = "net" /\ w.tag <= nint[w.at]
    /\ writes' = (writes \ {w}) \cup
                 {[w EXCEPT !.st = IF w.tag < nint[w.at] \/ Refused(nver[w.at], w)
                                   THEN "ended" ELSE "queued"]}
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, storageVars, lockHolder, lockGen, lockFloor,
                   budget, hist>>

\* A write completes when its primary commits it, once every live member of its interval holds
\* it, whenever its answer then reaches the client. A completed write of an older lock
\* generation must be ordered before every completed write of a newer one, in its version and
\* in the history (base) its primary held when it ordered the newer one.
Completes(w) ==
    [hist EXCEPT
       !.done = @ \cup {[gen |-> w.gen, v |-> w.v, id |-> w.id, base |-> w.base]},
       !.readMissed = @ \/ \E r \in hist.reads : r.gen > w.gen /\ w.id \notin r.base,
       !.misordered = @ \/ \E d \in hist.done :
            \/ d.gen > w.gen /\ w.id \notin d.base
            \/ d.gen < w.gen /\ d.id \notin w.base
            \/ d.gen < w.gen /\ (d.v[1] > w.v[1] \/ (d.v[1] = w.v[1] /\ d.v[2] > w.v[2]))]
Held(w, acks) == liveAt[w.tag] \ {w.at} \subseteq acks

\* A write every live member holds waits for its primary's commit (Commit). Only a read sees
\* that lag or the version a write was ordered on, so with MaxReads = 0 a write commits in the
\* step its last member stores it and notes no version: every other property reads a write's
\* completion only in pairs, whichever completes second, and its answer can lag anyway.
Reads == MaxReads > 0
HeldSt == IF Reads THEN "held" ELSE "ended"

\* The primary orders a queued write in the interval it itself activated, checking the fence
\* then, and applies it. A write it held across an interval change is ordered again only if
\* it led every interval since, one with no live member included; otherwise it is refused. It
\* orders none whose floor is above the session-table version it holds: it fetches the table
\* first. The write notes that version (ov).
Order(w) ==
    /\ w \in writes /\ w.st = "queued"
    /\ LET p == w.at
           k == nint[p]
           other == \E j \in w.tag + 1 .. k : Primary(j) # p
           fenced == CheckWhenOrdered /\ Refused(nver[p], w)
           \* Peering brought every write a reached member holds into p's history; the
           \* model takes every write any member has applied, which only weakens the check.
           w2 == [w EXCEPT !.tag = k, !.v = <<k, ctr[k] + 1>>, !.ov = IF Reads THEN nver[p] ELSE 0,
                           !.base = UNION {app[s] : s \in Storage}]
       IN /\ Primary(k) = p /\ actd[p] = k
          /\ FloorBeforeOrder => nver[p] >= w.floor
          /\ IF other \/ fenced
             THEN writes' = (writes \ {w}) \cup {[w EXCEPT !.st = "ended"]}
                  /\ UNCHANGED <<ctr, app, hist>>
             ELSE /\ ctr' = [ctr EXCEPT ![k] = @ + 1]
                  /\ writes' = (writes \ {w}) \cup
                               {[w2 EXCEPT !.st = IF Held(w2, {}) THEN HeldSt ELSE "replicating"]}
                  /\ app' = [app EXCEPT ![p] = @ \cup {w.id}]
                  /\ LET h == IF Held(w2, {}) /\ ~Reads THEN Completes(w2) ELSE hist
                     IN hist' = [h EXCEPT !.fencedApplied = @ \/ Refused(nver[p], w),
                                          !.outApplied = @ \/ w.late,
                                          !.ordered = IF Reads THEN @ \cup {[id |-> w.id, gen |-> w.gen, tag |-> k]}
                                                      ELSE @]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nver, nint, reach, down, unreach,
                   intv, liveAt, activated, actd, lockHolder, lockGen, lockFloor, budget>>

\* A member receives the replicated write: it refuses an older interval, fetches a newer
\* table first, checks the fence, and stores and acknowledges it.
Replicate(w, s) ==
    /\ w \in writes /\ w.st = "replicating"
    /\ s \in liveAt[w.tag] \ ({w.at} \cup w.acks) /\ w.tag <= nint[s]
    /\ IF w.tag < nint[s] \/ (ReplicaChecks /\ Refused(nver[s], w))
       THEN writes' = (writes \ {w}) \cup {[w EXCEPT !.st = "ended"]} /\ UNCHANGED <<app, hist>>
       ELSE LET acks == w.acks \cup {s}
                h == IF Held(w, acks) /\ ~Reads THEN Completes(w) ELSE hist
            IN /\ writes' = (writes \ {w}) \cup
                            {[w EXCEPT !.acks = acks, !.st = IF Held(w, acks) THEN HeldSt ELSE @]}
               /\ app' = [app EXCEPT ![s] = @ \cup {w.id}]
               /\ hist' = [h EXCEPT !.fencedApplied = @ \/ Refused(nver[s], w),
                                    !.outApplied = @ \/ w.late]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, nver, nint, reach, down, unreach,
                   intv, liveAt, activated, actd, ctr, lockHolder, lockGen, lockFloor, budget>>

\* The primary commits a write every live member holds once their answers reach it, whatever
\* session table it holds by then: the table applies to writes it has yet to order.
Commit(w) ==
    /\ w \in writes /\ w.st = "held"
    /\ writes' = (writes \ {w}) \cup {[w EXCEPT !.st = "ended"]}
    /\ hist' = Completes(w)
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, storageVars, lockHolder, lockGen, lockFloor, budget>>

\* A read returns the committed writes and those an activation kept.
ReadBase == {d.id : d \in hist.done} \cup hist.kept

\* A write ordered in interval k failed: it ended neither committed nor still replicating, so k
\* is ending and peering of the next interval decides whether the write stays.
Failed(k) ==
    \E o \in hist.ordered :
        /\ o.tag = k /\ o.id \notin {d.id : d \in hist.done}
        /\ ~\E w \in writes : w.id = o.id /\ w.st \in {"replicating", "held"}

\* A client that may write under a lock reads through the primary of whichever interval since
\* the last activated one its table shows, which answers while it serves its own interval. It
\* serves none whose floor is above the session-table version it holds: it fetches the table
\* first; nor while a write it ordered on an older version than the floor has yet to commit or
\* end; nor one with a floor while its interval is ending over a failed write. A shared lock
\* (rd) reads as the lock does.
Read(c) ==
    /\ budget.r > 0 /\ Acting(c) /\ Leased(c)
    /\ ~(RefuseWhileStale /\ Stale(c) # {})
    /\ \E g \in ({cl[c].holds, cl[c].rd} \cup Stale(c)) \ {0}, j \in activated .. intv :
       LET p == Primary(j)
           k == nint[p]
       IN /\ p # 0 /\ j <= k /\ Primary(k) = p /\ actd[p] = k
          /\ FloorBeforeRead => nver[p] >= cl[c].floor
          /\ SettleBeforeRead =>
               \A w \in writes : w.at = p /\ w.st \in {"replicating", "held"} => w.ov >= cl[c].floor
          /\ StopReadsOnFail /\ cl[c].floor # 0 => ~Failed(k)
          /\ budget' = [budget EXCEPT !.r = @ - 1]
          /\ hist' = [hist EXCEPT !.reads = @ \cup {[gen |-> g, base |-> ReadBase]}]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor>>

\* An application relying on the lock of a session that learned of its fence lets go of it,
\* as its close or unlock does.
LetGo(c) ==
    /\ cl[c].stale # 0
    /\ cl' = [cl EXCEPT ![c].stale = 0]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockHolder, lockGen, lockFloor,
                   budget, hist>>

\* The answer to a completed or refused write returns to its client.
Answered(w) ==
    /\ w \in writes /\ w.st = "ended"
    /\ writes' = writes \ {w}
    /\ cl' = [cl EXCEPT ![w.c].inflight = @ - 1]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, lockHolder, lockGen, lockFloor,
                   budget, hist>>

\* The next client takes the lock once the table its node holds, acknowledged at v, shows the
\* holder's session gone (with the rule off, once its fence commits), or once no session
\* holds it; the next holder deletes the old key, and its own names its incarnation. v may lag
\* the newest acknowledged version but never the client's last floor; nv keeps it while a restart needs it. A grant that deletes a
\* fenced holder's key raises the lock's floor key to v, and the holder's writes name the
\* larger of v and the floor key as their floor. A lock has two holders, and one more for
\* each restart and each unlock.
Grant(c) ==
    /\ WithLock /\ lockHolder # c /\ Acting(c) /\ Live(c)
    /\ lockGen < 2 + MaxRestarts + MaxUnlocks
    /\ \E v \in cl[c].floor .. acked :
       /\ \/ lockHolder = 0
          \/ lockHolder # 0 /\ IF ReleaseOnAck THEN FencedIn(v, lockHolder) ELSE ~Live(lockHolder)
       /\ cl' = [cl EXCEPT ![c].holds = lockGen + 1, ![c].kinc = cl[c].inc, ![c].nv = IF HandoffKeepsFloor THEN 0 ELSE v,
                           ![c].floor = IF LockKeepsFloor THEN Max(v, lockFloor) ELSE v]
       /\ lockFloor' = IF LockKeepsFloor /\ lockHolder # 0 THEN Max(v, lockFloor) ELSE lockFloor
    /\ lockHolder' = c
    /\ lockGen' = lockGen + 1
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, budget, hist>>

\* A live holder unlocks once its writes are answered: its unlock deletes its key.
Unlock(c) ==
    /\ WithLock /\ lockHolder = c /\ Acting(c) /\ cl[c].holds # 0 /\ budget.unlock > 0
    /\ ~\E w \in writes : w.c = c
    /\ lockHolder' = 0
    /\ cl' = [cl EXCEPT ![c].holds = 0]
    /\ budget' = [budget EXCEPT !.unlock = @ - 1]
    /\ UNCHANGED <<leaderVars, req, rep, tableVars, storageVars, writes, lockGen, lockFloor, hist>>

-----------------------------------------------------------------------------
\* New sessions and the out-of-service fact.

\* The session table's head, which every session Txn checks: the next ID, here the sessions
\* started, the version and the acknowledged version.
Head == <<ops.fresh, tver, acked>>

\* A fenced client asks to start a new session. The leader refuses it from a node out of
\* service, and otherwise stages it in a Txn that checks the node's out-of-service key.
StageStart(c) ==
    /\ Active /\ c \in ops.fresh
    /\ \E d \in Clients \ ops.fresh : SameNode(c, d) /\ cl[d].told /\ ~cl[d].stopped /\ ~cl[d].crashed
    /\ ~\E x \in ops.starts : x.c = c
    /\ ~(RefuseStarts /\ c \in OnNode /\ ops.fact)
    /\ ops' = [ops EXCEPT !.starts = @ \cup {[c |-> c, fact |-> ops.fact]}]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tver, fencedAt, acked, incs, fage, storageVars, writes,
                   lockHolder, lockGen, lockFloor, budget, hist>>

\* The staged start commits, unless the out-of-service key changed since the leader read it.
CommitStart(x) ==
    /\ Active /\ x \in ops.starts
    /\ IF StartChecksFact /\ x.c \in OnNode /\ x.fact # ops.fact
       THEN /\ ops' = [ops EXCEPT !.starts = @ \ {x}]
            /\ UNCHANGED timer
       ELSE /\ ops' = [ops EXCEPT !.starts = @ \ {x}, !.fresh = @ \ {x.c}]
            /\ timer' = [timer EXCEPT ![x.c] = 0]
    /\ UNCHANGED <<cl, rate, run, rose, term, lnode, holding, stalled, meas, evicting, req, rep,
                   tver, fencedAt, acked, incs, fage, storageVars, writes, lockHolder, lockGen, lockFloor, budget, hist>>

\* The operator marks the node out of service. The leader refuses unless every session of
\* the node has been fenced and has left the table, and stages the fact in a Txn that
\* checks the head it saw.
StageFact ==
    /\ Active /\ OnNode # {} /\ ~ops.fact /\ ops.head = None
    /\ \A c \in OnNode \ ops.fresh : LeftTable(c)
    /\ ops' = [ops EXCEPT !.head = Head]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tver, fencedAt, acked, incs, fage, storageVars, writes,
                   lockHolder, lockGen, lockFloor, budget, hist>>

\* The staged fact commits, unless the head changed, as a start that committed since the
\* leader's check changes it; the operator's command then asks the leader again.
CommitFact ==
    /\ Active /\ ops.head # None
    /\ ops' = [ops EXCEPT !.head = None,
                          !.fact = ~FactChecksHead \/ ops.head = Head]
    /\ UNCHANGED <<cl, leaderVars, req, rep, tver, fencedAt, acked, incs, fage, storageVars, writes,
                   lockHolder, lockGen, lockFloor, budget, hist>>

-----------------------------------------------------------------------------

Next ==
    \/ Tick
    \/ \E c \in Clients : \/ SendRenewal(c) \/ RenewNow(c) \/ Stop(c) \/ Resume(c) \/ CrashClient(c)
                          \/ Evict(c) \/ Write(c) \/ Read(c) \/ Grant(c) \/ StageStart(c)
                          \/ RestartClient(c) \/ Settle(c) \/ Release(c) \/ Downgrade(c)
                          \/ RaiseInc(c)
                          \/ LateUnlock(c) \/ LetGo(c) \/ Unlock(c)
    \/ \E c \in Clients, m \in rep : Answer(c, m)
    \/ \E t \in 1 .. MaxTerms, m \in req : Renew(t, m)
    \/ FenceDue \/ AckCommit \/ LoseLease \/ Stall \/ Wake \/ Lose \/ Activate
    \/ \E x \in ops.starts : CommitStart(x)
    \/ StageFact \/ CommitFact
    \/ \E n \in Leaders : Elect(n) \/ Reboot(n) \/ Rise(n)
    \/ \E s \in Storage : \/ ApplyTable(s) \/ AdoptInterval(s) \/ Partition(s) \/ Heal(s)
                          \/ MarkDown(s) \/ MarkUp(s)
    \/ \E w \in writes : \/ Arrive(w) \/ Order(w) \/ Commit(w) \/ Answered(w)
                         \/ \E s \in Storage : Replicate(w, s)

Spec == Init /\ [][Next]_vars

\* Liveness: time passes, the leader commits and acknowledges fences, storage nodes apply
\* tables, down marks are committed and leaders get elected.
FairSpec ==
    /\ Spec
    /\ WF_vars(Tick) /\ WF_vars(FenceDue) /\ WF_vars(AckCommit) /\ WF_vars(Wake)
    /\ \A n \in Leaders : WF_vars(Elect(n))
    /\ \A s \in Storage : WF_vars(ApplyTable(s)) /\ WF_vars(MarkDown(s)) /\ WF_vars(Heal(s))

-----------------------------------------------------------------------------
\* Properties.

TypeOK ==
    (D_(3,
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ,
    /\ TRUE                   /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ) /\ D_(4,
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ,
    /\ term \in 1 .. MaxTerms /\ TRUE                     
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ) /\ D_(5,
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ,
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ TRUE                          /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ) /\ D_(6,
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ,
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ TRUE         
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ) /\ D_(7,
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ,
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ TRUE                                                  
    ) /\ (
    /\ term \in 1 .. MaxTerms /\ holding \in 0 .. MaxTerms
    /\ fencedAt \in [Clients -> Nat] /\ acked <= tver
    /\ \A c \in Clients : cl[c].inflight \in 0 .. MaxInFlight
    ))
                                                             

\* No fence commits while the client's own lease still runs.
NoFenceWhileLeased ==
    (D_(8,
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ ~cl[c].stopped /\ ~cl[c].told)
    ,
    /\ TRUE              
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ ~cl[c].stopped /\ ~cl[c].told)
    ) /\ D_(9,
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ ~cl[c].stopped /\ ~cl[c].told)
    ,
    /\ ~hist.fenceInLease
    /\ TRUE                                                                        
    ) /\ D_(10,
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ ~cl[c].stopped /\ ~cl[c].told)
    ,
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(TRUE      /\ ~cl[c].stopped /\ ~cl[c].told)
    ) /\ D_(11,
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ ~cl[c].stopped /\ ~cl[c].told)
    ,
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ TRUE           /\ ~cl[c].told)
    ) /\ D_(12,
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ ~cl[c].stopped /\ ~cl[c].told)
    ,
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ ~cl[c].stopped /\ TRUE       )
    ) /\ (
    /\ ~hist.fenceInLease
    /\ \A c \in Clients : ~Live(c) => ~(Leased(c) /\ ~cl[c].stopped /\ ~cl[c].told)
    ))
                                                                                   

\* No fenced session's write is applied after the storage node applied the fence.
NoFencedWriteApplied == ~hist.fencedApplied

\* No lock reaches a new holder before the old holder's writes are ordered: every completed
\* write of an older lock generation completed before, and is ordered before, every
\* completed write of a newer one. It is an order, not "no lock is granted while a primary
\* would still accept the fenced holder's writes", which is stronger than the design gives:
\* when every live member of the old holder's interval is cut off from the control plane,
\* all are marked down, the fence is acknowledged without them and the lock moves, while
\* those members can still complete the old holder's queued write among themselves. The
\* next holder's write goes to a newer interval, which activates only once a member of the
\* old one has adopted it, so peering finds the old write; or, on an older placement table,
\* to such a member, which orders it only once it holds the fence and so refuses the old
\* write from then on.
LockOrder == ~hist.misordered

\* A read under a lock never misses a write of an earlier holder that a later read returns: no
\* write of an older lock generation completes, nor is ordered in an interval older than one
\* that activates, after a read under a newer one was answered without it. Otherwise the data
\* under a lock would change with no live writer: the next holder reads on an older placement
\* table through a primary cut off from the control plane, which then orders the fenced
\* holder's late write; through a primary that holds the fence, which then commits a write of
\* the fenced holder it ordered, and every member stored, before; or through one whose interval
\* ends over such a write that failed, which peering then keeps. Reads are answered only at the
\* last activated interval, so the activation check covers every read that could follow.
LockRead == ~hist.readMissed

\* At most one client holds the lock and may act on it.
AtMostOneHolder ==
    Cardinality({c \in Clients : (D_(13,
                                 cl[c].holds # 0 /\ Leased(c) /\ Acting(c)
                                 ,
                                 TRUE            /\ Leased(c) /\ Acting(c)
                                 ) /\ D_(14,
                                 cl[c].holds # 0 /\ Leased(c) /\ Acting(c)
                                 ,
                                 cl[c].holds # 0 /\ TRUE      /\ Acting(c)
                                 ) /\ D_(15,
                                 cl[c].holds # 0 /\ Leased(c) /\ Acting(c)
                                 ,
                                 cl[c].holds # 0 /\ Leased(c) /\ TRUE     
                                 ) /\ (
                                 cl[c].holds # 0 /\ Leased(c) /\ Acting(c)
                                 ))
                                                                          }) <= 1

\* The step check never trips between a client never stopped and a leader run whose rate
\* stays within the margin's headroom.
NoSpuriousTrip == ~hist.trip

\* A fenced session leaves the table, and its lock is free, within one tick of its fence
\* commit (the commit, the push and an acknowledgment), not counting ticks in which the
\* leader lacked its lease or a storage node was unreachable and not yet marked down; time
\* cannot pass a down mark that is due. The fence itself commits in the tick the session's
\* lease runs out on the leader's clock, since time cannot pass a fence the leader owes.
FenceReleasedInTime == \A c \in Clients : fage[c] >= 1 => LeftTable(c)

\* No write that a session of a node out of service issues after the fact commits is applied.
NoWriteAfterOutOfService == ~hist.outApplied

\* A client that crashed is eventually fenced and leaves the table (deep only).
CrashedClientReleased == \A c \in Clients : cl[c].crashed ~> LeftTable(c)

=============================================================================
