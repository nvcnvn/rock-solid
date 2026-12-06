----------------------------- MODULE epoch_split -----------------------------
\* epoch, with ci configurations that restart a node split so that each part
\* fits the ci budget: by the node restarted, or by the plan step the restart
\* comes at. "aimed1" restarts node 1, "aimed" node 2 and "stop2" node 3; none
\* of these plans fills a disk, formats one or runs clocks, where those flags
\* act too.
EXTENDS epoch

MoveAnswer1 == WithFlags(MoveAnswer, {"aimed1"})
MoveAnswer2 == WithFlags(MoveAnswer, {"aimed"})
MoveAnswer3 == WithFlags(MoveAnswer, {"stop2"})
Restarted12 == WithFlags(RestartedPlans, {"aimed1"}) \cup WithFlags(RestartedPlans, {"aimed"})

\* Next with a restart only while the plan is at step 1, step 2, or step 3 or
\* later. Restart is a choice, never a Protocol step, so fairness is unchanged:
\* a behavior of Spec or FairSpec with its one restart is in the part of the
\* step it came at, and one with none is in every part.
NextAt1 == Next /\ (run' = run \/ step = 1)
NextAt2 == Next /\ (run' = run \/ step = 2)
NextAt3 == Next /\ (run' = run \/ step >= 3)
Fair == WF_vars(Protocol) /\ WF_vars(\E g, h \in Node : OpenLapse(g, h))
SpecAt1 == Init /\ [][NextAt1]_vars
SpecAt2 == Init /\ [][NextAt2]_vars
SpecAt3 == Init /\ [][NextAt3]_vars
FairAt1 == SpecAt1 /\ Fair
FairAt2 == SpecAt2 /\ Fair
FairAt3 == SpecAt3 /\ Fair
=============================================================================
