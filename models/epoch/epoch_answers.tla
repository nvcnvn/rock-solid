---------------------------- MODULE epoch_answers ----------------------------
\* epoch, with peering's answers one by one, so that a table may come between an answer and the decision made from it (#587). Peer takes
\* both in one step, by one table.
EXTENDS epoch_decision

\* ans[n] is the answers node n has to its peering of the PGs' intervals, each with its PG p, its disk d and whether, by the table n held as
\* it came, d misses a decision (MissesDecision). One table and the next of the same interval differ only in the last activated interval,
\* which a late report raises: every other change peering reads, members, marks and give-ups, starts an interval, and a disk the PG left
\* goes only once the interval recovered. A disk that restarts answers anew, and one that left
\* the interval no longer counts: the decision takes what a disk says as it is by then.
VARIABLE ans
Answered(n, p) == {x.d : x \in {y \in ans[n] : y.p = p}}

\* The disks peering asks by the table n holds. An answer of a disk it no longer names there does not count.
Asked(n, p) ==
    LET k == IvAt(n, p)
    IN Mem(p, k) \cup UNION {Mem(p, i) : i \in LaAt(n, p)..k - 1} \cup MustHear(ep[n], p)
AnsweredElig(n, p) == Asked(n, p) \cap Answered(n, p)

\* An answer vouches by the table the decision is made by. With JudgedOnArrival it does by the one the primary held as it came.
JudgedVouching(e, p, J) ==
    LET n == PrimNode(p, tbl[e][p].iv)
        missed(d) == IF Bug("JudgedOnArrival") THEN [p |-> p, d |-> d, m |-> TRUE] \in ans[n] ELSE MissesDecision(e, p, d)
    IN {d \in J : (p \notin lost[AnsDisk(d)] \/ Bug("LostCounts")) /\ (~missed(d) \/ Bug("GapVouches"))}

\* The primary decides from every answer it has.
DecideAnswered(n, p) ==
    /\ PeerOpen(n, p)
    /\ \E P \in PeerPersists(n, p), U \in TornSets(n, p) : PeerOn(n, p, PeerElig(n, p), P, U)

TakeAnswer(n, p, d) ==
    LET k == IvAt(n, p)
    IN /\ Running(n)
       /\ pr[n][p].iv = k
       /\ ~pr[n][p].act
       /\ PrimNode(p, k) = n
       /\ ~Decided(n, p, k)
       /\ LiveCnt(p, k) >= MinLiveOf(p, k)
       /\ d \in Asked(n, p) \ Answered(n, p)
       /\ CanAnswer(d, p, k)
       /\ LapseFor({d}, p, k)
       /\ ans' = [ans EXCEPT ![n] = @ \cup {[p |-> p, d |-> d, m |-> MissesDecision(ep[n], p, d)]}]
       /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, rw, clockVars, raftVars>>

KeepAnswers ==
    ans' = [n \in Node |->
              IF run'[n] # run[n] THEN {}
              ELSE {x \in ans[n] : /\ IvAt(n, x.p)' = IvAt(n, x.p)
                                   /\ ~\E y \in dec' \ dec : y.n = n /\ y.p = x.p
                                   /\ dnode[x.d] # 0
                                   /\ dnode'[x.d] = dnode[x.d]
                                   /\ IvAt(dnode[x.d], x.p)' = IvAt(n, x.p)
                                   /\ run'[dnode[x.d]] = run[dnode[x.d]]}]
InitAnswers == Init /\ ans = [n \in Node |-> {}]
AnswersNext(step1) == (step1 /\ KeepAnswers) \/ \E n \in Node, p \in PG, d \in Disk : TakeAnswer(n, p, d)
SpecAnswers == InitAnswers /\ [][AnswersNext(Next)]_<<vars, ans>>

\* ci-judge-late-record, neg-judged-on-arrival: x is acknowledged on the three disks. The next interval, of disks 1 and 2, persists its
\* decision and reports it, and disk 2 restarts without its record. Peering of the interval after, of disks 2 and 3, has disk 2's answer
\* as the table that records the report comes.
SpecJudge ==
    InitAnswers /\ [][IF DropsIt(2, 1) THEN ForgetIt(2, 1) /\ KeepAnswers ELSE AnswersNext(Next /\ GoneOrder)]_<<vars, ans>>
=============================================================================
