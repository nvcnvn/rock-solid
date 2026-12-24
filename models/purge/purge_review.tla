---------------------------- MODULE purge_review ----------------------------
\* purge_resend with one history variable: late is TRUE once a cut returned to its caller from the replay
\* record while its node still counts a write made before that cut, whose bytes a stat and a read of that
\* node then show after the call returned.
EXTENDS purge_resend

VARIABLE late

VInit == RInit /\ late = FALSE
VNext == /\ RNext
         /\ late' = (late \/ \E c \in cuts \ cuts' : c.re /\ \E w \in writes' :
                        w.n = c.n /\ w.i = c.i /\ w.st = "size" /\ w.made < c.at[3] /\ w.b >= size[c.i])
VSpec == VInit /\ [][VNext]_<<rvars, late>>

ReturnedCutIsSeen == ~late
=============================================================================
