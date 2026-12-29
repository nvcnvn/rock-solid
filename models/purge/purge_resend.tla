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
\*   TestAReplayedCutKeepsWhatAnotherProcessWroteSince and TestAReplayedResizeKeepsAWriteSince). It reads
\*   the purge entry beside the attributes, in any order: the call holds the file since before its Txn,
\*   so no drain of its node ends in between. A purge drained before may, and a write acknowledged then is
\*   made under the cut's version, which Doomed spares. In the code another node's chmod may move the ctime past
\*   that write's too, so a call beside which its node found the entry gone reads both again
\*   (TestAWriteMadeBetweenTheReadsAfterAResentCutStays).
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

VARIABLE cuts               \* the cuts applied whose answer their node has not taken: at, the attributes
                            \* the Txn stored; re, that the answer will come from the record

rvars == <<vars, cuts>>

RInit == Init /\ cuts = {}

\* A cut of n's own on its way, whose daemon lives. Until its answer that daemon holds the file's lock, in
\* memory: it sends no other Txn of the file, answers no drain of it and takes none of its attributes.
\* Writes inside the size it holds go on. A GETATTR beside it may bring that daemon the smaller size, but a
\* write past that waits for the lock (fsclient's TestAWriteBesideTheNodesOwnCutWaitsForItsAnswer).
Own(n, i) == \E c \in cuts : c.n = n /\ c.i = i /\ ~c.re

\* A truncate of n's lands. re: a dead daemon sent it, and it lands before or after the successor
\* starts, or a call sent again did, and the answer to its own Txn was lost.
CutSend(n, i, s) ==
    /\ Live(n) /\ TruncateDown(i, s)
    /\ \E re \in BOOLEAN :
          /\ ~re => Ready(n) /\ Free(n, i) /\ ~Own(n, i)
          /\ cuts' = cuts \cup {[n |-> n, i |-> i, at |-> <<size'[i], alloc'[i], aver'[i]>>, re |-> re]}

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
Doomed(c) == IF entry[c.i] = None \/ entry[c.i][3] THEN {}
             ELSE {w \in Claims(c.n, c.i) : w.made < aver[c.i] /\ w.b >= size[c.i]}

\* The call sent again is answered by the record.
CutReplayed(c) ==
    /\ c \in cuts /\ c.re /\ Ready(c.n) /\ Free(c.n, c.i) /\ ~Own(c.n, c.i)
    /\ cuts' = cuts \ {c}
    /\ Ends(IF ~ReplayedCutRereads THEN Past(c) ELSE IF ReplayedCutShown THEN Doomed(c) ELSE {})
    /\ Takes({c.n}, c.i)

RCrash(n) == CrashDaemon(n) /\ cuts' = {IF c.n = n THEN [c EXCEPT !.re = TRUE] ELSE c : c \in cuts}

RNext ==
    \/ /\ Next /\ UNCHANGED cuts /\ ghost'.trunc = ghost.trunc
       /\ \A n \in Nodes, i \in Inodes : Live(n) /\ Own(n, i) =>
              held'[n][i] = held[n][i] /\ inc'[n] = inc[n] /\ purger'.at[n][i] = purger.at[n][i]
    \/ \E n \in Nodes : RCrash(n) \/ \E i \in Inodes, s \in TruncSizes : CutSend(n, i, s)
    \/ \E c \in cuts : CutAnswer(c) \/ CutReplayed(c)

RSpec == RInit /\ [][RNext]_rvars

\* A cut that returned to its caller leaves its node no claim of a write made before it, whose bytes a stat
\* and a read there would show.
ReturnedCutIsSeen ==
    [][\A c \in cuts \ cuts' : Live(c.n) /\ inc'[c.n] = "ok" =>
          ~\E w \in writes' : w.n = c.n /\ w.i = c.i /\ w.st = "size" /\ w.made < c.at[3] /\ w.b >= c.at[1]]_rvars

=============================================================================
