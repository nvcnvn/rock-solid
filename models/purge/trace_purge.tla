----------------------------- MODULE trace_purge -----------------------------
\* Trace validation of the purge model: TLC checks that the steps a group's files' owner, its purger, its
\* Txns and its clients took on a few files of one slot, as tools/purgedata writes them into module
\* trace_data, are a behavior of purge.tla. Each line names the spec action that takes it; what the record
\* observed is checked against the state the action leaves. No protocol rule lives here: see "From spec to
\* code" in docs/design/protocol-models.md.
\*
\* A Txn is recorded where it applies, with all it left of the files: its line (Txn) is whichever action
\* leaves that. Steps with no line are TLC's (Between), each only right before the line that needs it, as
\* another place would allow and forbid the same.
\*
\* closing has the closes a client sent whose files' owner has not heard them: the spec closes in one step,
\* here the owner's. An owner that failed over since never heard of the open. re has the files a session
\* re-registered with the newest owner before the end of its re-registration, which is the spec's one step.
\* born are the sessions begun, and young those that had not as the newest owner began: it does not wait for
\* them, which have nothing open with an older one, where the spec's nodes are all there from the start.
\*
\* A run whose line no state could take ends with the last "line" printed; TraceIncomplete is an
\* invariant whose violation is the pass.

EXTENDS purge, Sequences, trace_data

VARIABLES line, closing, re, born, young,
    took    \* the spec action of the last step, for the run's coverage

tvs == <<line, closing, re, born, young, took>>
kept == <<closing, re, born, young>>
Same == UNCHANGED vars

\* The spec's state is what the line's Txn left of every file.
Left(l) ==
    \A i \in Inodes : /\ size'[i] = l.f[i].size /\ alloc'[i] = l.f[i].alloc
                      /\ linked'[i] = l.f[i].linked /\ gone'[i] = l.f[i].gone /\ entry'[i] = l.f[i].entry

Txn(l) ==
    /\ \/ Same /\ took' = "stutter"
       \/ \E i \in Inodes : \/ Unlink(i) /\ took' = "Unlink"
                            \/ FreeOrphan(i) /\ took' = "FreeOrphan"
    /\ Left(l) /\ UNCHANGED kept

Line(l) ==
    \/ l.k = "txn" /\ Txn(l)
    \/ /\ l.k = "begin"
       /\ Same /\ took' = "stutter" /\ born' = born \cup {l.n} /\ UNCHANGED <<closing, re, young>>
    \* A client goes by a lookup, which an unlink may follow: the owner refuses its open.
    \/ /\ l.k = "opening"
       /\ IF linked[l.i] /\ opening[l.n][l.i] = "no" THEN Open(l.n, l.i) /\ took' = "Open" ELSE Same /\ took' = "stutter"
       /\ UNCHANGED kept
    \* An open sent again, as its answer was lost, finds itself registered.
    \/ /\ l.k = "open" /\ ~grace
       /\ IF opening[l.n][l.i] = "sent" /\ l.ok = linked[l.i] THEN Register(l.n, l.i) /\ took' = "Register"
          ELSE Same /\ took' = "stutter" /\ l.ok = (l.n \in reg[l.i])
       /\ UNCHANGED kept
    \/ /\ l.k = "opened" /\ opening[l.n][l.i] = "answer"
       /\ Answer(l.n, l.i) /\ took' = "Answer" /\ UNCHANGED kept
    \/ /\ l.k = "released" /\ l.i \in opens[l.n]
       /\ Same /\ took' = "stutter" /\ closing' = closing \cup {<<l.n, l.i>>} /\ UNCHANGED <<re, born, young>>
    \/ /\ l.k = "close" /\ <<l.n, l.i>> \in closing
       /\ Close(l.n, l.i) /\ took' = "Close"
       /\ closing' = closing \ {<<l.n, l.i>>} /\ re' = [re EXCEPT ![l.n] = @ \ {l.i}] /\ UNCHANGED <<born, young>>
    \/ /\ l.k = "own"
       /\ OwnerFailover /\ took' = "OwnerFailover"
       /\ re' = [n \in Nodes |-> {}] /\ young' = Nodes \ born /\ UNCHANGED <<closing, born>>
    \/ /\ l.k = "reopen"
       /\ IF grace THEN re' = [re EXCEPT ![l.n] = @ \cup {l.i}] ELSE l.n \in reg[l.i] /\ UNCHANGED re
       /\ Same /\ took' = "stutter" /\ UNCHANGED <<closing, born, young>>
    \* An owner asks until it hears, so a session may re-register twice.
    \/ /\ l.k = "reclaimed"
       /\ IF l.counted /\ l.n \notin rereg
          THEN l.own /\ re[l.n] = opens[l.n] /\ Reregister(l.n) /\ took' = "Reregister"
          ELSE Same /\ took' = "stutter"
       /\ UNCHANGED kept
    \/ l.k = "grace" /\ EndGrace /\ took' = "EndGrace" /\ UNCHANGED kept
    \/ l.k = "fence" /\ FenceCommit(l.n) /\ took' = "FenceCommit" /\ UNCHANGED kept
    \/ /\ l.k = "ack" /\ fence[l.n] = "applied"
       /\ FenceAck(l.n) /\ took' = "FenceAck"
       /\ closing' = {x \in closing : x[1] # l.n} /\ UNCHANGED <<re, born, young>>
    \/ l.k = "left" /\ Acked(l.n) /\ Same /\ took' = "stutter" /\ UNCHANGED kept

\* A close whose owner failed before it heard: the next one has no open of it.
Unheard(n, i) ==
    /\ <<n, i>> \in closing /\ n \notin reg[i]
    /\ Close(n, i) /\ took' = "Close" /\ closing' = closing \ {<<n, i>>} /\ UNCHANGED <<re, born, young>>

Between(l) ==
    \/ l.k = "ack" /\ FenceApply(l.n) /\ took' = "FenceApply" /\ UNCHANGED kept
    \/ l.k = "open" /\ opening[l.n][l.i] = "changed" /\ Answer(l.n, l.i) /\ took' = "Answer" /\ UNCHANGED kept
    \/ l.k = "reclaimed" /\ \E i \in Inodes \ re[l.n] : Unheard(l.n, i)
    \/ l.k = "opening" /\ Unheard(l.n, l.i)
    \/ l.k = "txn" /\ \E i \in Inodes, n \in Nodes : l.f[i].gone /\ Unheard(n, i)
    \/ l.k = "own" /\ \E i \in l.late, n \in Nodes : Unheard(n, i)
    \* The Txn that frees an orphan was proposed by the owner before, and applied in the grace period of this one.
    \/ l.k = "own" /\ \E i \in l.late : FreeOrphan(i) /\ took' = "FreeOrphan" /\ UNCHANGED kept
    \/ /\ grace /\ young \ rereg # {}
       /\ \/ l.k = "grace" /\ Reregister(CHOOSE n \in young \ rereg : TRUE)
          \/ l.k = "fence" /\ l.n \in young \ rereg /\ Reregister(l.n)
       /\ took' = "Reregister" /\ UNCHANGED kept

TraceInit ==
    /\ Init /\ line = 1 /\ closing = {} /\ re = [n \in Nodes |-> {}] /\ born = {} /\ young = Nodes
    /\ took = "" /\ TLCSet(1, 0)

TraceNext ==
    /\ line <= Len(Trace)
    /\ \/ Line(Trace[line]) /\ line' = line + 1
       \/ Between(Trace[line]) /\ UNCHANGED line

TraceSpec == TraceInit /\ [][TraceNext]_<<vars, tvs>>

Progress == IF line > TLCGet(1) THEN TLCSet(1, line) /\ PrintT(<<"line", line>>) ELSE TRUE
TraceIncomplete == line <= Len(Trace)
=============================================================================
