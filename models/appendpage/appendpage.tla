----------------------------- MODULE appendpage -----------------------------
\* A node's page cache after an O_APPEND write under the file's lock that the daemon placed elsewhere than the kernel did
\* (docs/design/lock-page-drop.md, "An append the daemon moved"). The file is a few records in one page. The lock's grant has
\* dropped the kernel's page and attributes and left it its old size, short of the stored one or past it. The holder h
\* appends and reads; o reads and looks the file up under no lock. The kernel's steps are fs/fuse's: an answer is discarded
\* once the attribute version moved (fuse_change_attributes_i), a taken one drops the page after the size and mtime are
\* stored, and a short READ cuts the size unless the version moved (fuse_short_read).
\* Folded: a write's fill and its WRITE's sending are one step, so the fill window (docs/design/fill-window.md) is not here.
\* Left out: other nodes, which the lock keeps away, and restarts.
EXTENDS Naturals, Sequences

CONSTANTS
    MaxAppends,
    Mends,       \* an attribute request after such an append has the page dropped first
    Raises,      \* the drop first gives the kernel the stored size, where its own is short of it
    Holds,       \* attribute requests wait for the drop
    Untimed      \* every other answer with attributes has no timeout until the drop is done

Procs == {"h", "o"}
Cells == 1..(3 + MaxAppends)

VARIABLES
    disk, mt,    \* the stored records, and a count that stands for the mtime
    ks, kmt,     \* the size and the mtime the kernel holds
    fresh,       \* it trusts them
    pg,          \* the cached page: up to date or not, and its records
    at,          \* each process's step
    ok,          \* the attribute version has not moved since each process's request went out
    ans,         \* the answer on its way to each process
    pos,         \* where the kernel put h's append
    moved,       \* an append was placed elsewhere since the last drop was asked for
    mend,        \* the drop's step
    to,          \* the size it gives the kernel
    bad          \* h read other than the stored records after an append of its own

vars == <<disk, mt, ks, kmt, fresh, pg, at, ok, ans, pos, moved, mend, to, bad>>

Cell(s, i) == IF i <= Len(s) THEN s[i] ELSE 0
Page(s) == [up |-> TRUE, d |-> [i \in Cells |-> Cell(s, i)]]
NoPage == [up |-> FALSE, d |-> [i \in Cells |-> 0]]
NoAns == [s |-> 0, m |-> 0, timed |-> FALSE]
Bumped == [p \in Procs |-> FALSE]
Appended == Len(disk) - 2

TypeOK ==
    /\ ks \in Cells /\ kmt \in 0..mt /\ fresh \in BOOLEAN
    /\ at["h"] \in {"idle", "asked", "answered", "drops", "read", "reading", "write", "stored"}
    /\ at["o"] \in {"idle", "asked", "answered", "drops", "read", "reading", "looks", "found", "lookdrops"}
    /\ mend \in {"none", "asked", "raised", "stale"} /\ to \in Cells \cup {0}

Init ==
    /\ disk = <<1, 2>> /\ mt = 1 /\ ks \in 1..3 /\ kmt = 0 /\ fresh = FALSE /\ pg = NoPage
    /\ at \in {[h |-> "idle", o |-> "idle"], [h |-> "idle", o |-> "read"]}
    /\ ok = Bumped /\ ans = [p \in Procs |-> NoAns] /\ pos = 0
    /\ moved = FALSE /\ mend = "none" /\ to = 0 /\ bad = FALSE

\* h appends at the kernel's size. A page not up to date stays so, locked until the answer.
Append1 ==
    /\ at["h"] = "idle" /\ Appended < MaxAppends /\ at["o"] # "reading"
    /\ pos' = ks + 1
    /\ pg' = IF pg.up THEN [pg EXCEPT !.d[ks + 1] = Len(disk) + 1] ELSE pg
    /\ at' = [at EXCEPT !["h"] = "write"]
    /\ UNCHANGED <<disk, mt, ks, kmt, fresh, ok, ans, moved, mend, to, bad>>

\* The daemon places it at the stored end.
Store ==
    /\ at["h"] = "write"
    /\ disk' = Append(disk, Len(disk) + 1) /\ mt' = mt + 1
    /\ moved' = (moved \/ pos # Len(disk) + 1)
    /\ at' = [at EXCEPT !["h"] = "stored"]
    /\ UNCHANGED <<ks, kmt, fresh, pg, ok, ans, pos, mend, to, bad>>

Written ==
    /\ at["h"] = "stored"
    /\ ks' = IF pos > ks THEN pos ELSE ks
    /\ fresh' = FALSE /\ ok' = Bumped
    /\ at' = [at EXCEPT !["h"] = "idle"]
    /\ UNCHANGED <<disk, mt, kmt, pg, ans, pos, moved, mend, to, bad>>

Ask(p) ==
    /\ at[p] = "idle"
    /\ at' = [at EXCEPT ![p] = IF fresh THEN "read" ELSE "asked"]
    /\ ok' = [ok EXCEPT ![p] = TRUE]
    /\ UNCHANGED <<disk, mt, ks, kmt, fresh, pg, ans, pos, moved, mend, to, bad>>

\* An open by path or a stat's LOOKUP brings attributes too.
Look ==
    /\ at["o"] = "idle"
    /\ at' = [at EXCEPT !["o"] = "looks"] /\ ok' = [ok EXCEPT !["o"] = TRUE]
    /\ UNCHANGED <<disk, mt, ks, kmt, fresh, pg, ans, pos, moved, mend, to, bad>>

Mending == Mends /\ (moved \/ mend # "none")
Answer(timed) == [s |-> Len(disk), m |-> mt, timed |-> timed]

Serve(p) ==
    /\ \/ at[p] = "asked" /\ ~(Holds /\ Mending) /\ at' = [at EXCEPT ![p] = "answered"]
       \/ at[p] = "looks" /\ at' = [at EXCEPT ![p] = "found"]
    /\ ans' = [ans EXCEPT ![p] = Answer(~(Untimed /\ Mending))]
    /\ UNCHANGED <<disk, mt, ks, kmt, fresh, pg, ok, pos, moved, mend, to, bad>>

MendAsk ==
    /\ Mends /\ moved /\ mend = "none" /\ \E p \in Procs : at[p] = "asked"
    /\ mend' = "asked" /\ moved' = FALSE /\ to' = Len(disk)
    /\ UNCHANGED <<disk, mt, ks, kmt, fresh, pg, at, ok, ans, pos, bad>>

\* FUSE_NOTIFY_STORE of the last byte moves the size, and the version with it, only where it ends past the size.
MendRaise ==
    /\ mend = "asked" /\ mend' = "raised"
    /\ IF Raises /\ to > ks THEN ks' = to /\ ok' = Bumped ELSE UNCHANGED <<ks, ok>>
    /\ UNCHANGED <<disk, mt, kmt, fresh, pg, at, ans, pos, moved, to, bad>>

\* FUSE_NOTIFY_INVAL_INODE moves the version, then waits for the page if it is locked.
MendStale ==
    /\ mend = "raised" /\ mend' = "stale" /\ fresh' = FALSE /\ ok' = Bumped
    /\ UNCHANGED <<disk, mt, ks, kmt, pg, at, ans, pos, moved, to, bad>>

MendDrop ==
    /\ mend = "stale" /\ \A p \in Procs : at[p] # "reading"
    /\ ~pg.up => at["h"] \notin {"write", "stored"}
    /\ mend' = "none" /\ to' = 0 /\ pg' = NoPage
    /\ UNCHANGED <<disk, mt, ks, kmt, fresh, at, ok, ans, pos, moved, bad>>

Take(p) ==
    /\ at[p] \in {"answered", "found"}
    /\ LET next == IF at[p] = "answered" THEN "read" ELSE "idle"
           drops == IF at[p] = "answered" THEN "drops" ELSE "lookdrops"
       IN IF ok[p]
          THEN /\ ks' = ans[p].s /\ kmt' = ans[p].m /\ fresh' = ans[p].timed /\ ok' = Bumped
               /\ at' = [at EXCEPT ![p] = IF ks # ans[p].s \/ kmt # ans[p].m THEN drops ELSE next]
          ELSE at' = [at EXCEPT ![p] = next] /\ UNCHANGED <<ks, kmt, fresh, ok>>
    /\ ans' = [ans EXCEPT ![p] = NoAns]
    /\ UNCHANGED <<disk, mt, pg, pos, moved, mend, to, bad>>

Drop(p) ==
    /\ at[p] \in {"drops", "lookdrops"} /\ \A q \in Procs : at[q] # "reading"
    /\ pg' = NoPage
    /\ at' = [at EXCEPT ![p] = IF @ = "drops" THEN "read" ELSE "idle"]
    /\ UNCHANGED <<disk, mt, ks, kmt, fresh, ok, ans, pos, moved, mend, to, bad>>

\* What a process that read page q at size n got wrong: h alone is promised anything, once it appended.
Wrong(p, q, n) == p = "h" /\ Appended > 0 /\ (n # Len(disk) \/ \E i \in 1..n : q.d[i] # Cell(disk, i))

Read(p) ==
    /\ at[p] = "read" /\ \A q \in Procs : at[q] # "reading"
    /\ IF pg.up
       THEN at' = [at EXCEPT ![p] = "idle"] /\ bad' = (bad \/ Wrong(p, pg, ks)) /\ UNCHANGED ok
       ELSE /\ p = "o" => at["h"] \notin {"write", "stored"}   \* The page is the write's, locked.
            /\ at' = [at EXCEPT ![p] = "reading"] /\ ok' = [ok EXCEPT ![p] = TRUE] /\ UNCHANGED bad
    /\ UNCHANGED <<disk, mt, ks, kmt, fresh, pg, ans, pos, moved, mend, to>>

ReadAnswered(p) ==
    /\ at[p] = "reading"
    /\ LET cut == ok[p] /\ Len(disk) < ks
           n == IF cut THEN Len(disk) ELSE ks
       IN /\ ks' = n /\ ok' = IF cut THEN Bumped ELSE ok
          /\ bad' = (bad \/ Wrong(p, Page(disk), n))
    /\ pg' = Page(disk) /\ at' = [at EXCEPT ![p] = "idle"]
    /\ UNCHANGED <<disk, mt, kmt, fresh, ans, pos, moved, mend, to>>

Next ==
    \/ Append1 \/ Store \/ Written \/ Look \/ MendAsk \/ MendRaise \/ MendStale \/ MendDrop
    \/ \E p \in Procs : Ask(p) \/ Serve(p) \/ Take(p) \/ Drop(p) \/ Read(p) \/ ReadAnswered(p)

Spec == Init /\ [][Next]_vars

\* A read under the lock after an append of the holder's returns the stored records, each in its place, and all of them.
AppendsReadBack == ~bad
=============================================================================
