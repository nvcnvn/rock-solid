---- MODULE review_d ----
EXTENDS epoch_unfound
\* deep-former-lost's plan, both writes sent once every node is in interval 2, each restart losing something.
DeepOrder ==
    /\ vers' = vers \/ \A n \in Node : IvAt(n, 2) = 2
    /\ run' = run \/ \E d \in 1..3 : dlog'[d] # dlog[d]
SpecDeepOrder == Init /\ [][Next /\ DeepOrder]_vars
====
