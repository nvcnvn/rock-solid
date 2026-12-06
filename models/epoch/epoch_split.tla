----------------------------- MODULE epoch_split -----------------------------
\* epoch, with the plans of ci configurations that restart any node split by
\* the node restarted, so that each part fits the ci budget. "aimed1"
\* restarts node 1, "aimed" node 2 and "stop2" node 3; none of these plans
\* fills a disk, formats one or runs clocks, where those flags act too.
EXTENDS epoch

At(S, x) == {[q EXCEPT !.f = @ \cup {x}] : q \in S}

MoveAnswer1 == At(MoveAnswer, "aimed1")
MoveAnswer2 == At(MoveAnswer, "aimed")
MoveAnswer3 == At(MoveAnswer, "stop2")
Restarted12 == At(RestartedPlans, "aimed1") \cup At(RestartedPlans, "aimed")
=============================================================================
