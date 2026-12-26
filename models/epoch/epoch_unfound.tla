---------------------------- MODULE epoch_unfound ----------------------------
\* epoch, with the plans of three decisions that leave a chunk unfound though a disk still holds, or may
\* hold, its acknowledged bytes (#337, #355, #312).
EXTENDS epoch

TwoOnPG2 == [i \in 1..2 |-> [TwoWhole[i] EXCEPT !.c = 2]]
MoveOut3 == <<AddM(2, 3, 1), RemoveM(2)>>

\* ci-unfound-doubt-beside-lost: PG 2 on disks 2 and 3; x, then y once x is acknowledged. y rots on
\* disk 3, which restarts holding it in doubt over x whole, and disk 2 restarts past a lost record.
DoubtBesideLostPlans == {[Plan(<<>>, TwoOnPG2, {"rot", "lostrec", "restart"}) EXCEPT !.k = 3]}

\* neg-unfound-disproved: the move of PG 2 from disk 3, its primary, to disk 1. y reaches disks 2 and 1
\* and fails on disk 3's own log, so it was never acknowledged; then the same faults on the two members.
DisprovedPlans ==
    {[Plan(MoveOut3, TwoOnPG2, {"ownfail", "rot", "norot3", "lostrec", "restart", "aftermoves", "formers"})
        EXCEPT !.k = 4]}

\* neg-unfound-former-dropped: the same move with disk 2 the primary. y reaches disk 1 alone and fails on
\* disk 2's own log, x rots on disk 2, and disks 3 and 2 restart: x is whole on disk 3 alone, gated.
FormerDroppedPlans ==
    {[Plan(MoveOut3, TwoOnPG2, {"ownfail", "rot", "norot3", "restart", "aftermoves", "formers"}) EXCEPT !.k = 4]}

\* ci-unfound-ahead: y reaches disk 3 and fails on disk 2's own log, so disk 3 is listed for x; it restarts, which
\* drops y, and disk 2 restarts past the lost record of x.
AheadPlans == {[Plan(<<>>, TwoOnPG2, {"ownfail", "lostrec", "restart"}) EXCEPT !.k = 4]}

\* Peering hears every disk it may, so a version it keeps in doubt has no holder left to wait for.
PeerHearsAll(n, p) ==
    /\ PeerOpen(n, p)
    /\ \E P \in PeerPersists(n, p), U \in TornSets(n, p) : PeerOn(n, p, PeerElig(n, p), P, U)

\* The same, and once the move is over it waits for disk 3, which left.
PeerHearsFormer(n, p) ==
    /\ IvAt(n, p) > 2 => 3 \in PeerElig(n, p)
    /\ PeerHearsAll(n, p)

\* The order of the seeds' events, which keeps each search within its budget: both writes are ordered in
\* the move's interval, the members named log y before the move ends, y fails on its primary, disk 2 rots,
\* then node a restarts, then node b, all before the next interval's decision. The rest is free.
Held2(d) == Cardinality(dlog'[d][2])
InAnyRestartOrder(prim, loggers, A) ==
    /\ vers' = vers \/ \A n \in Node : ep[n] = 2
    /\ step # 2 \/ step' = 2 \/ \A d \in loggers : Held2(d) = 2
    /\ \A d \in Disk : rot'[d] \subseteq rot[d] \/ (d = 2 /\ Held2(1) = 2 /\ Held2(prim) = 1)
    /\ run' = run \/ \A x \in dec : x.k < 3
    /\ \A n \in Node \ A : run'[n] = run[n]
    /\ run' = run \/ rot[2] # {} \/ \E n \in A : run[n] > 1
InOrder(prim, loggers, a, b) ==
    /\ InAnyRestartOrder(prim, loggers, {a, b})
    /\ run'[b] = run[b] \/ run[a] > 1
\* Only disk 2 passes a lost record: one on each copy destroys every copy of the acknowledged write, which no rule helps.
SpecOneLoss == Init /\ [][Next /\ \A d \in Disk \ {2} : lost'[d] \subseteq lost[d]]_vars
\* deep-unfound-disproved: either member restarts first, and one more interval may start.
SpecDisproved == Init /\ [][Next /\ InOrder(3, {1, 2}, 2, 1)]_vars
SpecDisprovedWide == Init /\ [][Next /\ InAnyRestartOrder(3, {1, 2}, {1, 2})]_vars
SpecFormerDropped == Init /\ [][Next /\ InOrder(2, {1}, 3, 2) /\ Held2(3) <= 1]_vars
\* ci-former-left, neg-former-forgotten: a write whole on the three disks of a move rots on the two that stay,
\* after the move, and both restart before the next decision, which leaves it unfound. The interval activates, the
\* next table records that, and one more table is free: another interval, or the recovery's record. Disk 3 may
\* restart in between, which gates its copy.
ForgottenOrder ==
    /\ vers' = vers \/ \A n \in Node : ep[n] = 2
    /\ step # 2 \/ step' = 2 \/ \A d \in 1..3 : Held2(d) = 1
    /\ tbl' = tbl \/ CASE Len(tbl) = 2 -> step' = 3
                       [] Len(tbl) = 3 -> tbl'[4][2].la = 3
                       [] OTHER -> TRUE
    /\ \A d \in 1..2 : rot'[d] \subseteq rot[d] \/ d = 2 \/ rot[2] # {}
    /\ run'[2] = run[2] \/ rot[1] # {}
    /\ run'[1] = run[1] \/ run[2] > 1
    /\ run'[3] = run[3] \/ run[1] > 1
    /\ (run'[1] = run[1] /\ run'[2] = run[2]) \/ \A x \in dec : x.k < 3
SpecForgotten == Init /\ [][Next /\ ForgottenOrder]_vars

\* ci-former-stale: x is whole on the three disks of a move, and y, ordered after it, on the two that stay. y rots on
\* disk 2, which restarts, then disk 1 past a lost record: y is kept for it, unfound, while disk 3, still named,
\* holds x whole. Recovery takes nothing from disk 3, as x is not the kept version.
FormerStalePlans ==
    {[Plan(MoveOut3, TwoOnPG2, {"rot", "norot3", "lostrec", "restart", "aftermoves", "formers"}) EXCEPT !.k = 3]}
StaleOrder ==
    /\ vers' = vers \/ \A n \in 1..2 : IvAt(n, 2) = IF vers = {} THEN 2 ELSE 3
    /\ step # 2 \/ step' = 2 \/ \A d \in 1..3 : Held2(d) = 1
    /\ tbl' = tbl \/ Len(tbl) # 2 \/ step' = 3
    /\ \A d \in Disk : rot'[d] \subseteq rot[d] \/ (d = 2 /\ Held2(1) = 2 /\ Held2(2) = 2)
    /\ \A d \in Disk \ {1} : lost'[d] \subseteq lost[d]
    /\ run'[3] = run[3]
    /\ run'[2] = run[2] \/ rot[2] # {}
    /\ run'[1] = run[1] \/ run[2] > 1
SpecFormerStale == Init /\ [][Next /\ StaleOrder]_vars

\* ci-former-lost and its negatives: the write is taken in the interval that has the disk to come beside the one to leave,
\* once every node is in it; the disk that leaves never restarts; each restart passes a lost record. The write may still
\* be on its way as the member goes, and every order of the losses and the reports after that stays in.
LostOrder ==
    /\ vers' = vers \/ \A n \in Node : IvAt(n, 2) = 2
    /\ run'[3] = run[3]
    /\ run' = run \/ \E d \in 1..2 : dlog'[d] # dlog[d]
SpecFormerLost == Init /\ [][Next /\ LostOrder]_vars

\* ci-former-unproven: one order of heavy-former-lost. Two writes are whole on the three disks of the move. Disks 1 and 2 restart
\* past the first one's lost record, the interval decides, and disk 3, which the PG left, restarts past the second one's. Blocks
\* of both are left, but no disk can prove the second over the first.
UnprovenOrder ==
    LET left(d, v) == Cardinality(dlog[d][2]) = 2 /\ dlog'[d][2] = {v}
    IN /\ vers' = vers \/ \A n \in Node : IvAt(n, 2) = 2
       /\ step # 2 \/ step' = 2 \/ \A i \in 1..2 : wst[i] = 2
       /\ rot' = rot
       /\ run'[1] = run[1] \/ left(1, Max(dlog[1][2]))
       /\ run'[2] = run[2] \/ (run[1] = 2 /\ left(2, Max(dlog[2][2])))
       /\ run'[3] = run[3] \/ (run[2] = 2 /\ (\E x \in dec : x.k = 3) /\ left(3, Min(dlog[3][2])))
SpecFormerUnproven == Init /\ [][Next /\ UnprovenOrder]_vars

\* ci-former-under-gated, neg-former-newest-only: disk 3, the primary PG 2 moves off, logs y alone, its sends to the
\* others never landing, and keeps it gated once it left. x, acknowledged, rots on the two members, which restart:
\* disk 3 maps it still, under y (#406). Disk 3 does not restart: replay would gate x too, under y, and as neither the
\* spec nor the store serves a version gated under a later one, x would have no source (PrimarySource breaks).
FormerUnderGatedPlans ==
    {[Plan(MoveOut3, TwoOnPG2, {"rot", "norot3", "restart", "aftermoves", "formers"}) EXCEPT !.k = 4]}
UnderGatedOrder ==
    /\ vers' = vers \/ \A n \in Node : ep[n] = 2
    /\ Held2(1) <= 1 /\ Held2(2) <= 1
    /\ step # 2 \/ step' = 2 \/ (Held2(3) = 2 /\ Held2(1) = 1 /\ Held2(2) = 1)
    /\ rot'[1] \subseteq rot[1] \/ rot[2] # {}
    /\ run'[2] = run[2] \/ rot[1] # {}
    /\ run'[1] = run[1] \/ run[2] > 1
    /\ run'[3] = run[3]
SpecUnderGated == Init /\ [][Next /\ UnderGatedOrder]_vars

\* ci-former-copy: a write whole on the three disks of a move rots on the two that stay, which restart, and interval 3
\* finds it on disk 3. The primary's own copy of that read stays gated until the primary leaves the interval, as disk 1's
\* ask after one more restart has it, and maps at the next decision; or the primary restarts, and it maps then; or disk 3
\* restarts.
FormerCopyPlans == {[x EXCEPT !.f = @ \cup {"late"}, !.k = 5] : x \in FormerSourcePlans}
Found3 == \E x \in dec : x.k = 3 /\ 2 \notin x.unf
AllAt(e) == \A n \in Node : ep[n] = e
GatedUntilLeft ==
    /\ vers' = vers \/ AllAt(2)
    /\ tbl' = tbl \/ AllAt(Len(tbl))
    /\ rot' = rot \/ ~Found3
    /\ (rot' = rot /\ run'[1] = run[1] /\ run'[2] = run[2]) \/ Found3 \/ \A n \in 1..2 : ep[n] < 3
    /\ tbl' = tbl \/ Len(tbl) < 3 \/ (Len(tbl) = 3 /\ tbl'[4][2].la = 3) \/ Found3
    /\ run' = run \/ Found3 \/ (run'[3] = run[3] /\ \A n \in 1..2 : run'[n] <= 2)
    /\ dec' = dec \/ (\A x \in dec' : x.k < 3) \/ (run[1] > 1 /\ run[2] > 1)
    /\ rcv'[2] = rcv[2] \/ ep[2] = 2 \/ IvAt(2, 2) > 3 \/ run'[2] > 2
CopyOrder ==
    /\ GatedUntilLeft
    /\ step # 2 \/ step' = 2 \/ \A d \in 1..3 : Held2(d) = 1
    /\ \A d \in 1..2 : rot'[d] \subseteq rot[d] \/ d = 2 \/ rot[2] # {}
    /\ run'[2] = run[2] \/ rot[1] # {}
    /\ run'[1] = run[1] \/ run[2] > 1
SpecFormerCopy == Init /\ [][Next /\ CopyOrder]_vars

\* ci-former-copy-giveup, neg-giveup-forgets-copy: the chunk is given up in interval 3, perhaps with the primary's copy of the read
\* gated, another block is written once interval 4 activated, and the primary may restart, which replays the copy.
FormerCopyGiveUpPlans ==
    {[Plan(MoveOut3 \o <<GiveUpM(2)>>, <<[OneWhole[1] EXCEPT !.c = 2, !.whole = FALSE], [OneWhole[1] EXCEPT !.c = 2, !.whole = FALSE, !.blk = 2, !.after = 1]>>,
           {"rot", "norot3", "restart", "formers", "late", "replaylater"}) EXCEPT !.k = 5]}
BothBlocks == [c \in OneChunk |-> 2]
CopyGiveUpOrder ==
    /\ vers' = vers \/ AllAt(2) \/ AllAt(4)
    /\ tbl' = tbl \/ AllAt(Len(tbl))
    /\ step # 2 \/ step' = 2 \/ \A d \in 1..3 : Held2(d) = 1
    /\ step # 3 \/ step' = 3 \/ \E x \in act : x.k = 3
    /\ rcv'[1] = rcv[1] \/ IvAt(1, 2) > 3
    /\ tbl' = tbl \/ Len(tbl) # 3 \/ step' = 4
    /\ rot' = rot \/ (step = 3 /\ \A d \in 1..2 : rot'[d] \subseteq rot[d] \/ d = 2 \/ rot[2] # {})
    /\ run'[3] = run[3]
    /\ run'[2] = run[2] \/ (rot[1] # {} /\ run[2] = 1 /\ \A x \in dec : x.k < 3) \/ (run[2] = 2 /\ wst[2] = 2)
    /\ run'[1] = run[1] \/ (run[2] > 1 /\ run[1] = 1 /\ \A x \in dec : x.k < 3)
    /\ dec' = dec \/ (\A x \in dec' : x.k < 3) \/ (run[1] > 1 /\ run[2] > 1)
    /\ sends'[2] = sends[2] \/ (step = 4 /\ \E x \in act : x.k = 4)
SpecFormerCopyGiveUp == Init /\ [][Next /\ CopyGiveUpOrder]_vars

\* ci-former-copy-split: ci-former-copy, where the pool's split ends interval 3 with the primary's own copy of the read gated.
\* The half that holds the chunk goes on over the same members, and disk 3 may be asked again or not.
FormerCopySplitPlans ==
    {[Plan(MoveOut3 \o <<SplitM>>, <<[OneWhole[1] EXCEPT !.c = 2]>>, {"rot", "norot3", "restart", "formers", "late"}) EXCEPT !.k = 4]}
CopySplitOrder ==
    /\ CopyOrder
    /\ step # 3 \/ step' = 3 \/ (Found3 /\ Len(tbl) = 3)
SpecFormerCopySplit == Init /\ [][Next /\ CopySplitOrder]_vars

\* neg-former-copy-unproven: ci-former-stale's writes and losses, so that disk 3 holds the older one. The primary takes what it
\* reads there for the kept version (SourceUnproven), and its restart maps the copy.
FormerCopyStalePlans == {[x EXCEPT !.f = @ \cup {"late"}, !.k = 4] : x \in FormerStalePlans}
CopyStaleOrder ==
    /\ vers' = vers \/ \A n \in 1..2 : IvAt(n, 2) = IF vers = {} THEN 2 ELSE 3
    /\ step # 2 \/ step' = 2 \/ \A d \in 1..3 : Held2(d) = 1
    /\ tbl' = tbl \/ (AllAt(Len(tbl)) /\ (Len(tbl) # 2 \/ step' = 3))
    /\ \A d \in Disk : rot'[d] \subseteq rot[d] \/ (d = 2 /\ Held2(1) = 2 /\ Held2(2) = 2)
    /\ \A d \in Disk \ {1} : lost'[d] \subseteq lost[d]
    /\ run'[3] = run[3]
    /\ run'[2] = run[2] \/ rot[2] # {}
    /\ run'[1] = run[1] \/ (run[2] > 1 /\ run[1] = 1)
SpecFormerCopyStale == Init /\ [][Next /\ CopyStaleOrder]_vars

\* ci-full-late: ci-full-source's PG, whose primary, disk 1, filled and is marked down holding the one clean copy. Once the next interval
\* activated, disk 3 restarts and asks for another, while the new primary may hold its own copy of the read from disk 1 gated.
FullLatePlans == {[x EXCEPT !.f = {"fill", "restart", "stop2", "late"}, !.k = 2, !.s = 3] : x \in FillSourcePlans}
SpecFullLate == Init /\ [][Next /\ full' \subseteq {1} /\ (run' = run \/ \E x \in act : x.k = 2)]_vars
=============================================================================
