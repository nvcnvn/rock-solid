----------------------------- MODULE epoch_held -----------------------------
\* epoch, with the plans where a disk that is down, but answers peering, proves that no client heard OK for the
\* newest write an up disk holds, and alone holds the version below it whole (#514).
EXTENDS epoch

\* PG 1 on disks 1, 2 and 3, min_live 2. Disk 3 misses the acknowledged write; the next one reaches disk 2 and not
\* the log of disk 1, its primary, which fails it or restarts first (no other node restarts). Disk 1 is marked down, before
\* disk 3 is back or after, and comes back at last.
TwoOutInTurn == <<Mark(3, "down"), Mark(1, "down"), Mark(3, "up"), Mark(1, "up")>>
OutAfterBack == <<Mark(3, "down"), Mark(3, "up"), Mark(1, "down"), Mark(1, "up")>>
DownHolderPlans == {Plan(m, TwoWhole, {"restart", "aimed1", "ownfail"}) : m \in {TwoOutInTurn, OutAfterBack}}

\* ci-down-holder-resend: the second write's client sends it again (AppliedOnce).
ResentPlans == {Plan(TwoOutInTurn, TwoWhole, {"restart", "aimed1"})}

\* ci-down-holder-reissue: the write over the acknowledged one is a daemon's that dies; its successor writes the block
\* again and, once that is acknowledged, writes over it. The dead daemon's write, kept as disk 2 holds it, must not
\* come back over those (NoResurrectedWrite).
Reissued ==
    <<[c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 1, re |-> 0, after |-> 0],
      [c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 1, re |-> 0, after |-> 1],
      [c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 2, re |-> 2, after |-> 0],
      [c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 2, re |-> 0, after |-> 3]>>
ReissuedPlans == {Plan(TwoOutInTurn, Reissued, {"restart", "aimed1", "die"})}

\* The first write is ordered once disk 3 is down, the next change waits until disk 2 holds the second over it, and disk 1
\* fails only then. Everything after that is free.
Logs1(d) == Cardinality(dlog[d][1])
DownHolderOrder ==
    /\ vers' = vers \/ vers # {} \/ \A n \in 1..2 : IvAt(n, 1) = 2
    /\ step # 2 \/ step' = 2 \/ Logs1(2) = 2
    /\ faults' = faults \/ (step = 2 /\ Logs1(2) = 2)
SpecDownHolder == Init /\ [][Next /\ DownHolderOrder]_vars
=============================================================================
