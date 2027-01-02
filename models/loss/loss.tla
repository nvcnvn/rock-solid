--------------------------------- MODULE loss ---------------------------------
\* What an fsync, a read and a size promise after a node's daemon lost acknowledged writes of a
\* file (docs/design/lost-writes.md). A database runs on node "a" as two processes, each with a
\* handle of its own on the file, and works as PostgreSQL does: a process reads a page, or the size
\* to add a page at the end, changes it, logs the whole page as it now is, and writes it back. An
\* fsync that fails has the database stop, and recover by writing the logged pages. Node "b" mounts
\* the same file and has lost nothing: every rule here is one of the node that lost, so b's reads and
\* fsyncs go on, and what a program on b may build on is a rule of its own (OneNode).
\*
\* A page is the set of the changes it holds, so a page built on bytes from before a lost write
\* lacks that write's number, and so does the log from then on: recovery cannot bring it back.
\*
\* Taken as given or as one step, and why that is safe:
\* - The kernel's page cache. It serves a page it still holds without the daemon: the acknowledged
\*   bytes, never older ones, so those reads are never wrong. The model has the reads that reach the
\*   daemon. The same holds for a size the kernel still trusts.
\* - One process of the database changes a page or the size at a time (Step's guard), as its buffer
\*   and extension locks have it.
\* - A flush and its commit of the size are one step. A crash between them loses the size alone,
\*   which is Crash after a write past the end.
\* - A lost flush for want of space (Refused) is a crash that spares the daemon: what follows is the
\*   same, the size too, which stays past the committed one only for other writes that landed.
\* - Nothing cuts the file to no bytes or removes it. Either ends the loss, as nothing lost is in the file then:
\*   the removal of the last name only once no handle is open on it and no open is under way, and a cut only if it
\*   can't be the kernel's own after a failed direct write, whose size says nothing of the lost bytes.
\* - A handle is one process's, so its close ends it. A copy of it in a forked child may close first: that error
\*   is no report either, and the handle still fails its next fsync, its reads and its size.

EXTENDS Naturals, FiniteSets

CONSTANTS
    Procs,          \* the database's processes on node "a", each with one handle at a time
    MaxWrites, MaxLosses, MaxOpens

CONSTANTS
    LateHandleTold, \* A: a handle opened after a loss fails its fsync until an fsync reported the loss
    ReadsFail,      \* B: every read of the file on the node fails until an fsync reported the loss
    SizeFails,      \* so does every request for its size through a handle, as lseek's; a size asked
                    \* for by path, as stat's, is served, or nobody could open the file to sync it
    CloseNotTold,   \* an error a close returns does not count as the report
    WriteNotTold,   \* nor does a later write of the file end the loss
    LossKept,       \* a loss nobody was told of outlives the next daemon's crash
    UntoldReadsFail, \* a handle that was open before an fsync through another one reported the loss fails its
    UntoldSizeFails, \* reads, and its size, until its own fsync has
    OpensWhileStopping, \* (with StopsAtOnce FALSE) a process of the database still opens the file after that fsync
    StopsAtOnce,    \* the database stops in the step in which its fsync fails (FALSE: its
                    \* other process goes on for a while)
    OneNode,        \* no program on node "b" takes the file over from one on "a" by a lock, whose
                    \* release commits what a's daemon knows of
    HoldUntilIdle   \* (with StopsAtOnce FALSE) reads and sizes fail until no handle is open

Pages == {0, 1}     \* page 0 is there from the start, page 1 is past the end
None == [k |-> "none", p |-> 0, base |-> {}]

VARIABLES
    store, size,    \* the stored pages and the committed size
    buf, bsize,     \* the daemon's buffered pages, {0} for none, and the size it acknowledged
    lost,           \* the daemon knows of a loss no fsync reported
    mark,           \* per process, its handle was open at a loss and was not told
    owes,           \* per process, its handle's next fsync fails though it was opened after the loss
    open,           \* the processes with the file open
    has,            \* per process, what it read and has yet to write back
    dying,          \* an fsync failed and the database has not stopped yet, and who exited
    acked,          \* per page, the changes acknowledged
    log,            \* per page, the last image logged
    untold,         \* history: a loss happened and no fsync has failed since
    hist, budget
vars == <<store, size, buf, bsize, lost, mark, owes, open, has, dying, acked, log, untold, hist, budget>>

NoBuf == [p \in Pages |-> {0}]
Off == [p \in Procs |-> FALSE]
Init ==
    /\ store = [p \in Pages |-> {}] /\ size = 1
    /\ buf = NoBuf /\ bsize = 1
    /\ lost = FALSE /\ mark = Off /\ owes = Off
    /\ open = {} /\ has = [q \in Procs |-> None]
    /\ dying = [on |-> FALSE, gone |-> {}]
    /\ acked = [p \in Pages |-> {}] /\ log = [p \in Pages |-> {}]
    /\ untold = FALSE
    /\ hist = [okAfterLoss |-> FALSE, staleRead |-> FALSE, staleSize |-> FALSE]
    /\ budget = [w |-> MaxWrites, l |-> MaxLosses, o |-> MaxOpens]

Shown(p) == IF buf[p] = {0} THEN store[p] ELSE buf[p]
Unsaved == buf # NoBuf \/ bsize > size
Alive(q) == q \notin dying.gone
Fails(q) == mark[q] \/ owes[q]

Open(q) ==
    /\ Alive(q) /\ q \notin open /\ budget.o > 0 /\ (dying.on => OpensWhileStopping)
    /\ open' = open \cup {q}
    /\ owes' = [owes EXCEPT ![q] = lost /\ LateHandleTold]
    /\ mark' = [mark EXCEPT ![q] = FALSE]
    /\ budget' = [budget EXCEPT !.o = @ - 1]
    /\ UNCHANGED <<store, size, buf, bsize, lost, has, dying, acked, log, untold, hist>>

NoneBusy == \A q \in Procs : has[q] = None
\* The daemon answers a read of page p. The page must hold every change acknowledged, unless an
\* fsync told of the loss.
ReadPage(q, p) ==
    /\ Alive(q) /\ q \in open /\ NoneBusy /\ p < bsize
    /\ ~(ReadsFail /\ (lost \/ (UntoldReadsFail /\ Fails(q))))
    /\ has' = [has EXCEPT ![q] = [k |-> "page", p |-> p, base |-> Shown(p)]]
    /\ hist' = [hist EXCEPT !.staleRead = @ \/ (untold /\ ~(acked[p] \subseteq Shown(p)))]
    /\ UNCHANGED <<store, size, buf, bsize, lost, mark, owes, open, dying, acked, log, untold, budget>>
\* It asks for the size to add a page at the end.
ReadSize(q) ==
    /\ Alive(q) /\ q \in open /\ NoneBusy /\ bsize \in Pages
    /\ ~(SizeFails /\ (lost \/ (UntoldSizeFails /\ Fails(q))))
    /\ has' = [has EXCEPT ![q] = [k |-> "size", p |-> bsize, base |-> {}]]
    /\ hist' = [hist EXCEPT !.staleSize = @ \/ (untold /\ acked[bsize] # {})]
    /\ UNCHANGED <<store, size, buf, bsize, lost, mark, owes, open, dying, acked, log, untold, budget>>
\* The change: logged as the whole page, then written and acknowledged from the buffer.
WriteBack(q) ==
    LET h == has[q]
        id == MaxWrites - budget.w + 1
        img == h.base \cup {id}
    IN /\ Alive(q) /\ h # None /\ budget.w > 0 /\ q \in open
       /\ budget' = [budget EXCEPT !.w = @ - 1]
       /\ log' = [log EXCEPT ![h.p] = img]
       /\ buf' = [buf EXCEPT ![h.p] = img]
       /\ bsize' = IF h.p >= bsize THEN h.p + 1 ELSE bsize
       /\ acked' = [acked EXCEPT ![h.p] = @ \cup {id}]
       /\ has' = [has EXCEPT ![q] = None]
       /\ lost' = (lost /\ WriteNotTold)
       /\ UNCHANGED <<store, size, mark, owes, open, dying, untold, hist>>

Saved == /\ store' = [p \in Pages |-> Shown(p)] /\ size' = bsize
         /\ buf' = NoBuf /\ UNCHANGED bsize
Flush == /\ Unsaved /\ Saved
         /\ UNCHANGED <<lost, mark, owes, open, has, dying, acked, log, untold, hist, budget>>

\* The daemon dies with writes unsaved, or a disk refuses them, and it or its successor knows that
\* the file lost some, for every handle open now.
Loses ==
    /\ Unsaved /\ budget.l > 0
    /\ budget' = [budget EXCEPT !.l = @ - 1]
    /\ buf' = NoBuf /\ bsize' = size
    /\ lost' = TRUE /\ untold' = TRUE
    /\ mark' = [q \in Procs |-> mark[q] \/ q \in open]
    /\ UNCHANGED <<store, size, owes, open, has, dying, acked, log, hist>>
\* A crash with nothing unsaved: the successor knows of an earlier loss only if the state kept it.
Crash ==
    /\ ~Unsaved /\ lost /\ budget.l > 0
    /\ budget' = [budget EXCEPT !.l = @ - 1]
    /\ lost' = LossKept
    /\ owes' = IF LossKept THEN owes ELSE Off
    /\ UNCHANGED <<store, size, buf, bsize, mark, open, has, dying, acked, log, untold, hist>>

\* The database recovers: it writes each logged page, whatever the file holds.
Recovered ==
    /\ buf' = [p \in Pages |-> IF log[p] = {} THEN {0} ELSE log[p]]
    /\ bsize' = IF log[1] # {} THEN 2 ELSE bsize
    /\ open' = {} /\ has' = [q \in Procs |-> None]
    /\ mark' = Off /\ owes' = Off
    /\ dying' = [on |-> FALSE, gone |-> {}]
FsyncOk(q) ==
    /\ Alive(q) /\ q \in open /\ ~Fails(q)
    /\ Saved
    /\ hist' = [hist EXCEPT !.okAfterLoss = @ \/ untold]
    /\ UNCHANGED <<lost, mark, owes, open, has, dying, acked, log, untold, budget>>
FsyncFails(q) ==
    /\ Alive(q) /\ q \in open /\ Fails(q)
    /\ untold' = FALSE
    /\ IF StopsAtOnce
       THEN Recovered /\ lost' = FALSE /\ UNCHANGED <<store, size>>
       ELSE /\ Saved
            /\ lost' = HoldUntilIdle
            /\ mark' = [mark EXCEPT ![q] = FALSE] /\ owes' = [owes EXCEPT ![q] = FALSE]
            /\ dying' = [on |-> TRUE, gone |-> dying.gone \cup {q}]
            /\ open' = open \ {q} /\ has' = [has EXCEPT ![q] = None]
    /\ UNCHANGED <<acked, log, hist, budget>>
\* (StopsAtOnce FALSE) the database's other processes exit, and the last one's exit lets it recover. A
\* later loss that no fsync reported stays the daemon's to tell.
Exit(q) ==
    /\ dying.on /\ Alive(q)
    /\ IF dying.gone \cup {q} = Procs
       THEN Recovered /\ lost' = (lost /\ untold) /\ UNCHANGED <<store, size, untold>>
       ELSE /\ dying' = [dying EXCEPT !.gone = @ \cup {q}]
            /\ open' = open \ {q} /\ has' = [has EXCEPT ![q] = None]
            /\ UNCHANGED <<store, size, buf, bsize, lost, mark, owes, untold>>
    /\ UNCHANGED <<acked, log, hist, budget>>
\* (HoldUntilIdle) once told, the loss ends when nobody has the file open.
Idle ==
    /\ HoldUntilIdle /\ dying.on /\ lost /\ open = {}
    /\ lost' = FALSE
    /\ UNCHANGED <<store, size, buf, bsize, mark, owes, open, has, dying, acked, log, untold, hist, budget>>
\* A close flushes, and its error, which programs ignore, leaves the loss for the next fsync.
Close(q) ==
    /\ Alive(q) /\ q \in open /\ has[q] = None
    /\ Saved
    /\ open' = open \ {q}
    /\ lost' = (lost /\ (CloseNotTold \/ ~mark[q]))
    /\ mark' = [mark EXCEPT ![q] = FALSE] /\ owes' = [owes EXCEPT ![q] = FALSE]
    /\ UNCHANGED <<has, dying, acked, log, untold, hist, budget>>

\* A process on node b took the file's lock after one on a let go of it, which commits all that a's
\* daemon holds. It reads a page from the store, changes it, and stores it, with a log of its own that
\* the database's stands for. Its daemon knows nothing of a's loss.
OtherNodeBuilds(p) ==
    LET id == MaxWrites - budget.w + 1
        img == store[p] \cup {id}
    IN /\ ~OneNode /\ ~Unsaved /\ NoneBusy /\ p < size /\ budget.w > 0
       /\ budget' = [budget EXCEPT !.w = @ - 1]
       /\ store' = [store EXCEPT ![p] = img] /\ log' = [log EXCEPT ![p] = img]
       /\ acked' = [acked EXCEPT ![p] = @ \cup {id}]
       /\ UNCHANGED <<size, buf, bsize, lost, mark, owes, open, has, dying, untold, hist>>

Next == \/ \E q \in Procs : \/ Open(q) \/ ReadSize(q) \/ WriteBack(q) \/ FsyncOk(q) \/ FsyncFails(q)
                            \/ Exit(q) \/ Close(q) \/ \E p \in Pages : ReadPage(q, p)
        \/ Flush \/ Loses \/ Crash \/ Idle \/ \E p \in Pages : OtherNodeBuilds(p)
Spec == Init /\ [][Next]_vars

TypeOK == /\ size \in 1 .. 2 /\ bsize \in 1 .. 2 /\ open \subseteq Procs
          /\ \A p \in Pages : store[p] \subseteq 1 .. MaxWrites

\* 1. An fsync that answers ok never follows a loss nobody was told of.
FsyncHonest == ~hist.okAfterLoss
\* 2. No read returns bytes from before a lost write before somebody was told,
NoStaleRead == ~hist.staleRead
\* and no size.
NoStaleSize == ~hist.staleSize
\* 3. No change is built on a page or a size a lost write is missing from: the log holds every change
\* acknowledged, so that recovery brings each one back.
NeverBuiltOnLoss == \A p \in Pages : acked[p] \subseteq log[p]
===============================================================================
