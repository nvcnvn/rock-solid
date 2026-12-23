---------------------------- MODULE recall_raise ----------------------------
\* A direct write of a holder that opened the file under Tier 1, with no mode, and so owes no mtime
\* commit, also once the format level brings Tier 2. recall.tla has no direct write of such a holder;
\* here one takes the place of its Fdatasync.
EXTENDS recall

BareStore(n) ==
    /\ ~dflags[n].mt
    /\ Open(n) /\ Serving(n) /\ Buffered(n) # {} /\ DSize(n) = size /\ ~cm[n].on
    /\ store' = Flushed(n)
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = LetGo(n, @)]
    /\ UNCHANGED <<size, kmt, kpo, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   pc, attr, ksize, fetch, dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg,
                   budget>>
=============================================================================
