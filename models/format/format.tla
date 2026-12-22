------------------------------- MODULE format --------------------------------
\* The cluster's format level (docs/design/file-frontend-ops.md, Nothing new is written until the
\* upgrade is finalized): the control-plane group commits a level, ctl/format/, the first leader
\* writing its own release and only `rock-solid upgrade --finalize` raising it after; each storage
\* node learns it from the membership answer to its report, writes no entry or record kind above
\* the level it learned, and stops once it learns a level above its release, so an older release
\* refuses to start and one still running stops. A replica reaching an entry kind above its
\* release halts at it, as at any entry it cannot decode. Level 1, the first release's, is every
\* release's floor: the code writes its kinds on any answer, including the answers of level 0 a
\* leader gives before the first one commits a level. The spec leaves those answers and writes
\* out, as every release reads a kind of level 1: no rollback or halt can meet one it cannot read.
\*
\* A kind is the level that introduced it, and a release writes and reads the kinds up to its own
\* level. The data every node replicates is one log, which each node applies in order and keeps
\* across restarts; reports and answers are a set of messages, lost or delayed at will, an answer
\* reaching only the run whose report it answers, as each run has connections of its own. The
\* leader's view of the nodes is what it heard, forgotten when a node falls silent past
\* node_down_after (Expire) and on failover. The rules are BOOLEAN constants: the ci configuration
\* sets every one TRUE, each negative configuration turns one off.
\*
\* Finalize's wait for every node with a disk up, none heard on an older release, keeps an
\* upgrade from stopping a running node, which is availability: no invariant here needs it, as a
\* node it misses stops on its next answer or halts its replicas, and no negative turns it off.
\*
\* The control plane is a group of voters, each on a release, the leader one of them. A voter that
\* applied a level above its release stops, as it could not read what the level allows, so
\* finalize also waits for every voter of the applied configuration to run at or above the level:
\* without that, a walk that upgraded the leader and finalized stops the voters it did not reach,
\* and with a majority of them the group. As the leader is a voter, the rule also keeps the level
\* within the leader's own release. The leader's view of the voters' releases is their
\* reports; the spec reads the releases themselves, as a voter restarted between its report and the
\* commit stops as a node does, which is availability again. A cluster's voters start on one
\* release, and a voter restarts on another only once the level is committed.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - Finalize: the level is checked as it is asked for and again as its Txn is built. A report from an
\*   older release while that Txn is in flight stops that node or voter, which is availability.
\* - Boot: the first leader's Txn, checked the same way.
\* - Learn: a node is one process with one level, whatever its count of disks.
\* - Hear marks the disk up in the step that hears the report; the code's mark is a later Txn, which
\*   only holds finalize to fewer nodes than were heard from.

EXTENDS Integers, Sequences, FiniteSets, TLC

CONSTANTS
    Nodes,          \* the storage nodes
    Voters,         \* the control-plane group's voters, its applied configuration
    NoVoter,        \* a model value: no voter leads
    MaxRelease,     \* releases are 1..MaxRelease
    MaxStarts, MaxWrites, MaxElections, MaxVoterStarts

CONSTANTS
    Gate,           \* a node writes no kind above the level it learned
    StopAbove,      \* a node that learns a level above its release stops
    BootOnce,       \* only the first leader writes its release as the level
    CtlRefuses,     \* a control-plane voter below the committed level never leads
    FinalizeVoters, \* finalize raises the level to at most every voter's release
    Raise,          \* finalize only raises the level
    HaltUnknown     \* a replica halts at a kind above its release

Releases == 1..MaxRelease

VARIABLES
    level,      \* the committed format level, 0 before the first leader writes it
    vrel,       \* per voter, the release it runs, 0 while stopped
    vfrom,      \* per voter, the level committed when its run started
    ctl,        \* the leading voter, NoVoter for none
    heard,      \* the leader's view: per node, the release of its last report, 0 for none
    up,         \* per node, its disk committed up
    rel,        \* per node, the release it runs, 0 while stopped
    run,        \* per node, its run, counting starts
    known,      \* per node, the level its run learned, 0 for none yet
    reports,    \* reports in flight: a node, its run and release
    answers,    \* membership answers in flight: a node, the run asked and the level
    log,        \* the replicated data: each entry's kind
    applied,    \* per node, the entries its disk applied
    halted,     \* per node, its replicas halted at a kind it cannot read
    raised,     \* history: the levels the first leader or finalize wrote
    budget      \* starts, writes, elections and voter starts left

vars == <<level, vrel, vfrom, ctl, heard, up, rel, run, known, reports, answers, log, applied, halted, raised, budget>>

Init ==
    /\ level = 0
    /\ \E r \in Releases : vrel = [v \in Voters |-> r]
    /\ vfrom = [v \in Voters |-> 0]
    /\ ctl = CHOOSE v \in Voters : TRUE
    /\ heard = [n \in Nodes |-> 0]
    /\ up = [n \in Nodes |-> FALSE]
    /\ rel = [n \in Nodes |-> 0]
    /\ run = [n \in Nodes |-> 0]
    /\ known = [n \in Nodes |-> 0]
    /\ reports = {}
    /\ answers = {}
    /\ log = <<>>
    /\ applied = [n \in Nodes |-> 0]
    /\ halted = [n \in Nodes |-> FALSE]
    /\ raised = {}
    /\ budget = [s |-> MaxStarts, w |-> MaxWrites, e |-> MaxElections, v |-> MaxVoterStarts]

\* The control-plane leader's release, 0 for none.
ctlRel == IF ctl = NoVoter THEN 0 ELSE vrel[ctl]
Running(n) == rel[n] # 0
\* Whether a replica of release r reading entries 1..k meets a kind it cannot read.
Unreadable(r, k) == \E i \in 1..k : log[i] > r

-----------------------------------------------------------------------------
\* The control plane.

\* The first leader of a new cluster commits its own release as the level.
Boot ==
    /\ level = 0 /\ ctlRel # 0
    /\ level' = ctlRel
    /\ raised' = raised \cup {ctlRel}
    /\ UNCHANGED <<vrel, vfrom, ctl, heard, up, rel, run, known, reports, answers, log, applied, halted, budget>>

\* The leader fails; its view of the nodes goes with it.
CtlFail ==
    /\ ctl # NoVoter
    /\ ctl' = NoVoter
    /\ heard' = [n \in Nodes |-> 0]
    /\ UNCHANGED <<level, vrel, vfrom, up, rel, run, known, reports, answers, log, applied, halted, raised, budget>>

\* Voter v leads, having read the committed level from its replica.
Elect(v) ==
    /\ ctl = NoVoter /\ vrel[v] # 0 /\ budget.e > 0
    /\ CtlRefuses => vrel[v] >= level
    /\ ctl' = v
    /\ budget' = [budget EXCEPT !.e = @ - 1]
    /\ IF ~BootOnce /\ level # 0
       THEN level' = vrel[v]
       ELSE UNCHANGED level
    /\ UNCHANGED <<vrel, vfrom, heard, up, rel, run, known, reports, answers, log, applied, halted, raised>>

\* The leader takes a report: one from a run below the level marks no disk up and leaves heard as
\* it was, where the code, stricter, records the release and so refuses finalize; any other is
\* heard and its disk marked up. The leader answers the report's run with the committed level.
Hear(m) ==
    /\ ctlRel # 0 /\ level # 0
    /\ reports' = reports \ {m}
    /\ IF m.r >= level
       THEN heard' = [heard EXCEPT ![m.n] = m.r] /\ up' = [up EXCEPT ![m.n] = TRUE]
       ELSE UNCHANGED <<heard, up>>
    /\ answers' = answers \cup {[n |-> m.n, run |-> m.run, l |-> level]}
    /\ UNCHANGED <<level, vrel, vfrom, ctl, rel, run, known, log, applied, halted, raised, budget>>

\* No report from n reached the leader within node_down_after.
Expire(n) ==
    /\ heard[n] # 0
    /\ heard' = [heard EXCEPT ![n] = 0]
    /\ UNCHANGED <<level, vrel, vfrom, ctl, up, rel, run, known, reports, answers, log, applied, halted, raised, budget>>

\* The leader marks down the disk of a node it has not heard from.
MarkDown(n) ==
    /\ ctlRel # 0 /\ up[n] /\ heard[n] = 0
    /\ up' = [up EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<level, vrel, vfrom, ctl, heard, rel, run, known, reports, answers, log, applied, halted, raised, budget>>

\* `rock-solid upgrade --finalize` raises the level to l once the leader has heard from every
\* node with a disk up and from none on a release below l.
Finalize(l) ==
    /\ ctlRel # 0 /\ level # 0
    /\ Raise => l > level
    /\ FinalizeVoters => \A v \in Voters : vrel[v] >= l
    /\ \A n \in Nodes : (up[n] => heard[n] # 0) /\ (heard[n] # 0 => heard[n] >= l)
    /\ level' = l
    /\ raised' = raised \cup {l}
    /\ UNCHANGED <<vrel, vfrom, ctl, heard, up, rel, run, known, reports, answers, log, applied, halted, budget>>

\* Voter v restarts on release r once the level is committed; a leader's view goes with it.
VoterStart(v, r) ==
    /\ level # 0 /\ budget.v > 0
    /\ vrel' = [vrel EXCEPT ![v] = r]
    /\ vfrom' = [vfrom EXCEPT ![v] = level]
    /\ budget' = [budget EXCEPT !.v = @ - 1]
    /\ IF ctl = v
       THEN ctl' = NoVoter /\ heard' = [n \in Nodes |-> 0]
       ELSE UNCHANGED <<ctl, heard>>
    /\ UNCHANGED <<level, up, rel, run, known, reports, answers, log, applied, halted, raised>>

\* Voter v, which applied a level above its release, stops.
VoterStop(v) ==
    /\ CtlRefuses /\ vrel[v] # 0 /\ vrel[v] < level
    /\ vrel' = [vrel EXCEPT ![v] = 0]
    /\ IF ctl = v
       THEN ctl' = NoVoter /\ heard' = [n \in Nodes |-> 0]
       ELSE UNCHANGED <<ctl, heard>>
    /\ UNCHANGED <<level, vfrom, up, rel, run, known, reports, answers, log, applied, halted, raised, budget>>

-----------------------------------------------------------------------------
\* The storage nodes.

\* Node n starts, or restarts, on release r: an upgrade, a rollback or the same release again.
Start(n, r) ==
    /\ budget.s > 0
    /\ rel' = [rel EXCEPT ![n] = r]
    /\ run' = [run EXCEPT ![n] = @ + 1]
    /\ known' = [known EXCEPT ![n] = 0]
    /\ halted' = [halted EXCEPT ![n] = FALSE]
    /\ budget' = [budget EXCEPT !.s = @ - 1]
    /\ UNCHANGED <<level, vrel, vfrom, ctl, heard, up, reports, answers, log, applied, raised>>

Crash(n) ==
    /\ Running(n)
    /\ rel' = [rel EXCEPT ![n] = 0]
    /\ UNCHANGED <<level, vrel, vfrom, ctl, heard, up, run, known, reports, answers, log, applied, halted, raised, budget>>

Report(n) ==
    /\ Running(n)
    /\ reports' = reports \cup {[n |-> n, run |-> run[n], r |-> rel[n]]}
    /\ UNCHANGED <<level, vrel, vfrom, ctl, heard, up, rel, run, known, answers, log, applied, halted, raised, budget>>

\* Node n's run takes an answer: above its release it stops; otherwise the level is learned and,
\* on the run's first answer, its disk recovers what it applied, halting at a kind it cannot read.
Learn(a) ==
    LET n == a.n IN
    /\ answers' = answers \ {a}
    /\ IF Running(n) /\ a.run = run[n]
       THEN IF StopAbove /\ a.l > rel[n]
            THEN rel' = [rel EXCEPT ![n] = 0] /\ UNCHANGED <<known, halted>>
            ELSE /\ known' = [known EXCEPT ![n] = IF a.l > @ THEN a.l ELSE @]
                 /\ halted' = [halted EXCEPT ![n] = @ \/ (known[n] = 0 /\ HaltUnknown /\ Unreadable(rel[n], applied[n]))]
                 /\ UNCHANGED rel
       ELSE UNCHANGED <<rel, known, halted>>
    /\ UNCHANGED <<level, vrel, vfrom, ctl, heard, up, run, reports, log, applied, raised, budget>>

Drop(a) ==
    /\ answers' = answers \ {a}
    /\ UNCHANGED <<level, vrel, vfrom, ctl, heard, up, rel, run, known, reports, log, applied, halted, raised, budget>>

Ready(n) == Running(n) /\ known[n] # 0 /\ ~halted[n]

\* A leader on node n writes an entry of kind k.
Write(n, k) ==
    /\ Ready(n) /\ budget.w > 0
    /\ k <= rel[n]
    /\ Gate => k <= known[n]
    /\ log' = Append(log, k)
    /\ budget' = [budget EXCEPT !.w = @ - 1]
    /\ UNCHANGED <<level, vrel, vfrom, ctl, heard, up, rel, run, known, reports, answers, applied, halted, raised>>

\* Node n applies the next entry, or halts at a kind it cannot read.
Apply(n) ==
    /\ Ready(n) /\ applied[n] < Len(log)
    /\ IF HaltUnknown /\ log[applied[n] + 1] > rel[n]
       THEN halted' = [halted EXCEPT ![n] = TRUE] /\ UNCHANGED applied
       ELSE applied' = [applied EXCEPT ![n] = @ + 1] /\ UNCHANGED halted
    /\ UNCHANGED <<level, vrel, vfrom, ctl, heard, up, rel, run, known, reports, answers, log, raised, budget>>

Next ==
    \/ Boot \/ CtlFail
    \/ \E v \in Voters : Elect(v) \/ VoterStop(v)
    \/ \E v \in Voters, r \in Releases : VoterStart(v, r)
    \/ \E m \in reports : Hear(m)
    \/ \E n \in Nodes : Expire(n) \/ MarkDown(n) \/ Crash(n) \/ Report(n) \/ Apply(n)
    \/ \E l \in Releases : Finalize(l)
    \/ \E n \in Nodes, r \in Releases : Start(n, r)
    \/ \E a \in answers : Learn(a) \/ Drop(a)
    \/ \E n \in Nodes, k \in Releases : Write(n, k)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* Properties.

TypeOK ==
    /\ level \in 0..MaxRelease /\ ctl \in Voters \cup {NoVoter}
    /\ \A v \in Voters : vrel[v] \in 0..MaxRelease /\ vfrom[v] \in 0..MaxRelease
    /\ \A n \in Nodes : heard[n] \in 0..MaxRelease /\ rel[n] \in 0..MaxRelease /\ known[n] \in 0..MaxRelease
    /\ \A i \in DOMAIN log : log[i] \in Releases

\* Every entry on any disk is of a kind the committed level allows, so every release from the
\* level on, which the previous one is until finalize, reads it: a rollback before finalize finds
\* nothing it cannot read.
KindsWithinLevel == \A i \in DOMAIN log : log[i] <= level

\* Only the first leader and finalize set the level.
LevelByFinalize == level = 0 \/ level \in raised

\* Neither a control-plane leader nor a node that learned the level runs a release below it.
NoOldRunning ==
    /\ ctlRel # 0 => ctlRel >= level
    /\ \A n \in Nodes : Running(n) => known[n] <= rel[n]

\* No replica serving has applied a kind its release cannot read.
ReadsOnlyKnown ==
    \A n \in Nodes : Ready(n) => ~Unreadable(rel[n], applied[n])

\* A voter runs below the level only if it started below it: finalize stops no voter it found
\* running, so an upgrade walk that finalizes keeps the control plane's quorum.
NoVoterStranded ==
    \A v \in Voters : vrel[v] # 0 /\ vrel[v] < level => vrel[v] < vfrom[v]

LevelNeverDown == [][level' >= level]_level

=============================================================================
