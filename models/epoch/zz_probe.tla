------------------------------ MODULE zz_probe ------------------------------
EXTENDS epoch_split
RECURSIVE SeqOf(_)
SeqOf(S) == IF S = {} THEN <<>> ELSE LET x == CHOOSE y \in S : TRUE IN <<x>> \o SeqOf(S \ {x})
PlanSeq == SeqOf(Plans)
PI == IF Cardinality(Plans) = 1 THEN 1 ELSE CHOOSE i \in DOMAIN PlanSeq : PlanSeq[i] = plan
Vs == {r.c * 100 + IvOfV(r.v) * 10 + r.w : r \in vers}
Ds == {x.p * 100 + x.k * 10 + (IF \E c \in ChunksOf(x.p) : x.kept[c] # 0 THEN 1 ELSE 0) : x \in {y \in dec : y.k > 1}}
As == {x.p * 10 + x.k : x \in {y \in act : y.k > 1}}
Rs == {n \in Node : run[n] > 1}
Probe == PrintT("@" \o ToString(PI) \o " " \o ToString(step) \o " V" \o ToString(Vs) \o " R" \o ToString(Rs) \o " D" \o ToString(Ds) \o " A" \o ToString(As) \o " F" \o ToString(faults) \o " K" \o ToString(Cardinality(ackd)))
PlansShown == PrintT("PLANS " \o ToString(PlanSeq))
ASSUME PlansShown
=============================================================================
