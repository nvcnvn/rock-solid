---- MODULE review_o ----
EXTENDS epoch_unfound
Loses == run' = run \/ \E d \in 1..3 : dlog'[d] # dlog[d]
In2 == vers' = vers \/ \A n \in Node : IvAt(n, 2) = 2
\* The disk that leaves may restart, past a lost record or clean.
SpecO3 == Init /\ [][Next /\ In2 /\ (run'[3] # run[3] \/ Loses)]_vars
\* A member may restart clean.
SpecOClean == Init /\ [][Next /\ In2 /\ run'[3] = run[3]]_vars
\* The write is taken at any interval.
SpecOAny == Init /\ [][Next /\ Loses /\ run'[3] = run[3]]_vars
\* The losses come at any point of the move (EarlyPlans has no "aftermoves").
EarlyPlans == {[x EXCEPT !.f = @ \ {"aftermoves"}] : x \in FormerLostOncePlans}
SpecOEarly == Init /\ [][Next /\ In2 /\ Loses /\ run'[3] = run[3]]_vars
\* One fault more.
ThreePlans == {[x EXCEPT !.k = 3] : x \in FormerLostOncePlans}
====
