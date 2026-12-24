---- MODULE review_j ----
EXTENDS epoch_unfound
Hist(c) == {<<g.v, IF g.d = 100 THEN "named" ELSE "gone">> : g \in {y \in lsrc : ~y.last /\ y.c = c}}
Zero(c) == [c |-> c, v |-> Newest(AckedV(c)), last |-> TRUE, d |-> 0] \in lsrc
AV(n, p, c) == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
Prem(p, n, c) ==
    /\ \A d \in Node : dnode[d] # 0
    /\ ChunkPG[c] = p /\ Leads(n, p) /\ pr[n][p].act /\ AV(n, p, c) # {}
    /\ Decided(n, p, IvAt(n, p))
    /\ ~(c \in TheDec(n, p, IvAt(n, p)).unf /\ ForLost(TheDec(n, p, IvAt(n, p)), c))
ConcOld(p, n, c) ==
    LET A == AV(n, p, c) IN
    \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
    \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ c \in ahd[d]
                         /\ \E g \in rdrp[d] : g.c = c
                         /\ ~ListedSource(TheDec(n, p, IvAt(n, p)), c)
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
YN(b) == IF b THEN "y" ELSE "n"
\* One line a distinct state: what each excuse of PrimarySource and NoStranded lets through.
Probe ==
    \A p \in PG, n \in Node, c \in Chunk :
       /\ (Prem(p, n, c) /\ (Zero(c) \/ \E d \in Disk : Forgotten(ep[n], p, d, c))) =>
            PrintT(<<"PS", "zero", YN(Zero(c)), "forgotten", YN(\E d \in Disk : Forgotten(ep[n], p, d, c)), "source", YN(ConcOld(p, n, c)),
                     "3 holds", YN(HoldsAcked(3, c)), Hist(c), "cur", YN(ep[n] = Len(tbl))>>)
       /\ (Prem(p, n, c) /\ ~Zero(c) /\ ~(\E d \in Disk : Forgotten(ep[n], p, d, c)) /\ ~ConcOld(p, n, c)) =>
            PrintT(<<"PSx", "next", YN(FormerNext(ep[n], p, c, AV(n, p, c))), "doubted", YN(OnlyDoubted(ep[n], p, c, AV(n, p, c))), Hist(c), "ask", YN(reqIv[p] = IvAt(n, p)), "room", YN(TableRoom)>>)
ProbeNS ==
    \A c \in Chunk : LET p == ChunkPG[c] IN
       (AckedV(c) # {} /\ \E d \in Disk : Forgotten(Len(tbl), p, d, c) /\ ~Removed(p, d) /\ ServesCommitted(d, c)) =>
          PrintT(<<"NS", "zero", YN(Zero(c)), "member serves", YN(\E d \in Mem(p, Cur(p)) : CanServe(d, c)), Hist(c)>>)
\* The excuse of #498 only: what the table still named at the last loss.
Stop == TRUE
====
