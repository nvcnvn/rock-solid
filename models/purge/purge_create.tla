---------------------------- MODULE purge_create ----------------------------
\* purge, with files that are made in the run: a CREATE's transaction carries the registration of the open
\* that the CREATE also is, so that it takes one trip where the directory and the file have one owner.
\* The leader that took the transaction registers the open as it answers it, after the transaction
\* applied, by the rules of any open, and its answer says whether it did and with which attributes. An
\* answer that says no sends the node on the second trip, purge's own Open.
\*
\* A node sends its transaction again, under the same replay ID, when it lost the answer, and so does the
\* successor of a daemon that died, whose kernel gives it the call again. Copies may arrive at any time.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - A transaction applies and is answered: in the code one step of the leader, which answers what it applied in
\*   the log's order before it takes anything else, so a copy is never answered before the one that made the
\*   file. The steps are apart here as another node's transaction may apply between them, in the same entry.
\* - Hear: the node takes the file's attributes with the answer that registered it, and holds the ones of
\*   the registration, as in purge's Register. What changed the file since is met by a drain, which waits
\*   for every node registered as it began.
\* - A call that fails ends with the close of the open it asked for, if no other handle of the node's holds
\*   the file: the node cannot know whether the owner registered it. Here it owes that close only where it did.
EXTENDS purge

CONSTANTS
    MaxCopies,          \* how often a CREATE is sent
    CreateChecksLink,   \* the leader registers the open only while the file has a link
    CreateChecksSender, \* and only for a session and start its table shows live, as it registers, not as it took the transaction
    CopyRegistersNot,   \* an answer from the replay record registers nothing and says so
    CreateMarked,       \* a re-registration marks a CREATE in flight, which then registers again
    CreateHoldsFile,    \* no other open or close of the file at the node starts before the CREATE ends
    FailedCallCloses,   \* a call that fails after its open was registered closes it
    CreateShowsCurrent  \* the answer has the attributes as of the registration, not the ones the CREATE wrote

VARIABLE make   \* inode -> [made; n the node that makes it; st "no", "wait", "marked" or "done";
                \* sent, the copies sent; txns, those on their way; run, those applied and not yet
                \* answered; answers, those on their way; owes, the node's close of a failed call]. A copy is [old: its daemon died; led: its leader still
                \* leads; first: it made the file]

mvars == <<vars, make>>

Unmade == [made |-> FALSE, n |-> None, st |-> "no", sent |-> 0, txns |-> {}, run |-> {}, answers |-> {}, owes |-> FALSE]

MInit ==
    /\ Init
    /\ make = [i \in Inodes |-> Unmade]

\* Before its CREATE applied an inode is there for nobody: purge's Init has it linked already, and no step
\* of purge's runs on it until then.
InFlight(i) == make[i].st \in {"wait", "marked"}
Copy(k) == [k |-> k, old |-> FALSE, led |-> TRUE, first |-> FALSE]

Create(n, i) ==
    /\ make[i].st = "no" /\ Ready(n)
    /\ make' = [make EXCEPT ![i].n = n, ![i].st = "wait", ![i].sent = 1, ![i].txns = {Copy(1)}]
    /\ UNCHANGED vars

SendAgain(i) ==
    /\ InFlight(i) /\ Ready(make[i].n) /\ make[i].sent < MaxCopies
    /\ make' = [make EXCEPT ![i].sent = @ + 1, ![i].txns = @ \cup {Copy(make[i].sent + 1)}]
    /\ UNCHANGED vars

\* A transaction applies. One a session sent before its fence may still, as in purge's FenceAck.
CreateApplies(i, t) ==
    /\ t \in make[i].txns
    /\ make' = [make EXCEPT ![i].made = TRUE, ![i].txns = @ \ {t},
                            ![i].run = @ \cup {[t EXCEPT !.first = ~make[i].made]}]
    /\ UNCHANGED vars

\* The leader answers. One that another followed without its knowing registers in a registry nobody asks.
CreateAnswered(i, t) ==
    LET n == make[i].n
        sender == ~CreateChecksSender \/ (~t.old /\ ~Acked(n))
        yes == /\ t.first \/ ~CopyRegistersNot
               /\ sender
               /\ t.led => ~grace
               /\ linked[i] \/ ~CreateChecksLink
        reged == yes /\ t.led /\ linked[i]
    IN
    /\ t \in make[i].run
    /\ ~t.first /\ t.led => ~\E f \in make[i].run : f.first /\ f.led
    /\ make' = [make EXCEPT ![i].run = @ \ {t}, ![i].answers = @ \cup {[k |-> t.k, old |-> t.old, yes |-> yes]}]
    /\ reg' = IF reged THEN [reg EXCEPT ![i] = @ \cup {n}] ELSE reg
    /\ held' = IF ~HoldsAttrs \/ ~yes \/ t.old THEN held
               ELSE [held EXCEPT ![n][i] = IF CreateShowsCurrent THEN Current(i) ELSE <<InitSize, {c \in ChunkIds : c < CreatedChunks(i)}, 0>>]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, grace, rereg, fence, inc, purger, budget, ghost, flags>>

\* The answer reaches the node, which hands out the handle, or opens the file by a second trip.
CreateHeard(i, a) ==
    LET n == make[i].n
        opened == a.yes /\ (make[i].st = "wait" \/ ~CreateMarked)
    IN
    /\ a \in make[i].answers /\ InFlight(i) /\ ~a.old /\ Ready(n)
    /\ make' = [make EXCEPT ![i].st = "done", ![i].answers = @ \ {a}]
    /\ opens' = IF opened THEN [opens EXCEPT ![n] = @ \cup {i}] ELSE opens
    /\ opening' = IF opened \/ i \in opens[n] THEN opening ELSE [opening EXCEPT ![n][i] = "sent"]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, reg, grace, rereg, fence, inc, purger, budget, ghost, flags, held>>

\* What purge's other steps do to CREATEs: a daemon's death leaves its copies on their way, and its
\* successor has the call; a failover leaves the leader that took them answering for a registry it lost; a
\* re-registration marks the calls in flight; and a fenced session's call ends.
Died(i) == [make[i] EXCEPT !.st = IF InFlight(i) THEN "wait" ELSE @,
                           !.txns = {[t EXCEPT !.old = TRUE] : t \in @},
                           !.run = {[t EXCEPT !.old = TRUE] : t \in @},
                           !.answers = {[a EXCEPT !.old = TRUE] : a \in @}]

Ends == {n \in Nodes : Acked(n)' /\ ~Acked(n)}
Fails(i) == LET n == make[i].n IN opening[n][i] = "sent" /\ opening'[n][i] = "no" /\ i \notin opens'[n] /\ n \in reg'[i]

Passed ==
    make' = [i \in Inodes |->
        IF make[i].n = None THEN make[i]
        ELSE IF make[i].n \in Ends THEN [make[i] EXCEPT !.st = "done", !.owes = FALSE]
        ELSE IF budget.c' < budget.c /\ inc[make[i].n] = "ok" /\ inc'[make[i].n] = "fencing" THEN Died(i)
        ELSE IF budget.o' < budget.o THEN [make[i] EXCEPT !.run = {[t EXCEPT !.led = FALSE] : t \in @}]
        ELSE IF make[i].n \in rereg' \ rereg /\ make[i].st = "wait" THEN [make[i] EXCEPT !.st = "marked"]
        ELSE IF FailedCallCloses /\ Fails(i) THEN [make[i] EXCEPT !.owes = TRUE]
        ELSE make[i]]

CloseOwed(i) ==
    /\ make[i].owes /\ Ready(make[i].n)
    /\ make' = [make EXCEPT ![i].owes = FALSE]
    /\ reg' = [reg EXCEPT ![i] = @ \ {make[i].n}]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, grace, rereg, held, fence, inc, purger, budget, ghost, flags>>

\* Another process of the node finds the file by its name once it is made.
Touched(i) == size'[i] # size[i] \/ aver'[i] # aver[i] \/ linked'[i] # linked[i] \/ orphan'[i] # orphan[i]
              \/ \E n \in Nodes : opening'[n][i] # opening[n][i] \/ (i \in opens'[n]) # (i \in opens[n])

MNext ==
    \/ /\ Next /\ Passed
       /\ \A i \in Inodes :
             /\ ~make[i].made => ~Touched(i)
             /\ (CreateHoldsFile /\ InFlight(i) /\ make[i].n \notin Ends) => opening'[make[i].n][i] = opening[make[i].n][i]
    \/ \E i \in Inodes :
         \/ \E n \in Nodes : Create(n, i)
         \/ SendAgain(i) \/ CloseOwed(i)
         \/ \E t \in make[i].txns : CreateApplies(i, t)
         \/ \E t \in make[i].run : CreateAnswered(i, t)
         \/ \E a \in make[i].answers : CreateHeard(i, a)

MSpec == MInit /\ [][MNext]_mvars

\* An open stays registered only while its node has the file open, or a call of the node's that will
\* say so: one nobody closes would keep an unlinked file's space until the session ends.
NoOpenLeftBehind ==
    \A n \in Nodes, i \in Inodes :
        n \in reg[i] => \/ i \in opens[n] \/ opening[n][i] # "no"
                        \/ make[i].n = n /\ (InFlight(i) \/ make[i].owes)

=============================================================================
