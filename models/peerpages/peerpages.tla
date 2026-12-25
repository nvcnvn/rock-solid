------------------------------ MODULE peerpages ------------------------------
\* Peering's two long lists, sent in pieces (docs/design/epochs.md): a member's answer, which
\* names every chunk of a PG, pulled by the primary page by page, and the missing list, pushed to
\* the member part by part. The epoch model takes each as one step (Peer, PersistAll); this one
\* checks that the pieces give what one step gives:
\* - AnswerWhole: what the primary decides from is every counted member's list, whole, as it stood
\*   at one moment of the interval;
\* - ListWhole: a list a member logs is every part of one decision, and that decision was made from
\*   the answer of the run that logs it, none of which the member has taken back since;
\* - BeforeWrites: no list is logged behind a write acknowledged after its decision. The member's next
\*   replay would settle the chunk at the list's version, and the member would veto the write.
\*
\* One PG, a primary, a member that must answer (U) and a former one that need not (F). A list is
\* one value a chunk, and a page holds one chunk. An answer is named by the member's run, raised by a
\* restart, and by a number the member raises when its answer changes without one. Messages stay in the
\* network, so each may be lost, late or taken twice; one that no rule can take any more is dropped from the
\* state, as is history no invariant reads. The primary keeps a member's pages until it has them all,
\* and decides from the members it has whole.

EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    Pages,       \* how many pages a member's list takes
    Parts,       \* how many parts a missing list takes
    MaxIv, MaxRestart, MaxChange, MaxPrimary, MaxWrite

CONSTANTS        \* the rules, TRUE in ci; each negative configuration sets one FALSE, and NewestHeard too where that hides it
    SameAnswer,  \* pages of one member are put together only under one run and answer number
    SameIv,      \* a page counts only in the interval it was asked for in
    ChangeNumbered, \* a member raises its answer's number when it changes without a restart
    ListNumbered, \* and when it logs a list, which changes what it says too
    WholeCounts, \* the primary decides from the members whose last page it has, and no others
    OneDecision, \* a member puts together only parts of one decision, each right behind the one before it
    LastLogs,    \* a member logs a list once it has the last part, not before
    ListOfRun,   \* a member takes a list only in the run whose answer it was made from
    ListOnce,    \* a member acknowledges a copy of the last list it logged, and does not log it again
    NewestHeard, \* a member takes a list only of the newest peering it heard an ask of
    NotTakenBack \* and none of a peering it gave a whole answer and then dropped something the answer named

U == 1
F == 2
Members == {U, F}
None == [r |-> 0, a |-> 0]

VARIABLES
    iv,      \* the primary's interval, which every member adopts at once
    list,    \* [Members -> [1..Pages -> value]]
    stamp,   \* [Members -> [r: run, a: answer number]]
    was,     \* every (member, stamp, list) of this interval there was: the history AnswerWhole reads
    restarts, changes,
    pid,     \* the primary's peering: raised by its restart, a new interval or starting again
    got,     \* [Members -> the pages it holds of each, in order]
    seen,    \* [Members -> stamp of the pages held], None before the first
    dec,     \* the decisions of this interval: [pid, s, w, count, whole], s the stamp of U's answer, w the writes before it
    pages, parts, \* messages on their way, for good
    acked,   \* the parts of the current decision the member acknowledged
    buf,     \* the parts the member U put together, in memory
    newest,  \* the newest peering whose list U logged, 0 for none
    heard,   \* the newest peering U heard an ask of
    gave,    \* the newest peering U gave the last page of its answer, 0 for none
    void,    \* the newest peering U gave a whole answer and then took something of it back
    taken,   \* U's stamp as it last did: what an answer up to it says may not hold any more
    writes,  \* the writes of this interval acknowledged, U among those that logged them
    log      \* what the lists U logged were made of, as Judged says

vars == <<iv, list, stamp, was, restarts, changes, pid, got, seen, dec, pages, parts, acked, buf, newest, heard, gave, void, taken, writes, log>>
primary == <<pid, got, seen, acked>>

Hist(l, s) == {[m |-> m, s |-> s[m], l |-> l[m]] : m \in Members}

Init ==
    /\ iv = 1
    /\ list = [m \in Members |-> [c \in 1..Pages |-> 0]]
    /\ stamp = [m \in Members |-> [r |-> 1, a |-> 0]]
    /\ was = Hist(list, stamp)
    /\ restarts = 0 /\ changes = 0
    /\ pid = 1
    /\ got = [m \in Members |-> <<>>]
    /\ seen = [m \in Members |-> None]
    /\ dec = {} /\ pages = {} /\ parts = {} /\ acked = 0 /\ buf = <<>> /\ newest = 0 /\ heard = 0 /\ gave = 0 /\ void = 0 /\ taken = None /\ writes = 0 /\ log = {}

Decided == \E d \in dec : d.pid = pid

\* A member answers the ask for the page behind those it gave of peering pid. An ask is not a
\* message of its own: a late one is a page of an older cursor, which stays in the network, and it
\* makes no older peering the newest heard, as the member knows those it heard before.
Answer(m) ==
    /\ ~Decided /\ Len(got[m]) < Pages
    /\ pages' = pages \cup {[m |-> m, iv |-> iv, pid |-> pid, s |-> stamp[m], at |-> Len(got[m]) + 1, v |-> list[m][Len(got[m]) + 1]]}
    /\ heard' = IF m = U THEN pid ELSE heard
    /\ gave' = IF m = U /\ Len(got[m]) + 1 = Pages THEN pid ELSE gave
    /\ UNCHANGED <<iv, list, stamp, was, restarts, changes, primary, dec, parts, buf, newest, void, taken, writes, log>>

\* The primary peers afresh. Old is the pages it could still take, were they not of another peering.
Old == IF SameIv THEN {} ELSE {p \in pages : p.iv < iv}
Again ==
    /\ pid' = pid + 1 /\ acked' = 0
    /\ got' = [m \in Members |-> <<>>]
    /\ seen' = [m \in Members |-> None]

\* The primary takes the page of a member it waits for. One under another answer than the pages before
\* it has the member start again.
Take(p) ==
    /\ ~Decided
    /\ p.pid = pid \/ (~SameIv /\ p.iv < iv)
    /\ p.at = Len(got[p.m]) + 1
    /\ IF seen[p.m] \in {None, p.s} \/ ~SameAnswer
       THEN /\ got' = [got EXCEPT ![p.m] = Append(@, p.v)]
            /\ seen' = [seen EXCEPT ![p.m] = p.s]
       ELSE /\ got' = [got EXCEPT ![p.m] = <<>>]
            /\ seen' = [seen EXCEPT ![p.m] = None]
    /\ pages' = pages \ {p}
    /\ UNCHANGED <<iv, list, stamp, was, restarts, changes, pid, acked, dec, parts, buf, newest, heard, gave, void, taken, writes, log>>

\* The primary decides once it has U whole. F may have stopped answering at any page.
Decide ==
    /\ ~Decided /\ Len(got[U]) = Pages
    /\ LET count == {m \in Members : Len(got[m]) = Pages \/ (~WholeCounts /\ got[m] # <<>>)}
       IN dec' = dec \cup {[pid |-> pid, s |-> seen[U], w |-> writes, count |-> count,
                            whole |-> \A m \in count : [m |-> m, s |-> seen[m], l |-> got[m]] \in was]}
    /\ pages' = {}
    /\ got' = [m \in Members |-> <<>>]
    /\ seen' = [m \in Members |-> None]
    /\ UNCHANGED <<iv, list, stamp, was, restarts, changes, pid, acked, parts, buf, newest, heard, gave, void, taken, writes, log>>

\* The primary sends U the part behind the last one acknowledged.
Send ==
    /\ Decided /\ acked < Parts
    /\ parts' = parts \cup {[pid |-> pid, r |-> (CHOOSE d \in dec : d.pid = pid).s.r, at |-> acked + 1, last |-> acked + 1 = Parts]}
    /\ UNCHANGED <<iv, list, stamp, was, restarts, changes, primary, dec, pages, buf, newest, heard, gave, void, taken, writes, log>>

\* Judged is whether a list logged now is one whole decision's, made from an answer of this run.
\* U takes a part: the first of a decision starts a list, and one right behind the parts it has goes
\* on. With the last it logs the list as one operation (the epoch model's PersistAll), which changes what it
\* says: the decision of a primary's earlier run may land while the next one gathers pages. An older
\* decision's list landing behind a newer one's leaves the list, to keep the states finite: Judged says
\* what is wrong with it.
Judged(b) == [r |-> stamp[U].r > 1, without |-> \E d \in dec : d.pid = b[1].pid /\ F \notin d.count,
              one |-> Len(b) = Parts /\ \A j \in 1..Len(b) : b[j].at = j /\ b[j].pid = b[1].pid,
              ran |-> \E d \in dec : d.pid = b[1].pid /\ d.s.r = stamp[U].r /\ ~(d.s.r = taken.r /\ d.s.a <= taken.a),
              behind |-> \E d \in dec : d.pid = b[1].pid /\ d.w < writes]
Collect(q) ==
    /\ q.r = stamp[U].r \/ ~ListOfRun
    /\ q.pid = heard \/ ~NewestHeard
    /\ q.pid # void \/ ~NotTakenBack
    /\ LET n == Len(buf)
           on == IF OneDecision THEN n > 0 /\ buf[n].pid = q.pid /\ buf[n].at + 1 = q.at
                 ELSE n > 0 /\ buf[n].at + 1 = q.at
           b == IF q.at = 1 THEN <<q>> ELSE Append(buf, q)
       IN /\ q.at = 1 \/ on
          /\ buf' = b
          /\ IF (q.last \/ ~LastLogs) /\ (q.pid # newest \/ ~ListOnce)
             THEN /\ log' = log \cup {Judged(b)}
                  /\ IF q.pid > newest
                     THEN /\ newest' = q.pid
                          /\ list' = [list EXCEPT ![U] = [c \in 1..Pages |-> @[c] + 1]]
                          /\ stamp' = [stamp EXCEPT ![U].a = IF ListNumbered THEN @ + 1 ELSE @]
                          /\ was' = was \cup Hist(list', stamp')
                     ELSE UNCHANGED <<newest, list, stamp, was>>
             ELSE UNCHANGED <<log, newest, list, stamp, was>>
    /\ UNCHANGED <<iv, restarts, changes, primary, dec, pages, parts, heard, gave, void, taken, writes>>

\* U acknowledges a part it holds, and the last one once the list is logged.
Ack ==
    /\ Decided /\ acked < Parts
    /\ Len(buf) > acked /\ buf[acked + 1].pid = pid
    /\ acked' = acked + 1
    /\ UNCHANGED <<iv, list, stamp, was, restarts, changes, pid, got, seen, dec, pages, parts, buf, newest, heard, gave, void, taken, writes, log>>

\* A member's list changes at the chunks C, together: with a restart, whose replay may have lost what the answer
\* claimed, or without, as a disk the PG left drops the versions it held gated.
Change(m, C) ==
    /\ ~Decided \/ m = U
    /\ list' = [list EXCEPT ![m] = [c \in 1..Pages |-> @[c] + IF c \in C THEN 1 ELSE 0]]
    /\ \/ /\ restarts < MaxRestart /\ restarts' = restarts + 1 /\ UNCHANGED changes
          /\ stamp' = [stamp EXCEPT ![m].r = @ + 1]
          /\ buf' = IF m = U THEN <<>> ELSE buf
          /\ gave' = IF m = U THEN 0 ELSE gave
          /\ void' = IF m = U THEN 0 ELSE void
       \/ /\ ~Decided /\ changes < MaxChange /\ changes' = changes + 1 /\ UNCHANGED restarts
          /\ stamp' = [stamp EXCEPT ![m].a = IF ChangeNumbered THEN @ + 1 ELSE @]
          /\ UNCHANGED <<buf, gave, void>>
    /\ was' = was \cup Hist(list', stamp')
    /\ UNCHANGED <<iv, primary, dec, pages, parts, newest, heard, taken, writes, log>>

\* U hears the ask of its newest peering again, as its answer was slow or a page of it is still to come, and first drops at the
\* chunks C what it may have named before: a punch whose sender ended meanwhile. Once it logged that peering's list there is none left.
TakeBack(C) ==
    /\ heard = pid /\ newest # pid /\ changes < MaxChange /\ changes' = changes + 1
    /\ list' = [list EXCEPT ![U] = [c \in 1..Pages |-> @[c] + IF c \in C THEN 1 ELSE 0]]
    /\ stamp' = [stamp EXCEPT ![U].a = IF ChangeNumbered THEN @ + 1 ELSE @]
    /\ was' = was \cup Hist(list', stamp')
    /\ taken' = stamp[U]
    /\ void' = IF gave = heard THEN heard ELSE void
    /\ UNCHANGED <<iv, restarts, primary, dec, pages, parts, buf, newest, heard, gave, writes, log>>

\* A new interval, whose writes since may have changed every list. The member's answers have the same
\* stamp: the interval tells them apart.
NewIv ==
    /\ iv < MaxIv /\ iv' = iv + 1
    /\ list' = [m \in Members |-> [c \in 1..Pages |-> 10 * iv]]
    /\ Again
    /\ was' = Hist(list', stamp)
    /\ dec' = {} /\ parts' = {} /\ buf' = <<>>
    /\ pages' = IF SameIv THEN {} ELSE pages
    /\ writes' = 0 /\ gave' = 0 /\ void' = 0 /\ taken' = None
    /\ UNCHANGED <<stamp, restarts, changes, newest, heard, log>>

\* The primary has its last part acknowledged, so it activated, and orders a write, which U logs.
Write ==
    /\ Decided /\ acked = Parts /\ writes < MaxWrite /\ writes' = writes + 1
    /\ list' = [list EXCEPT ![U] = [c \in 1..Pages |-> @[c] + 1]]
    /\ was' = was \cup Hist(list', stamp)
    /\ UNCHANGED <<iv, stamp, restarts, changes, primary, dec, pages, parts, buf, newest, heard, gave, void, taken, log>>

\* The primary restarts and peers again in the same interval: its decision may be another one. It does so
\* only on a table older than the one it ran on, which the control plane's leader does not send
\* (docs/design/epochs.md, Restarts): on any other it asks for a new interval.
PrimaryRestart ==
    /\ pid < MaxPrimary /\ Again /\ pages' = Old
    /\ UNCHANGED <<iv, list, stamp, was, restarts, changes, dec, parts, buf, newest, heard, gave, void, taken, writes, log>>

Next ==
    \/ \E m \in Members : Answer(m) \/ \E C \in SUBSET (1..Pages) \ {{}} : Change(m, C)
    \/ \E C \in SUBSET (1..Pages) \ {{}} : TakeBack(C)
    \/ \E p \in pages : Take(p)
    \/ Decide \/ Send \/ Ack \/ Write \/ NewIv \/ PrimaryRestart
    \/ \E q \in parts : Collect(q)

Spec == Init /\ [][Next]_vars

\* Every decision was made from each counted member's whole list as it was at one moment of the
\* interval.
AnswerWhole == \A d \in dec : d.whole

ListWhole == \A x \in log : x.one /\ x.ran

BeforeWrites == \A x \in log : ~x.behind

\* Reached, so checked as invariants they must fail: a list is logged after a member restarted, and
\* after a decision without the former one.
NeverRestarted == \A x \in log : ~x.r
NeverWithout == \A x \in log : ~x.without
=============================================================================
