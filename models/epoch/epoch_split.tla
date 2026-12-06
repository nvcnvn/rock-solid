----------------------------- MODULE epoch_split -----------------------------
\* epoch, with ci configurations that restart a node split so that each part
\* fits the ci budget, by the plan step the restart comes at.
EXTENDS epoch

\* Next with a restart only while the plan is at step 1, step 2, or step 3 or
\* later. Restart is a choice, never a Protocol step, so fairness is unchanged:
\* a behavior of Spec or FairSpec with its one restart is in the part of the
\* step it came at, and one with none is in every part.
NextAt1 == Next /\ (run' = run \/ step = 1)
NextAt2 == Next /\ (run' = run \/ step = 2)
NextAt3 == Next /\ (run' = run \/ step >= 3)
SpecAt1 == Init /\ [][NextAt1]_vars
SpecAt2 == Init /\ [][NextAt2]_vars
SpecAt3 == Init /\ [][NextAt3]_vars
=============================================================================
