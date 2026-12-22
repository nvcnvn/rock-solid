---------------------------- MODULE trace_lease ----------------------------
\* Trace validation of the epoch model's lease half: TLC checks that a lease
\* conformance run of internal/lease, as tools/leasedata writes it into module
\* trace_data, is a behavior of epoch.tla with two clocks per node. Node 1 leads
\* PG 1 and holds a lease from node 2, its only other member; no table changes
\* and no client writes. Each line names the spec action that takes it and what
\* the code held after it is checked against the state the action leaves. No
\* protocol rule lives here.
\*
\* A tick line moves real time to its t by as many Ticks as reach it: Tick
\* moves only to the next deadline, and only once no step is due, so a step the
\* spec has due at a deadline the code passed without it leaves no Tick.
\*
\* TraceIncomplete is an invariant whose violation is the pass: the line counter
\* passed the end. A run that finishes with no violation failed, and its search
\* depth names the line no state could take.

EXTENDS epoch, trace_data

VARIABLES line

TNode == {1, 2}
TPG == {1}
TChunk == {1}
TChunkPG == [c \in TChunk |-> 1]
TBlocks == [c \in TChunk |-> 1]
TMinLive == [p \in TPG |-> 2]
TMaint == [p \in TPG |-> FALSE]
TInitMem == [p \in TPG |-> <<1, 2>>]
\* The faults the run injects, all on the holder; no spare table, so no
\* renewal or fold of the table.
TPlanSet == {[free |-> FALSE, m |-> <<>>, w |-> <<>>, f |-> {"susp", "pause", "hide"},
              t |-> TMaxTime, k |-> 100000, s |-> 0]}

\* The holder's state after a step against the code's: a window open, a lease,
\* and, with a window, its bound and the lease's margin and support epoch.
HolderAfter(l) ==
    LET x == hl'[l.h][l.g]
    IN /\ x.w = l.w
       /\ x.a = l.a

GrantHeld(l) ==
    LET x == hl'[l.h][l.g]
    IN /\ HolderAfter(l)
       /\ l.w => /\ x.B = Min({l.bound, 200 * PPM})
                 /\ x.am = l.margin
                 /\ x.ep = l.ep

\* A fault is a Choice that left the node's clocks as the line says.
Line(l) ==
    \/ /\ l.k = "grant"
       /\ RoundTrip(l.h, l.g)
       /\ GrantHeld(l)
    \/ /\ l.k = "beat"
       /\ Beat(l.g, l.h)
       /\ HolderAfter(l)
    \/ /\ l.k = "sendhb"
       /\ SendHb(l.g, l.h)
    \/ /\ l.k = "recvhb"
       /\ RecvHb(l.h, l.g)
       /\ HolderAfter(l)
    \/ /\ l.k = "suspend"
       /\ Choice
       /\ frz'[l.n] = "susp" /\ frz[l.n] = "run"
    \/ /\ l.k = "wake"
       /\ Choice
       /\ frz[l.n] = "susp" /\ frz'[l.n] = "run"
       /\ runId'[l.n] # runId[l.n]
       /\ boot'[l.n] = boot[l.n] - l.cut
    \/ /\ l.k = "hide"
       /\ Choice
       /\ frz[l.n] = "susp" /\ frz'[l.n] = "run"
       /\ runId'[l.n] = runId[l.n]
    \/ /\ l.k = "pause"
       /\ Choice
       /\ frz'[l.n] = "pause" /\ frz[l.n] = "run"
    \/ /\ l.k = "thaw"
       /\ Choice
       /\ frz[l.n] = "pause" /\ frz'[l.n] = "run"
    \/ /\ l.k = "held"
       /\ LeaseOK(l.h, l.g) = l.valid
       /\ GrantLive(l.g, l.h) = l.live
       /\ UNCHANGED vars

TraceInit == Init /\ line = 1

TraceNext ==
    /\ line <= Len(Trace)
    /\ IF Trace[line].k = "tick"
       THEN /\ Tick
            /\ now' <= Trace[line].t
            /\ line' = IF now' = Trace[line].t THEN line + 1 ELSE line
       ELSE /\ Line(Trace[line])
            /\ line' = line + 1

TraceSpec == TraceInit /\ [][TraceNext]_<<vars, line>>

TraceIncomplete == line <= Len(Trace)
=============================================================================
