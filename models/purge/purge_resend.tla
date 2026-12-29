---------------------------- MODULE purge_resend ----------------------------
\* purge, with a truncate whose answer is lost: its daemon dies between the truncate's Txn and the
\* answer, the kernel sends the call again, and the next daemon's Txn is answered by the replay record
\* of the first. By then that daemon may have acknowledged writes the truncate came before.
\*
\* A cut here is any call that commits a smaller size: truncate(), ftruncate(), or an open with
\* O_CREAT and O_TRUNC of a file another node made. For the first two Linux holds the inode's lock and
\* its writeback until the answer, through the daemon's death (fuse_do_setattr, request_wait_answer in
\* 6.1, 6.12 and 6.18), so the node acknowledges no write in between. The open holds neither. The rule
\* asks nothing of the kernel, so here a node writes beside every kind of cut.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - CutReplayed: the call's Txn, its answer from the record, and a read of the attributes. The record
\*   does not change, and the node may acknowledge writes until the read (fsclient's
\*   TestAReplayedCutKeepsWhatAnotherProcessWroteSince and TestAReplayedResizeKeepsAWriteSince).
\*   So are its reads of the purge entry and the attributes, unless ReadsApart takes them in steps, the entry's
\*   first: before the code ends a claim it has read the attributes after the entry.
\*   A deletion's entry is never met here, as a node acts only while its session lives. In the code a node
\*   may not have heard of its fence when the owner frees the file, so it takes an entry for a cut's only
\*   if the attributes, read after it, are there (TestADeletionsPurgeHidesNoWriteMadeAfterAResentCut).
\* - A session lost with the daemon: the call keeps the first session's replay key, so its successor
\*   finds the same record under the next session (TestACallResentByDaemonsThatLostTheirSessionsIsDoneOnce).
\* - A call that commits a larger size, a truncate or fallocate, takes the same answer by the same rule
\*   in the code, and is in no step here: with the rule it ends no claim, as if no answer came.
\*
\* A node may take a smaller size, with the answer to its own cut or a read, while a write it sent under
\* the larger one is on its way. The write, acknowledged after the cut returned, then counts until the
\* cut's drain, which drops it as made before the cut, and until then a reader on that node may see cut
\* bytes below it. No byte is lost, so the configurations here leave OwnGapReadsZeros out. Of the writes
\* acknowledged before the cut returned none counts from then on (ReturnedCutIsSeen).
EXTENDS purge

CONSTANT ReplayedCutRereads \* an answer from the record of a call sent again ends no claim of its node,
                            \* which reads the file's attributes again
CONSTANT ReplayedCutShown   \* but those the drain of the cut's purge would end, if it is still to come: of
                            \* writes sent before the cut, which the call's process must not see once it returned

\* The call sent again reads the purge entry and then the attributes, and between the two the purge may end, a
\* write past the size be acknowledged and another node's chmod move the ctime past that write's: it then looks
\* like one from before a cut whose entry is there. A call beside which its node found the entry gone reads both
\* again (ReadsAgain). A configuration replaces ReadsApart with Apart to take the two in steps, with chmods, each
\* of which counts as a truncate; a negative one replaces ReadsAgain with Not.
ReadsApart == FALSE
Apart == TRUE
ReadsAgain == TRUE

VARIABLE cuts               \* the cuts applied whose answer their node has not taken: at, the attributes
                            \* the Txn stored; re, that the answer will come from the record; rd, once its call
                            \* read the purge entry, whether that is a "cut" or "not", or a cut's that its node
                            \* found "gone" since; "no" before

rvars == <<vars, cuts>>

RInit == Init /\ cuts = {}

\* A cut of n's own on its way, whose daemon lives. Until its answer that daemon holds the file's lock, in
\* memory: it sends no other Txn of the file, answers no drain of it and takes none of its attributes.
\* Writes inside the size it holds go on. A GETATTR beside it may bring that daemon the smaller size, but a
\* write past that waits for the lock (fsclient's TestAWriteBesideTheNodesOwnCutWaitsForItsAnswer).
\* A call sent again holds it too, from before its first read to its second.
Own(n, i) == \E c \in cuts : c.n = n /\ c.i = i /\ (~c.re \/ c.rd # "no")

\* A truncate of n's lands. re: a dead daemon sent it, and it lands before or after the successor
\* starts, or a call sent again did, and the answer to its own Txn was lost.
CutSend(n, i, s) ==
    /\ Live(n) /\ TruncateDown(i, s)
    /\ \E re \in BOOLEAN :
          /\ ~re => Ready(n) /\ Free(n, i) /\ ~Own(n, i)
          /\ cuts' = cuts \cup {[n |-> n, i |-> i, at |-> <<size'[i], alloc'[i], aver'[i]>>, re |-> re, rd |-> "no"]}

\* The claims a cut made just now ends: every one past its size, whatever its write was sent under.
Past(c) == {w \in Claims(c.n, c.i) : w.b >= c.at[1]}
Ends(ws) == /\ writes' = writes \ ws
            /\ flags' = [flags EXCEPT !.lost = @ \/ \E w \in ws : w.made >= ghost.trunc[w.i]]
            /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                           opens, opening, reg, grace, rereg, fence, inc, purger, budget, ghost>>

\* The daemon that sent it takes the answer.
CutAnswer(c) ==
    /\ c \in cuts /\ ~c.re /\ Ready(c.n)
    /\ cuts' = cuts \ {c}
    /\ Ends(Past(c))
    /\ held' = [held EXCEPT ![c.n][c.i] = c.at]

\* The claims the drain of a cut's purge still to come will end. With no purge left it has ended them.
CutsEntry(i) == entry[i] # None /\ ~entry[i][3]
Doomed(c, cut) == IF cut THEN {w \in Claims(c.n, c.i) : w.made < aver[c.i] /\ w.b >= size[c.i]} ELSE {}

\* The call sent again is answered by the record.
CutReplayed(c) ==
    /\ ~ReadsApart /\ c \in cuts /\ c.re /\ Ready(c.n) /\ Free(c.n, c.i) /\ ~Own(c.n, c.i)
    /\ cuts' = cuts \ {c}
    /\ Ends(IF ~ReplayedCutRereads THEN Past(c) ELSE IF ReplayedCutShown THEN Doomed(c, CutsEntry(c.i)) ELSE {})
    /\ Takes({c.n}, c.i)

\* The same with its reads apart: the purge entry's, then the attributes'.
ReadEntry(c) ==
    /\ ReadsApart /\ c \in cuts /\ c.re /\ Ready(c.n) /\ Free(c.n, c.i) /\ ~Own(c.n, c.i)
    /\ cuts' = (cuts \ {c}) \cup {[c EXCEPT !.rd = IF CutsEntry(c.i) THEN "cut" ELSE "not"]}
    /\ UNCHANGED vars
ReadAttrs(c) ==
    /\ c \in cuts /\ c.rd # "no" /\ Ready(c.n)
    /\ IF c.rd = "gone" /\ ReadsAgain
       THEN cuts' = (cuts \ {c}) \cup {[c EXCEPT !.rd = "no"]} /\ UNCHANGED vars
       ELSE /\ cuts' = cuts \ {c}
            /\ Ends(Doomed(c, c.rd # "not"))
            /\ Takes({c.n}, c.i)

\* A node finds the entry gone as a write of its own past the size goes on.
Finds(n, i) == entry[i] = None /\ \E w \in writes' \ writes : w.n = n /\ w.i = i /\ w.st = "land" /\ w.ext

\* Another node, or this one, changes the file's mode: its ctime moves, and no node takes the attributes.
Chmod(i) ==
    /\ ReadsApart /\ ~gone[i] /\ budget.t > 0
    /\ aver' = [aver EXCEPT ![i] = @ + 1]
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ UNCHANGED <<size, alloc, linked, orphan, gone, data, exists, seen, entry, writes, punches, opens,
                   opening, reg, grace, rereg, held, fence, inc, purger, ghost, flags, cuts>>

RCrash(n) == CrashDaemon(n) /\ cuts' = {IF c.n = n THEN [c EXCEPT !.re = TRUE, !.rd = "no"] ELSE c : c \in cuts}

RNext ==
    \/ /\ Next /\ ghost'.trunc = ghost.trunc
       /\ cuts' = {IF c.rd = "cut" /\ Finds(c.n, c.i) THEN [c EXCEPT !.rd = "gone"] ELSE c : c \in cuts}
       /\ \A n \in Nodes, i \in Inodes : Live(n) /\ Own(n, i) =>
              held'[n][i] = held[n][i] /\ inc'[n] = inc[n] /\ purger'.at[n][i] = purger.at[n][i]
    \/ \E n \in Nodes : RCrash(n) \/ \E i \in Inodes, s \in TruncSizes : CutSend(n, i, s)
    \/ \E c \in cuts : CutAnswer(c) \/ CutReplayed(c) \/ ReadEntry(c) \/ ReadAttrs(c)
    \/ \E i \in Inodes : Chmod(i)

RSpec == RInit /\ [][RNext]_rvars

\* A cut that returned to its caller leaves its node no claim of a write made before it, whose bytes a stat
\* and a read there would show.
ReturnedCutIsSeen ==
    [][\A c \in cuts : (\A d \in cuts' : d.at # c.at \/ d.i # c.i) /\ Live(c.n) /\ inc'[c.n] = "ok" =>
          ~\E w \in writes' : w.n = c.n /\ w.i = c.i /\ w.st = "size" /\ w.made < c.at[3] /\ w.b >= c.at[1]]_rvars

=============================================================================
