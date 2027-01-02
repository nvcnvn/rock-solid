-------------------------------- MODULE keepbuf --------------------------------
\* Write-back buffers that outlive the daemon (docs/design/kept-buffers.md).
\* One node's daemon answers a write from its buffer. The buffer, and an entry that says which bytes of
\* the file it holds, lie in memory the holder keeps too, so the daemon's successor finds them and
\* goes on as the daemon would have: it flushes them under the same session. The model asks whether
\* a daemon's crash then loses nothing, and whether those late flushes ever harm: another node takes
\* the file's lock, truncates the file, or removes it; the session ends; the disks refuse a flush; a
\* daemon of a release that knows no entries adopts the mount in between.
\*
\* It is a model of its own: recall's daemon has no memory that outlives it, and every variable added
\* there multiplies some 90 configurations; sessions has no file. What it takes from both is named below.
\*
\* What the daemon does to memory that outlives it, and to the world, is a queue of steps (q), each
\* one step of the model, so that a crash falls between any two: "dat" puts a write's bytes into the
\* buffer, "ent" sets the entry, "st" writes the mount's state, "ans" answers the kernel, "go" lets go
\* of something others wait for, "reuse" gives the buffer to another file. The order of a queue is
\* the rule. A daemon's private memory (v) changes as the queue is made, and dies with it.
\*
\* The file has two regions, 0 inside the starting size and 1 at its end. Writes and the other node's
\* are numbered in the order they are ordered in: the lock is taken for every write (Locked), so on one region
\* a lower number that lands over a higher one is an old write over a newer. What a truncate cut is 0
\* under the truncate's ctime. Size 3 is the other node's own write past both, which takes no lock and
\* which nobody here overwrites: only the size says it is there.
\*
\* Taken as given or as one step, and why that is safe or what checks it:
\* - A process's stores are seen by its successor in program order up to the instruction it was killed
\*   at (page cache pages, and the kernel orders an exit before what follows it), and no predecessor
\*   runs on: the successor takes a lock on the memory that the kernel frees at the exit.
\* - A write that overlaps bytes already in the buffer changes them in place. A crash in the copy leaves
\*   some bytes of each write; the new one was not answered, the kernel sends it again, and a write in
\*   flight may show in part. So "dat" is one step: a region stands for each byte.
\* - A chunk write lands once per incarnation, whatever primary orders it (the epoch model's
\*   resends and fences), and no older incarnation's lands once the session table that lists the new
\*   one is acknowledged (sessions, neg-answer-on-commit), whose arrival is Settle. A write or flush in
\*   flight lands at any time before that, or never. So a new primary is a late landing here.
\* - An append's place is the daemon's to choose. Under no lock of the file it is the kernel's, which the resent
\*   one names again, as any write does. A call the kernel sends in parts has a place for each, all listed.
\* - The deletion of the volume is a refusal of every later flush (voldel, neg-write-after-deleting),
\*   as a full log's is: Refuse.
\* - A lease's end and the fence are one step, Fence: the daemon sends nothing between (sessions).
\* - The other node's lock, write, commit and unlock are one step; its messages have their models.
\* - The node's own truncate is Truncate too: the owner asks every node with the file open to drain, that
\*   one as well (docs/design/freeing-space.md).
\* - The machine's crash and the holder's death take the memory with the daemon: as today.
\* - After a refused flush the daemon drops the claim on the size but for what it still holds. The code keeps it
\*   for what landed too, so that a commit shows those bytes, and no zeros past them.
\* - No write syncs. One that does is answered once its commit is, so the entry never counts it: a crash before
\*   that leaves it to the kernel, which sends it again (TestASyncedWriteNobodyWasAnsweredForIsNoKeptLoss).
\* - No direct write fails. The kernel undoes one by a truncate to the size it holds, and the daemon lowers the
\*   end it owes by what that call wrote, before it answers; the entry holds how far it moved the last append
\*   past the kernel's offset, or a successor would take that append for the failed call's
\*   (TestAKeptAppendOutlivesTheUndoingOfAFailedDirectCall). The state holds what tells the kernel's truncate from
\*   a program's where its sender can't be told (TestAKeptAppendOutlivesAnUndoingWhoseCallerCantBeTold).
\* - That a kept buffer is flushed in the end is not checked: every property here is one of safety.

EXTENDS Integers, FiniteSets, Sequences

CONSTANTS
    Sizes,                  \* the file's size at the start, in regions: a subset of {1, 2}
    MaxWrites, MaxOther,    \* writes of the node, and of the other one
    MaxCrashes, MaxFences, MaxTruncs, MaxUnlinks, MaxRefusals,
    MaxOld,                 \* adoptions by a daemon of a release that knows no entries
    MaxAppends,             \* writes of the node that are O_APPEND: the daemon chooses their place
    MaxGiveUps,             \* successors that drop what they find, as one that died on it too often
    MaxAsks,                \* drains the owner asks for again after the purge, its answer lost or its term over
    MaxChmods,              \* changes of the file's ctime by the other node that cut nothing
    MaxExtends,             \* writes of the other node past the end, under no lock
    Locked,                 \* the node writes under the file's lock, which orders its writes and the other node's;
                            \* FALSE: under none, as most programs do, the other node writing nothing
    LeaderRefuses,          \* the metadata leader refuses a dead daemon's commit once a successor is served, as the
                            \* code does (sessions.md, "Shard leaders refuse"), and the successor reads the file
                            \* only then; FALSE leaves a late commit to what it compares
    Beside                  \* a write sent through may be in flight beside a commit (fsclient's write)

CONSTANTS
    Flights,            \* the most flushes of the file in flight at once, each of bytes of its own and answered alone, in any
                        \* order; a write is buffered beside them
    BehindApart,        \* and never joins the bytes one of them carries
    FlushClearsOwn,     \* a flush's answer lets go of the bytes it carried alone
    EntryBeforeAnswer,  \* a buffered write's entry is set before the write is answered
    DataBeforeEntry,    \* and its bytes are in place before the entry names them
    EntryTwoCopies,     \* a new entry is written beside the old one, which stands until it is whole
    NoSumOverData,      \* the entry's checksum covers the entry alone, not the bytes, which a later
                        \* write changes in place
    EntryHoldsEnd,      \* an entry stays, with the end of the file's writes, until a commit of the
                        \* size covers it, though its bytes are flushed or were never buffered
    EntryHoldsCtime,    \* and says under which ctime of the file they were made
    ClearAfterLanded,   \* the entry goes once the flush is answered, not as it is sent
    ClearFirst,         \* it goes before the daemon does anything that counts on the flush: the next
                        \* write, an unlock, a close, a drain's answer
    CoveredClears,      \* also when a successor finds the size committed already, its predecessor's
                        \* commit having landed with its answer lost
    ReuseLast,          \* it goes before its buffer is another file's
    LossBeforeClear,    \* a flush refused: the state says so before the entry goes
    WaitSettled,        \* a successor sends nothing until its predecessor's messages are refused
    LeaveDrops,         \* a daemon that leaves its session drops what it buffered under it
    LeaveNewGen,        \* and names a new generation in the same state write, so that
                        \* no entry of the session counts, whoever reads it
    ListedFirst,        \* the state lists an append in hand with its place before the entry counts its bytes, and
                        \* a resent one takes that place again
    ListedUntilAnswered,\* and every state written lists it until it is answered
    CloseSettled,       \* the file is closed at its owner only once the daemon owes it no byte and no size
    CommitRefusedKept,  \* a commit its compare refused is made again from the file as it now is, not taken as done
    CommitComparesSize, \* a commit compares the size it was built on, not the ctime alone
    AskCutsOlder,       \* a drain ends only the claims of writes from before its truncate, by their ctime, whenever
                        \* it is asked
    GiveUpNewGen,       \* a successor that gives up names a new generation as it tells of the loss
    GenInState          \* entries count only if the newest state names their generation, and an older
                        \* release's state names none

Regions == {0, 1}
Junk == -1
NoEnt == [on |-> FALSE, torn |-> FALSE, g |-> 0, R |-> {}, end |-> 0, c |-> 0, sum |-> <<0, 0>>]
Torn == [NoEnt EXCEPT !.torn = TRUE]
NoThru == [s |-> "no", c |-> 0]
NoPend == [id |-> 0, r |-> 0, a |-> FALSE]
\* The daemon's own: the regions buffered, the end of the writes no commit carried (0 none) and the
\* ctime they were made under, and the file's ctime and size as it last read them.
\* last is the append in hand whose place it knows, 0 for none; fl what each flush in flight carries, a set of regions.
NoV == [R |-> {}, fl |-> {}, end |-> 0, c |-> 0, last |-> 0, kc |-> 0, ks |-> 1]
Max(a, b) == IF a >= b THEN a ELSE b

VARIABLES
    store, size, ct,    \* per region the write stored and its ctime; the file's size and ctime
    tc,                 \* the ctime of the newest truncate, which its drain's ask names
    cut,                \* a truncate's purge is pending
    linked, freed,      \* the file has a name; its chunks were freed
    lk,                 \* the file's lock: "no" or "me", the node's session
    opened, drain,      \* the owner counts an open of the node's; it waits for the node's drain
    fenced, sinc,       \* storage: the newest session fenced, the oldest incarnation it takes
    net, ack,           \* messages in flight; the answer to the daemon's commit in flight
    fack,               \* the answers to its flushes, each with the regions that one carried
    thru,               \* the write sent through: s "no", "sent", or its answer, "ok" or "refused", and c the
                        \* ctime of the file it was sent under
    dat, ent,           \* kept: the buffer's bytes, and the entry
    st,                 \* kept: the mount's state, its session, the generation of its entries, and the append it
                        \* lists as in hand, 0 for none
    up, old, inc, settled, v, q, wait, lazy,   \* the daemon
    pend, begun,        \* the kernel's write in hand, and whether this daemon took it
    acked, told,        \* the writes answered, and the ones whose loss the state holds
    gmax, hist, budget
file == <<store, size, ct, tc, cut, linked, freed>>
owner == <<lk, opened, drain>>
kept == <<dat, ent, st>>
daemon == <<up, old, inc, settled, v, q, wait, lazy>>
app == <<pend, begun, acked, told>>
acks == <<ack, fack>>
vars == <<file, owner, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist, budget>>

Init ==
    /\ store = [r \in Regions |-> [id |-> 0, c |-> 0]] /\ size \in Sizes /\ ct = 0 /\ tc = 0
    /\ cut = FALSE /\ linked = TRUE /\ freed = FALSE
    /\ lk = (IF Locked THEN "me" ELSE "no") /\ opened = TRUE /\ drain = FALSE
    /\ fenced = 0 /\ sinc = 1 /\ net = {} /\ ack = "no" /\ fack = {} /\ thru = NoThru
    /\ dat = [r \in Regions |-> Junk] /\ ent = NoEnt /\ st = [s |-> 1, g |-> 1, ap |-> 0]
    /\ up = TRUE /\ old = FALSE /\ inc = 1 /\ settled = TRUE
    /\ v = [NoV EXCEPT !.ks = size] /\ q = <<>> /\ wait = "no" /\ lazy = FALSE
    /\ pend = NoPend /\ begun = FALSE /\ acked = {} /\ told = {}
    /\ gmax = 1
    /\ hist = [older |-> FALSE, back |-> FALSE, junk |-> FALSE, freed |-> FALSE, regrown |-> FALSE,
               why |-> FALSE, twice |-> FALSE, shrunk |-> FALSE]
    /\ budget = [n |-> 0, w |-> MaxWrites, o |-> MaxOther, k |-> MaxCrashes, f |-> MaxFences,
                 t |-> MaxTruncs, u |-> MaxUnlinks, r |-> MaxRefusals, d |-> MaxOld,
                 a |-> MaxAppends, g |-> MaxGiveUps, q |-> MaxAsks, m |-> MaxChmods, e |-> MaxExtends]

----
\* Where an acknowledged write is.

\* It is stored, or a newer one is, inside the size; or a truncate took it, or the removal of the file's name
\* once nobody has it open: until then a program can still read it, so its loss is told as any other's (nameGone).
Durable(w) == \/ freed \/ (~linked /\ ~opened)
              \/ w.r = 1 /\ w.c < tc
              \/ store[w.r].id >= w.id /\ (w.r = 0 \/ size >= 2)
\* What a daemon that owes regions R and end e still holds of it.
Held(w, R, e) == /\ w.r \in R => dat[w.r] >= w.id
                 /\ w.r \notin R => store[w.r].id >= w.id
                 /\ w.r = 1 => size >= 2 \/ e = 2
Lost == {w.id : w \in {x \in acked : ~Durable(x) /\ x.id \notin told}}

\* The entry for what x holds: none once nothing is owed.
Ent(x, g) ==
    IF x.R = {} /\ (x.end <= x.ks \/ ~EntryHoldsEnd) THEN NoEnt
    ELSE [on |-> TRUE, torn |-> FALSE, g |-> g, R |-> x.R, end |-> x.end,
          c |-> IF EntryHoldsCtime THEN x.c ELSE 0, sum |-> <<0, 0>>]
\* An entry a successor takes: whole, and of the generation the newest state names.
Usable == /\ ent.on
          /\ ~GenInState \/ (st.g # 0 /\ ent.g = st.g)
          /\ NoSumOverData \/ \A r \in ent.R : ent.sum[r + 1] = dat[r]
Loaded == IF Usable THEN [R |-> ent.R, fl |-> {}, end |-> ent.end, c |-> IF EntryHoldsCtime THEN ent.c ELSE ct,
                          last |-> st.ap, kc |-> ct, ks |-> size]
          ELSE [NoV EXCEPT !.kc = ct, !.ks = size, !.last = st.ap]

EntOp(x) == IF old THEN <<>>
            ELSE IF EntryTwoCopies THEN <<[o |-> "ent", e |-> Ent(x, st.g)]>>
            ELSE <<[o |-> "ent", e |-> Torn], [o |-> "ent", e |-> Ent(x, st.g)]>>
\* The entry without the regions R, whose buffer goes back.
ClearOps(x, R) == IF R = {} THEN EntOp(x)
                  ELSE IF ReuseLast THEN EntOp(x) \o <<[o |-> "reuse", R |-> R]>>
                  ELSE <<[o |-> "reuse", R |-> R]>> \o EntOp(x)
Go(what) == <<[o |-> "go", what |-> what]>>

\* The append a state written now lists: the one the newest listed, while it is in hand.
InHand == IF ListedUntilAnswered /\ pend.a /\ st.ap = pend.id THEN pend.id ELSE 0
\* The daemon runs its queue.
Step ==
    /\ up /\ q # <<>>
    /\ LET h == Head(q) IN
       /\ q' = Tail(q)
       /\ dat' = CASE h.o = "dat" -> [dat EXCEPT ![h.r] = h.id]
                   [] h.o = "reuse" -> [r \in Regions |-> IF r \in h.R THEN Junk ELSE dat[r]]
                   [] OTHER -> dat
       /\ ent' = IF h.o = "ent" THEN [h.e EXCEPT !.sum = <<dat[0], dat[1]>>] ELSE ent
       /\ st' = IF h.o = "st" THEN [s |-> h.s, g |-> h.g, ap |-> h.ap] ELSE st
       /\ told' = IF h.o = "st" THEN told \cup h.lost ELSE told
       /\ acked' = IF h.o = "ans" THEN acked \cup {h.w} ELSE acked
       /\ pend' = IF h.o = "ans" THEN NoPend ELSE pend
       /\ begun' = IF h.o = "ans" THEN FALSE ELSE begun
       /\ lk' = IF h.o = "go" /\ h.what = "lock" THEN "no" ELSE lk
       /\ opened' = IF h.o = "go" /\ h.what = "open" THEN FALSE ELSE opened
       /\ drain' = IF h.o = "go" /\ h.what \in {"open", "drain"} THEN FALSE ELSE drain
    /\ UNCHANGED <<file, fenced, sinc, net, acks, thru, up, old, inc, settled, v, wait, lazy, gmax, hist, budget>>

Live == st.s > fenced
\* The daemon may start something: its queue ran out, nothing of its is in flight, and it holds a
\* session whose older incarnations are refused.
Free == /\ up /\ q = <<>> /\ wait = "no" /\ Live /\ (settled \/ ~WaitSettled)
        /\ Beside \/ thru = NoThru
Settled == v.R = {} /\ v.end = 0

\* A process of the node writes region r, holding the file's lock and an open of it, neither of which it
\* has asked to let go of.
\* An append's place is the daemon's to choose, the file's end; it is 1 while the file has one region.
AppWrite(r, a) ==
    /\ up /\ pend = NoPend /\ (Locked => lk = "me") /\ opened /\ Live /\ budget.w > 0
    /\ \A i \in DOMAIN q : q[i].o # "go"
    /\ (a => (r = 1 /\ budget.a > 0 /\ v.ks = 1 /\ v.end < 2))
    /\ pend' = [id |-> budget.n + 1, r |-> r, a |-> a]
    /\ budget' = [budget EXCEPT !.w = @ - 1, !.n = @ + 1, !.a = IF a THEN @ - 1 ELSE @]
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, daemon, begun, acked, told, gmax, hist>>
\* The daemon takes it, or, resent, its successor does. One past the size waits for a purge the daemon
\* knows of.
Placed == ~pend.a \/ v.last = pend.id \/ Max(v.ks, v.end) = 1
Ready == up /\ q = <<>> /\ Live /\ (settled \/ ~WaitSettled)
Writable == /\ Ready /\ pend # NoPend /\ ~begun /\ Placed
            /\ ~(pend.r = 1 /\ v.ks = 1 /\ v.kc >= tc /\ cut)
\* The ctime an entry holds is that of the write that reached furthest, whose claim on the size it is.
Wrote(x, c) == LET y == [x EXCEPT !.last = IF pend.a THEN pend.id ELSE 0]
            IN IF pend.r + 1 >= x.end THEN [y EXCEPT !.end = pend.r + 1, !.c = c] ELSE y
\* A resent append whose first send is in the file already, as the predecessor's entry or the size says,
\* and that nothing tells the daemon the place of: it goes to the end, after its own first copy.
AppendAgain ==
    /\ Ready /\ wait = "no" /\ pend # NoPend /\ ~begun /\ ~Placed
    /\ (IF 1 \in v.R THEN dat[1] ELSE store[1].id) = pend.id
    /\ hist' = [hist EXCEPT !.twice = TRUE]
    /\ pend' = NoPend
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, daemon, begun, acked, told, gmax, budget>>
Answer(c) == [o |-> "ans", w |-> [id |-> pend.id, r |-> pend.r, c |-> c]]
TakeBuffered ==
    /\ Writable /\ (wait = "no" \/ (wait = "flush" /\ (pend.r \notin UNION v.fl \/ ~BehindApart)))
    /\ LET x == [Wrote(v, v.kc) EXCEPT !.R = @ \cup {pend.r}]
           d == <<[o |-> "dat", r |-> pend.r, id |-> pend.id]>>
           e == EntOp(x)
           a == <<Answer(v.kc)>>
           l == IF pend.a /\ ListedFirst /\ st.ap # pend.id
                THEN <<[o |-> "st", s |-> st.s, g |-> st.g, ap |-> pend.id, lost |-> {}]>> ELSE <<>>
       IN /\ v' = x
          /\ q' = l \o (IF ~DataBeforeEntry THEN e \o d \o a
                        ELSE IF ~EntryBeforeAnswer THEN d \o a \o e ELSE d \o e \o a)
    /\ begun' = TRUE /\ lazy' = FALSE
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, up, old, inc, settled, wait, pend, acked,
                   told, gmax, hist, budget>>
Msg(k, vals, c, to) == [k |-> k, t |-> FALSE, s |-> st.s, i |-> inc, vals |-> vals, c |-> c, kc |-> v.kc, was |-> v.ks, to |-> to]
NoVals == [r \in Regions |-> 0]
\* The state lists an append sent through before the message goes: the daemon writes it at the end of the pass, and
\* sends after.
TakeThrough ==
    /\ Writable /\ v.R = {} /\ (wait = "no" \/ (Beside /\ wait = "commit"))
    /\ net' = net \cup {[Msg("data", [NoVals EXCEPT ![pend.r] = pend.id], v.kc, 0) EXCEPT !.t = TRUE]}
    /\ thru' = [s |-> "sent", c |-> v.kc] /\ begun' = TRUE
    /\ st' = IF pend.a /\ ListedFirst THEN [st EXCEPT !.ap = pend.id] ELSE st
    /\ UNCHANGED <<file, owner, fenced, sinc, acks, dat, ent, up, old, inc, settled, v, q, wait, lazy, pend, acked,
                   told, gmax, hist, budget>>

\* One of some of what is buffered and in no flight: the code sends a chunk at a time.
Flush ==
    /\ Ready /\ (Beside \/ thru = NoThru)
    /\ wait = "no" \/ (wait = "flush" /\ Cardinality(v.fl) < Flights)
    /\ \E F \in SUBSET (v.R \ UNION v.fl) \ {{}} :
       /\ net' = net \cup {Msg("data", [r \in Regions |-> IF r \in F THEN dat[r] ELSE 0], v.c, 0)}
       /\ v' = [v EXCEPT !.fl = @ \cup {F}]
       /\ q' = IF ClearAfterLanded THEN <<>> ELSE EntOp([v EXCEPT !.R = @ \ F])
    /\ wait' = "flush"
    /\ UNCHANGED <<file, owner, fenced, sinc, acks, thru, kept, up, old, inc, settled, lazy, app, gmax, hist, budget>>
\* A commit that raises the size is not sent while the daemon knows of a purge pending, whose drain is to
\* cut its claim.
Commit ==
    /\ Free /\ v.R = {} /\ v.end > v.ks /\ ~(cut /\ v.kc >= tc)
    /\ net' = net \cup {Msg("size", NoVals, v.c, v.end)}
    /\ wait' = "commit"
    /\ UNCHANGED <<file, owner, fenced, sinc, acks, thru, kept, up, old, inc, settled, v, q, lazy, app, gmax, hist, budget>>
\* Writes inside the size owe their mtime alone, in a Txn that compares the size. So does a claim whose
\* commit the predecessor had in flight and that landed: its entry is still there.
Touch ==
    /\ Free /\ v.R = {} /\ v.end > 0 /\ v.end <= v.ks
    /\ IF size = v.ks
       THEN LET x == [v EXCEPT !.end = 0] IN
            v' = x /\ q' = IF ent.on /\ CoveredClears /\ ClearFirst THEN EntOp(x) ELSE <<>>
       ELSE v' = [v EXCEPT !.kc = ct, !.ks = size] /\ q' = <<>>
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, up, old, inc, settled, wait, lazy, app, gmax, hist, budget>>

Carried(m) == {r \in Regions : m.vals[r] # 0}
Mine(m) == /\ up /\ m.i = inc /\ m.s = st.s
           /\ IF m.t THEN thru # NoThru ELSE IF m.k = "data" THEN Carried(m) \in v.fl ELSE wait = "commit"
Answered(m, a) == /\ ack' = IF Mine(m) /\ m.k = "size" THEN a ELSE ack
                  /\ fack' = IF Mine(m) /\ m.k = "data" /\ ~m.t THEN fack \cup {[R |-> Carried(m), a |-> a]} ELSE fack
                  /\ thru' = IF Mine(m) /\ m.t THEN [thru EXCEPT !.s = a] ELSE thru
\* A chunk write lands, unless storage refuses its session or incarnation, in which case it never does.
LandData(m) ==
    /\ m.k = "data" /\ m.s > fenced /\ m.i >= sinc
    /\ LET R == Carried(m) IN
       /\ store' = [r \in Regions |-> IF r \in R THEN [id |-> m.vals[r], c |-> m.c] ELSE store[r]]
       /\ hist' = [hist EXCEPT
            !.older = @ \/ \E r \in R : m.vals[r] # Junk /\ m.vals[r] < store[r].id,
            !.back = @ \/ \E r \in R : store[r].id = 0 /\ store[r].c > m.c,
            !.junk = @ \/ \E r \in R : m.vals[r] = Junk,
            !.freed = @ \/ freed]
    /\ net' = net \ {m} /\ Answered(m, "ok")
    /\ UNCHANGED <<size, ct, tc, cut, linked, freed, owner, fenced, sinc, kept, daemon, app, gmax, budget>>
\* The Txn of a commit compares the size and the ctime it was built on, and finds no purge pending. Its
\* incarnation is checked only under LeaderRefuses: but for an append's place, what it compares is enough.
LandSize(m) ==
    /\ m.k = "size" /\ m.s > fenced /\ (LeaderRefuses => m.i >= sinc)
    /\ LET ok == (CommitComparesSize => size = m.was) /\ ct = m.kc /\ ~cut /\ ~freed IN
       /\ size' = IF ok THEN m.to ELSE size
       /\ hist' = [hist EXCEPT !.regrown = @ \/ (ok /\ m.to = 2 /\ store[1].id = 0 /\ store[1].c > 0),
                                !.shrunk = @ \/ (ok /\ m.to < size)]
       /\ Answered(m, IF ok THEN "ok" ELSE "changed")
    /\ net' = net \ {m}
    /\ UNCHANGED <<store, ct, tc, cut, linked, freed, owner, fenced, sinc, kept, daemon, app, gmax, budget>>
\* The disks refuse it: no room, or the volume is being deleted. Or a commit ends for good, as a release's that
\* failed or one that finds the file gone: CommitRefused then ends the claim, before an unlock.
Refuse(m) ==
    /\ Mine(m) /\ budget.r > 0
    /\ budget' = [budget EXCEPT !.r = @ - 1]
    /\ net' = net \ {m} /\ Answered(m, "refused")
    /\ UNCHANGED <<file, owner, fenced, sinc, kept, daemon, app, gmax, hist>>
\* One storage refuses never lands.
Gone(m) ==
    /\ m.s <= fenced \/ ((m.k = "data" \/ LeaderRefuses) /\ m.i < sinc)
    /\ net' = net \ {m}
    /\ UNCHANGED <<file, owner, fenced, sinc, acks, thru, kept, daemon, app, gmax, hist, budget>>

\* The regions the answer of the flush of F lets go of, and what the daemon owes then.
Flown(F) == IF FlushClearsOwn THEN F ELSE v.R
Landed(F) == [v EXCEPT !.R = @ \ Flown(F), !.fl = @ \ {F}]
Waits(x) == IF x.fl = {} THEN "no" ELSE "flush"
AckFlush ==
    /\ up /\ q = <<>>
    /\ \E f \in fack :
       /\ f.a = "ok" /\ fack' = fack \ {f}
       /\ LET x == Landed(f.R) IN
          /\ v' = x /\ wait' = Waits(x)
          /\ q' = IF ClearFirst THEN ClearOps(x, Flown(f.R)) ELSE <<>>
          /\ lazy' = ~ClearFirst
    /\ UNCHANGED <<file, owner, fenced, sinc, net, ack, thru, kept, up, old, inc, settled, app, gmax, hist, budget>>
\* (not ClearFirst) the entry goes when the daemon comes round to it.
ClearLate ==
    /\ up /\ q = <<>> /\ lazy
    /\ q' = EntOp(v) /\ lazy' = FALSE
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, up, old, inc, settled, v, wait, app, gmax, hist, budget>>
\* A refused flush, or a commit that ended for good, loses what it carried and the claim on the size but for what is still
\* buffered, in flight or not: the state says so, of no write the daemon, left with x, still holds.
Losing(x) == [o |-> "st", s |-> st.s, g |-> st.g, ap |-> InHand, lost |-> {i \in Lost : \E w \in acked : w.id = i /\ ~Held(w, x.R, x.end)}]
LosingOps(x, R) == IF LossBeforeClear THEN <<Losing(x)>> \o ClearOps(x, R) ELSE ClearOps(x, R) \o <<Losing(x)>>
FlushRefused ==
    /\ up /\ q = <<>>
    /\ \E f \in fack :
       /\ f.a = "refused" /\ fack' = fack \ {f}
       /\ LET y == Landed(f.R)
              x == [y EXCEPT !.end = IF 1 \in y.R THEN 2 ELSE IF 0 \in y.R THEN 1 ELSE 0] IN
          /\ v' = x /\ wait' = Waits(x) /\ q' = LosingOps(x, Flown(f.R))
    /\ hist' = [hist EXCEPT !.why = TRUE]
    /\ UNCHANGED <<file, owner, fenced, sinc, net, ack, thru, kept, up, old, inc, settled, lazy, app, gmax, budget>>
CommitRefused ==
    /\ up /\ q = <<>> /\ ack = "refused"
    /\ wait' = "no" /\ ack' = "no"
    /\ LET x == [v EXCEPT !.end = 0] IN v' = x /\ q' = LosingOps(x, {})
    /\ hist' = [hist EXCEPT !.why = TRUE]
    /\ UNCHANGED <<file, owner, fenced, sinc, net, fack, thru, kept, up, old, inc, settled, lazy, app, gmax, budget>>
ThroughRefused ==
    /\ up /\ q = <<>> /\ thru.s = "refused"
    /\ thru' = NoThru /\ pend' = NoPend /\ begun' = FALSE
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, kept, daemon, acked, told, gmax, hist, budget>>
AckThrough ==
    /\ up /\ q = <<>> /\ thru.s = "ok"
    /\ LET x == Wrote(v, thru.c) IN
       /\ v' = x
       /\ q' = (IF x.end > x.ks /\ EntryHoldsEnd THEN EntOp(x) ELSE <<>>) \o <<Answer(thru.c)>>
    /\ thru' = NoThru
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, kept, up, old, inc, settled, wait, lazy, app, gmax, hist, budget>>
AckCommit ==
    /\ up /\ q = <<>> /\ ack # "no" /\ wait = "commit"
    /\ IF ack = "ok" \/ ~CommitRefusedKept
       THEN LET x == [v EXCEPT !.ks = v.end, !.end = 0] IN v' = x /\ q' = EntOp(x)
       ELSE v' = [v EXCEPT !.kc = ct, !.ks = size] /\ q' = <<>>
    /\ wait' = "no" /\ ack' = "no"
    /\ UNCHANGED <<file, owner, fenced, sinc, net, fack, thru, kept, up, old, inc, settled, lazy, app, gmax, hist, budget>>

\* What the daemon lets go of, once it owes the file nothing.
Unlock ==
    /\ Free /\ lk = "me" /\ pend = NoPend /\ Settled
    /\ q' = Go("lock")
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, up, old, inc, settled, v, wait, lazy, app, gmax, hist, budget>>
Close ==
    /\ Free /\ opened /\ (Locked => lk = "no") /\ pend = NoPend /\ (CloseSettled => Settled)
    /\ q' = Go("open")
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, up, old, inc, settled, v, wait, lazy, app, gmax, hist, budget>>
\* A drain is answered once everything buffered landed, and ends the node's claim on a size the
\* truncate cut: writes made under an earlier ctime.
DrainAnswer ==
    /\ Free /\ drain /\ v.R = {} /\ thru = NoThru
    /\ LET x == [v EXCEPT !.end = IF tc > 0 /\ (v.c < tc \/ ~AskCutsOlder) THEN 0 ELSE @, !.kc = ct, !.ks = size] IN
       /\ v' = x
       /\ q' = (IF ClearFirst THEN EntOp(x) ELSE <<>>) \o Go("drain")
       /\ lazy' = (lazy \/ ~ClearFirst)
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, up, old, inc, settled, wait, app, gmax, hist, budget>>
\* The node opens the file again and takes its lock.
Reopen ==
    /\ Free /\ linked /\ (~opened \/ (Locked /\ lk = "no")) /\ budget.w > 0
    /\ opened' = TRUE /\ lk' = IF Locked THEN "me" ELSE lk
    /\ v' = [v EXCEPT !.kc = ct, !.ks = size]
    /\ UNCHANGED <<file, drain, fenced, sinc, net, acks, thru, kept, up, old, inc, settled, q, wait, lazy, app, gmax, hist, budget>>

----
\* The other node.
OtherWrite(r) ==
    /\ lk = "no" /\ linked /\ budget.o > 0 /\ ~(r = 1 /\ cut)
    /\ store' = [store EXCEPT ![r] = [id |-> budget.n + 1, c |-> ct]]
    /\ size' = Max(size, r + 1)
    /\ budget' = [budget EXCEPT !.o = @ - 1, !.n = @ + 1]
    /\ UNCHANGED <<ct, tc, cut, linked, freed, owner, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist>>
Truncate ==
    /\ budget.t > 0 /\ size >= 2 /\ ~cut /\ ~drain /\ linked
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ size' = 1 /\ ct' = ct + 1 /\ tc' = ct + 1 /\ cut' = TRUE /\ drain' = opened
    /\ UNCHANGED <<store, linked, freed, lk, opened, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist>>
Punch ==
    /\ cut /\ ~drain
    /\ store' = [store EXCEPT ![1] = [id |-> 0, c |-> tc]] /\ cut' = FALSE
    /\ UNCHANGED <<size, ct, tc, linked, freed, owner, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist, budget>>
\* The owner asks for the drain again, though the purge is done: a new leader, or an answer that was lost.
AskAgain ==
    /\ budget.q > 0 /\ tc > 0 /\ ~cut /\ ~drain /\ opened
    /\ budget' = [budget EXCEPT !.q = @ - 1]
    /\ drain' = TRUE
    /\ UNCHANGED <<file, lk, opened, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist>>
Chmod ==
    /\ budget.m > 0 /\ linked
    /\ budget' = [budget EXCEPT !.m = @ - 1]
    /\ ct' = ct + 1
    /\ UNCHANGED <<store, size, tc, cut, linked, freed, owner, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist>>
\* Its ctime need not move: a commit raises it to the write's time only where that is later.
OtherExtend ==
    /\ budget.e > 0 /\ linked /\ ~cut /\ size < 3
    /\ budget' = [budget EXCEPT !.e = @ - 1]
    /\ size' = 3
    /\ UNCHANGED <<store, ct, tc, cut, linked, freed, owner, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist>>
Unlink ==
    /\ budget.u > 0 /\ linked
    /\ budget' = [budget EXCEPT !.u = @ - 1]
    /\ linked' = FALSE
    /\ UNCHANGED <<store, size, ct, tc, cut, freed, owner, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist>>
Purge ==
    /\ ~linked /\ ~freed /\ ~opened
    /\ freed' = TRUE
    /\ UNCHANGED <<store, size, ct, tc, cut, linked, owner, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist, budget>>

----
\* Faults.
Crash ==
    /\ up /\ budget.k > 0
    /\ budget' = [budget EXCEPT !.k = @ - 1]
    /\ up' = FALSE /\ v' = NoV /\ q' = <<>> /\ wait' = "no" /\ ack' = "no" /\ fack' = {} /\ lazy' = FALSE /\ settled' = FALSE
    /\ thru' = NoThru /\ begun' = FALSE
    /\ UNCHANGED <<file, owner, fenced, sinc, net, kept, old, inc, pend, acked, told, gmax, hist>>
\* A successor takes the memory. One of an older release finds its handles marked lost where the file
\* had writes a crash loses, says so, and writes a state that names no generation; so
\* does one of this release after it, which names a new one.
\* One that gives up takes no entry, tells of the loss and names a new generation in one state write,
\* before it looks at a buffer; why it does, as a count of starts that ended early, is left open.
\* Each writes its state before it sends anything, and lists the append its predecessor's listed.
Adopt(o, giveUp) ==
    /\ ~up /\ (o => budget.d > 0) /\ (giveUp => ~o /\ Usable /\ budget.g > 0)
    /\ up' = TRUE /\ old' = o /\ inc' = inc + 1
    /\ budget' = [budget EXCEPT !.d = IF o THEN @ - 1 ELSE @, !.g = IF giveUp THEN @ - 1 ELSE @]
    /\ LET blind == o \/ giveUp \/ (GenInState /\ st.g = 0)
           next == IF giveUp /\ ~GiveUpNewGen THEN st.g ELSE gmax + 1 IN
       /\ v' = IF blind THEN [NoV EXCEPT !.kc = ct, !.ks = size, !.last = st.ap] ELSE Loaded
       /\ q' = <<[o |-> "st", s |-> st.s, g |-> IF o THEN 0 ELSE IF blind THEN next ELSE st.g,
                    ap |-> IF ListedUntilAnswered THEN st.ap ELSE 0, lost |-> IF blind THEN Lost ELSE {}]>>
       /\ gmax' = IF blind /\ ~o THEN Max(gmax, next) ELSE gmax
       /\ hist' = [hist EXCEPT !.why = @ \/ blind]
    /\ UNCHANGED <<file, owner, fenced, sinc, net, acks, thru, kept, settled, wait, lazy, app>>
Settle ==
    /\ up /\ ~settled /\ Live
    /\ settled' = TRUE /\ sinc' = inc
    /\ v' = IF LeaderRefuses THEN [v EXCEPT !.kc = ct, !.ks = size] ELSE v
    /\ UNCHANGED <<file, owner, fenced, net, acks, thru, kept, up, old, inc, q, wait, lazy, app, gmax, hist, budget>>
\* The session's lease ran out and every storage node refuses it: its lock is free, its opens closed.
Fence ==
    /\ budget.f > 0 /\ Live
    /\ budget' = [budget EXCEPT !.f = @ - 1]
    /\ fenced' = st.s /\ lk' = "no" /\ opened' = FALSE /\ drain' = FALSE
    /\ hist' = [hist EXCEPT !.why = TRUE]
    /\ UNCHANGED <<file, sinc, net, acks, thru, kept, daemon, app, gmax>>
\* The daemon learns of it and goes on under a new session: what it held is lost, and said so.
Leave ==
    /\ up /\ ~Live /\ q = <<>>
    /\ LET g == IF st.g = 0 THEN 0 ELSE IF LeaveNewGen THEN gmax + 1 ELSE st.g
           s == <<[o |-> "st", s |-> st.s + 1, g |-> g, ap |-> InHand, lost |-> IF LeaveDrops THEN Lost ELSE {}]>>
           x == [v EXCEPT !.R = {}, !.fl = {}, !.end = 0]
       IN /\ gmax' = Max(gmax, g)
          /\ IF LeaveDrops THEN v' = x /\ q' = s \o ClearOps(x, v.R)
             ELSE v' = v /\ q' = s
    /\ wait' = "no" /\ ack' = "no" /\ fack' = {} /\ thru' = NoThru /\ lazy' = FALSE /\ settled' = TRUE
    /\ pend' = NoPend /\ begun' = FALSE
    /\ UNCHANGED <<file, owner, fenced, sinc, net, kept, up, old, inc, acked, told, hist, budget>>

Next ==
    \/ Step \/ TakeBuffered \/ TakeThrough \/ Flush \/ Commit \/ Touch
    \/ AckFlush \/ ClearLate \/ FlushRefused \/ CommitRefused \/ ThroughRefused \/ AckThrough \/ AppendAgain \/ AckCommit
    \/ Unlock \/ Close \/ DrainAnswer \/ Reopen
    \/ \E r \in Regions : OtherWrite(r) \/ \E a \in BOOLEAN : AppWrite(r, a)
    \/ \E m \in net : LandData(m) \/ LandSize(m) \/ Refuse(m) \/ Gone(m)
    \/ Truncate \/ Punch \/ AskAgain \/ Chmod \/ OtherExtend \/ Unlink \/ Purge
    \/ Crash \/ (\E o, g \in BOOLEAN : Adopt(o, g)) \/ Settle \/ Fence \/ Leave
Spec == Init /\ [][Next]_vars

----
TypeOK == /\ size \in 1 .. 3 /\ wait \in {"no", "flush", "commit"} /\ thru.s \in {"no", "sent", "ok", "refused"} /\ v.R \subseteq Regions
          /\ (wait = "flush") = (v.fl # {}) /\ \A F, G \in v.fl : F = G \/ F \cap G = {}
          /\ ack \in {"no", "ok", "changed", "refused"} /\ told \subseteq {w.id : w \in acked}

\* 1. An acknowledged write is stored, or the daemon still holds it, or its successor will find it, or
\* its loss is told. So an fsync, answered once the daemon owes the file nothing, is honest.
NoSilentLoss ==
    q = <<>> => \A w \in acked :
        \/ Durable(w) \/ w.id \in told
        \/ up /\ Held(w, v.R, v.end)
        \/ ~up /\ Usable /\ Held(w, ent.R, ent.end)
        \/ ~up /\ (GenInState => st.g = 0)   \* an older release's daemon died: the handles' marks tell
\* 2. A crash of the daemon loses nothing: whatever was lost, a session ended, the disks refused a
\* flush, or a release that knows no entries had the mount.
CrashLosesNothing == told # {} => hist.why
\* 3. No write lands over a newer one, of this node or of the next holder of the lock.
NoOldOverNew == ~hist.older
\* 4. No byte a truncate cut comes back, and no commit of writes from before it raises the size again.
CutStaysCut == ~hist.back /\ ~hist.regrown
\* 5. No chunk of a deleted file comes back.
NoChunkOfDeletedInode == ~hist.freed
\* 6. No bytes of another file are ever stored in this one.
NoStrangeBytes == ~hist.junk
\* 7. An append the kernel sends again is in the file once.
AppendOnce == ~hist.twice
\* 8. No commit takes back a size another node's write reached.
NoSizeLowered == ~hist.shrunk
================================================================================
