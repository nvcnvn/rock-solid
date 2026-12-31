---------------------------- MODULE trace_recall ----------------------------
\* Trace validation of the recall model's Tier 1: TLC checks that the steps the mounts of a run
\* took on one file, as tools/recalldata writes them into module trace_data, are a behavior of
\* recall.tla. Each line names the spec action that takes it; what the record observed is
\* checked against the state the action leaves. No protocol rule lives here: see "From spec to
\* code" in docs/design/protocol-models.md. Variables no line observes, as every kernel's, stay
\* free.
\*
\* A mount records a Txn's send and its answer, and it lands at the owner somewhere between: a
\* step with no line (Lands), which TLC places. So are the owner's own steps, the ask of a drain
\* and the purge. ask holds, per node, the requests in flight whose landing no spec variable
\* does: a truncate or utimes (tx), the deletion of the lock's key (free), the answer to a drain
\* (dr), the opens sent (asks) and those landed and not answered (opens), and the chunk writes sent
\* and not yet ended (fly), and the settles sent that have not landed (gaps). key says that the node's fence found the lock its own or free, and late
\* that it sent a commit after the fence. top is the largest size to which a write acknowledged to its program still gives the node a claim, 0
\* for none: a commit ends it, and a drain that cuts, as each truncate below it brings. since is the same of the writes acknowledged since
\* the commit or call that stores the size was sent, which its answer leaves (SizeStored). owes says that such a write waits for a commit of its
\* mtime, which neither a truncate nor a drain is. A WRITE that syncs counts for neither, as its answer waits for its commit. after says that
\* the node wrote, by any WRITE, since it sent the truncate or utimes, whose Txn then carries less than the node holds.
\* buffered says that the write-back buffer holds writes, and syncs has each FLUSH, FSYNC
\* and WRITE that syncs (write) in hand: due while a write acknowledged before it came may have no commit answered, and
\* sent once a commit that carries them all was sent, lost if the mount gave them up meanwhile.
\*
\* A line is dirty when the mount holds writes no commit carried: a mount that says it holds
\* none while the spec's node does has lost their commit, whatever step lost it.
\*
\* A run whose line no state could take ends with the last "line" printed; TraceIncomplete is an
\* invariant whose violation is the pass.

EXTENDS recall, Sequences, trace_data

VARIABLES line, ask,
    took    \* the spec action of the last step, for the run's coverage

tvs == <<line, ask, took>>

Idle == [tx |-> "no", s |-> 0, c |-> 0, free |-> FALSE, dr |-> "no", settle |-> FALSE, cut |-> FALSE, sz |-> 0, fly |-> 0, asks |-> 0, opens |-> 0,
         key |-> FALSE, late |-> FALSE, buffered |-> FALSE, top |-> 0, since |-> 0, after |-> FALSE, owes |-> FALSE, syncs |-> {}, gaps |-> {}]

\* The spec's frames of the steps used here.
InSteps == UNCHANGED <<tier2, held, avars, mp, tvars, lk, rel, cm>> /\ PurgeFirst /\ HoldsWrites
AsStep == InSteps /\ mark' = Marked
Rest == UNCHANGED <<lk, rel, cm, mark>>

Ask(n, a) == ask' = [ask EXCEPT ![n] = a]

\* The Txn of a cut compares every attribute it read, as does that of a utimes that stores no new size, so the owner refuses
\* it once any other change landed. That of a call that grows the file compares the size, the allocation and the ctime, which a commit
\* inside the size leaves, and which every truncate, utimes and settle moves (MovesCtime), one that leaves the size as it was too
\* (TestACallThatLandsLateIsRefusedAfterWhatItCompares asks the store).
ComparesAll(a) == (a.tx \in {"truncate", "resize"} /\ a.s < a.c) \/ (a.tx = "times" /\ a.s = a.c)
Changed(asks) == ask' = [m \in Nodes |-> IF ComparesAll(asks[m]) THEN [asks[m] EXCEPT !.tx = "no"] ELSE asks[m]]
CtimeMoved(asks) == ask' = [m \in Nodes |-> IF asks[m].tx \in {"truncate", "resize", "times"} THEN [asks[m] EXCEPT !.tx = "no"] ELSE asks[m]]
MovesCtime(n, a) == CtimeMoved([ask EXCEPT ![n] = a])
Same == UNCHANGED vars

\* A write is one step of the spec, from its send to its end.
Wrote(l) == Write(l.n, l.v - 1) /\ AsStep

\* A FLUSH or FSYNC comes. A commit in flight carries every write acknowledged so far, or one came
\* since it was sent.
SyncComes(l) ==
    LET n == l.n
    IN  Ask(n, [ask[n] EXCEPT !.syncs = @ \cup {[id |-> l.id, write |-> l.write, due |-> mark[n], lost |-> FALSE,
                   sent |-> cm[n].on /\ cm[n].mt /\ \A r \in Regions : buf[n][r] \in {0, cm[n].sn[r]}]}])

\* It is answered with no error: every write acknowledged before it came has a commit answered, and
\* none was given up.
Synced(l) ==
    LET n == l.n
    IN  /\ \E s \in ask[n].syncs : s.id = l.id /\ ~s.lost /\ (~s.due \/ ~mark[n])
        /\ Ask(n, [ask[n] EXCEPT !.syncs = {s \in @ : s.id # l.id}])

\* Commit c's answer settles what the FLUSHes and FSYNCs it was sent for wait for.
Carried(a, c) == [a EXCEPT !.syncs = IF c.mt THEN {[s EXCEPT !.due = @ /\ ~s.sent] : s \in @} ELSE @]

\* Its answer leaves what the node still has to commit.
Left(n, a) == IF mark'[n] THEN a ELSE [a EXCEPT !.top = 0, !.owes = FALSE]

\* An answer that stored size to ends the claim of the writes it was sent with, where to covers them. A truncate below one
\* acknowledged since cut that, and so came after it and all before it.
SizeStored(a, to, trunc) == [a EXCEPT !.top = IF trunc THEN IF a.since > to THEN 0 ELSE a.since ELSE IF @ <= to THEN a.since ELSE @]

\* A daemon goes on until it learns of its session's fence. What it sends since changes nothing, and
\* an answer it takes is to a request that landed before: a lock it is told of was its own at the
\* fence, or free, so that its request could land right before it; one it finds gone is, as the
\* fence freed it; an answer to a commit sent since would be to one the fence did not stop.
Late(l) ==
    LET n == l.n
        a == ask[n]
    IN  /\ Same /\ took' = "stutter"
        /\ CASE l.k \in {"commit", "raise"} -> Ask(n, [a EXCEPT !.late = TRUE])
             [] l.k \in {"truncate", "resize", "times"} -> Ask(n, [a EXCEPT !.tx = "late"])
             [] l.k = "committed" -> cm[n].landed /\ cm[n].to = l.v /\ ~a.late /\ Ask(n, Carried(a, cm[n]))
             [] l.k = "sync" -> SyncComes(l)
             [] l.k = "synced" -> Synced(l)
             [] l.k \in {"truncated", "timed"} -> a.tx = "done" /\ a.s = l.v /\ UNCHANGED ask
             [] l.k \in {"locked", "settled"} -> a.key /\ UNCHANGED ask
             [] l.k = "shown" -> Serving(n) /\ UNCHANGED ask
             [] OTHER -> UNCHANGED ask

Line(l) ==
    LET n == l.n
        a == ask[n]
    \* An open takes effect at the owner between the two lines, where a truncate may come before or
    \* after it (OpenLands).
    IN  \/ /\ l.k = "opening"
           /\ Same /\ Ask(n, [a EXCEPT !.asks = @ + 1]) /\ took' = "stutter"
        \/ /\ l.k = "opened"
           /\ a.opens > 0 /\ Same /\ Ask(n, [a EXCEPT !.opens = @ - 1]) /\ took' = "stutter"
        \/ /\ l.k = "refused" /\ l.of = "opening"
           /\ a.asks > 0 /\ Same /\ Ask(n, [a EXCEPT !.asks = @ - 1]) /\ took' = "stutter"
        \/ /\ l.k = "released"
           /\ mark[n] => l.dirty /\ hc[n] + hd[n] > 1
           /\ Close(n)
           /\ UNCHANGED <<tier2, held, avars, mp, cut, dr, hdrop, tf, lk, rel, cm>>
           /\ PurgeFirst
           /\ mark' = Marked
           /\ UNCHANGED ask /\ took' = "Close"
        \* The answer of a drain is one step of the spec: no write starts within it.
        \/ /\ l.k = "sent"
           /\ a.dr = "no" /\ Same
           /\ Ask(n, [a EXCEPT !.fly = @ + 1]) /\ took' = "stutter"
        \/ /\ l.k = "unwritten"
           /\ Same /\ Ask(n, [a EXCEPT !.fly = @ - 1]) /\ took' = "stutter"
        \/ /\ l.k = "wrote"
           /\ Wrote(l) /\ took' = "Write"
           /\ Ask(n, [a EXCEPT !.fly = @ - 1, !.top = IF l.waits THEN @ ELSE Max(@, l.v),
                                !.since = IF l.waits THEN @ ELSE Max(@, l.v), !.after = TRUE, !.owes = @ \/ ~l.waits])
        \/ /\ l.k = "buffered"
           /\ Wrote(l) /\ Ask(n, [a EXCEPT !.buffered = TRUE, !.top = Max(@, l.v), !.since = Max(@, l.v), !.after = TRUE, !.owes = TRUE]) /\ took' = "Write"
        \* No commit, truncate or drain goes ahead of the writes the buffer holds.
        \/ /\ l.k = "flushed"
           /\ Same /\ Ask(n, [a EXCEPT !.buffered = FALSE]) /\ took' = "stutter"
        \/ /\ l.k \in {"commit", "raise"}
           /\ CommitSend(n, l.was, l.k = "commit") /\ cm'[n].to = l.v
           /\ l.k = "commit" => ~a.buffered
           /\ Ask(n, [a EXCEPT !.since = 0, !.syncs = IF l.k = "commit" THEN {[s EXCEPT !.sent = TRUE] : s \in @} ELSE @])
           /\ took' = "CommitSend"
        \/ /\ l.k = "committed"
           /\ cm[n].to = l.v /\ CommitAnswer(n)
           /\ Ask(n, Left(n, SizeStored(Carried(a, cm[n]), l.v, FALSE))) /\ took' = "CommitAnswer"
        \* The owner refuses a commit for the size it compares, or for a change the spec does not
        \* have, of the allocation or the ctime. One with no
        \* answer (not known) may have landed; one refused never did.
        \/ /\ l.k = "refused" /\ l.of \in {"commit", "raise"}
           /\ l.known => ~cm[n].landed
           /\ \/ CommitRefused(n) /\ took' = "CommitRefused"
              \/ cm[n].on /\ CommitLost(n, FALSE, FALSE) /\ took' = "CommitLost"
           /\ UNCHANGED ask
        \* One with no answer may also be on its way still, and lands until the node's next, its fence, or a change it compares (Changed).
        \/ /\ l.k = "refused" /\ l.of \in {"truncate", "resize", "times"}
           /\ l.known => a.tx # "done"
           /\ Same /\ took' = "stutter"
           /\ Ask(n, [a EXCEPT !.tx = "no"]) \/ (~l.known /\ a.tx # "done" /\ UNCHANGED ask)
        \/ /\ l.k = "refused" /\ l.of = "free"
           /\ Same /\ UNCHANGED ask /\ took' = "stutter"
        \/ /\ l.k = "refused" /\ l.of = "drain"
           /\ dr[n].st = "no" /\ Same /\ Ask(n, [a EXCEPT !.dr = "no"]) /\ took' = "stutter"
        \/ /\ l.k = "lost"
           /\ IF mark[n] THEN CommitLost(n, TRUE, FALSE) /\ took' = "CommitLost" ELSE Same /\ took' = "stutter"
           /\ Ask(n, [a EXCEPT !.buffered = FALSE, !.top = 0, !.owes = FALSE, !.syncs = {[s EXCEPT !.lost = @ \/ (mark[n] /\ s.due)] : s \in @}])
        \/ /\ l.k = "sync"
           /\ Same /\ SyncComes(l) /\ took' = "stutter"
        \/ /\ l.k = "synced"
           /\ Same /\ Synced(l) /\ took' = "stutter"
        \/ /\ l.k = "unsynced"
           /\ Same /\ Ask(n, [a EXCEPT !.syncs = {s \in @ : s.id # l.id}]) /\ took' = "stutter"
        \/ /\ l.k \in {"truncate", "resize", "times"}
           /\ a.tx = "no" /\ ~a.buffered /\ Same
           /\ Ask(n, [a EXCEPT !.tx = l.k, !.s = l.v, !.c = l.was, !.since = 0, !.after = FALSE]) /\ took' = "stutter"
        \/ /\ l.k \in {"truncated", "timed"}
           /\ a.tx = "done" /\ a.s = l.v /\ Same
           /\ Ask(n, [SizeStored(a, l.v, l.k = "truncated") EXCEPT !.tx = "no"]) /\ took' = "stutter"
        \/ /\ l.k = "locked"
           /\ Grant(n) /\ UNCHANGED ask /\ took' = "Grant"
        \* The key was a predecessor's, or this mount's own of a Txn whose answer was lost.
        \/ /\ l.k = "settled"
           /\ IF lk = n THEN Settle(n) /\ took' = "Settle" ELSE Grant(n) /\ took' = "Grant"
           /\ UNCHANGED ask
        \* The spec tells who holds the key in a release alone: outside one, another range or process of
        \* the node locks and unlocks under a key it holds.
        \/ /\ l.k = "lockshared"
           /\ IF rel.on /\ ~rel.peer THEN PeerLock(n) /\ took' = "PeerLock" ELSE lk = n /\ Same /\ took' = "stutter"
           /\ UNCHANGED ask
        \/ /\ l.k = "unlockshared"
           /\ IF rel.peer THEN PeerUnlock(n, l.left) /\ took' = "PeerUnlock" ELSE lk = n /\ Same /\ took' = "stutter"
           /\ UNCHANGED ask
        \* A release goes on after a refusal under another request of the mount.
        \/ /\ l.k = "unlock"
           /\ IF lk = n /\ rel.on THEN Same /\ took' = "stutter" ELSE ReleaseStart(n) /\ took' = "ReleaseStart"
           /\ UNCHANGED ask
        \/ /\ l.k = "kept"
           /\ rel.peer /\ ReleaseEnd(n) /\ UNCHANGED ask /\ took' = "ReleaseEnd"
        \* The daemon decides to free the key here, whatever it has in flight lands first. One whose
        \* answer was lost it sends again, though the first may have landed.
        \/ /\ l.k = "free"
           /\ IF lk = n THEN MayFree(n) ELSE a.free
           /\ Same /\ Ask(n, [a EXCEPT !.free = TRUE]) /\ took' = "stutter"
        \/ /\ l.k = "unlocked"
           /\ lk # n /\ Same /\ Ask(n, [a EXCEPT !.free = FALSE]) /\ took' = "stutter"
        \/ /\ l.k = "settles"
           /\ Same /\ Ask(n, [a EXCEPT !.gaps = @ \cup {l.v}]) /\ took' = "stutter"
        \/ /\ l.k = "gapsettled"
           /\ l.v \notin a.gaps /\ Same /\ UNCHANGED ask /\ took' = "stutter"
        \/ /\ l.k = "refused" /\ l.of = "settles"
           /\ Same /\ took' = "stutter"
           /\ IF l.known THEN \E to \in a.gaps : Ask(n, [a EXCEPT !.gaps = @ \ {to}]) ELSE UNCHANGED ask
        \* Every write sent before the answer ended.
        \/ /\ l.k = "drain"
           /\ a.fly = 0 /\ ~a.buffered /\ a.dr = "no" /\ Same
           /\ Ask(n, [a EXCEPT !.dr = "asked", !.settle = l.settle]) /\ took' = "stutter"
        \/ /\ l.k = "drained"
           /\ a.dr = "answered" /\ a.cut = l.cut /\ a.sz = l.v /\ Same
           /\ Ask(n, [a EXCEPT !.dr = "no", !.top = IF l.cut /\ ~a.settle THEN 0 ELSE @]) /\ took' = "stutter"
        \* What the predecessor had in flight has no answer; lost says that it died with writes the
        \* successor tells the handles of the file are lost. It tells no loss of a WRITE that syncs and was not answered, as
        \* the kernel sends that again: the claim may end with none told where such a one waited, if every write
        \* acknowledged since the last commit lies within the size. The successor still owes the mtime of those.
        \/ /\ l.k = "adopted"
           /\ IF /\ ~l.lost /\ mark[n] /\ (DSize(n) > size \/ ~l.dirty)
                 /\ (\E s \in a.syncs : s.write) /\ ~a.buffered /\ a.top <= size /\ (l.dirty \/ ~a.owes)
              THEN CommitLost(n, TRUE, l.dirty) /\ took' = "CommitLost"
              ELSE IF cm[n].on \/ l.lost THEN CommitLost(n, l.lost, l.lost) /\ took' = "CommitLost" ELSE Same /\ took' = "stutter"
           /\ Ask(n, [Idle EXCEPT !.free = a.free, !.gaps = a.gaps, !.top = IF l.lost \/ a.top <= size THEN 0 ELSE a.top,
                                  !.owes = mark'[n] /\ (l.lost \/ a.owes)])
        \/ /\ l.k = "lapsed"
           /\ LeaseEnd(n) /\ AsStep /\ UNCHANGED ask /\ took' = "LeaseEnd"
        \* An attribute answer (AttrReply), recorded only from a mount whose lease ran out.
        \/ /\ l.k = "shown"
           /\ Serving(n) /\ Same /\ UNCHANGED ask /\ took' = "stutter"
        \/ /\ l.k = "fenced"
           /\ Fence(n)
           /\ UNCHANGED <<tier2, held, mp, cut, tf>> /\ Rest
           /\ Ask(n, [a EXCEPT !.key = lk = n \/ LockFree]) /\ took' = "Fence"

\* A call of n that sets the size to one its writes do not pass commits it over them, as TruncateTo does: they are
\* stored, and n has no claim on the size left. What they owe the mtime stays (mark).
Covered(n) ==
    /\ store' = Flushed(n) /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ dr' = [dr EXCEPT ![n].cl = 0]
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = Superseded(@, Buffered(n))]
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg,
                   tier2, held, avars, mp, budget, cut, drain, stale, hdrop, tf, lk, rel, cm, mark>>

\* A truncate that grows the file, by a node that may have it open or not. The recall model has none,
\* as what may lie past the size is purge.tla's: here it is the size it leaves, once no purge is due.
Grows(n, s) ==
    /\ s > size /\ size' = s /\ PurgeFirst /\ Serving(n) /\ dr[n].st = "no" /\ ~cm[n].on
    /\ MtimeMoves /\ Covered(n)

\* A truncate lands: the size the mount compared with s is the one it knows, of its own writes too.
\* One to a size no smaller than the file's that its own uncommitted writes pass commits them first:
\* the code does both in the one Txn, and its next commit still carries the mtime, so the mark
\* stays. One to the size of those writes commits them too. One to the size the file has changes none, but commits
\* on it, so it covers the node's writes as any other, or cuts them where it is below them.
TruncateLands(n) ==
    LET a == ask[n]
        done == MovesCtime(n, [a EXCEPT !.tx = "done"])
    IN  /\ a.tx \in {"truncate", "resize"} /\ DSize(n) = a.c
        /\ \/ a.s = a.c /\ a.s = size /\ Serving(n) /\ Covered(n) /\ UNCHANGED <<size, kmt, kpo>> /\ done /\ took' = "stutter"
           \/ a.s > a.c /\ Grows(n, a.s) /\ done /\ took' = "Grows"
           \/ a.s <= size /\ a.s < a.c /\ TruncateTo(n, a.s, a.tx = "truncate") /\ Rest /\ done /\ took' = "Truncate"
           \/ a.s >= size /\ a.s <= a.c /\ DSize(n) > size /\ Fsync(n) /\ InSteps /\ UNCHANGED <<mark, ask>> /\ took' = "Fsync"

OpenLands(n) ==
    LET a == ask[n]
    IN  /\ a.asks > 0
        /\ IF Open(n) THEN OpenMore(n) ELSE OpenFirst(n)
        /\ UNCHANGED hd \* A cached handle: the lines do not tell, and nothing they check does.
        /\ AsStep /\ Ask(n, [a EXCEPT !.asks = @ - 1, !.opens = @ + 1]) /\ took' = "Open"

\* A utimes that lands after a write its node ended since it was sent stores its own size and the mtime, and carries none of the
\* node's writes for certain: they stay the node's to commit.
TimesOnly(n, s) ==
    /\ size' = s /\ PurgeFirst /\ Open(n) /\ Serving(n) /\ dr[n].st = "no" /\ ~cm[n].on /\ MtimeMoves
    /\ UNCHANGED <<store, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr, ksize, fetch, dflags, buf,
                   iw, oq, wq, lease, paused, evicted, fenced, rereg, tier2, held, avars, mp, budget, hist, tvars, lk, rel, cm, mark>>

\* A utimes lands, committing the node's writes, if it has any uncommitted.
TimesLand(n) ==
    LET a == ask[n]
    IN  /\ a.tx = "times" /\ size = a.c
        /\ CASE mark[n] /\ ~a.after -> SetTimes(n) /\ size' = a.s /\ AsStep /\ took' = "SetTimes"
             [] mark[n] /\ a.after -> TimesOnly(n, a.s) /\ took' = "TimesOnly"
             [] OTHER -> Same /\ took' = "stutter"
        /\ MovesCtime(n, Left(n, [a EXCEPT !.tx = "done"]))

\* The answer to an ask that found the file closed, whose node the owner waits for no more, is a read
\* of its attributes.
DrainLands(n) ==
    LET a == ask[n]
        answered == Ask(n, [a EXCEPT !.dr = "answered", !.cut = CutDue, !.sz = size])
    IN  /\ a.dr = "asked"
        /\ \/ ~Open(n) /\ dr[n].st = "no" /\ Same /\ answered /\ took' = "stutter"
           \/ DrainTake(n) /\ Rest /\ UNCHANGED ask /\ took' = "DrainTake"
           \/ DrainFlushed(n) /\ Rest /\ UNCHANGED ask /\ took' = "DrainFlushed"
           \/ /\ IF a.settle THEN ~CutDue ELSE drain.by = "none"
              /\ DrainAnswer(n) /\ Rest /\ answered /\ took' = "DrainAnswer"
           \* A settle's ask that a truncate since overtook: the node cuts nothing, and as the owner asks anew
           \* for the truncate, it does not count this answer. Nor does it a truncate's that a settle since finds.
           \/ /\ IF a.settle THEN CutDue ELSE drain.by # "none"
              /\ dr[n].st = "held" /\ Serving(n)
              /\ dr' = [dr EXCEPT ![n].st = "no"]
              /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                             kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg, tier2, held, avars,
                             mp, budget, hist, cut, drain, stale, hdrop, tf>>
              /\ Rest /\ answered /\ took' = "stutter"

Lands ==
    \/ \E n \in Nodes : \/ CommitLand(n) /\ Changed(ask) /\ took' = "CommitLand"
                        \/ /\ ask[n].free /\ ~rel.peer /\ ReleaseEnd(n)
                           /\ UNCHANGED ask /\ took' = "ReleaseEnd"
                        \/ /\ ~fenced[n] /\ \E to \in ask[n].gaps : GapSettle(n, to) /\ MovesCtime(n, [ask[n] EXCEPT !.gaps = @ \ {to}])
                           /\ Rest /\ took' = "GapSettle"
                        \/ OpenLands(n) \/ TruncateLands(n) \/ TimesLand(n) \/ DrainLands(n)
    \/ DrainAsk /\ Rest /\ UNCHANGED ask /\ took' = "DrainAsk"
    \/ Punch /\ Rest /\ UNCHANGED ask /\ took' = "Punch"

TraceInit == Init /\ line = 1 /\ ask = [n \in Nodes |-> Idle] /\ took = "" /\ TLCSet(1, 0)

TraceNext ==
    /\ \/ /\ line <= Len(Trace)
          /\ LET l == Trace[line]
             IN IF fenced[l.n] THEN Late(l) ELSE Line(l) /\ (~l.dirty => ~mark'[l.n])
          /\ line' = line + 1
       \/ line <= Len(Trace) /\ Lands /\ UNCHANGED line
    /\ UNCHANGED late
    \* An order of landings that shows lost bytes is one the run did not take: a settle of a client that was fenced, or
    \* the count of its last answer, has no line that tells when it landed, or whether. A run that did show them has
    \* no other order, so no step takes its line.
    /\ ExtensionNeverExposes'

TraceSpec == TraceInit /\ [][TraceNext]_<<vars, tvs>>

\* The writes that storage, a daemon or a commit in flight still holds. No step asks of another whether it was lost or
\* spared, as its bytes come back from nowhere.
Held == LET ids(f) == {f[r] : r \in Regions}
        IN  ids(store) \cup UNION {ids(buf[n]) \cup ids(cm[n].sn) \cup hist.bufd[n] : n \in Nodes}

\* A fenced node takes no step at the owner but the landing of a commit it sent before, and Late asks nothing of its opens,
\* drains and settles. Whether they landed before the fence is told by no line, and multiplied the states with each fence.
AskNamed == [n \in Nodes |-> IF fenced[n] THEN [ask[n] EXCEPT !.asks = 0, !.opens = 0, !.dr = "no", !.gaps = {}] ELSE ask[n]]
HandlesNamed == [n \in Nodes |-> IF fenced[n] THEN <<>> ELSE <<hc[n], dflags[n]>>]

\* A state's name leaves out what allows or forbids no line: the coverage name, what the kernels hold,
\* the floors of reads, when a purge ran, the budgets, which the data module makes ample, what a fenced node
\* asked for (AskNamed, HandlesNamed), and the fate of writes nothing holds.
TraceView == <<store, size, members, HandlesNamed, buf, iw, lease, fenced, hist.acked, hist.failed \cap Held, hist.spared \cap Held,
               hist.bufd, cut, drain, dr, stale, tf.lost, lk, rel, cm, mark, line, AskNamed>>

Progress == IF line > TLCGet(1) THEN TLCSet(1, line) /\ PrintT(<<"line", line>>) ELSE TRUE
TraceIncomplete == line <= Len(Trace)
=============================================================================
