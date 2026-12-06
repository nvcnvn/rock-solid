--------------------------- MODULE neg_halted_next ---------------------------
\* compare, with every step applying at most one entry per replica, for neg-halted-serves-next.
EXTENDS compare

OneEntryAStep == \A r \in Replicas : app'[r] <= app[r] + 1
SpecNext == Init /\ [][Next /\ OneEntryAStep]_vars
=============================================================================
