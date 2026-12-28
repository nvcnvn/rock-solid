--------------------------- MODULE epoch_decision ---------------------------
\* epoch, with a restart that finds the record of its disk's last decision damaged as a torn round is too (#583).
EXTENDS epoch

\* Where one sector of the header is gone, the others rebuild it, and the disk takes the decision as persisted, with its list. If the
\* record rotted, that is the truth. If it never landed whole, the disk told no primary of it, so the interval cannot have activated,
\* and the disk is as one that persisted the decision and went down before its answer left (PeerPersists): neither needs a step
\* here. DecisionDropped has the replay drop the record without a word instead, DecisionUnlisted take its marker without its list.
\* With "headergone" two sectors are gone and the header names nothing, so the replay drops the record in every spec. Once a table
\* records the interval active, the disk's own answer shows it (MissesDecision), so the step waits for that table: before it nothing
\* does, as for any newest record that loses two sectors. The spec keeps no history of a disk's lists, so a dropped decision is
\* that of the first interval after Init's, which left the disk off every list.
DropsIt(d, p) ==
    /\ Bug("DecisionDropped") \/ ("headergone" \in plan.f /\ tbl[Len(tbl)][p].la = 2)
    /\ run[dnode[d]] = 2
    /\ persIv[d][p] = 2
UnlistsIt(d, p) ==
    /\ Bug("DecisionUnlisted")
    /\ run[dnode[d]] = 2
    /\ persIv[d][p] = 3
    /\ \E c \in ChunksOf(p) : miss[d][c] # NoMiss
ForgetIt(d, p) ==
    /\ persIv' = IF DropsIt(d, p) THEN [persIv EXCEPT ![d][p] = 1] ELSE persIv
    /\ miss' = [miss EXCEPT ![d] = [c \in Chunk |-> IF ChunkPG[c] = p THEN NoMiss ELSE @[c]]]
    /\ gat' = [gat EXCEPT ![d] = @ \cup IF DropsIt(d, p) THEN {g \in [c : ChunksOf(p), v : UNION {dlog[d][c] : c \in Chunk}] : g.v \in dlog[d][g.c]} ELSE {}]
    /\ UNCHANGED <<rot, fix, ids, wm, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, dlog, rcv, drp, rdrp, ahd, ldrp, dbt, lost,
                   mrecv, failed, priVars, dataVars, leaseVars, clockVars, raftVars>>

\* The first thing after the restart, before the disk answers anyone.
LastDecisionRots(d, order) == IF DropsIt(d, 1) \/ UnlistsIt(d, 1) THEN ForgetIt(d, 1) ELSE Next /\ order

Tables3(a, b, c) == Tab(1, <<1, 2, 3>>, <<a, b, c>>, {})

\* ci-decision-rotted, neg-decision-dropped: x reaches disks 1 and 3 in the first interval, and disk 2, which then goes down,
\* or not. The next interval, of 1 and 3, keeps x, and may answer its client. Disk 1 restarts once it persisted that decision, its last
\* record, and disk 2 is back as disk 3 goes down.
RottedPlans == {[Plan(<<Mark(2, "down"), Tables3("up", "up", "down")>>, OneWhole, {"restart", "aimed1"}) EXCEPT !.k = 2]}
RottedOrder ==
    /\ sends'[1] = sends[1] \/ \A n \in Node : IvAt(n, 1) = 1
    /\ run'[1] = run[1] \/ (persIv[1][1] = 2 /\ dlog'[1] = dlog[1])
SpecRotted == Init /\ [][LastDecisionRots(1, RottedOrder)]_vars

\* ci-decision-gone, neg-decision-gap-vouches: x is acknowledged on the three disks. The next interval, of disks 1 and 2, activates, and a
\* table says so. Disk 2 restarts without its record of that decision, disk 1 goes down and disk 3 is back: peering waits for disk 1, back at last.
GonePlans ==
    {Plan(<<Mark(3, "down"), Tables3("down", "up", "up"), Mark(1, "up")>>, OneWhole, {"restart", "aimed", "headergone"})}
GoneOrder ==
    /\ step # 1 \/ step' = 1 \/ (wst[1] = 2 /\ \A d \in 1..3 : dlog[d][1] # {})
    /\ step # 2 \/ step' = 2 \/ run[2] = 2
    /\ run'[2] = run[2] \/ (persIv[2][1] = 2 /\ tbl[Len(tbl)][1].la = 2)
SpecGone == Init /\ [][LastDecisionRots(2, GoneOrder)]_vars

\* ci-decision-listed, neg-decision-unlisted: x is acknowledged with disk 2 down, and the next interval, of disks 1 and 2, lists it on
\* disk 2, which restarts before its copy. Then disk 3 is back as disk 1 goes down: only disk 2's list says that x was kept.
ListedPlans == {Plan(<<Mark(2, "down"), Tables3("up", "up", "down"), Tables3("down", "up", "up")>>, OneWhole, {"restart", "aimed"})}
ListedOrder ==
    /\ sends'[1] = sends[1] \/ \A n \in Node : IvAt(n, 1) = 2
    /\ step # 2 \/ step' = 2 \/ wst[1] = 2
    /\ run'[2] = run[2] \/ (persIv[2][1] = 3 /\ miss[2][1] # NoMiss)
SpecListed == Init /\ [][LastDecisionRots(2, ListedOrder)]_vars

\* ci-decision-late, neg-decision-late, neg-decision-skipped: disk 1 took decision 2 from a damaged record and marked it, and has persisted
\* decision 3 since. Now its replay finds the mark only once it is past the records logged after it, as the segment's own header is gone too. It
\* has no place left for the decision, so it does without, and answers lost, with the chunks the decision named in doubt. DecisionLate has it take the
\* decision over what it logged since, which goes. DecisionSkipped has it leave the decision out and say nothing, though what that one dropped is
\* there again: no later decision named it, as no member held it. The spec keeps no history of what a decision dropped, so that is what disk 3
\* still holds, down since before decision 2.
Back == dlog[3][1]
PassesIt(d) ==
    /\ run[dnode[d]] = 2
    /\ persIv[d][1] = 3
    /\ 1 \notin lost[d]
    /\ IF Bug("DecisionLate") THEN \E v \in dlog[d][1] : IvOfV(v) = 3 ELSE \/ ~Bug("DecisionSkipped") \/ ~(Back \subseteq Held(d, 1))
PassIt(d) ==
    LET L == IF Bug("DecisionLate") THEN {v \in dlog[d][1] : IvOfV(v) < 2} ELSE dlog[d][1] \cup Back
        quiet == Bug("DecisionLate") \/ Bug("DecisionSkipped")
    IN /\ dlog' = [dlog EXCEPT ![d][1] = L]
       /\ lost' = IF quiet THEN lost ELSE [lost EXCEPT ![d] = PG]
       /\ dbt' = IF quiet THEN dbt ELSE [dbt EXCEPT ![d][1] = Newest(L)]
       /\ drp' = [drp EXCEPT ![d] = {g \in @ : g.v \notin L}]
       /\ rdrp' = [rdrp EXCEPT ![d] = {g \in @ : g.v \notin L}]
       /\ ldrp' = [ldrp EXCEPT ![d] = {g \in @ : g.v \notin L}]
       /\ UNCHANGED <<rot, fix, ids, wm, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, rcv, miss, persIv, ahd, mrecv,
                      gat, failed, priVars, dataVars, leaseVars, clockVars, raftVars>>

\* x reaches disks 1 and 3 of the first interval, and the second, of disks 1 and 2, drops it, as disk 2 never had it; or x is acknowledged in the
\* third, of the same two. Then disk 3 is back as disk 2 goes down, and is up again at last.
LatePlans ==
    {Plan(<<Mark(3, "down"), Tab(1, <<2, 1, 3>>, <<"up", "up", "down">>, {}), Tab(1, <<2, 1, 3>>, <<"down", "up", "up">>, {}), Mark(2, "up")>>,
          OneWhole, {"restart", "aimed1"})}
LateOrder ==
    /\ sends'[1] = sends[1] \/ (\A n \in Node : IvAt(n, 1) = 1) \/ (\A n \in {1, 2} : IvAt(n, 1) = 3)
    /\ step # 1 \/ step' = 1 \/ sends[1] = 0 \/ (dlog[1][1] # {} /\ dlog[3][1] # {} /\ dlog[2][1] = {})
    /\ step # 3 \/ step' = 3 \/ run[1] = 2
    /\ run'[1] = run[1] \/ (persIv[1][1] = 3 /\ (sends[1] = 0 \/ wst[1] = 2 \/ dlog[3][1] # {}))
SpecLate == Init /\ [][IF PassesIt(1) THEN PassIt(1) ELSE Next /\ LateOrder]_vars
=============================================================================
