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
=============================================================================
