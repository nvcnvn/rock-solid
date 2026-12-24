----------------------------- MODULE epoch_lost -----------------------------
\* epoch, with the plan of a record that a disk passed as lost and reads well at a later restart (#405).
EXTENDS epoch

\* PG 1 on disks 1 and 2, with a min_live of 1. W1 is acknowledged on both. W2, to block 1, reaches the log of disk 1, the
\* primary, alone. Disk 1 restarts past the record of W2, so the PG decides without it; W3, to block 2, is acknowledged, and
\* disk 1 restarts once more.
Lone == OneWhole \o <<[OneWhole[1] EXCEPT !.whole = FALSE, !.after = 1], [OneWhole[1] EXCEPT !.whole = FALSE, !.blk = 2, !.after = 1]>>
TwoBlocks == [c \in Chunks1 |-> 2]
LostStaysPlans == {[Plan(<<>>, Lone, {"lostrec", "restart"}) EXCEPT !.k = 2, !.s = 3]}
\* W1 is version 9 and W2 version 10, both of interval 1. The order that keeps the search small: each restart comes at its
\* step above.
LoneOrder ==
    /\ run'[1] = run[1] \/ (run[1] = 1 /\ dlog[1][1] = {9, 10} /\ dlog[2][1] = {9}) \/ (run[1] = 2 /\ wst[3] = 2)
    /\ \A n \in Node \ {1} : run'[n] = run[n]
    /\ wst'[3] = wst[3] \/ run[1] = 2
SpecLone == Init /\ [][Next /\ LoneOrder]_vars
=============================================================================
