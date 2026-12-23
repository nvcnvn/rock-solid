---- MODULE review_taken ----
\* review: names a changed step no control of epoch_eq meets: a run that breaks the property takes the step.
EXTENDS epoch_split
NoRecoverLate == [][~\E n \in Node, c \in Chunk, x \in dec : RecoverLate(n, c, x)]_vars
NoGoneRefusesRecovery == [][~\E n \in Node, c \in Chunk, d \in Disk : GoneRefusesRecovery(n, c, d)]_vars
NoOver == [][~\E n \in Node, c \in Chunk, x \in dec : \E v \in {x.kept[c]} \cup {r.v : r \in vers}, s \in Disk : RecoverOver(n, c, x, v, s)]_vars
NoReplay == [][~\E n \in Node, c \in Chunk, x \in dec : \E s \in Disk : RecoverReplay(n, c, x, s)]_vars
NoOwn == \A n \in Node, c \in Chunk, x \in dec : ~OwnCopy(n, c, x)
NoOwnLeft == \A n \in Node, c \in Chunk, x \in dec : ~(OwnCopy(n, c, x) /\ Cur(x.p) > x.k)
====
