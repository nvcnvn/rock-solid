---- MODULE review_r ----
EXTENDS epoch_unfound
\* One order of deep-former-lost's plan: disks 1 and 2 restart past the first write's lost record, the interval decides, and
\* then disk 3, which the PG left, restarts past the second write's.
Lost1(d) == dlog[d][2] # {} /\ Cardinality(dlog[d][2]) = 1
ThreeOrder ==
    /\ vers' = vers \/ \A n \in Node : IvAt(n, 2) = 2
    /\ step # 2 \/ step' = 2 \/ (\A i \in 1..2 : wst[i] = 2)
    /\ rot' = rot
    /\ run'[1] = run[1] \/ (Cardinality(dlog[1][2]) = 2 /\ dlog'[1][2] = {Max(dlog[1][2])})
    /\ run'[2] = run[2] \/ (run[1] = 2 /\ Cardinality(dlog[2][2]) = 2 /\ dlog'[2][2] = {Max(dlog[2][2])})
    /\ run'[3] = run[3] \/ (run[2] = 2 /\ (\E x \in dec : x.k = 3) /\ Cardinality(dlog[3][2]) = 2 /\ dlog'[3][2] = {Min(dlog[3][2])})
SpecThree == Init /\ [][Next /\ ThreeOrder]_vars
====
