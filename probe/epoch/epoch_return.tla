----------------------------- MODULE epoch_return -----------------------------
\* epoch, with the plans of a node that reboots under its maintenance mark: the
\* leader ends the mark at the node's first good heartbeat after
\* node_down_after of silence, MarkDisk from maint to up.
EXTENDS epoch

\* PG 2's member on node d marked, W1 taken on the other alone, node d
\* restarted at any point, and the mark ended; W2, sent once W1 is
\* acknowledged, waits for recovery of the copy that missed W1. Disk 3 returns
\* a replica, disk 2 the primary, which then lists the chunk itself.
MaintReturn(d, f) == Plan(<<Mark(d, "maint"), Mark(d, "up")>>, <<Partial2[1], [Partial2[2] EXCEPT !.after = 1]>>, {"restart", f, "past", "late"})
ReplicaReturnPlans == {MaintReturn(3, "stop2")}
PrimaryReturnPlans == {MaintReturn(2, "aimed")}

\* A member back from maintenance is recovered: once the plan is done and the
\* last interval activated, in the end no up member lists a chunk, unless the
\* table bound left the new interval its primary asked for unmade.
ReturnedRecovers ==
    <>[](\A p \in PG :
           (step > Len(plan.m) /\ reqIv[p] # Cur(p) /\ \E a \in act : a.p = p /\ a.k = Cur(p))
           => \A d \in UpIn(p, Cur(p)), c \in ChunksOf(p) : miss[d][c] = NoMiss)
=============================================================================
