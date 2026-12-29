---------------------------- MODULE trace_epoch ----------------------------
\* Trace validation of the epoch model: TLC checks that a simulator run, as
\* tools/tracedata writes it into module trace_data, is a behavior of epoch.tla.
\* Each line names the spec action that takes it; what the record observed is
\* checked against the state the action leaves. No protocol rule lives here.
\* A record the spec compresses into another action's step is a stutter, whose
\* guard says which step holds it: see "From spec to code" in
\* docs/design/protocol-models.md. Variables no line observes stay free.
\*
\* TraceIncomplete is an invariant whose violation is the pass: the line counter
\* passed the end. A run that finishes with no violation failed, and its search
\* depth names the line no state could take.

EXTENDS epoch, trace_data

VARIABLES line, healed, stayed, rdropped, reads

\* healed: the [c, v] a recovered line took Recover for. A primary records its
\* own copy of a recovery write, on a disk that lists nothing, so that line is a
\* stutter while a member lists the chunk or once one recovered that version.
\* stayed: the mayfail lines whose version the crash kept.
\* reads: what each read of a disk that was no up member of its interval returned,
\* [c, iv, m], as the disk was at the read line (Image), if it could serve it then
\* (LeftServes).

\* The code's primary reports an interval and serves it by a table that says so: no trace takes both in one step (InPlace).
TInPlace == FALSE

\* A version in a trace needs more than the 3 bits of epoch.tla's counter.
TBase == 1048576
TVer(k, n) == k * TBase + n
TIvOfV(v) == v \div TBase
TCnt(v) == v % TBase

\* The one disk fault a traced run injects is a log that fills (a fill line). A
\* primary's own log may fail a version for room before its store counts as
\* full, which the spec takes as the ownfail fault. The one MemberFail a trace
\* takes is an unready line, a refusal while the member's store replays its log after a
\* restart: a refusal of a version of its interval by a store that serves, an
\* mfail line, has no step. That no step, not UnchangedIntervalAccepts, which
\* a budget for "mfail" leaves silent on refusals, is what rejects one.
\* With "heard" RestartAsk is the leader hearing the ask, but a trace writes its line as the member
\* asks. The stand-in leader hears every ask by its next table; a trace of the real control plane whose
\* removal commits between the two is rejected at the removal though no rule is broken.
TPlanSet == {[free |-> FALSE, m |-> TPlan, w |-> TWrites, f |-> {"restart", "format", "ownfail", "lateask", "heard", "mfail", "lose", "trim", "past", "late", "replaylater", "fill", "rot", "formers", "lostrec", "lostother"},
              t |-> 0, k |-> 100000, s |-> 100000]}
TMaint == [p \in TPG |-> FALSE]
TRates == [n \in TNode |-> {1000}]
TSlews == [n \in TNode |-> {0}]

\* A persisted interval below 1 reads as interval 1: the spec's Init persisted
\* it on every disk of Node, and the keep rule reads at least the table's.
Decided1(x) == Max({x, 1})

\* A crash loses a suffix of the log in LSN order, so an own record it kept in
\* part, logged above the newest whole version, is the oldest one it lost: the
\* mayfail line after its own kept its version.
KeptBelowTorn(r) ==
    LET at == {i \in 1..line - 1 : /\ Trace[i].k = "mayfail" /\ Trace[i].n = dnode[r.d]
                                   /\ Trace[i].c = r.c /\ Trace[i].v = r.logged}
        i == Max(at)
    IN at # {} /\ Trace[i + 1].k = "mayfail" /\ Trace[i + 1].n = Trace[i].n => i + 1 \in stayed

\* A recovery write the disk took in part (a mayrecover line), in flight or cut
\* by a crash, leaves the chunk listed at its whole version, the copy's records
\* logged above it.
RecoveryTorn(r) ==
    \E i \in 1..line - 1 : /\ Trace[i].k = "mayrecover" /\ Trace[i].n = dnode[r.d]
                           /\ Trace[i].c = r.c /\ Trace[i].v = r.logged

\* The versions in doubt after a restart line's replay: those the disk's next
\* reply reports (dbt), or, where none comes before the doubt ends or the node
\* restarts again (-1), a rotted record's alone, as no torn one is read: the
\* next restart's line names it if its replay finds it again.
RestartDoubts(l) ==
    LET d == ddisk[l.n]
    IN \A c \in Chunk :
         IF l.dbt[c] >= 0
         THEN dbt'[d][c] = l.dbt[c]
         ELSE dbt'[d][c] \in {dbt[d][c], Max({dbt[d][c], Newest(dlog[d][c])})}

\* The record a restart line's replay passed as lost: the code cannot tell which,
\* so the trace tries each the disk held, and only where the disk's next reply for
\* a PG answers lost (1; 0 where it does not, -1 where none comes).
RestartLost(l) ==
    LET d == ddisk[l.n]
    IN /\ \A p \in PG : l.lost[p] >= 0 => (p \in lost'[d]) = (l.lost[p] = 1)
       /\ (\A p \in PG : l.lost[p] < 1) => lost' = lost
\* The records it tries, in place of LostRecords: on a disk not lost already, only
\* a line that answers lost takes one. Restarting once per logged version for
\* RestartLost to rule out took minutes a line.
TLostRecords(d) ==
    IF lost[d] # PG /\ \A p \in PG : Trace[line].lost[p] < 1 THEN {NoLost}
    ELSE {NoLost, OtherRecord} \cup UNION {{[c |-> c, v |-> v] : v \in dlog[d][c]} : c \in Chunk}
             \cup {ListRecord(c) : c \in {x \in Chunk : miss[d][x] # NoMiss}}

\* On a chunk the disk lists, the store's replay may drop fewer of the versions
\* it logged than Held does: ReplayDrops gates every version past the disk's
\* persisted decision, where the store holds back only those past its replay
\* point, so the reply may name a newer version that a replay dropped while
\* the running store had it mapped (rdropped). An entry leaves rdropped when a
\* recovery or format clears it from drp, and a later drop of that version is
\* the store's own, so it stays compared, as does every version the store
\* itself dropped.
ReplyMatches(l) ==
    \A r \in l.rep :
        /\ \/ Reply(r.d, r.c).whole = r.whole
           \/ /\ Reply(r.d, r.c).list # NoMiss
              /\ r.whole > Reply(r.d, r.c).whole
              /\ [c |-> r.c, v |-> r.whole] \in rdropped[r.d]
        /\ \/ r.logged = r.whole
           \/ /\ r.logged > r.whole
              /\ \E x \in vers : x.c = r.c /\ x.v = r.logged
              /\ KeptBelowTorn(r)
           \/ /\ r.logged > r.whole
              /\ r.list # NoMiss
              /\ RecoveryTorn(r)
           \/ Unproven(AnsDisk(r.d), r.c) /\ r.logged = Newest(Held(AnsDisk(r.d), r.c))
        /\ Reply(r.d, r.c).list = r.list
        /\ Reply(r.d, r.c).doubt = r.doubt
        /\ (ChunkPG[r.c] \in lost[AnsDisk(r.d)]) = r.lost
        /\ Decided1(Reply(r.d, r.c).decided) = Decided1(r.decided)

\* The decision's U: the up members whose reply shows a version logged above the
\* newest whole one, listing nothing. A lost one's say counts for nothing.
TornIn(l) ==
    {[d |-> r.d, c |-> r.c] :
       r \in {y \in l.rep : y.logged > y.whole /\ y.list = NoMiss /\ ~y.lost /\ y.d \in UpIn(l.p, l.iv)}}

\* The decision's lists: PeerOn's, its image members (ims) listing nothing. The
\* spec's replay gates every version past a disk's persisted decision, where the
\* store maps those behind its replay floor (Unmapped), so the code may list an
\* image member with a replay-gated version above the kept one, where its reply
\* says the store mapped a version above the kept one.
ListsMatch(l) ==
    LET up == [d : UpIn(l.p, l.iv), c : ChunksOf(l.p)]
        ims(c) == {d \in UpIn(l.p, l.iv) : Newest(Held(d, c)) # l.kept[c] /\ IsImage(d, l.p, l.iv, c, l.kept[c])}
        off(c) == {d \in UpIn(l.p, l.iv) : Lists(d, c, l.kept[c], ims(c), {}) = NoMiss}
        ls(x) == Lists(x.d, x.c, l.kept[x.c], ims(x.c), Unchosen(l.p, l.iv, ep[l.n], x.c, l.kept[x.c], l.j, Vouching(ep[l.n], l.p, l.j), off(x.c)))
        replayed(x) == x.d \in ims(x.c) /\ \E g \in gat[x.d] : g.c = x.c /\ g.v > l.kept[x.c] /\ g.v \in dlog[x.d][x.c]
                       /\ \E r \in l.rep : r.d = x.d /\ r.c = x.c /\ r.mapped > l.kept[x.c]
        code(x) == {y \in l.listed : y.d = x.d /\ y.c = x.c}
    IN /\ \A y \in l.listed : [d |-> y.d, c |-> y.c] \in up
       /\ \A x \in up :
            \/ code(x) = IF ls(x) # NoMiss THEN {[d |-> x.d, c |-> x.c, v |-> ls(x)]} ELSE {}
            \/ replayed(x) /\ code(x) = {[d |-> x.d, c |-> x.c, v |-> Entry(x.d, x.c, l.kept[x.c])]}

KeptMatches(l) ==
    \E x \in dec' :
        /\ x.p = l.p /\ x.k = l.iv /\ x.n = l.n /\ x.r = run[l.n]
        /\ \A c \in Chunk : x.kept[c] = l.kept[c]

\* The disks whose lists the trace records durable for a peer line's interval:
\* the spec has them persist at the decision, the code after it.
PersistsAfter(l) ==
    {Trace[i].d : i \in {j \in line + 1..Len(Trace) :
        Trace[j].k = "persisted" /\ Trace[j].p = l.p /\ Trace[j].iv = l.iv}}

\* The code's table against the spec's, after the lines that made its changes.
RowMatches(r) ==
    LET x == ivs[r.p][r.iv]
    IN /\ Cur(r.p) = r.iv
       /\ tbl[Len(tbl)][r.p].la = Decided1(r.la)
       /\ x.mem = r.mem
       /\ \A j \in 1..Len(r.mem) : x.st[r.mem[j]] = r.marks[j]
       /\ x.lv = r.lv
       /\ x.ml = r.ml
       /\ Left(Len(tbl), r.p) = (r.left \cup UNION {Range(y.mem) : y \in Range(r.past)}) \ Range(r.mem)
       /\ {y.iv : y \in Range(r.past)} = Decided1(r.la)..r.iv - 1
       /\ \A y \in Range(r.past) :
            /\ ivs[r.p][y.iv].mem = y.mem
            /\ ivs[r.p][y.iv].ml = y.ml
            /\ \A j \in 1..Len(y.mem) : ivs[r.p][y.iv].st[y.mem[j]] = y.marks[j]

\* The reads of l's recovery that a disk which was no up member served.
ReadBy(l) == {r \in reads : r.c = l.c /\ r.iv = l.iv}

\* A recovered line a stutter holds, the node's own copy of a recovery write it
\* ordered as primary of l.iv: the version is that decision's kept one or one of
\* the interval, and the source an up member of the interval or a disk that
\* served its read (reads), none only for a chunk nothing was kept of.
OwnRecovery(l) ==
    \E x \in dec :
        /\ x.p = ChunkPG[l.c] /\ x.k = l.iv /\ x.n = l.n
        /\ \/ l.v = x.kept[l.c]
           \/ IvOfV(l.v) = l.iv /\ \E r \in vers : r.c = l.c /\ r.v = l.v
        /\ IF x.kept[l.c] = 0 THEN l.s = 0 ELSE l.s \in UpIn(x.p, l.iv) \/ \E r \in ReadBy(l) : r.m.d = l.s

\* A primary's gated recovery write settled by a later interval's peering of the
\* same primary: one that went to the members alone (Relayed), or onto a disk
\* that peering left unlisted, changes nothing there. No copy the disk lists the
\* chunk for may land so late: it lands before the disk answers that peering.
RecoveryOver(l) ==
    /\ OwnRecovery(l)
    /\ l.l = l.n
    /\ \E a \in act, y \in dec :
         /\ a.p = ChunkPG[l.c] /\ a.k > l.iv
         /\ y.p = a.p /\ y.k = a.k /\ y.r = a.r /\ y.n = l.n

\* The primary ordered this recovery write at an earlier line.
RecoveryOrdered(l) ==
    \E i \in 1..line - 1 :
        /\ Trace[i].k = "recoverorder"
        /\ Trace[i].c = l.c /\ Trace[i].iv = l.iv /\ Trace[i].s = l.s

\* A primary's record of a recovery write that landed after it left the interval:
\* its own copy lands before its disk persists a later decision (RecoverReplay,
\* RecoverLate), and one that went to the members alone changes nothing.
RecoveredLate(l) ==
    /\ RecoveryOrdered(l)
    /\ OwnRecovery(l)
    /\ IvAt(l.n, ChunkPG[l.c]) > l.iv
    /\ miss[ddisk[l.n]][l.c] # NoMiss

\* The decision of l's interval its own copy was ordered under.
OwnDec(l) == {x \in dec : x.n = l.n /\ x.p = ChunkPG[l.c] /\ x.k = l.iv}

\* Whether l's write went to the members alone: the activation it was ordered
\* under listed nothing of the chunk on the primary's disk, so the store logged
\* none of it there. However late its record comes, and whatever a later decision
\* listed by then, the disk is as it was. RecoverLate and RecoverReplay are for the
\* copy that a listed disk logs.
Relayed(l) == \E x \in OwnDec(l) : l.c \notin x.ol

\* The images l's copy, ordered under decision x, may hold: an up member's as it
\* is, any other source's as it was read.
CopyRead(l, x) ==
    IF l.s = 0 \/ l.s \in UpIn(x.p, l.iv)
    THEN {m \in CopyImages(x, l.c) : m.d = IF l.s = 0 THEN ddisk[l.n] ELSE l.s}
    ELSE {r.m : r \in {y \in ReadBy(l) : y.m.d = l.s}}

\* A crash loses a suffix of a disk's log in LSN order, and a primary submits its
\* own records in the order it orders them, so the mayfail lines, newest first,
\* lose a prefix of themselves: a line loses its version only if the one before
\* lost its own.
LostAbove(l) ==
    IF line > 1 /\ Trace[line - 1].k = "mayfail" /\ Trace[line - 1].n = l.n
    THEN Trace[line - 1].v \notin dlog[ddisk[l.n]][Trace[line - 1].c]
    ELSE TRUE

RecoverLine(l) ==
    /\ (l.s = 0) = (CopyOf(l.l, ChunkPG[l.c], l.c, ddisk[l.n]) = 0)
    /\ RecoverFrom(l.l, ChunkPG[l.c], l.c, ddisk[l.n], IF l.s = 0 THEN ddisk[l.n] ELSE l.s, l.v)

\* The entries of chunk c the resend table of disk d answers from. The code
\* drops a version's entry at the decision marker that drops it, earlier than
\* the spec's Persist, so a disk listing c is not compared (Known in epoch.tla).
KnownIds(d, c) == {g \in ids[d] : g.c = c /\ g.v \in Known(d, c)}

\* The entry of write w in n's pin that an order, reanswer or stale line takes.
\* A write's entries differ in hold, which a step's guards see only in Fenced,
\* and in dup, which only Reanswer reads: a reanswer line may also take any
\* duplicate, which the code answers whatever its hold or fence. Of the holds
\* the step takes the earliest it allows, which a later hold, or none, is fenced
\* no more often than, so the trace does not double its states at each line of
\* a write sent again while held. A later Send of w may merge into an unheld
\* entry this leaves, where taking that one would have kept two, so the choice
\* may reject a trace the spec accepts, never accepts one it rejects, and hides
\* no bug of the code. Fenced reads n's decision of its interval, which Order
\* and Reanswer require before they read it.
Took(n, w, fenceable) ==
    LET p == ChunkPG[Writes[w].c]
        S == {y \in pin[n] : y.w = w /\ ~(fenceable /\ Decided(n, p, IvAt(n, p)) /\ Fenced(n, y))}
        H == {y \in S : y.hold # 0}
    IN IF H = {} THEN S ELSE {y \in H : \A z \in H : y.hold <= z.hold}

\* A read repair's copy (Mend) is a stutter: no version of any disk changes. It
\* holds the bytes of the version the disk's map stores the block at, one the
\* spec's disk holds (a recovery's label included), or it mapped nothing. A
\* copy of another version's bytes, a repair that changed what a read returns,
\* has no step. Blocks are not compared: the trace takes a write as its first
\* block.
RepairedMaps(l) ==
    \/ l.at = 0
    \/ /\ l.at = l.v
       /\ l.v \in MapOf(ddisk[l.n], l.c) \cup {rcv[ddisk[l.n]][l.c].v}

\* A rot line is blocks the run made bad over version v of c on disk d. Where a
\* disk later reports v in doubt (need, rotDoubted in tools/tracedata), RotBlock
\* takes a block of the disk's map stored at v, or of a write it logged and
\* keeps gated, so the replay may drop v
\* (Doubtful), or the line stutters where none is good: the rot is already
\* there. Any other rot line stutters: the trace takes a write as its first
\* block, so the spec's block of the rot is not the code's.
RotLine(l) ==
    LET Bad(S) == {b \in 1..Blocks[l.c] : Content(l.c, S)[b] = l.v /\ ~Damaged(l.d, l.c, b, S)}
        S == IF Bad(MapOf(l.d, l.c)) # {} THEN MapOf(l.d, l.c) ELSE Held(l.d, l.c)
    IN IF l.need /\ dnode[l.d] # 0 /\ Bad(S) # {} THEN \E b \in Bad(S) : RotBlockOf(l.d, l.c, b, S) ELSE UNCHANGED vars

\* l is the last up member's list of its interval to be durable, which its primary reports then: the trace has no line for the report.
PersistsLast(l) ==
    /\ \A d \in UpIn(l.p, l.iv) : persIv[d][l.p] = l.iv
    /\ ~\E i \in line + 1..Len(Trace) : Trace[i].k = "persisted" /\ Trace[i].p = l.p /\ Trace[i].iv = l.iv /\ ~Trace[i].again
    /\ \E n \in Node : IvAt(n, l.p) = l.iv /\ ENABLED ReportActive(n, l.p)

Line(l) ==
    \/ /\ l.k = "table"
       /\ \A r \in Range(l.rows) : RowMatches(r)
       /\ UNCHANGED vars
    \/ /\ l.k = "plan"
       /\ Membership
    \/ /\ l.k = "fold"
       /\ Reactive
       /\ tbl'[Len(tbl')][l.p].la = l.iv
    \/ /\ l.k = "foldrec"
       /\ Reactive
       /\ tbl'[Len(tbl')][l.p].rc # tbl[Len(tbl)][l.p].rc
    \/ /\ l.k = "renew"
       /\ Reactive
       /\ Cur(l.p) < tbl'[Len(tbl')][l.p].iv
    \/ /\ l.k = "adopt"
       /\ IF l.e = ep[l.n] THEN UNCHANGED vars ELSE Adopt(l.n, l.e)
    \/ /\ l.k = "send"
       /\ IF ENABLED Send(l.w) THEN Send(l.w) ELSE UNCHANGED vars
    \/ /\ l.k = "order"
       /\ \E x \in Took(l.n, l.w, TRUE) : Order(l.n, x)
       /\ pv'[l.n][l.c] = l.v
    \/ /\ l.k = "logged"
       /\ IF l.v \in dlog[ddisk[l.n]][l.c]
          THEN UNCHANGED vars
          ELSE \E m \in {x \in rm : x.to = ddisk[l.n] /\ x.c = l.c /\ x.v = l.v} : Deliver(m)
    \/ /\ l.k = "ownlogged"
       /\ \E r \in {x \in ownw : x.n = l.n /\ x.c = l.c /\ x.v = l.v} : OwnLogged(r)
    \/ /\ l.k = "maydeliver"
       /\ \/ UNCHANGED vars
          \/ \E m \in {x \in rm : x.to = ddisk[l.n] /\ x.c = l.c /\ x.v = l.v} : Deliver(m)
    \/ /\ l.k = "unready"
       /\ \E m \in {x \in rm : x.to = ddisk[l.n] /\ x.c = l.c /\ x.v = l.v} :
            IF Heard(m.to, m.p, m.iv) THEN MemberFail(m) ELSE UnheardRefuses(m)
    \/ /\ l.k = "pastrefused"
       /\ \E m \in {x \in rm : dhost[x.to] = l.n /\ x.c = l.c /\ x.v = l.v} : PastRefuses(m)
    \/ /\ l.k = "gone"
       /\ \E m \in {x \in rm : dhost[x.to] = l.n /\ x.c = l.c /\ x.v = l.v} :
            IF [c |-> l.c, v |-> l.v] \in failed[m.to] THEN UNCHANGED vars ELSE GoneRefuses(m)
    \/ /\ l.k \in {"gonerecover", "unreadyrecover"}
       /\ LET p == ChunkPG[l.c]
          IN IF \E n \in Node : Running(n) /\ Leads(n, p) /\ pr[n][p].act /\ IvAt(n, p) = IvAt(l.n, p)
             THEN \E n \in Node, d \in Disk :
                    /\ dhost[d] = l.n
                    /\ GoneRefusesRecovery(n, l.c, d)
                    /\ pend' = pend \ {x \in pend : x.n = n /\ x.r = run[n] /\ x.c = l.c /\ x.v > l.v}
             ELSE /\ ~\E r \in pend : r.c = l.c /\ r.v > l.v
                  /\ UNCHANGED vars
    \/ /\ l.k = "pastrecover"
       /\ LET p == ChunkPG[l.c]
          IN IF \E n \in Node : Running(n) /\ Leads(n, p) /\ pr[n][p].act /\ IvAt(n, p) = l.iv
             THEN \E n \in Node, d \in Disk :
                    /\ dhost[d] = l.n
                    /\ PastRefusesRecovery(n, l.c, d)
                    /\ pend' = pend \ {x \in pend : x.n = n /\ x.r = run[n] /\ x.c = l.c /\ x.v > l.v}
             ELSE /\ ~\E r \in pend : r.c = l.c /\ r.v > l.v /\ IvOfV(r.v) = l.iv
                  /\ UNCHANGED vars
    \/ /\ l.k = "full"
       /\ \E m \in {x \in rm : x.to = ddisk[l.n] /\ x.c = l.c /\ x.v = l.v} : FullRefuses(m)
    \/ /\ l.k = "ownfail"
       /\ \E r \in {x \in ownw : x.n = l.n /\ x.c = l.c /\ x.v = l.v} : OwnFail(l.n, r)
    \/ /\ l.k = "fill"
       /\ Fill(l.d)
    \/ /\ l.k = "failfull"
       /\ FailFull(l.d)
    \/ /\ l.k = "fullread"
       /\ IF l.c \in TheDec(l.n, ChunkPG[l.c], IvAt(l.n, ChunkPG[l.c])).unf
          THEN FullLate(l.n, ChunkPG[l.c], l.c, l.d)
          ELSE /\ l.d \in FullSources(l.n, ChunkPG[l.c], l.c)
               /\ UNCHANGED vars
    \/ /\ l.k = "rot"
       /\ RotLine(l)
    \/ /\ l.k = "repaired"
       /\ RepairedMaps(l)
       /\ UNCHANGED vars
    \/ /\ l.k = "mayfail"
       /\ \/ UNCHANGED vars
          \/ /\ LostAbove(l)
             /\ \E r \in {x \in ownw : x.c = l.c /\ x.v = l.v} : OwnFail(l.n, r)
    \/ /\ l.k = "restart"
       /\ Restart(l.n)
       /\ RestartDoubts(l)
       /\ RestartLost(l)
    \/ /\ l.k = "format"
       /\ Format(l.n)
    \/ /\ l.k = "lost"
       /\ Lost(l.d)
       /\ UNCHANGED step
    \/ /\ l.k = "recoverorder"
       /\ Leads(l.n, ChunkPG[l.c])
       /\ pr[l.n][ChunkPG[l.c]].act
       /\ IvAt(l.n, ChunkPG[l.c]) = l.iv
       /\ \E d \in Disk : Lacks(d, l.c)
       /\ UNCHANGED vars
    \/ /\ l.k = "read"
       /\ UNCHANGED vars
    \/ /\ l.k = "recovered"
       /\ RecoveryOrdered(l)
       /\ IF RecoveryOver(l)
          THEN /\ Relayed(l) \/ miss[ddisk[l.n]][l.c] = NoMiss
               /\ UNCHANGED vars
          ELSE IF ~Lacks(ddisk[l.n], l.c)
          THEN /\ OwnRecovery(l)
               /\ \E d \in Disk : Lacks(d, l.c) \/ [c |-> l.c, v |-> l.v] \in healed
               /\ UNCHANGED vars
          ELSE /\ l.iv = IvAt(l.l, ChunkPG[l.c])
               /\ \/ l.v = CopyOf(l.l, ChunkPG[l.c], l.c, ddisk[l.n])
                  \/ IvOfV(l.v) = IvAt(l.l, ChunkPG[l.c]) /\ l.v <= pv[l.l][l.c]
               /\ RecoverLine(l)
    \/ /\ l.k = "recoveredlate"
       /\ RecoveredLate(l)
       /\ IF Relayed(l) THEN UNCHANGED vars
          ELSE IF l.v = 0 THEN \E x \in OwnDec(l) : RecoverLate(l.n, l.c, x)
          ELSE \E x \in OwnDec(l) : l.v = x.kept[l.c] /\ \E m \in CopyRead(l, x) : RecoverReplay(l.n, l.c, x, m)
    \/ /\ l.k = "mayrecover"
       /\ RecoveryOrdered(l)
       /\ \/ UNCHANGED vars
          \/ RecoverLine(l)
    \/ /\ l.k = "mayreplay"
       /\ RecoveryOrdered(l)
       /\ \/ UNCHANGED vars
          \/ \E x \in OwnDec(l) : l.v = x.kept[l.c] /\ \E m \in CopyRead(l, x) : RecoverReplay(l.n, l.c, x, m)
    \/ /\ l.k = "reported"
       /\ IF (ivs[l.p][l.iv].lv = {} /\ Left(ep[l.n], l.p) = {}) \/ \E r \in recd : r.p = l.p /\ r.k = l.iv
          THEN UNCHANGED vars
          ELSE IvAt(l.n, l.p) = l.iv /\ ReportRecovered(l.n, l.p)
    \/ /\ l.k = "ask"
       /\ IF reqIv[l.p] = l.iv
          THEN UNCHANGED vars
          ELSE IvAt(l.n, l.p) = l.iv /\ (AskNext(l.n, l.p) \/ CounterOut(l.n, l.p))
    \/ /\ l.k = "restartask"
       /\ IF reqIv[l.p] = l.iv
          THEN UNCHANGED vars
          ELSE IvAt(l.n, l.p) = l.iv /\ RestartAsk(l.n, l.p)
    \/ /\ l.k = "committed"
       /\ IF [c |-> l.c, v |-> l.v] \in ackd
          THEN UNCHANGED vars
          ELSE \E r \in {x \in pend : x.c = l.c /\ x.v = l.v} : IF l.heard THEN Answer(r) ELSE LoseAnswer(r)
    \/ /\ l.k = "reanswer"
       /\ \E x \in Took(l.n, l.w, TRUE) \cup {y \in pin[l.n] : y.w = l.w /\ y.dup # 0} :
            /\ KnownOf(l.n, x) # {}
            /\ Max(KnownOf(l.n, x)) = l.v
            /\ IF l.heard THEN Reanswer(l.n, x) ELSE LoseReanswer(l.n, x)
    \/ /\ l.k = "reanswered"
       /\ [c |-> l.c, v |-> l.v] \in ackd
       /\ UNCHANGED vars
    \/ /\ l.k = "stale"
       /\ \E x \in Took(l.n, l.w, FALSE) : Stale(l.n, x)
    \/ /\ l.k = "staled"
       /\ l.w \in wm[ddisk[l.n]]
       /\ UNCHANGED vars
    \/ /\ l.k = "trim"
       /\ IF l.w \in wm[l.d] THEN UNCHANGED vars ELSE Trim(l.d, l.w)
    \/ /\ l.k = "resends"
       /\ \A c \in Chunk : miss[l.d][c] = NoMiss => {g \in l.e : g.c = c} = KnownIds(l.d, c)
       /\ UNCHANGED vars
    \/ /\ l.k = "peer"
       /\ pr[l.n][l.p].iv = l.iv
       /\ ReplyMatches(l)
       /\ PeerOpen(l.n, l.p)
       /\ l.j \subseteq PeerElig(l.n, l.p)
       /\ PersistsAfter(l) \in PeerPersists(l.n, l.p)
       /\ TornIn(l) \in TornSets(l.n, l.p)
       /\ ListsMatch(l)
       /\ PeerOn(l.n, l.p, l.j, PersistsAfter(l), TornIn(l))
       /\ KeptMatches(l)
    \/ /\ l.k = "persisted"
       /\ \E x \in dec : x.p = l.p /\ x.k = l.iv
       /\ l.again \/ ~\E a \in act : a.p = l.p /\ a.k = l.iv
       /\ persIv[l.d][l.p] = l.iv
       /\ IF PersistsLast(l) THEN \E n \in Node : IvAt(n, l.p) = l.iv /\ ReportActive(n, l.p) ELSE UNCHANGED vars
    \/ /\ l.k = "activate"
       /\ pr[l.n][l.p].iv = l.iv
       /\ \A d \in UpIn(l.p, l.iv) : persIv[d][l.p] = l.iv
       /\ Activate(l.n, l.p)

TraceInit == Init /\ line = 1 /\ healed = {} /\ stayed = {} /\ rdropped = [d \in Disk |-> {}] /\ reads = {}

TraceNext ==
    /\ line <= Len(Trace)
    /\ Line(Trace[line])
    /\ line' = line + 1
    /\ healed' = IF Trace[line].k = "recovered" /\ Lacks(ddisk[Trace[line].n], Trace[line].c)
                    /\ ~RecoveryOver(Trace[line])
                 THEN healed \cup {[c |-> Trace[line].c, v |-> Trace[line].v]}
                 ELSE healed
    /\ stayed' = IF Trace[line].k = "mayfail" /\ Trace[line].v \in dlog'[ddisk[Trace[line].n]][Trace[line].c]
                 THEN stayed \cup {line}
                 ELSE stayed
    /\ rdropped' = LET R == IF Trace[line].k = "restart"
                            THEN [rdropped EXCEPT ![ddisk[Trace[line].n]] = @ \cup rdrp[ddisk[Trace[line].n]]]
                            ELSE rdropped
                   IN [d \in Disk |-> R[d] \cap drp'[d]]
    /\ reads' = LET l == Trace[line]
                IN IF l.k = "read" /\ \E x \in dec : x.p = ChunkPG[l.c] /\ x.k = l.iv /\ x.r = run[x.n] /\ l.d \notin UpIn(x.p, x.k) /\ LeftServes(x, l.c, l.d)
                   THEN reads \cup {[c |-> l.c, iv |-> l.iv, m |-> Image(l.d, l.c)]}
                   ELSE reads

TraceSpec == TraceInit /\ [][TraceNext]_<<vars, line, healed, stayed, rdropped, reads>>

TraceIncomplete == line <= Len(Trace)

\* Vers, ackd, dec and tbl only grow and what these read of them never changes,
\* so a break stays: each is checked once, at the end of the trace, since on
\* every state a long trace takes hours. A trace stopped by a line evaluates
\* none of them.
AtEndCommitted == line <= Len(Trace) \/ NothingCommittedDropped
AtEndOneWrite == line <= Len(Trace) \/ OneWritePerVersion
AtEndMerges == line <= Len(Trace) \/ MergesOnKept
AtEndTables == line <= Len(Trace) \/ TablesForward
AtEndAppliedOnce == line <= Len(Trace) \/ AppliedOnce
AtEndStaleOnlyHeard == line <= Len(Trace) \/ StaleOnlyHeard
\* PrimarySource can break and heal: at the end alone it misses a break healed
\* before, as checking every state of a long trace takes too long.
AtEndPrimarySource == line <= Len(Trace) \/ PrimarySource
=============================================================================
