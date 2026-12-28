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

\* ci-doubt-back, neg-doubt-kept-for-good, neg-doubt-drops-unproved: x on the three disks, then y with disk 2 down. Disk 1
\* restarts naming y in doubt: it rotted there, acknowledged or not. Disk 3, which may
\* hold y or not, goes down as disk 2 comes back: y is kept, unfound. Then disk 3 is back (#576), and says which. Any
\* interval may start over: the restart asks for one.
Up3(a, b, c) == Tab(1, <<1, 2, 3>>, <<a, b, c>>, {})
DoubtBackMoves == <<Mark(2, "down"), Up3("up", "up", "down"), Mark(3, "up")>>
DoubtBackPlans == {[Plan(DoubtBackMoves, TwoWhole, {"rot", "rotheld", "norot3", "restart", "aimed1"}) EXCEPT !.k = 2]}
\* neg-doubt-drops-unproved: disk 3, still down, restarts, for which the PG decides again without it.
DoubtAwayPlans == {[Plan(SubSeq(DoubtBackMoves, 1, 2), TwoWhole, {"rot", "rotheld", "norot3", "restart"}) EXCEPT !.k = 3]}
\* ci-doubt-back-lost, neg-doubt-lost-proves: disk 3 comes back past a lost record, which may have held y. The intervals that
\* the restarts ask for are left to ci-doubt-back ("heard").
DoubtBackLostPlans == {[Plan(DoubtBackMoves, TwoWhole, {"rot", "rotheld", "norot3", "restart", "lostrec", "heard"}) EXCEPT !.k = 3]}
\* ci-doubt-back-rotted, neg-doubt-doubter-proves: disk 3 comes back naming x in doubt, which rotted there.
DoubtBackRottedPlans == {[Plan(DoubtBackMoves, TwoWhole, {"rot", "rotheld", "restart", "heard"}) EXCEPT !.k = 4]}
\* The order of #576: y is ordered with disk 2 down, disk 1 alone rots, and only disks 1 and then 3 restart, 3 while it is
\* down and once disk 2 has the decision that keeps y.
DoubtBackOrder ==
    /\ sends'[2] = sends[2] \/ \A n \in Node : IvAt(n, 1) = 2
    /\ tbl' = tbl \/ Len(tbl) # 2 \/ run[1] = 2
    /\ rot'[2] = rot[2]
    /\ rot'[1] \subseteq rot[1] \/ Cardinality(dlog[1][1]) = 2
    /\ run'[2] = run[2]
    /\ run'[1] = run[1] \/ (run[1] = 1 /\ rot[1] # {} /\ Cur(1) = 2)
    /\ run'[3] = run[3] \/ persIv[2][1] > 2
    /\ lost'[1] = {}
SpecDoubtBack == Init /\ [][Next /\ DoubtBackOrder]_vars
\* The same where y alone rots, disk 1 still holds x, and disk 3 loses its record once both others decided, before it is back.
DoubtLostOrder ==
    /\ DoubtBackOrder
    /\ run'[1] = run[1] \/ dlog'[1][1] # {}
    /\ rot'[1] \subseteq rot[1] \/ \E e \in rot'[1] : IvOfV(e.v) = 2
    /\ run'[3] = run[3] \/ (persIv[1][1] > 2 /\ lost'[3] # {})
    /\ tbl' = tbl \/ Len(tbl) # 3 \/ lost[3] # {}
SpecDoubtLost == Init /\ [][Next /\ DoubtLostOrder]_vars
\* The same with a copy that rots on disk 3 in place of the lost record.
DoubtRottedOrder ==
    /\ DoubtBackOrder
    /\ run'[1] = run[1] \/ dlog'[1][1] # {}
    /\ rot'[1] \subseteq rot[1] \/ \E e \in rot'[1] : IvOfV(e.v) = 2
    /\ rot'[3] = rot[3] \/ (persIv[1][1] > 2 /\ persIv[2][1] > 2)
    /\ run'[3] = run[3] \/ rot[3] # {}
    /\ tbl' = tbl \/ Len(tbl) # 3 \/ run[3] = 2
SpecDoubtRotted == Init /\ [][Next /\ DoubtRottedOrder]_vars

\* ci-doubt-served, neg-doubt-drops-served, neg-doubt-unrecorded-is-never: y, ordered with disk 2 down, reaches no disk but 1, or 3 too, and is kept and
\* served with disk 3 down. Disk 1 goes down before disk 2 has its copy, as disk 3 comes back: disk 3 proves that no client
\* heard OK for y, not that none read it.
DoubtServedPlans == {Plan(<<Mark(2, "down"), Up3("up", "up", "down"), Up3("down", "up", "up")>>, TwoWhole, {})}

\* ci-doubt-withheld, neg-doubt-serves-unproved: a write with disk 4 down reaches disks 1 and 2, not 3. It rots on disk 1,
\* which restarts, and disk 2, whose log is full, is down with 3: the write is kept, unfound, until disk 2 serves the
\* recovery's read, and lands on disks 1 and 4 one after the other, or in the interval the primary then asks for. Then 1
\* and 2 are down, and 3 is back beside 4.
Up4(a, b, c, d) == Tab(1, <<1, 2, 3, 4>>, <<a, b, c, d>>, {})
DoubtWithheldPlans ==
    {[Plan(<<Mark(4, "down"), Up4("up", "down", "down", "up"), Up4("down", "down", "up", "up")>>, OneWhole,
           {"rot", "rotheld", "norot3", "fill", "aimed2", "restart", "aimed1"}) EXCEPT !.k = 3]}
Mem4 == [p \in PGs |-> <<1, 2, 3, 4>>]
DoubtWithheldOrder ==
    /\ sends'[1] = sends[1] \/ \A n \in Node : IvAt(n, 1) = 2
    /\ step # 2 \/ step' = 2 \/ (run[1] = 2 /\ dlog'[2][1] # {} /\ dlog'[3][1] = {})
    /\ full' = full \/ Cur(1) > 2
    /\ run'[1] = run[1] \/ (rot[1] # {} /\ dlog[2][1] # {} /\ Cur(1) = 2)
    /\ \A d \in Disk \ {1} : rot'[d] = rot[d]
    /\ step # 3 \/ step' = 3 \/ \E x \in act : x.k > 2
SpecDoubtWithheld == Init /\ [][Next /\ DoubtWithheldOrder]_vars
\* ci-doubt-end-lost, neg-doubt-serves-recopied: the same, with the restart right after the rot and disk 2 full as soon as the
\* interval starts. Once disks 1 and 4 have their copies, 1 and 2 go down, and at once disk 4 restarts without the record
\* that ended its copy: it says once more that nobody read the write.
DoubtEndLostPlans == {[x EXCEPT !.f = (@ \ {"aimed1"}) \cup {"endrot"}, !.k = 4] : x \in DoubtWithheldPlans}
DoubtEndLostLater ==
    /\ DoubtWithheldOrder
    /\ run'[2] = run[2] /\ run'[3] = run[3]
    /\ rot[1] = {} \/ run[1] # 1 \/ run'[1] # 1
    /\ Cur(1) < 3 \/ full # {} \/ full' # {}
    /\ step # 3 \/ step' = 3 \/ (miss[1][1] = NoMiss /\ miss[4][1] = NoMiss)
    /\ faults # 3 \/ faults' = 3 \/ run'[4] # run[4]
    /\ run'[4] = run[4] \/ (step > 3 /\ miss[4][1] = NoMiss /\ miss'[4][1] # NoMiss)
    /\ run'[1] = run[1] \/ miss'[1] = miss[1]
DoubtEndLostOrder == DoubtEndLostLater /\ (step < 4 \/ run[4] # 1 \/ run'[4] # 1)
SpecDoubtEndLost == Init /\ [][Next /\ DoubtEndLostOrder]_vars
\* deep-doubt-end-lost: disk 4 restarts so at any moment after 1 and 2 go down.
SpecDoubtEndLostLater == Init /\ [][Next /\ DoubtEndLostLater]_vars

\* neg-doubt-down-proves: the same, where disk 3, which was not up in the interval that served y, is taken to prove that it never activated.
\* neg-doubt-one-proves: then disk 3 restarts before it persists the next decision, which only disk 2 has, so that interval never activates. In the
\* one after, disk 3 proves that of it, and of the interval that served y nothing.
DoubtServedAgainPlans == {[x EXCEPT !.f = {"restart"}, !.k = 1, !.s = 1] : x \in DoubtServedPlans}
ServedAgainOrder ==
    /\ run'[1] = run[1] /\ run'[2] = run[2]
    /\ sends'[1] = sends[1] \/ \A n \in Node : IvAt(n, 1) = 2
    /\ step # 3 \/ step' = 3 \/ \E x \in act : x.k = 3
    /\ run'[3] = run[3] \/ (persIv[2][1] = 4 /\ persIv[3][1] < 4)
SpecDoubtServedAgain == Init /\ [][Next /\ ServedAgainOrder]_vars

\* ci-doubt-kept-then-lost: y may reach disks 1 and 3 alone. Disk 3 loses its record of y, and with disk 2, which lacks y, down, y is
\* kept from disk 1. Disk 1 then loses its record too, and disk 2 is back.
KeptThenLostPlans == {[Plan(<<Mark(2, "down"), Mark(2, "up")>>, OneWhole, {"restart", "lostrec", "heard"}) EXCEPT !.k = 2]}
KeptThenLostOrder == run'[2] = run[2] /\ (run'[1] = run[1] \/ persIv[3][1] > 1)
SpecKeptThenLost == Init /\ [][Next /\ KeptThenLostOrder]_vars

\* ci-doubt-idle, neg-doubt-idle-unheard: y, ordered with disk 2 down, reaches disk 1 alone, and is kept from there with disk 3 down. It rots on
\* disk 1, which restarts, and disk 3 is back. Where disk 1 went without that decision, its reply proves that nobody read y.
IdlePlans == {[Plan(DoubtBackMoves, OneWhole, {"rot", "rotheld", "norot3", "restart", "heard"}) EXCEPT !.k = 2]}
IdleOrder == /\ run'[2] = run[2] /\ run'[3] = run[3]
             /\ rot'[2] = rot[2]
             /\ sends'[1] = sends[1] \/ \A n \in Node : IvAt(n, 1) = 2
SpecIdle == Init /\ [][Next /\ IdleOrder]_vars

=============================================================================
