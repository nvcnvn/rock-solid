----------------------------- MODULE epoch_split -----------------------------
\* epoch, with ci configurations that restart a node split so that each part
\* fits the ci budget: by the node restarted, or by the plan step the restart
\* comes at. "aimed1" restarts node 1, "aimed" node 2 and "stop2" node 3; none
\* of these plans fills a disk, formats one or runs clocks, where those flags
\* act too.
EXTENDS epoch

At(S, x) == {[q EXCEPT !.f = @ \cup {x}] : q \in S}

MoveAnswer1 == At(MoveAnswer, "aimed1")
MoveAnswer2 == At(MoveAnswer, "aimed")
MoveAnswer3 == At(MoveAnswer, "stop2")
Restarted12 == At(RestartedPlans, "aimed1") \cup At(RestartedPlans, "aimed")

\* Next with a restart only while the plan is at a step in S. Restart is a
\* choice, never a Protocol step, so fairness is unchanged, and each behavior
\* of Spec or FairSpec is in the part whose step its one restart came at.
RestartAt(S) == run' = run \/ step \in S
NextAt1 == Next /\ RestartAt({1})
NextAt2 == Next /\ RestartAt({2})
NextAt3 == Next /\ RestartAt({3})
Fair == WF_vars(Protocol) /\ WF_vars(\E g, h \in Node : OpenLapse(g, h))
SpecAt1 == Init /\ [][NextAt1]_vars
SpecAt2 == Init /\ [][NextAt2]_vars
SpecAt3 == Init /\ [][NextAt3]_vars
FairAt1 == SpecAt1 /\ Fair
FairAt2 == SpecAt2 /\ Fair
FairAt3 == SpecAt3 /\ Fair
=============================================================================
