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

\* The same for the first client send, for a plan with no restart: a send only
\* at a plan step from lo to hi, and no plan step past hi before one. With hi
\* past the plan's end, the part also holds every behavior that sends nothing.
SendIn(lo, hi) == LET sent == \E i \in DOMAIN sends : sends[i] > 0
                  IN /\ Next
                     /\ sends' = sends \/ step \in lo..hi \/ sent
                     /\ step' <= hi \/ sent
SpecSendIn1to2 == Init /\ [][SendIn(1, 2)]_vars
SpecSendIn3on == Init /\ [][SendIn(3, Len(plan.m) + 1)]_vars
SpecSendIn3 == Init /\ [][SendIn(3, 3)]_vars
SpecSendIn4 == Init /\ [][SendIn(4, 4)]_vars
SpecSendIn4on == Init /\ [][SendIn(4, Len(plan.m) + 1)]_vars

\* For a plan with no restart, by the interval the first version is ordered
\* in, which every later state keeps in vers: up to k, or after k. A behavior
\* that orders nothing is in both.
FirstOrderBy(k) == Next /\ (vers # {} \/ \A r \in vers' : IvOfV(r.v) <= k)
FirstOrderAfter(k) == Next /\ (vers # {} \/ \A r \in vers' : IvOfV(r.v) > k)
SpecFirstBy2 == Init /\ [][FirstOrderBy(2)]_vars
SpecFirstAfter2 == Init /\ [][FirstOrderAfter(2)]_vars
SpecFirstBy3 == Init /\ [][FirstOrderBy(3)]_vars
SpecFirstAfter3 == Init /\ [][FirstOrderAfter(3)]_vars
SpecFirstBy1 == Init /\ [][FirstOrderBy(1)]_vars
SpecFirstAfter1 == Init /\ [][FirstOrderAfter(1)]_vars
=============================================================================
