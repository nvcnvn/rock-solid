----------------------------- MODULE epoch_split -----------------------------
\* epoch, with ci configurations split so that each part fits the ci budget,
\* by the plan step a restart comes at or the interval the first write is
\* ordered in.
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

\* For Spec alone, parts that share less: a restart only at a plan step from lo
\* to hi, and no plan step past hi before one; or no restart. A behavior with
\* its one restart is in the part of its step, one with none in NoRestart; at
\* step 2 a part may take node 2's restart or another's.
\* Stopping the plan breaks fairness, so a FairSpec configuration uses NextAt.
RestartIn(lo, hi) == /\ Next
                     /\ run' = run \/ step \in lo..hi
                     /\ step' <= hi \/ \E n \in Node : run[n] > 1
SpecIn1 == Init /\ [][RestartIn(1, 1)]_vars
SpecIn2Node2 == Init /\ [][RestartIn(2, 2) /\ \A n \in Node \ {2} : run'[n] = run[n]]_vars
SpecIn2Others == Init /\ [][RestartIn(2, 2) /\ run'[2] = run[2]]_vars
SpecIn2 == Init /\ [][RestartIn(2, 2)]_vars
SpecIn3on == Init /\ [][RestartIn(3, Len(plan.m) + 1)]_vars
SpecIn1to3 == Init /\ [][RestartIn(1, 3)]_vars
SpecIn4 == Init /\ [][RestartIn(4, 4)]_vars
SpecIn5 == Init /\ [][RestartIn(5, 5)]_vars
SpecIn6on == Init /\ [][RestartIn(6, Len(plan.m) + 1)]_vars
SpecNoRestart == Init /\ [][Next /\ run' = run]_vars

\* For a plan with no restart, by the interval the first version is ordered
\* in, which every later state keeps in vers. A behavior that orders nothing is
\* in every part.
FirstOrderIn(P(_)) == Next /\ (vers # {} \/ \A r \in vers' : P(IvOfV(r.v)))
SpecFirstBy1 == Init /\ [][FirstOrderIn(LAMBDA k : k <= 1)]_vars
SpecFirstIn2 == Init /\ [][FirstOrderIn(LAMBDA k : k = 2)]_vars
SpecFirstAfter2 == Init /\ [][FirstOrderIn(LAMBDA k : k > 2)]_vars
\* The interval-1 part again, by the write the first version ordered is of.
FirstOfWrite(i) == Next /\ (vers # {} \/ \A r \in vers' : r.w = i)
SpecFirstBy1W1 == Init /\ [][FirstOrderIn(LAMBDA k : k <= 1) /\ FirstOfWrite(1)]_vars
SpecFirstBy1W2 == Init /\ [][FirstOrderIn(LAMBDA k : k <= 1) /\ FirstOfWrite(2)]_vars
=============================================================================
