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
\* sent has the spec's punch of each one the purger sent, by its number in the lines.
\*
\* A run whose writes are its own, by no session, has a node for each file (TWriters), which opens it for a
\* write and closes it before its next truncate or unlink. The write's chunk is written with the answer to its raise, so
\* one with none then never lands: its daemon crashed.
\* born are the sessions begun, and young those that had not as the newest owner began: it does not wait for
\* them, which have nothing open with an older one, where the spec's nodes are all there from the start.
\*
\* A run whose line no state could take ends with the last "line" printed; TraceIncomplete is an
\* invariant whose violation is the pass.

EXTENDS purge, Sequences, trace_data

VARIABLES line, closing, re, born, young, sent,
    took    \* the spec action of the last step, for the run's coverage

tvs == <<line, closing, re, born, young, sent, took>>
sessions == <<closing, re, born, young>>
kept == <<sessions, sent>>
Same == UNCHANGED vars

\* The spec's state is what the line's Txn left of every file.
Left(l) ==
    \A i \in Inodes : /\ size'[i] = l.f[i].size /\ alloc'[i] = l.f[i].alloc
                      /\ linked'[i] = l.f[i].linked /\ gone'[i] = l.f[i].gone /\ entry'[i] = l.f[i].entry

Now(i) == [size |-> size[i], alloc |-> alloc[i], linked |-> linked[i], gone |-> gone[i], entry |-> entry[i]]

\* What sent is once the purger leaves the file it is at: the punches of its term are old.
Aged == [t \in DOMAIN sent |-> IF sent[t].term = purger.term THEN [sent[t] EXCEPT !.old = TRUE] ELSE sent[t]]

\* The purger sends its next punch in the run it is in, rather than read the list anew.
GoesOn == \E j \in line .. Len(Trace) : Trace[j].k = "punch" /\ \A h \in line .. j : Trace[h].k # "scan"

\* Whether line l's Txn may be node n's.
By(l, n) == l.n \in {"", n}

\* The first sent of ws: the commits of covered writes leave the same in any order, which is not TLC's to search.
First(ws) == {w \in ws : \A x \in ws : w.id >= x.id}

\* The writes of node n whose commit moves the mtime alone, as another node's raised the size past them.
CoveredClaims(n) == {w \in writes : w.n = n /\ w.st = "size" /\ w.b < size[w.i] /\ Free(n, w.i)}

\* A truncate up that settled its gap and then failed with an error stays in writes and never commits: its node may start one to another size.
\* One that failed a check, or left the files as they were, is no step, but its node commits its covered writes before
\* it (ClientAside), so that no purge may zero them since. Their bytes are in the file already.
Txn(l) ==
    /\ IF \A i \in Inodes : l.f[i] = Now(i) THEN CoveredClaims(l.n) = {} /\ Same /\ took' = "stutter"
       ELSE \/ \E i \in Inodes : \/ Unlink(i) /\ took' = "Unlink"
                                 \/ FreeOrphan(i) /\ took' = "FreeOrphan"
                                 \/ TruncateDown(i, l.f[i].size) /\ took' = "TruncateDown"
                                 \/ /\ l.up
                                    /\ \E n \in Nodes : /\ l.n = n /\ ~\E w \in writes : w.n = n /\ w.i = i /\ w.st = "up" /\ w.b = l.f[i].size - 1
                                                        /\ TruncateUp(n, i, l.f[i].size)
                                    /\ took' = "TruncateUp"
            \/ \E w \in writes : /\ By(l, w.n)
                                 /\ \/ w.st = "raise" /\ Raise(w) /\ took' = "Raise"
                                    \/ CommitSize(w) /\ took' = "CommitSize"
                                    \/ CommitUp(w) /\ took' = "CommitUp"
                                    \/ (\E c \in l.by : w.n = c[1] /\ w.b = c[2]) /\ Settle(w) /\ took' = "Settle"
            \/ RecordProgress /\ took' = "RecordProgress" /\ purger'.on = GoesOn
            \/ PurgeSkip /\ took' = "PurgeSkip"
            \/ RemoveRun /\ took' = "RemoveRun"
    /\ Left(l) /\ UNCHANGED sessions
    /\ sent' = IF took' = "PurgeSkip" THEN Aged ELSE sent

\* Whether node n has file i open, with no close of it on its way.
Holds(n, i) == i \in opens[n] /\ <<n, i>> \notin closing

Line(l) ==
    \/ l.k = "txn" /\ Txn(l)
    \/ /\ l.k = "begin"
       /\ Same /\ took' = "stutter" /\ born' = born \cup {l.n} /\ UNCHANGED <<closing, re, young, sent>>
    \* A client goes by a lookup, which an unlink may follow: the owner refuses its open. One that has the file open
    \* registers it again for its next handle, and closes it with the last. One whose session is fenced before it heard
    \* asks too, as an open began under its lease goes on: the spec has none, and the owner may register nothing of it.
    \/ /\ l.k = "opening"
       /\ IF linked[l.i] /\ Live(l.n) /\ opening[l.n][l.i] = "no" /\ ~Holds(l.n, l.i) THEN Open(l.n, l.i) /\ took' = "Open" ELSE Same /\ took' = "stutter"
       /\ UNCHANGED kept
    \* A release may end with no answer and the file be opened again. Until that open reaches the owner, the registration
    \* stands and a drain waits for the client: the spec's client never closed the file.
    \/ /\ l.k = "opening" /\ <<l.n, l.i>> \in closing /\ l.n \in reg[l.i]
       /\ Same /\ took' = "stutter" /\ closing' = closing \ {<<l.n, l.i>>} /\ UNCHANGED <<re, born, young, sent>>
    \* An open sent again, as its answer was lost, finds itself registered.
    \/ /\ l.k = "open" /\ ~grace
       /\ IF opening[l.n][l.i] = "sent" /\ l.ok = linked[l.i] THEN Register(l.n, l.i) /\ took' = "Register"
          ELSE Same /\ took' = "stutter" /\ l.ok = (l.n \in reg[l.i])
       /\ UNCHANGED kept
    \* An answer may reach a client that has not heard of its session's fence. The handle it gives out, and releases, does
    \* nothing: the spec has none.
    \/ /\ l.k = "opened" /\ UNCHANGED kept
       /\ \/ opening[l.n][l.i] = "answer" /\ Answer(l.n, l.i) /\ took' = "Answer"
          \/ (Acked(l.n) \/ Holds(l.n, l.i)) /\ Same /\ took' = "stutter"
    \/ /\ l.k = "released" /\ Same /\ took' = "stutter" /\ UNCHANGED <<re, born, young, sent>>
       /\ \/ l.i \in opens[l.n] /\ closing' = closing \cup {<<l.n, l.i>>}
          \/ Acked(l.n) /\ UNCHANGED closing
    \/ /\ l.k = "close" /\ <<l.n, l.i>> \in closing
       /\ Close(l.n, l.i) /\ took' = "Close"
       /\ closing' = closing \ {<<l.n, l.i>>} /\ re' = [re EXCEPT ![l.n] = @ \ {l.i}] /\ UNCHANGED <<born, young, sent>>
    \/ /\ l.k = "own"
       /\ OwnerFailover /\ took' = "OwnerFailover"
       /\ re' = [n \in Nodes |-> {}] /\ young' = Nodes \ born /\ UNCHANGED <<closing, born, sent>>
    \/ /\ l.k = "reopen"
       /\ IF grace THEN re' = [re EXCEPT ![l.n] = @ \cup {l.i}] ELSE l.n \in reg[l.i] /\ UNCHANGED re
       /\ Same /\ took' = "stutter" /\ UNCHANGED <<closing, born, young, sent>>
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
       /\ closing' = {x \in closing : x[1] # l.n} /\ UNCHANGED <<re, born, young, sent>>
    \/ l.k = "left" /\ Acked(l.n) /\ Same /\ took' = "stutter" /\ UNCHANGED kept
    \* The run the purger took, and the byte each file's punches start at.
    \/ /\ l.k = "scan"
       /\ Scan /\ took' = "Scan" /\ purger'.run = l.run /\ UNCHANGED kept
       /\ \A i \in l.run : Max(purger'.read[i][1], purger'.mark[i]) = l.start[i]
    \/ /\ l.k = "punch" /\ l.own
       /\ LET p == [i |-> l.i, c |-> l.c, lo |-> l.lo, term |-> purger.term, old |-> FALSE, fl |-> l.fl]
          IN PurgeSend /\ p \notin punches /\ p \in punches' /\ sent' = sent @@ (l.t :> p)
       /\ took' = "PurgeSend" /\ UNCHANGED sessions
    \* The purger leaves a file it can't free now: every punch before the one it stopped at landed. Where it first recorded
    \* how far it got, that Txn's line has the spec's step.
    \/ /\ l.k = "stay" /\ UNCHANGED sessions
       /\ \/ /\ purger.on /\ purger.run # purger.done /\ l.i = SetMin(purger.run \ purger.done)
             /\ ~\E p \in punches : p.i = l.i /\ ~p.old /\ p.term = purger.term /\ p.c < l.c
             /\ PurgeSkip /\ UNCHANGED entry /\ took' = "PurgeSkip" /\ sent' = Aged
          \/ /\ l.i \notin purger.run /\ purger.wrote # None /\ purger.wrote[1] = l.i /\ ChunkOf(purger.wrote[2][1]) = l.c
             /\ Same /\ took' = "stutter" /\ UNCHANGED sent
    \/ /\ l.k = "land"
       /\ sent[l.t].term >= seen[sent[l.t].i][sent[l.t].c]
       /\ PunchLand(sent[l.t]) /\ took' = "PunchLand" /\ UNCHANGED kept
    \/ /\ l.k = "fresh"
       /\ IF seen[l.i][l.c] # 0 THEN PrimaryChange(l.i, l.c) /\ took' = "PrimaryChange" ELSE Same /\ took' = "stutter"
       /\ UNCHANGED kept
    \* A write sent on no raise: the allocation held its chunk. One whose session is fenced goes nowhere.
    \/ /\ l.k = "sent" /\ UNCHANGED kept
       /\ \/ /\ \E w \in writes : w.n = l.n /\ w.i = l.i /\ w.b = l.b /\ w.st = "raise" /\ Raise(w)
             /\ UNCHANGED alloc /\ took' = "Raise"
          \/ ~Live(l.n) /\ Same /\ took' = "stutter"
    \* The spec may have landed a fenced session's write before, or never had it, so a store that
    \* takes one after its fence passes here, and no other trace checks it. One that failed may have stored its bytes. One
    \* that a settle found on the disk (FoundUnheard) has landed there.
    \/ /\ l.k = "stored" /\ UNCHANGED kept
       /\ LET ws == {w \in writes : w.n = l.n /\ w.i = l.i /\ w.b = l.b /\ w.st = "land"}
          IN \/ (l.ok \/ ~Live(l.n)) /\ (\E w \in ws : Land(w)) /\ took' = "Land"
             \/ ~l.ok /\ (\E w \in ws : WriteFails(w)) /\ took' = "WriteFails"
             \/ ~Live(l.n) /\ (l.ok => ws = {} /\ Acked(l.n)) /\ Same /\ took' = "stutter"
             \/ /\ l.ok /\ ws = {} /\ \E w \in writes : w.n = l.n /\ w.i = l.i /\ w.b = l.b /\ w.st = "size"
                /\ Same /\ took' = "stutter"
    \/ /\ l.k = "drain" /\ DrainStart(l.i) /\ Cardinality(purger'.drain[l.i].wait) = l.waits
       /\ took' = "DrainStart" /\ UNCHANGED kept
    \* An ask for a settle that ended drops nothing: the spec has none left. Nor does one that finds the file closed,
    \* as no claim outlives a close.
    \/ /\ l.k = "answer"
       /\ LET ks == {k \in purger.asks : k.n = l.n /\ k.i = l.i /\ k.late = ~l.now /\ (l.n \in reg[l.i] \/ l.i \in opens[l.n])}
          IN IF ks # {} THEN (\E k \in ks : DrainAnswer(k)) /\ took' = "DrainAnswer" ELSE Same /\ took' = "stutter"
       /\ UNCHANGED kept
    \* A mark below the entry's start spares nothing, and none binds once a truncate has taken the settle's entry over: the
    \* daemon that sent the truncate dropped the claims it cut, which the spec's node holds until it hears a later drain's reply.
    \/ /\ l.k = "counted"
       /\ LET en == IF entry[l.i] # None /\ ~entry[l.i][3] THEN entry[l.i] ELSE purger.drain[l.i].en
          IN IF l.n \in Awaited(l.i)
             THEN /\ \E a \in purger.answers :
                        a.n = l.n /\ a.i = l.i /\ DrainTake(a) /\ (en[3] => Max(a.mark, en[1]) = Max(l.mark, en[1]))
                  /\ took' = "DrainTake"
             \* The spec waits for no node that closed the file since the drain began, whose answer has no mark.
             ELSE Same /\ took' = "stutter" /\ (en[3] => l.mark <= en[1])
       /\ UNCHANGED kept
    \/ /\ l.k = "heard"
       /\ IF purger.at[l.n][l.i] # None THEN DrainHeard(l.n, l.i) /\ took' = "DrainHeard" ELSE Same /\ took' = "stutter"
       /\ UNCHANGED kept
    \/ l.k = "wrote" /\ \E w \in writes : w.i = l.i /\ w.b = l.b /\ Land(w) /\ took' = "Land" /\ UNCHANGED kept

\* A close that no owner heard of.
Unheard(n, i) ==
    /\ <<n, i>> \in closing
    /\ Close(n, i) /\ took' = "Close" /\ closing' = closing \ {<<n, i>>} /\ UNCHANGED <<re, born, young, sent>>

\* A run's own write of byte b of file i, up to its chunk write or the Txn that raises the allocation for it.
Writes(i, b) ==
    LET n == TWriters[i]
        w == {x \in writes : x.i = i /\ x.st \in {"raise", "land"}}
    IN  \/ Open(n, i) /\ took' = "Open"
        \/ Register(n, i) /\ took' = "Register"
        \/ Answer(n, i) /\ took' = "Answer"
        \/ w = {} /\ StartWrite(n, i, b) /\ took' = "StartWrite"

\* What the run's own writes do before a Txn.
WritesAside(l) ==
    \/ \E n \in Nodes : \/ (\E w \in writes : w.n = n /\ w.st = "land") /\ CrashDaemon(n) /\ took' = "CrashDaemon"
                        \/ FenceIncarnation(n) /\ took' = "FenceIncarnation"
    \/ \E i \in Inodes :
          \/ ~(l.f[i].alloc \subseteq alloc[i]) /\ Writes(i, l.b)
          \/ /\ l.f[i].size < size[i] \/ l.f[i].linked # linked[i]
             /\ Claims(TWriters[i], i) = {} /\ Close(TWriters[i], i) /\ took' = "Close"
          \* A commit refused for a change since: its node read the attributes again.
          \/ \E w \in writes : /\ w.i = i /\ l.f[i].size > size[i] /\ w.av # aver[i]
                               /\ CommitSize(w) /\ took' = "CommitSize"

Settles(l, i) == l.f[i].entry # None /\ l.f[i].entry[3] /\ entry[i] # l.f[i].entry
\* The settles, raises and truncates up that the session line l shows fenced had sent, and that commit after it: each
\* the client's entry of the Txn's line, or what that is for a raise or a truncate, and the file.
LateTxns(l) ==
    IF l.k # "fence" THEN {}
    ELSE UNION {{<<c, i>> : c \in {x \in Trace[j].by : x[1] = l.n}, i \in {x \in Inodes : Settles(Trace[j], x)}}
                \cup {<<<<l.n, Trace[j].b, TRUE>>, i>> :
                      i \in {x \in Inodes : Trace[j].n = l.n /\ ChunkOf(Trace[j].b) \in Trace[j].f[x].alloc \ alloc[x]}}
                \cup {<<<<l.n, Trace[j].f[i].size - 1, FALSE>>, i>> :
                      i \in {x \in Inodes : Trace[j].up /\ Trace[j].n = l.n /\ Trace[j].f[x].size > size[x]}} :
                j \in {h \in line .. Len(Trace) : Trace[h].k = "txn"}}
\* The truncates up that sessions fenced on a later line had sent, and that commit after that.
LateUps == UNION {{<<<<Trace[j].n, Trace[j].f[i].size - 1, FALSE>>, i>> :
                      i \in {x \in Inodes : x \in opens[Trace[j].n] /\ Trace[j].f[x].size > size[x]}} :
                  j \in {h \in line .. Len(Trace) : /\ Trace[h].k = "txn" /\ Trace[h].up
                                                    /\ \E f \in line .. h : Trace[f].k = "fence" /\ Trace[f].n = Trace[h].n}}

\* The writes of the session line l shows fenced whose size it commits in a Txn that applies after the fence, and whose
\* attributes another commit changed since. The node had read them again before it sent that Txn: once fenced, the spec's
\* commits nothing it built on older ones.
LateCommits(l) ==
    IF l.k # "fence" THEN {}
    ELSE {w \in writes : /\ w.n = l.n /\ w.st = "size" /\ w.av # aver[w.i]
                         /\ \E j \in line .. Len(Trace) : /\ Trace[j].k = "txn" /\ By(Trace[j], l.n)
                                                          /\ Trace[j].f[w.i].size = w.b + 1 /\ w.b >= size[w.i]}

\* A write or a truncate that settles its file looks at its gap first. One that raised the size over a gap has no line
\* of its look, nor of what it found, but one that commits after its session's fence found nothing.
Looking == /\ line <= Len(Trace)
           /\ \/ Trace[line].k = "txn" /\ \E i \in Inodes : Settles(Trace[line], i)
              \/ Trace[line].k = "txn" /\ Trace[line].up /\ Trace[line].n \in Nodes /\ ~Live(Trace[line].n)
              \/ LateTxns(Trace[line]) # {}
              \/ Trace[line].k = "ack" /\ LateUps # {}

\* A truncate up that finds the file as long, or longer, ends, or cuts it: before a Txn of its node's that cuts the
\* file, or grows it once more.
EndedUps(l) == {w \in writes : w.st = "up" /\ w.n = l.n /\ w.b < size[w.i] /\ (l.f[w.i].size < size[w.i] \/ l.up)}

FirstChunks(i) == TCreated[i]
\* Purge.tla has a raise add any set of chunks, 2^17 of them in a file of 18: only the set the line shows can leave it.
RaisedChunks(w, h) ==
    LET cs == IF Trace[line].k = "txn" THEN Trace[line].f[w.i].alloc \ h[2] ELSE {}
    IN IF ChunkOf(w.b) \in cs THEN {cs} ELSE {}
\* A merged entry may fill any of the chunks between, 2^17 sets of them too: only the one the line shows can leave it.
FilledChunks(old, s, cs) ==
    LET between == {c \in ChunkIds \ (old[2] \cup cs) : Min(old[1], s) <= c * ChunkBytes}
    IN  IF old = None THEN {{}}
        ELSE IF line > Len(Trace) \/ Trace[line].k # "txn" THEN SUBSET between
        ELSE {more \in {Trace[line].f[i].entry[2] \ (old[2] \cup cs) : i \in {x \in Inodes : Trace[line].f[x].entry # None}} :
                 more \subseteq between}
\* The purger keeps purge_window punches in flight, which the spec bounds at 2 for its state count alone.
AnyWindow == Chunks

\* What the client that settles file i did before it: c is its node, the last byte of its write or of the size it
\* sets, and whether it writes.
SettleAside(c, i) ==
    LET ws == {w \in writes : w.n = c[1] /\ w.i = i /\ w.b = c[2] /\ w.st = IF c[3] THEN "raise" ELSE "up"}
    IN  \/ /\ ws = {}
           /\ IF c[3] THEN StartWrite(c[1], i, c[2]) /\ took' = "StartWrite"
              ELSE TruncateUp(c[1], i, c[2] + 1) /\ took' = "TruncateUp"
        \/ \E w \in ws : Look(w) /\ took' = "Look"

\* What node n, the client of a Txn, did before it.
ClientAside(l, n) ==
    \E i \in Inodes :
       \/ /\ ~(l.f[i].alloc \subseteq alloc[i])
          /\ ~\E w \in writes : w.n = n /\ w.i = i /\ w.b = l.b /\ w.st = "raise"
          /\ StartWrite(n, i, l.b) /\ took' = "StartWrite"
       \* It commits what it claims, of attributes it read again after a change, and a truncate may cut that size at once.
       \* Those the new size covers stay claimed, and need no such read.
       \/ \E w \in writes : /\ w.n = n /\ w.i = i /\ l.f[i].size > size[i]
                            /\ (w.av # aver[i] /\ l.f[i].size = w.b + 1) \/ l.f[i].size <= w.b
                            /\ CommitSize(w) /\ took' = "CommitSize"
       \/ /\ \A x \in Inodes : l.f[x] = Now(x)
          /\ \E w \in First(CoveredClaims(n)) : w.i = i /\ CommitSize(w) /\ took' = "CommitSize"

\* The purger goes on to its run's next file.
NextFile ==
    /\ purger.on /\ purger.run # purger.done /\ purger.step = NPunches(Work(SetMin(purger.run \ purger.done)))
    /\ PurgeSend /\ took' = "PurgeSend"

\* The writes of live clients to file i past its size whose answer has a later line, or that never have one, as their session is fenced
\* first: they may be on the disk before it, where the look of a client that settles the file finds them.
FoundUnheard(i) ==
    LET answers(w, j) == Trace[j].k = "stored" /\ Trace[j].n = w.n /\ Trace[j].i = i /\ Trace[j].b = w.b
    IN  {w \in writes : /\ w.i = i /\ w.st = "land" /\ w.b >= size[i] /\ Live(w.n)
                        /\ \E j \in line .. Len(Trace) :
                              \/ answers(w, j) /\ Trace[j].ok
                              \/ Trace[j].k = "fence" /\ Trace[j].n = w.n /\ ~\E h \in line .. j : answers(w, h)}

\* Whether a later line has file i settled.
SettledLater(i) == \E j \in line .. Len(Trace) :
    Trace[j].k = "txn" /\ Trace[j].f[i].entry # None /\ Trace[j].f[i].entry[3]

Between(l) ==
    \* A write of a client that crashed has no line of where it landed, which a later settle finds.
    \/ /\ l.k = "ack" /\ \E w \in writes : w.n = l.n /\ SettledLater(w.i) /\ Land(w)
       /\ took' = "Land" /\ UNCHANGED kept
    \* A truncate up that commits after its own node's fence may have looked at its gap before that write landed.
    \/ /\ l.k = "ack" /\ \E w \in writes : w.n = l.n /\ w.st = "land" /\ SettledLater(w.i)
       /\ (\E s \in LateUps : SettleAside(s[1], s[2])) /\ UNCHANGED kept
    \/ (\E s \in LateTxns(l) : SettleAside(s[1], s[2])) /\ UNCHANGED kept
    \/ (\E w \in LateCommits(l) : CommitSize(w)) /\ took' = "CommitSize" /\ UNCHANGED kept
    \/ l.k = "ack" /\ FenceApply(l.n) /\ took' = "FenceApply" /\ UNCHANGED kept
    \/ l.k = "open" /\ opening[l.n][l.i] = "changed" /\ Answer(l.n, l.i) /\ took' = "Answer" /\ UNCHANGED kept
    \/ l.k = "reclaimed" /\ \E i \in Inodes \ re[l.n] : l.n \notin reg[i] /\ Unheard(l.n, i)
    \* A close the last owner never answered may come before the node's answer to an ask of it, as its registrations leave the file out.
    \/ l.k = "answer" /\ l.n \notin reg[l.i] /\ Unheard(l.n, l.i)
    \* A write that gave up before its chunk write has no line. The kernel closes the file once it returned.
    \/ /\ l.k = "close" /\ UNCHANGED kept
       /\ \E w \in writes : w.n = l.n /\ w.i = l.i /\ w.st = "raise" /\ WriteFails(w) /\ took' = "WriteFails"
    \* A client opens a file again once its close was answered: with an error if the registration is still there.
    \/ l.k = "opening" /\ Unheard(l.n, l.i)
    \/ l.k = "txn" /\ \E i \in Inodes, n \in Nodes : l.f[i].gone /\ n \notin reg[i] /\ Unheard(n, i)
    \/ l.k = "txn" /\ TWriters # <<>> /\ WritesAside(l) /\ UNCHANGED kept
    \/ l.k = "txn" /\ l.n \in Nodes /\ ClientAside(l, l.n) /\ UNCHANGED kept
    \/ l.k = "txn" /\ (\E w \in EndedUps(l) : CommitUp(w)) /\ took' = "CommitUp" /\ UNCHANGED kept
    \/ l.k = "txn" /\ (\E i \in Inodes, c \in l.by : Settles(l, i) /\ SettleAside(c, i)) /\ UNCHANGED kept
    \/ /\ l.k = "txn" /\ l.by # {} /\ (\E i \in Inodes : Settles(l, i) /\ \E w \in FoundUnheard(i) : Land(w))
       /\ took' = "Land" /\ UNCHANGED kept
    \/ /\ l.k = "sent" /\ ~\E w \in writes : w.n = l.n /\ w.i = l.i /\ w.b = l.b /\ w.st = "raise"
       /\ StartWrite(l.n, l.i, l.b) /\ took' = "StartWrite" /\ UNCHANGED kept
    \/ /\ l.k = "wrote" /\ UNCHANGED kept
       /\ \/ Writes(l.i, l.b)
          \/ \E w \in writes : w.i = l.i /\ w.st = "raise" /\ Raise(w) /\ UNCHANGED alloc /\ took' = "Raise"
          \/ FenceIncarnation(TWriters[l.i]) /\ took' = "FenceIncarnation"
    \/ l.k = "punch" /\ NextFile /\ UNCHANGED kept
    \/ l.k = "txn" /\ (\E i \in purger.run : l.f[i].entry = None /\ entry[i] # None) /\ NextFile /\ UNCHANGED kept
    \* A run given up, by a leader that failed over or after a punch or a check of it failed: the purger reads the list anew.
    \/ l.k \in {"scan", "drain"} /\ CrashPurger /\ took' = "CrashPurger" /\ UNCHANGED kept
    \* The drain of a file nobody has open waits for no answer.
    \/ /\ l.k = "scan" /\ UNCHANGED kept
       /\ \E i \in l.run : reg[i] = {} /\ ~Resumed(i) /\ DrainStart(i) /\ took' = "DrainStart"
    \/ l.k = "own" /\ \E i \in l.late, n \in Nodes : n \notin reg[i] /\ Unheard(n, i)
    \* The Txn that frees an orphan was proposed by the owner before, and applied in the grace period of this one.
    \/ l.k = "own" /\ \E i \in l.late : FreeOrphan(i) /\ took' = "FreeOrphan" /\ UNCHANGED kept
    \/ /\ grace /\ young \ rereg # {}
       /\ \/ l.k = "grace" /\ Reregister(CHOOSE n \in young \ rereg : TRUE)
          \/ l.k = "fence" /\ l.n \in young \ rereg /\ Reregister(l.n)
       /\ took' = "Reregister" /\ UNCHANGED kept

TraceInit ==
    /\ Init /\ line = 1 /\ closing = {} /\ re = [n \in Nodes |-> {}] /\ born = {} /\ young = Nodes /\ sent = <<>>
    /\ took = "" /\ TLCSet(1, 0)

TraceNext ==
    /\ line <= Len(Trace)
    /\ \/ Line(Trace[line]) /\ line' = line + 1
       \/ Between(Trace[line]) /\ UNCHANGED line

TraceSpec == TraceInit /\ [][TraceNext]_<<vars, tvs>>

Progress == IF line > TLCGet(1) THEN TLCSet(1, line) /\ PrintT(<<"line", line>>) ELSE TRUE
TraceIncomplete == line <= Len(Trace)
=============================================================================
