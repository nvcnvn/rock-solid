----------------------------- MODULE appendpage -----------------------------
\* The page and the size a node's kernel holds of a file that two nodes write in turn under its lock
\* (docs/design/lock-page-drop.md, "The size"). The file is a few records in one page. Here the lock's holder h appends with
\* O_APPEND, reads, and rewrites record 1 through a shared mapping, which the kernel writes back whole, up to its size. The
\* other node appends and truncates while it has the lock. A process o of this node reads, looks the file up and writes under no lock.
\* A grant, g, has the kernel drop the page and the attributes, then has it ask for the attributes until the size it holds is the one
\* answered, and only then is the lock h's. Where nobody can ask the kernel, it raises the size instead.
\* The kernel's steps are fs/fuse's: an attribute answer is discarded once the attribute version moved since its request, or while a
\* write past the size runs (fuse_change_attributes_i); a taken one stores its size and mtime, then, if the size moved, zeroes the page
\* past it, then drops the page, each a step; a short READ cuts the size unless the version moved (fuse_short_read). A write is in the page
\* before its WRITE is sent (fuse_fill_write_pages), so the zeroing of an answer stored earlier goes into the WRITE.
\* So the daemon answers o only while no grant runs. An answer it gives after one is discarded, as g's own moved the version since the
\* request, or has the size the kernel holds and zeroes nothing. One o took before the grant is out of the daemon's reach: GrantCompare has its
\* thread zero the page before the grant ends, which the kernel does not promise (neg-sleeps).
\* The daemon holds o's requests for 10 s from the drop's start, and for 10 s more once the kernel is asked or the size raised. One it lets go
\* then, beside a drop that takes longer, is as in neg-not-held: a stated limit, in no configuration that passes.
\* Folded: a page read in by o while h's write fills it (docs/design/fill-window.md), and what o's write puts in the file. A daemon or a holder process that dies in a grant starts it over; the request it left in the kernel is one
\* of o's. h writes back its mapped page before it lets go, as limits.md asks. The configurations of the rule leave out a SETATTR's answer,
\* which the kernel takes unchecked, however late: neg-setattr-late shows what it does (lock-page-drop.md, "What it leaves open").
EXTENDS Naturals, Sequences

CONSTANTS
    MaxAppends,  \* h's
    MaxOther,    \* the other node's changes
    Cuts,        \* which may be truncates
    MaxMapped,   \* h's writes through the mapping
    MaxWrites,   \* o's writes
    MaxRestarts, \* grants started over or given up
    Asks,        \* the grant has the kernel ask for the attributes
    Stored,      \* the daemon answers with the stored attributes, not those it knew
    Repeats,     \* the grant asks again while the kernel's size is not the one answered
    Raises,      \* where it can't ask, it raises the size by a store of the last record, if that is past the size the daemon knew before
    Real,        \* the record stored is the one in the file, not zeros
    Asking,      \* o asks for attributes
    Holds,       \* the daemon answers o's requests only once the grant ended
    Sleeps,      \* o's thread, having stored a size before the grant, can cut the page after it
    MaxSetattrs  \* o's calls whose answer the kernel takes unchecked

Procs == {"h", "o", "g"}
Cells == 1..(2 + MaxAppends + MaxOther)
Sizes == {0} \cup Cells

VARIABLES
    disk, mt,    \* the stored records, and a count that stands for the mtime
    truth,       \* the records as the lock's holders left them
    lock,        \* whose the lock is: "h", "away", or "grant" while it comes back
    known,       \* the size the daemon last saw
    ks, kmt,     \* the size and the mtime the kernel holds
    fresh,       \* it trusts them
    pg,          \* the cached page: up to date, written through the mapping, its records, and whether h's append under way is in it
    w,           \* the record h's WRITE will carry
    at,          \* each process's step
    ok,          \* the attribute version has not moved since each process's request went out
    ans,         \* the answer on its way to each process
    pos,         \* where the kernel put h's append
    writing,     \* o's write runs
    left,        \* what each bound has left
    bad          \* h read other than the records

vars == <<disk, mt, truth, lock, known, ks, kmt, fresh, pg, w, at, ok, ans, pos, writing, left, bad>>

Cell(s, i) == IF i <= Len(s) THEN s[i] ELSE 0
Page(s) == [up |-> TRUE, dirty |-> FALSE, w |-> FALSE, d |-> [i \in Cells |-> Cell(s, i)]]
NoPage == [up |-> FALSE, dirty |-> FALSE, w |-> FALSE, d |-> [i \in Cells |-> 0]]
NoAns == [s |-> 0, m |-> 0]
Bumped == [p \in Procs |-> FALSE]
Used(b) == [left EXCEPT ![b] = @ - 1]
\* A record no other shares.
New == 10 * mt + left.mapped

TypeOK ==
    /\ ks \in Sizes /\ kmt \in 0..mt /\ fresh \in BOOLEAN /\ known \in Sizes /\ Len(disk) \in Sizes
    /\ lock \in {"h", "away", "grant"} /\ writing \in BOOLEAN
    /\ at["h"] \in {"idle", "asked", "answered", "cuts", "drops", "read", "reading", "faulting", "write", "stored"}
    /\ at["o"] \in {"idle", "asked", "answered", "cuts", "drops", "read", "reading", "looks", "found", "lookcuts", "lookdrops", "sets"}
    /\ at["g"] \in {"idle", "stale", "ask", "asked", "answered", "cuts", "drops", "compare", "raise", "raised"}
    /\ (lock = "grant") = (at["g"] # "idle")

Init ==
    /\ disk = <<1, 2>> /\ truth = disk /\ mt = 1 /\ lock = "away" /\ known = 2
    /\ ks = 2 /\ kmt = 1 /\ fresh = TRUE /\ pg = Page(disk)
    /\ at = [p \in Procs |-> "idle"] /\ ok = Bumped /\ ans = [p \in Procs |-> NoAns] /\ pos = 0 /\ w = 0 /\ writing = FALSE
    /\ left = [appends |-> MaxAppends, other |-> MaxOther, mapped |-> MaxMapped, writes |-> MaxWrites, restarts |-> MaxRestarts,
               setattrs |-> MaxSetattrs]
    /\ bad = FALSE

\* The kernel writes the page back up to its size: for msync, or before it drops the page.
Flushed(s) == [i \in 1..(IF ks > Len(s) THEN ks ELSE Len(s)) |-> IF i <= ks THEN pg.d[i] ELSE s[i]]

\* The other node, with the lock: it appends a record, or truncates the file.
Other ==
    /\ lock = "away" /\ left.other > 0 /\ left' = Used("other")
    /\ \/ disk' = Append(disk, New)
       \/ Cuts /\ \E n \in 0..(Len(disk) - 1) : disk' = SubSeq(disk, 1, n)
    /\ truth' = disk' /\ mt' = mt + 1
    /\ UNCHANGED <<lock, known, ks, kmt, fresh, pg, at, ok, ans, pos, writing, w, bad>>

Release ==
    /\ lock = "h" /\ at["h"] = "idle" /\ ~pg.dirty /\ lock' = "away"
    /\ UNCHANGED <<disk, mt, truth, known, ks, kmt, fresh, pg, at, ok, ans, pos, writing, w, left, bad>>

\* The session has the key. A daemon that restarted knows no size, and so raises to any. FUSE_NOTIFY_INVAL_INODE moves the version, then waits for the page if it is locked.
Grant ==
    /\ \/ lock = "away" /\ UNCHANGED left
       \/ lock = "grant" /\ at["g"] # "stale" /\ left.restarts > 0 /\ left' = Used("restarts")
    /\ lock' = "grant" /\ at' = [at EXCEPT !["g"] = "stale"] /\ ans' = [ans EXCEPT !["g"] = [s |-> IF Raises /\ lock = "grant" THEN 0 ELSE known, m |-> 0]]
    /\ fresh' = FALSE /\ ok' = Bumped
    /\ UNCHANGED <<disk, mt, truth, known, ks, kmt, pg, pos, writing, w, bad>>

GrantDrop ==
    /\ at["g"] \in {"stale", "raised"} /\ \A p \in Procs : at[p] # "reading"
    /\ LET next == IF at["g"] = "raised" THEN "idle" ELSE IF Asks THEN "ask" ELSE IF Raises THEN "raise" ELSE "idle"
       IN at' = [at EXCEPT !["g"] = next] /\ lock' = IF next = "idle" THEN "h" ELSE "grant"
    /\ IF pg.dirty THEN disk' = Flushed(disk) /\ known' = Len(disk') /\ mt' = mt + 1 ELSE UNCHANGED <<disk, known, mt>>
    /\ pg' = NoPage
    /\ UNCHANGED <<truth, ks, kmt, fresh, ok, ans, pos, writing, w, left, bad>>

\* FUSE_NOTIFY_STORE of the last record raises the size, and puts the record in the page if the kernel has read that in.
GrantRaise ==
    /\ at["g"] = "raise" /\ at["o"] # "reading"
    /\ LET n == Len(disk)
       IN IF n > ans["g"].s
          THEN /\ ks' = (IF n > ks THEN n ELSE ks) /\ ok' = Bumped /\ at' = [at EXCEPT !["g"] = "raised"] /\ UNCHANGED lock
               /\ pg' = IF pg.up THEN [pg EXCEPT !.d[n] = IF Real THEN disk[n] ELSE 0] ELSE pg
          ELSE at' = [at EXCEPT !["g"] = "idle"] /\ lock' = "h" /\ UNCHANGED <<ks, ok, pg>>
    /\ known' = Len(disk) /\ fresh' = FALSE
    /\ UNCHANGED <<disk, mt, truth, kmt, ans, pos, writing, w, left, bad>>

\* o, without the lock, rewrites record 1 through a mapping, in the page it read in since the first drop.
OtherMaps ==
    /\ at["g"] \in {"raise", "raised"} /\ at["o"] = "idle" /\ left.mapped > 0 /\ left' = Used("mapped") /\ ks > 0 /\ truth # <<>>
    /\ pg' = [(IF pg.up THEN pg ELSE Page(disk)) EXCEPT !.dirty = TRUE, !.d[1] = New] /\ truth' = [truth EXCEPT ![1] = New]
    /\ UNCHANGED <<disk, mt, lock, known, ks, kmt, fresh, at, ok, ans, pos, writing, w, bad>>

GrantAsk ==
    /\ at["g"] = "ask" /\ at' = [at EXCEPT !["g"] = "asked"] /\ ok' = [ok EXCEPT !["g"] = TRUE]
    /\ UNCHANGED <<disk, mt, truth, lock, known, ks, kmt, fresh, pg, ans, pos, writing, w, left, bad>>

GrantCompare ==
    /\ at["g"] = "compare" /\ (Sleeps \/ at["o"] \notin {"cuts", "lookcuts"})
    /\ IF Repeats /\ ks # ans["g"].s
       THEN at' = [at EXCEPT !["g"] = "ask"] /\ UNCHANGED lock
       ELSE at' = [at EXCEPT !["g"] = "idle"] /\ lock' = "h"
    /\ ans' = [ans EXCEPT !["g"] = NoAns]
    /\ UNCHANGED <<disk, mt, truth, known, ks, kmt, fresh, pg, ok, pos, writing, w, left, bad>>

\* The kernel took no answer for too long: the lock fails.
GiveUp ==
    /\ at["g"] = "ask" /\ left.restarts > 0 /\ left' = Used("restarts")
    /\ at' = [at EXCEPT !["g"] = "idle"] /\ lock' = "away"
    /\ UNCHANGED <<disk, mt, truth, known, ks, kmt, fresh, pg, ok, ans, pos, writing, w, bad>>

\* h appends at the kernel's size. A page not up to date stays so, locked until the answer.
Append1 ==
    /\ lock = "h" /\ at["h"] = "idle" /\ left.appends > 0 /\ left' = Used("appends") /\ at["o"] # "reading"
    /\ ks + 1 \in Cells
    /\ pos' = ks + 1
    /\ pg' = IF pg.up THEN [pg EXCEPT !.d[ks + 1] = New, !.w = TRUE] ELSE pg
    /\ w' = New /\ truth' = Append(truth, New)
    /\ at' = [at EXCEPT !["h"] = "write"]
    /\ UNCHANGED <<disk, mt, lock, known, ks, kmt, fresh, ok, ans, writing, bad>>

\* The daemon places it at the stored end.
Store ==
    /\ at["h"] = "write" /\ at' = [at EXCEPT !["h"] = "stored"]
    /\ disk' = Append(disk, w) /\ pg' = [pg EXCEPT !.w = FALSE] /\ known' = Len(disk') /\ mt' = mt + 1
    /\ UNCHANGED <<truth, lock, ks, kmt, fresh, ok, ans, pos, writing, w, left, bad>>

Written ==
    /\ at["h"] = "stored" /\ at' = [at EXCEPT !["h"] = "idle"]
    /\ ks' = IF pos > ks THEN pos ELSE ks
    /\ fresh' = FALSE /\ ok' = Bumped
    /\ UNCHANGED <<disk, mt, truth, lock, known, kmt, pg, ans, pos, writing, w, left, bad>>

\* h touches the mapping, which asks for no attributes.
Fault ==
    /\ lock = "h" /\ at["h"] = "idle" /\ left.mapped > 0 /\ ~pg.up /\ ks > 0 /\ at["o"] # "reading"
    /\ at' = [at EXCEPT !["h"] = "faulting"] /\ ok' = [ok EXCEPT !["h"] = TRUE]
    /\ UNCHANGED <<disk, mt, truth, lock, known, ks, kmt, fresh, pg, ans, pos, writing, w, left, bad>>

MapWrite ==
    /\ lock = "h" /\ at["h"] = "idle" /\ left.mapped > 0 /\ left' = Used("mapped") /\ pg.up /\ ks > 0 /\ truth # <<>>
    /\ pg' = [pg EXCEPT !.dirty = TRUE, !.d[1] = New] /\ truth' = [truth EXCEPT ![1] = New]
    /\ UNCHANGED <<disk, mt, lock, known, ks, kmt, fresh, at, ok, ans, pos, writing, w, bad>>

Msync ==
    /\ pg.dirty /\ at["h"] = "idle"
    /\ disk' = Flushed(disk) /\ known' = Len(disk') /\ mt' = mt + 1 /\ pg' = [pg EXCEPT !.dirty = FALSE] /\ fresh' = FALSE
    /\ UNCHANGED <<truth, lock, ks, kmt, at, ok, ans, pos, writing, w, left, bad>>

\* o writes the file elsewhere than in the page.
Write ==
    /\ \/ ~writing /\ left.writes > 0 /\ left' = Used("writes") /\ UNCHANGED <<ok, fresh>>
       \/ writing /\ ok' = Bumped /\ fresh' = FALSE /\ UNCHANGED left
    /\ writing' = ~writing
    /\ UNCHANGED <<disk, mt, truth, lock, known, ks, kmt, pg, at, ans, pos, w, bad>>

Ask(p) ==
    /\ at[p] = "idle" /\ (p = "h" => lock = "h") /\ (p = "o" => Asking)
    /\ at' = [at EXCEPT ![p] = IF fresh THEN "read" ELSE "asked"] /\ ok' = [ok EXCEPT ![p] = TRUE]
    /\ UNCHANGED <<disk, mt, truth, lock, known, ks, kmt, fresh, pg, ans, pos, writing, w, left, bad>>

\* An open by path or a stat's LOOKUP brings attributes too.
Look ==
    /\ Asking /\ at["o"] = "idle" /\ at' = [at EXCEPT !["o"] = "looks"] /\ ok' = [ok EXCEPT !["o"] = TRUE]
    /\ UNCHANGED <<disk, mt, truth, lock, known, ks, kmt, fresh, pg, ans, pos, writing, w, left, bad>>

\* A chmod, chown, truncate to the same size or link: the kernel takes its answer whenever the caller's thread wakes, whatever came since.
Setattr ==
    /\ \/ at["o"] = "idle" /\ left.setattrs > 0 /\ left' = Used("setattrs") /\ at' = [at EXCEPT !["o"] = "sets"]
          /\ ans' = [ans EXCEPT !["o"] = [s |-> Len(disk), m |-> mt]] /\ UNCHANGED <<ks, kmt, fresh, ok>>
       \/ at["o"] = "sets" /\ UNCHANGED left /\ at' = [at EXCEPT !["o"] = IF ks = ans["o"].s THEN "idle" ELSE "lookdrops"]
          /\ ks' = ans["o"].s /\ kmt' = ans["o"].m /\ fresh' = TRUE /\ ok' = Bumped /\ ans' = [ans EXCEPT !["o"] = NoAns]
    /\ UNCHANGED <<disk, mt, truth, lock, known, pg, pos, writing, w, bad>>

Serve(p) ==
    /\ at[p] \in {"asked", "looks"} /\ (Holds /\ p = "o" => at["g"] = "idle") /\ at' = [at EXCEPT ![p] = IF @ = "asked" THEN "answered" ELSE "found"]
    /\ ans' = [ans EXCEPT ![p] = [s |-> IF Stored \/ p # "g" THEN Len(disk) ELSE known, m |-> mt]]
    /\ known' = IF Stored \/ p # "g" THEN Len(disk) ELSE known
    /\ UNCHANGED <<disk, mt, truth, lock, ks, kmt, fresh, pg, ok, pos, writing, w, left, bad>>

\* The step of p once it took or lost its answer, and once it dropped the page.
After(p) == CASE p = "g" -> "compare" [] at[p] \in {"answered", "cuts", "drops"} -> "read" [] OTHER -> "idle"

Take(p) ==
    /\ at[p] \in {"answered", "found"}
    /\ IF ok[p] /\ ~writing /\ at["h"] \notin {"write", "stored"}
       THEN /\ ks' = ans[p].s /\ kmt' = ans[p].m /\ fresh' = TRUE /\ ok' = Bumped
            /\ at' = [at EXCEPT ![p] = IF ks # ans[p].s THEN IF @ = "answered" THEN "cuts" ELSE "lookcuts"
                                       ELSE IF kmt = ans[p].m THEN After(p) ELSE IF @ = "answered" THEN "drops" ELSE "lookdrops"]
       ELSE at' = [at EXCEPT ![p] = After(p)] /\ UNCHANGED <<ks, kmt, fresh, ok>>
    /\ ans' = IF p = "g" \/ at'[p] \in {"cuts", "lookcuts"} THEN ans ELSE [ans EXCEPT ![p] = NoAns]
    /\ UNCHANGED <<disk, mt, truth, lock, known, pg, pos, writing, w, left, bad>>

\* truncate_pagecache zeroes the page past the size p took. It waits for a locked page, but an append into a page up to date has let go of
\* it before its WRITE is sent (fuse_fill_write_pages). A size of 0 takes the page away as it is.
Cut(p) ==
    /\ at[p] \in {"cuts", "lookcuts"} /\ \A q \in Procs : at[q] \notin {"reading", "faulting"}
    /\ at["h"] \in {"write", "stored"} => pg.up
    /\ LET s == ans[p].s
       IN /\ pg' = IF s = 0 THEN NoPage ELSE IF pg.up THEN [pg EXCEPT !.d = [i \in Cells |-> IF i > s THEN 0 ELSE pg.d[i]]] ELSE pg
          /\ w' = IF pg.w /\ s > 0 /\ pos > s THEN 0 ELSE w
    /\ at' = [at EXCEPT ![p] = IF @ = "cuts" THEN "drops" ELSE "lookdrops"] /\ ans' = IF p = "g" THEN ans ELSE [ans EXCEPT ![p] = NoAns]
    /\ UNCHANGED <<disk, mt, truth, lock, known, ks, kmt, fresh, ok, pos, writing, left, bad>>

Drop(p) ==
    /\ at[p] \in {"drops", "lookdrops"} /\ \A q \in Procs : at[q] \notin {"reading", "faulting"}
    /\ IF pg.dirty THEN disk' = Flushed(disk) /\ known' = Len(disk') /\ mt' = mt + 1 ELSE UNCHANGED <<disk, known, mt>>
    /\ pg' = NoPage /\ at' = [at EXCEPT ![p] = After(p)]
    /\ UNCHANGED <<truth, lock, ks, kmt, fresh, ok, ans, pos, writing, w, left, bad>>

\* What a process that read page q at size n got wrong: h alone is promised anything.
Wrong(p, q, n) == (p = "h") /\ (n # Len(truth) \/ \E i \in 1..n : q.d[i] # Cell(truth, i))

Read(p) ==
    /\ at[p] = "read" /\ \A q \in Procs : at[q] \notin {"reading", "faulting"}
    /\ IF pg.up
       THEN at' = [at EXCEPT ![p] = "idle"] /\ bad' = (bad \/ Wrong(p, pg, ks)) /\ UNCHANGED ok
       ELSE /\ p = "o" => at["h"] \notin {"write", "stored"}   \* The page is the write's, locked.
            /\ at' = [at EXCEPT ![p] = "reading"] /\ ok' = [ok EXCEPT ![p] = TRUE] /\ UNCHANGED bad
    /\ UNCHANGED <<disk, mt, truth, lock, known, ks, kmt, fresh, pg, ans, pos, writing, w, left>>

ReadAnswered(p) ==
    /\ at[p] \in {"reading", "faulting"}
    /\ LET cut == ok[p] /\ Len(disk) < ks
           n == IF cut THEN Len(disk) ELSE ks
       IN /\ ks' = n /\ ok' = IF cut THEN Bumped ELSE ok
          /\ bad' = (bad \/ (at[p] = "reading" /\ Wrong(p, Page(disk), n)))
    /\ pg' = Page(disk) /\ at' = [at EXCEPT ![p] = "idle"]
    /\ UNCHANGED <<disk, mt, truth, lock, known, kmt, fresh, ans, pos, writing, w, left>>

Next ==
    \/ Other \/ Release \/ Grant \/ GrantDrop \/ GrantAsk \/ GrantCompare \/ GiveUp \/ GrantRaise \/ OtherMaps \/ Setattr
    \/ Append1 \/ Store \/ Written \/ Fault \/ MapWrite \/ Msync \/ Write \/ Look
    \/ \E p \in Procs : Serve(p) \/ Take(p) \/ Cut(p) \/ Drop(p)
    \/ \E p \in {"h", "o"} : Ask(p) \/ Read(p) \/ ReadAnswered(p)

Spec == Init /\ [][Next]_vars

\* A read under the lock returns the records, each in its place, and all of them.
ReadsAreWhole == ~bad

\* Each record a holder left is stored in its place, but for the append under way and the mapped one not yet written back.
RecordsAreStored ==
    LET n == IF at["h"] = "write" THEN Len(truth) - 1 ELSE Len(truth)
    IN Len(disk) = n /\ \A i \in 1..n : disk[i] = truth[i] \/ (i = 1 /\ pg.dirty /\ pg.d[1] = truth[1])
=============================================================================
