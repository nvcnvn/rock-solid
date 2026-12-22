------------------------------- MODULE compare -------------------------------
\* The replica comparison of a MetaStore group (docs/design/metastore.md, Replicas are
\* compared): the leader commits a check marker, each replica hashes its state as of the
\* marker's index and reports the hash, and the leader commits a verdict that halts each
\* replica whose hash differs from a majority's, or every replica when no hash can reach a
\* majority. A replica halts on applying a verdict that names it, as on an entry it cannot
\* decode, so the halt is in the log. A replica that installs a snapshot of the leader's state
\* halts when a verdict that state applied names it, so no snapshot carries it past its verdict.
\*
\* Raft is abstracted to one committed log the leader appends to and each replica applies
\* in order; elections, which the voters model checks, to a leader that changes and loses
\* the reports it gathered. A replica's state is the count of writes it applied and the set
\* of divergences it took: a write a replica on another release applies differently, or a
\* changed key. A hash is the state itself, so two states collide only when equal.
\* Each rule the design states is a BOOLEAN constant: the ci and deep configurations set
\* every one TRUE, and each negative configuration turns one off.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - Hash: bounded steps over a view taken at the marker, which later writes do not touch.
\* - Decide: the verdict is proposed and applied later. A replica that installs a snapshot in between
\*   is halted though it is whole again, as here when its report is older than its install.
\* - Mark, Write: proposed and applied later, in the log's order, which is the order here.

EXTENDS Integers, Sequences, FiniteSets, TLC

CONSTANTS
    Replicas,       \* the group's voters
    Other,          \* replicas on a release that applies every write differently
    MaxWrites, MaxMarks, MaxFlips, MaxElections, MaxInstalls

CONSTANTS
    PointInTime,        \* a replica hashes its state as of the marker, not as it is when it hashes
    SameMarker,         \* the leader compares only reports for the marker it applied last
    MajorityOfVoters,   \* a majority counts the group's voters, not the reports received
    HaltMinority,       \* the leader halts each reporter whose hash differs from the majority's
    HaltGroup,          \* with no majority possible, the leader halts every replica
    MajorityNotOwn,     \* the leader compares with the majority's hash, not its own
    HaltOnInstall,      \* a replica installing a state a verdict naming it was applied to halts
    HaltedServesNone,   \* a halted leader sends no replica a snapshot of its state
    CheckAtMarker       \* a replica applying a marker starts its check there

Zero == [w |-> 0, d |-> {}]
None == [m |-> 0, h |-> Zero]
NoCheck == [m |-> 0, view |-> Zero, done |-> FALSE, h |-> Zero]
N == Cardinality(Replicas)
Majority(S) == 2 * Cardinality(S) > N

VARIABLES
    log,        \* the committed log: writes, markers and verdicts
    app,        \* per replica, the index it applied through
    st,         \* per replica, its state: [w |-> writes applied, d |-> divergences]
    halted,     \* per replica, halted by a verdict
    chk,        \* per replica, its last check: the marker, the view taken, and the hash once done
    msgs,       \* reports sent: a replica, a marker and a hash
    ldr,        \* the leader
    reps,       \* the leader's reports, per replica the last it received
    seen,       \* history: per replica and marker, its state as of the marker
    budget      \* writes, markers, flips, elections and installs left

vars == <<log, app, st, halted, chk, msgs, ldr, reps, seen, budget>>

Init ==
    /\ log = <<>>
    /\ app = [r \in Replicas |-> 0]
    /\ st = [r \in Replicas |-> [w |-> 0, d |-> {}]]
    /\ halted = [r \in Replicas |-> FALSE]
    /\ chk = [r \in Replicas |-> NoCheck]
    /\ msgs = {}
    /\ ldr \in Replicas
    /\ reps = [r \in Replicas |-> None]
    /\ seen = [r \in Replicas |-> <<>>]
    /\ budget = [w |-> MaxWrites, m |-> MaxMarks, f |-> MaxFlips, e |-> MaxElections, i |-> MaxInstalls]

Live(r) == ~halted[r]
Markers == {i \in 1..Len(log) : log[i].t = "m"}
Applied(m) == {r \in Replicas : m \in DOMAIN seen[r]}
Verdicts(m) == {i \in 1..Len(log) : log[i].t = "v" /\ (log[i].m = m \/ m = 0)}
\* The replicas the verdicts for marker m name, or for every marker with m 0, and whether one
\* halted the group.
Named(m) == UNION {log[i].who : i \in Verdicts(m)}
GroupHalted(m) == \E i \in Verdicts(m) : log[i].all
\* Whether a verdict among the first n entries halts replica r.
HaltsBy(r, n) == \E i \in 1..n : log[i].t = "v" /\ (r \in log[i].who \/ log[i].all)

-----------------------------------------------------------------------------
\* The leader appends.

Write ==
    /\ budget.w > 0 /\ Live(ldr)
    /\ log' = Append(log, [t |-> "w"])
    /\ budget' = [budget EXCEPT !.w = @ - 1]
    /\ UNCHANGED <<app, st, halted, chk, msgs, ldr, reps, seen>>

Mark ==
    /\ budget.m > 0 /\ Live(ldr)
    /\ log' = Append(log, [t |-> "m"])
    /\ budget' = [budget EXCEPT !.m = @ - 1]
    /\ UNCHANGED <<app, st, halted, chk, msgs, ldr, reps, seen>>

\* A replica on another release applies write i its own way; a flip changes a key.
Apply(r) ==
    /\ Live(r) /\ app[r] < Len(log)
    /\ LET i == app[r] + 1
           e == log[i]
       IN /\ app' = [app EXCEPT ![r] = i]
          /\ CASE e.t = "w" ->
                    /\ st' = [st EXCEPT ![r] = [w |-> @.w + 1,
                                                d |-> IF r \in Other THEN @.d \cup {i} ELSE @.d]]
                    /\ UNCHANGED <<halted, chk, seen>>
               [] e.t = "v" ->
                    /\ halted' = [halted EXCEPT ![r] = e.all \/ r \in e.who]
                    /\ UNCHANGED <<st, chk, seen>>
               [] OTHER ->
                    /\ chk' = IF CheckAtMarker
                             THEN [chk EXCEPT ![r] = [m |-> i, view |-> st[r], done |-> FALSE, h |-> Zero]]
                             ELSE chk
                    /\ seen' = IF CheckAtMarker THEN [seen EXCEPT ![r] = @ @@ (i :> st[r])] ELSE seen
                    /\ UNCHANGED <<st, halted>>
    /\ UNCHANGED <<log, msgs, ldr, reps, budget>>

Flip(r) ==
    /\ budget.f > 0 /\ Live(r)
    /\ st' = [st EXCEPT ![r].d = @ \cup {-budget.f}]
    /\ budget' = [budget EXCEPT !.f = @ - 1]
    /\ UNCHANGED <<log, app, halted, chk, msgs, ldr, reps, seen>>

\* A replica behind the leader installs a snapshot of its state, skipping the entries between.
Install(r) ==
    /\ budget.i > 0 /\ Live(r) /\ (Live(ldr) \/ ~HaltedServesNone) /\ app[r] < app[ldr]
    /\ app' = [app EXCEPT ![r] = app[ldr]]
    /\ st' = [st EXCEPT ![r] = st[ldr]]
    /\ halted' = [halted EXCEPT ![r] = HaltOnInstall /\ HaltsBy(r, app[ldr])]
    /\ budget' = [budget EXCEPT !.i = @ - 1]
    /\ UNCHANGED <<log, chk, msgs, ldr, reps, seen>>

\* The hash takes bounded steps over the view; its end is one step here.
Hash(r) ==
    /\ Live(r) /\ chk[r].m # 0
    /\ chk' = [chk EXCEPT ![r] = [@ EXCEPT !.done = TRUE,
                                            !.h = IF PointInTime THEN chk[r].view ELSE st[r]]]
    /\ UNCHANGED <<log, app, st, halted, msgs, ldr, reps, seen, budget>>

\* A replica answers the leader's ask with its last check; the leader takes it.
Report(r) ==
    /\ Live(r) /\ chk[r].done
    /\ msgs' = msgs \cup {[from |-> r, m |-> chk[r].m, h |-> chk[r].h]}
    /\ UNCHANGED <<log, app, st, halted, chk, ldr, reps, seen, budget>>

Receive(x) ==
    /\ Live(ldr) /\ x.from # ldr
    /\ reps' = [reps EXCEPT ![x.from] = [m |-> x.m, h |-> x.h]]
    /\ UNCHANGED <<log, app, st, halted, chk, msgs, ldr, seen, budget>>

\* A new leader gathers reports anew; a halted leader hands its leadership on.
Elect(r) ==
    /\ r # ldr /\ Live(r)
    /\ budget.e > 0 \/ halted[ldr]
    /\ ldr' = r
    /\ reps' = [q \in Replicas |-> None]
    /\ budget' = [budget EXCEPT !.e = IF halted[ldr] THEN @ ELSE @ - 1]
    /\ UNCHANGED <<log, app, st, halted, chk, msgs, seen>>

-----------------------------------------------------------------------------
\* The leader compares at the marker it applied last.

\* The hashes the leader holds for marker m, its own included.
Held(m) ==
    LET own == IF chk[ldr].m = m /\ chk[ldr].done THEN {[from |-> ldr, h |-> chk[ldr].h]} ELSE {}
        rs == {[from |-> q, h |-> reps[q].h] : q \in {q \in Replicas \ {ldr} :
                    reps[q].m # 0 /\ (reps[q].m = m \/ ~SameMarker)}}
    IN own \cup rs
Reporters(H) == {x.from : x \in H}
With(H, h) == {x.from : x \in {y \in H : y.h = h}}
\* A hash a majority holds, counted against the voters or against the reports.
MajorityHash(H) ==
    {h \in {x.h : x \in H} :
        IF MajorityOfVoters THEN Majority(With(H, h))
        ELSE 2 * Cardinality(With(H, h)) > Cardinality(H)}
\* No hash can reach a majority, the replicas not heard from counted with each, but not those
\* an earlier verdict halted.
NoMajority(H) ==
    \A h \in {x.h : x \in H} : ~Majority(With(H, h) \cup ((Replicas \ Reporters(H)) \ Named(0)))

Decide ==
    /\ Live(ldr)
    /\ LET m == chk[ldr].m
           H == Held(m)
           maj == MajorityHash(H)
           base == IF MajorityNotOwn THEN maj
                   ELSE IF chk[ldr].done THEN {chk[ldr].h} ELSE {}
           who == IF base # {} /\ HaltMinority
                  THEN {x.from : x \in {y \in H : y.h \notin base}} \ Named(0)
                  ELSE {}
       IN /\ ~GroupHalted(m)
          /\ \/ /\ who # {}
                /\ log' = Append(log, [t |-> "v", m |-> m, who |-> who, all |-> FALSE])
             \/ /\ HaltGroup /\ H # {} /\ NoMajority(H)
                /\ log' = Append(log, [t |-> "v", m |-> m, who |-> {}, all |-> TRUE])
    /\ UNCHANGED <<app, st, halted, chk, msgs, ldr, reps, seen, budget>>

\* The steps left to do. A report older than the one the leader holds is no work: msgs keeps every
\* report, so the leader may take an old one again and again, as the code takes whichever came last.
Work ==
    \/ \E r \in Replicas : Apply(r) \/ Hash(r) \/ Report(r)
    \/ \E x \in msgs : x.m >= reps[x.from].m /\ Receive(x)
    \/ Decide
    \/ halted[ldr] /\ \E r \in Replicas : Elect(r)

Next ==
    \/ Work
    \/ \E x \in msgs : Receive(x)
    \/ Write \/ Mark
    \/ \E r \in Replicas : Flip(r) \/ Elect(r) \/ Install(r)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------

TypeOK ==
    /\ app \in [Replicas -> Nat]
    /\ halted \in [Replicas -> BOOLEAN]
    /\ ldr \in Replicas

\* Each verdict for marker m halts only replicas whose state there differs from a state a
\* majority held, and halts the group only when no state could reach a majority, counting with
\* each state the replicas that have not applied m and no verdict halted, and none an earlier
\* verdict named: such a replica halts as it applies that verdict, even when a snapshot it
\* installed since gave it the state of others.
VerdictsJust ==
    \A i \in 1..Len(log) : log[i].t = "v" =>
        LET m == log[i].m
            Q(r) == {q \in Applied(m) : seen[q][m] = seen[r][m]}
            Open == (Replicas \ Applied(m)) \ Named(0)
            Earlier == UNION {log[j].who : j \in {j \in 1..i-1 : log[j].t = "v"}}
        IN IF log[i].all
           THEN \A r \in Applied(m) : ~Majority((Q(r) \ Earlier) \cup Open)
           ELSE \A r \in log[i].who :
                    r \in Applied(m) /\ \E q \in Applied(m) : seen[q][m] # seen[r][m] /\ Majority(Q(q))

\* A replica a verdict halts runs on past no entry that verdict was applied with.
NamedHalted == \A r \in Replicas : HaltsBy(r, app[r]) => halted[r]

\* Once nothing is left to do, the replicas still running agree as of the last marker: none that
\* differs keeps running beside the majority, and no split survives. A difference at an earlier
\* marker lasts to the last one unless a snapshot replaced the state that held it. A replica
\* running that installed a snapshot past the last marker never reports for it, so that check
\* waits for the next marker.
Skipped(m) == {r \in Replicas : Live(r) /\ app[r] >= m /\ r \notin Applied(m)}
Settled ==
    ~ENABLED <<Work>>_vars =>
        \A m \in Markers : (\A k \in Markers : k <= m) /\ Skipped(m) = {} =>
            \A r, q \in {p \in Applied(m) : Live(p)} : seen[r][m] = seen[q][m]

\* A marker a replica applied past started a check at some replica. It restates CheckAtMarker, as
\* seen is what that rule's step writes, but it is the one property that sees a skipped check:
\* Settled excuses the replicas that skipped one.
MarkersChecked == \A m \in Markers : (\E r \in Replicas : app[r] >= m) => Applied(m) # {}

\* A halted replica is still: its applied index, state and check stay, it sends no report and
\* becomes no leader. While the leader is halted it appends nothing and takes no report, and no
\* replica installs its state, until another replica is elected.
HaltedStill ==
    [][/\ \A r \in Replicas : halted[r] =>
            /\ halted'[r] /\ app'[r] = app[r] /\ st'[r] = st[r] /\ chk'[r] = chk[r]
            /\ \A x \in msgs' \ msgs : x.from # r
            /\ ldr' = r => ldr = r
       /\ halted[ldr] /\ ldr' = ldr =>
            /\ log' = log /\ reps' = reps
            /\ \A r \in Replicas : app'[r] # app[r] =>
                    app'[r] = app[r] + 1 /\ (st'[r] = st[r] \/ log[app'[r]].t = "w")]_vars

=============================================================================
