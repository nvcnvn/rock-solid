--------------------------- MODULE epoch_restarts ---------------------------
\* epoch_split, with ReplicaThenMaint's restart of node 1 between its two
\* changes cut again, by the interval the first version is ordered in: at most
\* 1, or later. Every later state keeps that version in vers, so the parts
\* share only what orders nothing. RestartIn leaves out a behavior with no
\* restart from the second change on: ci-restarts-at1-maint and -maint13 take
\* the same plan with none. A module of its own, so no pass of a
\* configuration of epoch_split is void.
EXTENDS epoch_split

RestartPlansMaint1 == WithFlags(RestartPlansMaint, {"aimed1"})
SpecIn2FirstBy1 == Init /\ [][RestartIn(2, 2) /\ FirstOrderIn(LAMBDA k : k <= 1)]_vars
SpecIn2FirstAfter1 == Init /\ [][RestartIn(2, 2) /\ FirstOrderIn(LAMBDA k : k > 1)]_vars
=============================================================================
