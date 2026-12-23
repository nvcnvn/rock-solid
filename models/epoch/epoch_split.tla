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

\* By the node that restarts first: a behavior whose first restart is of a
\* node in N is in the part of N, any restart allowed after it; one with none
\* is in every part.
RestartOnly(N) == (\E n \in Node : run[n] > 1) \/ \A n \in Node \ N : run'[n] = run[n]
SpecAt1Node2 == Init /\ [][NextAt1 /\ RestartOnly({2})]_vars
SpecAt1Others == Init /\ [][NextAt1 /\ RestartOnly({1, 3})]_vars
SpecNode1 == Init /\ [][Next /\ RestartOnly({1})]_vars
SpecNode2 == Init /\ [][Next /\ RestartOnly({2})]_vars
SpecNode3 == Init /\ [][Next /\ RestartOnly({3})]_vars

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
\* SpecIn2 again, by how many versions were ordered before the plan's first
\* step, which every later state keeps in vers: at most one, or more; a
\* behavior that never takes the step is in the second.
SpecIn2Upto1 == Init /\ [][RestartIn(2, 2) /\ (step > 1 \/ Cardinality(vers') <= 1)]_vars
SpecIn2From2 == Init /\ [][RestartIn(2, 2) /\ (step' = step \/ step > 1 \/ Cardinality(vers) > 1)]_vars

\* For a plan with no restart, by the interval the first version is ordered
\* in, which every later state keeps in vers. A behavior that orders nothing is
\* in every part.
FirstOrderIn(P(_)) == Next /\ (vers # {} \/ \A r \in vers' : P(IvOfV(r.v)))
SpecFirstBy1 == Init /\ [][FirstOrderIn(LAMBDA k : k <= 1)]_vars
SpecFirstIn2 == Init /\ [][FirstOrderIn(LAMBDA k : k = 2)]_vars
SpecFirstAfter2 == Init /\ [][FirstOrderIn(LAMBDA k : k > 2)]_vars
\* The interval-1 part again, by the write the first version ordered is of
\* and the node that restarts, if one does: a behavior with no restart is in
\* every part of its write.
FirstOfWrite(i) == Next /\ (vers # {} \/ \A r \in vers' : r.w = i)
By1Restarting(i, m) == FirstOrderIn(LAMBDA k : k <= 1) /\ FirstOfWrite(i) /\ \A n \in Node \ {m} : run'[n] = run[n]
SpecBy1W1R1 == Init /\ [][By1Restarting(1, 1)]_vars
SpecBy1W1R2 == Init /\ [][By1Restarting(1, 2)]_vars
SpecBy1W1R3 == Init /\ [][By1Restarting(1, 3)]_vars
SpecBy1W2R1 == Init /\ [][By1Restarting(2, 1)]_vars
SpecBy1W2R2 == Init /\ [][By1Restarting(2, 2)]_vars
SpecBy1W2R3 == Init /\ [][By1Restarting(2, 3)]_vars
\* The interval-1 part again, by the write the first version ordered is of, for a plan with no restart, and the rest.
FirstBy1Of(i) == Next /\ (vers # {} \/ \A r \in vers' : IvOfV(r.v) <= 1 /\ r.w = i)
SpecFirstBy1W1 == Init /\ [][FirstBy1Of(1)]_vars
SpecFirstBy1W2 == Init /\ [][FirstBy1Of(2)]_vars
SpecFirstAfter1 == Init /\ [][FirstOrderIn(LAMBDA k : k > 1)]_vars
\* The interval-1 part again, for a plan that may restart a node more than
\* once: by the plan step the first restart comes at, any restart allowed
\* after it; a behavior with no restart is in SpecBy1NoRestart.
By1FirstRestartIn(lo, hi) == /\ FirstOrderIn(LAMBDA k : k <= 1)
                             /\ \/ \E n \in Node : run[n] > 1
                                \/ run' = run /\ step' <= hi
                                \/ run' # run /\ step \in lo..hi
SpecBy1Restart1 == Init /\ [][By1FirstRestartIn(1, 1)]_vars
SpecBy1Restart2 == Init /\ [][By1FirstRestartIn(2, 2)]_vars
SpecBy1Restart3on == Init /\ [][By1FirstRestartIn(3, Len(plan.m) + 1)]_vars
SpecBy1NoRestart == Init /\ [][FirstOrderIn(LAMBDA k : k <= 1) /\ run' = run]_vars
\* UnactivatedLeftPlans along its story alone: member 1 goes down once the write
\* is ordered, primary 2 is cut off with its decision persisted and its interval
\* not activated, and comes back once the interval without it activated and its
\* store holds the table that left it out. deep-decided-then-left takes the
\* changes at any other point.
DecidedThenLeft ==
    CASE step = 1 -> vers # {}
      [] step = 2 -> persIv[2][2] = 2 /\ ~\E a \in act : a.p = 2 /\ a.k = 2
      [] step = 4 -> ep[2] = Len(tbl) /\ \E a \in act : a.p = 2 /\ a.k = Cur(2)
      [] OTHER -> TRUE
SpecDecidedLeft == Init /\ [][Next /\ (step' = step \/ DecidedThenLeft)]_vars
\* The same story with primary 2's decision still in flight to its log as the PG leaves it: the records turn durable
\* at any later point, or are lost to its restart. The other members' lists are durable as they were decided, or asked for later.
LeftInFlight ==
    /\ \A d \in Disk \ {2} : mrecv'[d] = {}
    /\ step' = step \/ IF step = 2 THEN \E x \in mrecv[2] : x.k = 2 ELSE DecidedThenLeft
SpecLeftInFlight == Init /\ [][Next /\ LeftInFlight]_vars
=============================================================================
