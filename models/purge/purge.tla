-------------------------------- MODULE purge --------------------------------
\* Freeing space (docs/design/freeing-space.md): the inodes of one slot, their sizes, allocations
\* and chunk bytes, the slot's purge list and its purger, writes from client daemons on
\* several nodes, truncates, unlinks and orphans, an inode owner that fails over, sessions
\* that are fenced, crashes of daemons and of the purger, and changes of a chunk's primary.
\*
\* Bytes hold 0 or 1 (non-zero). A chunk is ChunkBlocks blocks of BlockBytes bytes, and a
\* missing chunk reads as zeros. Chunk writes and the purger's punches travel as messages
\* that can arrive late; MetaStore transactions are single steps. Each rule the design
\* states is a BOOLEAN constant: the ci and deep configurations set every rule TRUE, and each
\* negative configuration changes one.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - Look: the gap's reads and the attributes', sent together. What another node does between them it
\*   does while the write is in progress.
\* - Raise, CommitSize, the truncates, Unlink, FreeOrphan, RecordProgress and RemoveRun: a read, then
\*   a Txn that checks what was read, so a change in between fails it.
\* - A node's truncate to a size past the committed one and below writes of its own: a CommitSize, then a
\*   TruncateDown. In the code one Txn, which always leaves an entry; the node drops those writes' claims with its
\*   answer, or with the drain if none comes, and holds the file's lock from the Txn to its answer or its daemon's
\*   death, so no other Txn of its own carries them in between (fsclient's
\*   TestNoCommitUndoesTheNodesOwnTruncateBelowItsWrites). A successor that gets the answer from the replay
\*   record drops those the purge's drain would drop, and no other (ReplayedCutRereads and ReplayedCutShown, in
\*   a module of their own).
\* - StartWrite sees the pending entry itself. The daemon goes by the last read that found none, sent
\*   after it took the newest attributes; a truncate since is met by its drain, which waits for the
\*   chunk write and cuts its claim.
\* - Drained: the owner's ask, each mount's flush and wait, its answer, counted per drain, and the
\*   reply. The configurations with DrainInSteps take them one by one.
\* - Land with its answer: the claim counts from the answer, and the drain waits for it.
\* - FenceApply: every storage node at once; the sessions model takes them one by one.
\* - The attributes a node holds: a size, an allocation and a version, taken whole and as they are at that
\*   step. In the code a call of the node's own may move its version alone, bring an answer older than what it
\*   holds, or be answered from a replay record; each held (size, ctime) must be one the owner stored. The recall
\*   model has the late answers and the ctime moved alone (LateAttrs), and the file client's seeded runs check
\*   the pairs.
\* - A purged range is one entry per inode, each punch a message of its own.

EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    Inodes,         \* inode numbers of one slot, which order the purge list's keys
    Nodes,          \* client daemons
    BlockBytes, ChunkBlocks, Chunks,
    InitSize,       \* every file starts this many bytes long, its bytes written
    WriteOffsets,   \* the bytes a write may target
    TruncSizes,     \* the sizes a truncate may set
    MaxWrites, MaxTruncates, MaxUnlinks, MaxCrashes, MaxFences, MaxFailovers,
    MaxPrimaryChanges

CONSTANTS
    TruncEntryAtByte,       \* a truncate's entry starts at the new size, not the next chunk
    MergePartialBlock,      \* the first punch zeroes the rest of the partial block too
    ExtendFinishesPurge,    \* an extension waits for a pending purge of its inode to finish
    CutAtDrain,             \* a drain cuts the node's claim on the size to the new size
    RaiseBeforeWrite,       \* the allocation is raised before the chunk write, not after
    MissingPunchSucceeds,   \* a punch to a missing chunk succeeds
    PurgerTermFence,        \* a primary rejects punches from an older term of the purger
    PurgerLease,            \* a purger sends and resends punches only under its lease
    IncarnationFence,       \* a crashed daemon's writes are fenced before its files are released
    OrphanWhileOpen,        \* unlink makes an orphan, freed at its last close
    OrphanAfterGrace,       \* an orphan moves to the purge list only after the grace period
    GraceUntilReregistered, \* the grace period lasts until every live session re-registered
    ReleaseOnAck,           \* a fenced session's opens count as closed at its acknowledgment
    AnswerAfterReregister,  \* an open in flight at a re-registration registers again
    MergeEntries,           \* a new purge range for an inode is merged with its pending one
    CheckedRemoval,         \* the purger's range removal checks each entry and each gap
    DrainBeforePurge,       \* the purger waits for chunk writes sent under an older size
    ProgressAfterPunch,     \* the purger records progress only once its punches completed
    PunchFloor,             \* a primary orders a punch only once it holds every acknowledged
                            \* session-table version
    SettleGap,              \* a raise of the size over a gap that holds bytes settles it first
    SettleKeepsMarks,       \* a settle punches only past the highest mark its drain was answered
    DrainAfterGrace,        \* a drain begins once the owner's grace period has ended
    DrainAnswerNamed        \* an answer counts only for the drain that asked for it

ChunkBytes == BlockBytes * ChunkBlocks
FileBytes == ChunkBytes * Chunks
Bytes == 0 .. FileBytes - 1
ChunkIds == 0 .. Chunks - 1
ChunkOf(b) == b \div ChunkBytes
CeilChunk(s) == (s + ChunkBytes - 1) \div ChunkBytes
NextBlock(b) == ((b + BlockBytes - 1) \div BlockBytes) * BlockBytes
Min(a, b) == IF a <= b THEN a ELSE b
Max(a, b) == IF a >= b THEN a ELSE b
SetMin(S) == CHOOSE x \in S : \A y \in S : x <= y
SetMax(S) == CHOOSE x \in S : \A y \in S : x >= y

None == <<>>
\* A node's attributes of an inode it does not have open: the size, the allocation and the version.
NoAttrs == <<0, {}, 0>>
\* A purge entry <<s, cs>> covers byte s up to the end of each chunk of cs at or past s's: the
\* chunks the file's allocation held, so a sparse file costs its purge the chunks it may hold.
Todo(en) == {c \in en[2] : en[1] < (c + 1) * ChunkBytes}
Overlaps(en, lo, hi) ==
    en # None /\ \E c \in Todo(en) : Max(en[1], c * ChunkBytes) < hi /\ lo < (c + 1) * ChunkBytes
NPunches(en) == Cardinality(Todo(en))
\* Punch k of entry en zeroes chunk Nth(en, k), the k-th of Todo(en) from 0, from byte
\* PunchFrom(en, k) to its end: one in the entry's start chunk merges the partial block holding
\* the start, the rest delete whole chunks.
Nth(en, k) == CHOOSE c \in Todo(en) : Cardinality({d \in Todo(en) : d < c}) = k
PunchFrom(en, k) ==
    IF Nth(en, k) = ChunkOf(en[1]) THEN (IF MergePartialBlock THEN en[1] ELSE NextBlock(en[1]))
    ELSE Nth(en, k) * ChunkBytes

VARIABLES
    size, alloc,        \* inode attributes in the MetaStore: the size and the chunks that may
                        \* hold data, alloc_end with its hole in the code
    aver,               \* changes with every write of the size or allocation, and every
                        \* truncate: in the code the size, alloc_end, hole and ctime, which a
                        \* commit of writes inside the size, moving mtime alone, leaves
    linked,             \* the inode has a directory entry
    orphan,             \* unlinked while open, not yet on the purge list
    gone,               \* the inode's keys are removed: unlinked and on the purge list
    data, exists,       \* chunk bytes on disk, and which chunks exist
    seen,               \* per chunk, the newest purger term its primary has seen
    entry,              \* the slot's purge list: inode -> <<start byte, chunk set, settle>> or None
    writes,             \* writes in progress
    punches,            \* the purger's punches in flight
    opens,              \* node -> inodes it has open
    opening,            \* node -> inode -> "no", "sent", "answer", or "changed": an answer
                        \* a re-registration marked, as the owner that sent it may have failed
    reg,                \* the owner's open registry: inode -> nodes
    grace, rereg,       \* the owner's grace period, and who re-registered in it
    held,               \* node -> inode -> the attributes the node holds, used when HoldsAttrs
    fence,              \* node -> "live", "committed", "applied" (by storage) or "acked", or
                        \* "down": acknowledged by a down mark before the storage node applied it
    inc,                \* node -> "ok", or "fencing" while a crashed daemon's writes may land
    purger,             \* the purger: [on, term, read, run, done, step, out, wrote, mark], mark
                        \* the byte a settle's punches start at; and its owner's drains: [drain,
                        \* answers, asks, at], used when DrainInSteps; at is each node's: the ask
                        \* it answered and has not heard the reply of; and left, the entries it left
                        \* for a late answer
    budget,             \* operations and faults left
    ghost,              \* history: per byte, cut by a truncate or unlink, junk, acknowledged;
                        \* and trunc, the version each file's last truncate left, and since, the one
                        \* the first truncate in its purge entry left, where nodes hold attributes
    flags               \* history: rerunFailed, lost, exposed

vars == <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes, punches,
          opens, opening, reg, grace, rereg, held, fence, inc, purger, budget, ghost, flags>>

\* The bytes of a file written before the run. A configuration replaces this with OneByte for a file
\* that is sparse past its first chunk.
Written == InitSize
OneByte == 1

\* A metadata restore brings a file back at an older size and allocation, over its chunks as they are
\* now: the bytes past its size, and those of every chunk outside its allocation, may be ones written
\* since. A configuration replaces Restored with Restoring to start from such a file.
Restored == FALSE
Restoring == TRUE

\* What makes those bytes read as zeros, in a restored file alone. A read of a chunk outside the
\* allocation gives zeros without asking the disks (HidesUnheld). A write that raises the allocation
\* over a chunk first clears it (ClearsFirst): it reads the version of each chunk it adds (Peek), reads
\* the attributes again, which shows whether another node added and wrote the chunk before that version
\* was read (ClearsReread), and punches each chunk that exists on condition that it is still at that
\* version (ClearsVersioned), so that a punch that is late, doubled or its sender's last spares what
\* was written since. Each negative configuration replaces one with Not.
HidesUnheld == TRUE
ClearsFirst == TRUE
ClearsReread == TRUE
ClearsVersioned == TRUE
Not == FALSE
Hidden(i, b) == Restored /\ HidesUnheld /\ ChunkOf(b) \notin alloc[i]

\* A write's clear: the chunks it adds, those of them whose version it read and that are still at it,
\* whether one is no longer, the version of the attributes it went by, and how far it is.
NoClear == [cs |-> {}, old |-> {}, late |-> FALSE, av |-> 0, st |-> "no"]
\* Chunk c of inode i takes a new version: a clear that read the one before, or sent its punch, has
\* nothing left to do to it and learns so from the punch's answer.
Outdated(ws, i, c) ==
    IF ~Restored \/ ~ClearsVersioned THEN ws
    ELSE {IF x.i = i /\ c \in x.clear.old THEN [x EXCEPT !.clear.old = @ \ {c}, !.clear.late = TRUE] ELSE x : x \in ws}
\* A clear's punch is one of term 0, which no purger has.
Refused(ps, i, c) == IF ClearsVersioned THEN {p \in ps : ~(p.term = 0 /\ p.i = i /\ p.c = c)} ELSE ps

\* The chunks a new file's allocation holds: a CREATE commits alloc_end 1, so the first needs no raise. A file
\* of a MKNOD holds none, which the trace spec has.
CreatedChunks(i) == 1

Init ==
    /\ size = [i \in Inodes |-> InitSize]
    /\ alloc = [i \in Inodes |-> {c \in ChunkIds : c < Max(CreatedChunks(i), CeilChunk(Written))}]
    /\ aver = [i \in Inodes |-> 0]
    /\ linked = [i \in Inodes |-> TRUE]
    /\ orphan = [i \in Inodes |-> FALSE]
    /\ gone = [i \in Inodes |-> FALSE]
    /\ data = [i \in Inodes |-> [b \in Bytes |-> IF b < Written \/ Restored THEN 1 ELSE 0]]
    /\ exists = [i \in Inodes |-> [c \in ChunkIds |-> c < CeilChunk(Written) \/ Restored]]
    /\ seen = [i \in Inodes |-> [c \in ChunkIds |-> 0]]
    /\ entry = [i \in Inodes |-> None]
    /\ writes = {}
    /\ punches = {}
    /\ opens = [n \in Nodes |-> {}]
    /\ opening = [n \in Nodes |-> [i \in Inodes |-> "no"]]
    /\ reg = [i \in Inodes |-> {}]
    /\ grace = FALSE
    /\ rereg = {}
    /\ held = [n \in Nodes |-> [i \in Inodes |-> NoAttrs]]
    /\ fence = [n \in Nodes |-> "live"]
    /\ inc = [n \in Nodes |-> "ok"]
    /\ purger = [on |-> FALSE, term |-> 1, read |-> [i \in Inodes |-> None], run |-> {},
                 done |-> {}, step |-> 0, out |-> 0, wrote |-> None, mark |-> [i \in Inodes |-> 0],
                 drain |-> [i \in Inodes |-> None], answers |-> {}, asks |-> {},
                 at |-> [n \in Nodes |-> [i \in Inodes |-> None]], left |-> 0]
    /\ budget = [w |-> MaxWrites, t |-> MaxTruncates, u |-> MaxUnlinks, c |-> MaxCrashes,
                 f |-> MaxFences, o |-> MaxFailovers, p |-> MaxPrimaryChanges]
    /\ ghost = [cut |-> [i \in Inodes |-> [b \in Bytes |-> Restored /\ ChunkOf(b) \notin alloc[i]]],
                junk |-> [i \in Inodes |-> [b \in Bytes |-> FALSE]],
                acked |-> [i \in Inodes |-> [b \in Bytes |-> b < Written]],
                trunc |-> [i \in Inodes |-> 0], since |-> [i \in Inodes |-> 0]]
    /\ flags = [rerunFailed |-> FALSE, lost |-> FALSE, exposed |-> FALSE]

\* A cut merged into a pending settle is a cut: no write past the new size outlives it.
Merge(old, s, cs) ==
    IF old = None \/ ~MergeEntries THEN <<s, cs, FALSE>> ELSE <<Min(old[1], s), old[2] \cup cs, FALSE>>

\* A merged entry may cover chunks neither did, which hold nothing: the code's entry keeps one hole. Not the one
\* its start is inside, whose punch would write a block of zeroes, and so the chunk.
Fills(old, s, cs) ==
    IF old = None \/ ~MergeEntries THEN {{}}
    ELSE SUBSET {c \in ChunkIds \ (old[2] \cup cs) : Min(old[1], s) <= c * ChunkBytes}

InRange(b, lo, hi) == lo <= b /\ b < hi
\* Bytes lo .. hi - 1 of inode i zeroed on disk; zeroing an acknowledged byte loses a write.
ZeroData(i, lo, hi) == [data EXCEPT ![i] = [b \in Bytes |-> IF InRange(b, lo, hi) THEN 0 ELSE @[b]]]
LosesAcked(i, lo, hi) == \E b \in Bytes : InRange(b, lo, hi) /\ ghost.acked[i][b] /\ data[i][b] = 1

\* A punch reaching chunk c of inode i's primary: it zeroes the chunk from byte lo, and
\* deletes it when lo is the chunk's first byte. A missing chunk takes it as done, a partial
\* punch of one by writing a zero block, as the store merges the block's edge against zeros.
ApplyPunch(i, c, lo) ==
    IF ~exists[i][c]
    THEN /\ flags' = [flags EXCEPT !.rerunFailed = @ \/ ~MissingPunchSucceeds]
         /\ exists' = [exists EXCEPT ![i][c] = MissingPunchSucceeds /\ lo > c * ChunkBytes]
         /\ UNCHANGED data
    ELSE /\ data' = ZeroData(i, lo, (c + 1) * ChunkBytes)
         /\ exists' = [exists EXCEPT ![i][c] = lo > c * ChunkBytes]
         /\ flags' = [flags EXCEPT !.lost = @ \/ LosesAcked(i, lo, (c + 1) * ChunkBytes)]

\* Whether a drain runs in steps, a node's answer travelling as a message, or in one with the
\* read of the list. DrainStepsHold, checked where it runs in steps, says that the one step
\* stands for them.
DrainInSteps == FALSE
InSteps == TRUE

Exposes(d, i, lo, hi) ==
    \E b \in Bytes : InRange(b, lo, hi) /\ d[i][b] = 1 /\ ~Hidden(i, b) /\ (ghost.cut[i][b] \/ ghost.junk[i][b])

Live(n) == fence[n] = "live"
Acked(n) == fence[n] \in {"acked", "down"}
Ready(n) == Live(n) /\ inc[n] = "ok"
\* From its answer to a drain until it hears the reply, a node starts no write of the file, sends no
\* transaction for it and closes it not.
Free(n, i) == purger.at[n][i] = None

\* A write whose chunk write returned claims the size up to its byte until a commit, which is
\* the node's written mark.
Claims(n, i) == {x \in writes : x.n = n /\ x.i = i /\ x.st = "size"}

\* The bytes past the size a live node claims, and the ones left there by a write no node will
\* commit: its daemon died, its session was fenced, or its last close gave it up.
Claimed(i) == {x.b : x \in {y \in writes : y.i = i /\ y.st = "size" /\ ~Acked(y.n)}}
Stale(i) == {b \in Bytes : b >= size[i] /\ data[i][b] = 1 /\ ~Hidden(i, b)} \ Claimed(i)

\* Whether a node acts on the attributes it holds: those of its open, its last transaction, its last
\* drain and the reads its rules make, which another node may have changed since. A configuration
\* replaces this with Holding; the rest have every node see the current ones, to stay within their
\* budgets.
HoldsAttrs == FALSE
Holding == TRUE
Current(i) == <<size[i], alloc[i], aver[i]>>
Held(n, i) == IF HoldsAttrs THEN held[n][i] ELSE Current(i)
\* Nodes ns hold i's attributes as this step leaves them; the last conjunct of its action.
Takes(ns, i) ==
    held' = IF HoldsAttrs THEN [n \in Nodes |-> IF n \in ns THEN [held[n] EXCEPT ![i] = <<size'[i], alloc'[i], aver'[i]>>] ELSE held[n]]
            ELSE held

\* A node's mark is the end of the writes it acknowledged past the size, 0 without any. Every byte
\* below it is the node's own or one it looked over before it wrote, so a commit of its size looks at
\* nothing. It leaves out the size the node holds, which a truncate that freed nothing may have
\* lowered since. A negative configuration replaces MarkHeldSize with Marking.
MarkHeldSize == FALSE
Marking == TRUE
Mark(n, i) == SetMax({0} \cup {x.b + 1 : x \in Claims(n, i)} \cup (IF MarkHeldSize THEN {Held(n, i)[1]} ELSE {}))

\* A read of a node's own writes past the size reads the purge entry first, and while a truncate's is
\* pending ends at the size: the drain to come cuts those writes, as an extension under the truncate's
\* attributes waits. A settle cuts none, so the node goes on reading its writes beside one. A negative
\* configuration replaces ReadAsksPurge with ReadAsksNot, or SettleHides with SettleHiding.
ReadAsksPurge == TRUE
ReadAsksNot == FALSE
SettleHides == FALSE
SettleHiding == TRUE
Served(n, i) == IF ReadAsksPurge /\ entry[i] # None /\ (~entry[i][3] \/ SettleHides) THEN size[i] ELSE Mark(n, i)

\* A write (st "raise") or a truncate up (st "up") past the size leaves a gap: the bytes between
\* its start, or the new size, and the end of its node's writes past the size, acknowledged or sent,
\* as the node knows it from attributes h.
PastSize(n, i) == {y \in writes : y.n = n /\ y.i = i /\ (y.ext \/ HoldsAttrs) /\ ~y.dead /\ y.st \in {"land", "size"}}
Reach(n, i, h) == SetMax({h[1]} \cup {y.b + 1 : y \in PastSize(n, i)})
Gap(w, h) == {b \in Bytes : InRange(b, Reach(w.n, w.i, h), IF w.st = "up" THEN w.b + 1 ELSE w.b)}
\* The bytes of the gap that the allocation in h holds, and those among them not looked at yet.
Covered(w, h) == {b \in Gap(w, h) : ChunkOf(b) \in h[2]}
Unseen(w, h) == Covered(w, h) \ w.seen
\* A write in a chunk its node holds is sent on no transaction, which would check those attributes, so
\* it reads them beside its look, and once even when they show nothing to look at.
LookReads == TRUE
LookReadsNot == FALSE
Unread(w, h) == HoldsAttrs /\ LookReads /\ w.st = "raise" /\ ~w.fresh /\ ChunkOf(w.b) \in h[2] /\ Gap(w, h) # {}
\* It looks again at what a changed allocation adds to its gap. Negative configurations replace
\* LookAgain with LookOnce, and LookReads with LookReadsNot.
LookAgain == TRUE
LookOnce == FALSE
MustLook(w, h) == IF LookAgain THEN Unread(w, h) \/ Unseen(w, h) # {} ELSE (w.look = "no" /\ Unseen(w, h) # {})

\* The bytes a live node's write looked over, which its size commit will show: one a client that
\* dies leaves there later may show too, as a crash may keep a write no fsync covered.
Under(i) == {b \in Bytes : \E x \in writes : /\ x.i = i /\ x.st # "up" /\ ~Acked(x.n)
                                             /\ (x.st \in {"land", "size"} /\ ~x.dead) \/ x.look = "clean"
                                             /\ b < x.b /\ b \notin x.bad}
\* The stale bytes on disk now that w's commit must not show, in its gap as the store has it.
Bad(w) == (Stale(w.i) \cap Gap(w, Current(w.i))) \ Under(w.i)

\* What w still answers for as it goes on: the bytes a write its node sent since lies past are that one's.
Answers(w) == IF HoldsAttrs THEN w.bad \cap Gap(w, Current(w.i)) ELSE w.bad

\* Whether writes and truncates look at their gaps. A configuration that checks the purge's other
\* rules replaces this with NoLooks to stay within its budget: each then shows its gap unread, and
\* no property covers the stale bytes in it.
Looks == TRUE
NoLooks == FALSE

\* A raise may go on once it looked at all its node's attributes show of the gap and found zeros, or
\* the purge entry it put to settle them is gone.
MayRaise(w) == ~Looks \/ (w.look \notin {"dirty", "settling"} /\ ~MustLook(w, Held(w.n, w.i)))
ShowsStale(w) == \E b \in w.bad : b >= size[w.i] /\ data[w.i][b] = 1

-----------------------------------------------------------------------------
\* Client operations.

\* open() sends its registration to the inode owner.
Open(n, i) ==
    /\ linked[i] /\ Ready(n) /\ i \notin opens[n] /\ opening[n][i] = "no"
    /\ opening' = [opening EXCEPT ![n][i] = "sent"]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, reg, grace, rereg, fence, inc, purger, budget, ghost, flags, held>>

\* A drain waits no more for a node that closed the file, once its owner looks who has left. A look before
\* the node opens the file again forgets it for good: it has no write from before, and takes the attributes
\* with its open. After a later look the owner waits for its answer.
Reopens(n, i) ==
    IF purger.drain[i] # None /\ n \notin reg[i] /\ n \in purger.drain[i].wait
    THEN {purger, [purger EXCEPT !.drain[i].wait = @ \ {n}]} ELSE {purger}

\* The owner registers an open of a linked file, and takes none in its grace period; it
\* answers an open of an unlinked one with a failure.
Register(n, i) ==
    /\ opening[n][i] = "sent" /\ ~grace
    /\ opening' = [opening EXCEPT ![n][i] = IF linked[i] THEN "answer" ELSE "no"]
    /\ reg' = IF linked[i] THEN [reg EXCEPT ![i] = @ \cup {n}] ELSE reg
    /\ purger' \in IF linked[i] THEN Reopens(n, i) ELSE {purger}
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, grace, rereg, fence, inc, budget, ghost, flags>>
    /\ Takes(IF linked[i] THEN {n} ELSE {}, i)

\* The owner's answer reaches the node, which hands out the handle, or registers again when
\* a re-registration marked the open.
Answer(n, i) ==
    /\ opening[n][i] \in {"answer", "changed"}
    /\ IF opening[n][i] = "changed" /\ AnswerAfterReregister
       THEN /\ opening' = [opening EXCEPT ![n][i] = "sent"]
            /\ UNCHANGED opens
       ELSE /\ opening' = [opening EXCEPT ![n][i] = "no"]
            /\ opens' = [opens EXCEPT ![n] = @ \cup {i}]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, reg, grace, rereg, fence, inc, purger, budget, ghost, flags, held>>

\* The last close of a file on a node. The kernel sends it only once the node's writes to
\* it have returned, and a successor sends none while its predecessor's writes may land.
\* It ends the node's claim on the size, of writes whose commit failed included.
Close(n, i) ==
    /\ i \in opens[n] /\ inc[n] = "ok" /\ Free(n, i)
    /\ ~\E w \in writes : w.n = n /\ w.i = i /\ ~w.dead /\ w.st \notin {"size", "up"}
    /\ opens' = [opens EXCEPT ![n] = @ \ {i}]
    /\ reg' = [reg EXCEPT ![i] = @ \ {n}]
    /\ writes' = writes \ Claims(n, i)
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opening, grace, rereg, fence, inc, purger, budget, ghost, flags>>
    /\ held' = [held EXCEPT ![n][i] = NoAttrs]

\* A write keeps the version of the attributes its chunk write was sent under: a drain drops by it.
Made(v) == IF DrainInSteps THEN v ELSE 0

\* A write of byte b starts by reading the inode. An extension (past the size, or a chunk
\* the allocation does not hold) waits while a purge of the inode is pending.
StartWrite(n, i, b) ==
    LET h == Held(n, i)
        w == [id |-> budget.w, n |-> n, i |-> i, b |-> b, ext |-> b >= h[1], av |-> h[3], made |-> Made(h[3]), dead |-> FALSE,
              look |-> "no", seen |-> {}, fresh |-> FALSE, bad |-> {}, clear |-> NoClear, st |-> IF RaiseBeforeWrite THEN "raise" ELSE "land"]
    IN
    /\ i \in opens[n] /\ Ready(n) /\ Free(n, i) /\ budget.w > 0 /\ ~gone[i]
    /\ ~(ExtendFinishesPurge /\ entry[i] # None /\ (b >= h[1] \/ ChunkOf(b) \notin h[2]))
    /\ writes' = writes \cup {[w EXCEPT !.bad = IF HoldsAttrs THEN Bad(w) ELSE {}]}
    /\ budget' = [budget EXCEPT !.w = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, inc, purger, ghost, flags, held>>

AfterRaise(w) == IF RaiseBeforeWrite THEN "land" ELSE IF w.ext THEN "size" ELSE "done"
\* A write inside a size its node holds that a truncate lowered since is one past the size.
AfterLand(w) == IF w.dead THEN "done" ELSE IF ~RaiseBeforeWrite THEN "raise"
                ELSE IF w.ext \/ (HoldsAttrs /\ w.b >= size[w.i]) THEN "size" ELSE "done"
Advance(w, st) == IF st = "done" THEN writes \ {w} ELSE (writes \ {w}) \cup {[w EXCEPT !.st = st]}

\* Before writing a chunk the allocation does not hold, past alloc_end or in its hole, the
\* daemon raises it in a MetaStore transaction, with any other chunks beside it: the code raises the
\* end by doubling steps and keeps one hole, so a write that opens a wider one fills the old. It
\* commits the size its claims reach, or only some of them, or none, under the check the transaction
\* makes on the attributes: a direct write's leaves out what its node wrote since its last raise, which
\* may be a part of a call that fails.
\* A live node reads again until the check holds; one whose lease ran out sends no new
\* transaction, so its write ends when the one it built fails.
\* A write past a gap looks at it before its chunk write (Look): once that is acknowledged, its
\* node reads its gap as part of the file.
\* With DrainBeforePurge, the daemon sends its chunk write under the newest size it took,
\* which stands for a drain having handed it a truncate's new size: so a write that has
\* become an extension waits for a pending purge too.
\* The chunks a raise adds to those its node holds, its write's among them; the trace spec has the ones its line shows.
Adds(w, h) == {cs \in SUBSET (ChunkIds \ h[2]) : ChunkOf(w.b) \in cs}
Clearing == Restored /\ ClearsFirst
\* A raise may go on once every chunk it adds that existed is punched, by its own punch, under the
\* attributes its transaction checks.
Cleared(w, h) == w.clear.st # "no" /\ w.clear.old = {} /\ ~w.clear.late /\ w.clear.av = h[3]

Raise(w) ==
    /\ w \in writes /\ w.st = "raise" /\ Free(w.n, w.i)
    /\ gone[w.i] \/ w.b < Held(w.n, w.i)[1] \/ MayRaise(w)
    /\ LET h == Held(w.n, w.i)
           w2 == IF DrainBeforePurge THEN [w EXCEPT !.ext = w.b >= h[1], !.av = h[3], !.made = Made(h[3]), !.seen = {}, !.fresh = FALSE,
                                                       !.bad = Answers(w), !.clear = NoClear]
                 ELSE w
       IN IF gone[w.i]
          THEN writes' = writes \ {w} /\ UNCHANGED <<size, alloc, aver, ghost, flags>>
          ELSE IF ChunkOf(w.b) \in h[2]
          THEN /\ ~(DrainBeforePurge /\ ExtendFinishesPurge /\ entry[w.i] # None /\ w2.ext)
               /\ writes' = (writes \ {w}) \cup {[w2 EXCEPT !.st = AfterRaise(w2)]}
               /\ UNCHANGED <<size, alloc, aver, ghost, flags>>
          ELSE IF ~Live(w.n) /\ w.av # aver[w.i]
          THEN writes' = writes \ {w} /\ UNCHANGED <<size, alloc, aver, ghost, flags>>
          ELSE IF h[3] # aver[w.i]
          THEN /\ writes' = (writes \ {w}) \cup {[w EXCEPT !.av = aver[w.i]]}
               /\ UNCHANGED <<size, alloc, aver, ghost, flags>>
          ELSE \E m \in {0, Mark(w.n, w.i)} \cup {x.b + 1 : x \in Claims(w.n, w.i)} :
               LET hi == Max(size[w.i], m)
                   c == {x \in Claims(w.n, w.i) : x.b < hi}
               IN /\ ~(ExtendFinishesPurge /\ entry[w.i] # None)
                  /\ Clearing => Cleared(w, h)
                  /\ \E cs \in IF Clearing THEN {w.clear.cs} ELSE Adds(w, h) : alloc' = [alloc EXCEPT ![w.i] = @ \cup cs]
                  /\ aver' = [aver EXCEPT ![w.i] = @ + 1]
                  /\ size' = [size EXCEPT ![w.i] = hi]
                  /\ ghost' = [ghost EXCEPT !.acked[w.i] = [b \in Bytes |-> @[b] \/ \E x \in c : x.b = b]]
                  /\ flags' = [flags EXCEPT !.lost = @ \/ \E x \in c : data[w.i][x.b] = 0,
                                            !.exposed = @ \/ Exposes(data, w.i, size[w.i], hi - 1)
                                                          \/ \E x \in c : ShowsStale(x)]
                  /\ writes' = (writes \ ({w} \cup c)) \cup
                                {[w2 EXCEPT !.st = AfterRaise(w2), !.av = aver[w.i] + 1, !.made = Made(aver[w.i] + 1)]}
    /\ UNCHANGED <<linked, orphan, gone, data, exists, seen, entry, punches, opens, opening, reg,
                   grace, rereg, fence, inc, purger, budget>>
    /\ Takes(IF ~gone[w.i] /\ ChunkOf(w.b) \notin Held(w.n, w.i)[2] THEN {w.n} ELSE {}, w.i)

\* The chunk write reaches its primary, which rejects it once its storage node applied
\* the session's fence. A write already sent outlives its daemon's crash. A write inside
\* the size is acknowledged here; one that finds the file cut below it lands past the size.
\* One that lands once the fence is acknowledged is answered after the session's lease
\* ended, so its daemon fails it.
Land(w) ==
    /\ w \in writes /\ w.st = "land"
    /\ IF fence[w.n] \in {"applied", "acked"}
       THEN writes' = writes \ {w} /\ UNCHANGED <<data, exists, ghost>>
       ELSE /\ data' = [data EXCEPT ![w.i][w.b] = 1]
            /\ exists' = [exists EXCEPT ![w.i][ChunkOf(w.b)] = TRUE]
            /\ ghost' = [ghost EXCEPT !.cut[w.i][w.b] = FALSE,
                                      !.junk[w.i][w.b] = ~w.ext /\ w.b >= size[w.i] /\ ~HoldsAttrs,
                                      !.acked[w.i][w.b] = @ \/ (~w.ext /\ ~w.dead /\ w.b < size[w.i] /\ ~Acked(w.n))]
            /\ writes' = {IF x.i = w.i THEN [x EXCEPT !.bad = @ \ {w.b}] ELSE x : x \in Outdated(Advance(w, AfterLand(w)), w.i, ChunkOf(w.b))}
    /\ punches' = IF fence[w.n] \in {"applied", "acked"} THEN punches ELSE Refused(punches, w.i, ChunkOf(w.b))
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, seen, entry, opens, opening,
                   reg, grace, rereg, fence, inc, purger, budget, flags, held>>

\* A live node's chunk write may fail, for a disk's error or a base it could not read, with its bytes stored
\* or not: its call fails, and no commit covers it. A call may fail before that write too, when a read it needs
\* fails. It counts as a crash.
WriteFails(w) ==
    /\ w \in writes /\ w.st \in {"raise", "land"} /\ ~w.dead /\ Live(w.n) /\ budget.c > 0
    /\ \/ /\ w.st = "land"
          /\ data' = [data EXCEPT ![w.i][w.b] = 1]
          /\ exists' = [exists EXCEPT ![w.i][ChunkOf(w.b)] = TRUE]
          /\ ghost' = [ghost EXCEPT !.cut[w.i][w.b] = FALSE, !.junk[w.i][w.b] = ~w.ext /\ w.b >= size[w.i] /\ ~HoldsAttrs]
          /\ writes' = {IF x.i = w.i THEN [x EXCEPT !.bad = @ \ {w.b}] ELSE x : x \in Outdated(writes \ {w}, w.i, ChunkOf(w.b))}
          /\ punches' = Refused(punches, w.i, ChunkOf(w.b))
       \/ writes' = writes \ {w} /\ UNCHANGED <<data, exists, ghost, punches>>
    /\ budget' = [budget EXCEPT !.c = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, seen, entry, opens, opening,
                   reg, grace, rereg, fence, inc, purger, flags, held>>

Clears(w, c) == writes' = (writes \ {w}) \cup {[w EXCEPT !.clear = c]}
\* A write that has looked at its gap reads the version of each chunk it is about to add.
Peek(w) ==
    /\ Clearing /\ w \in writes /\ w.st = "raise" /\ w.clear.st = "no" /\ Live(w.n) /\ ~gone[w.i]
    /\ LET h == Held(w.n, w.i)
       IN /\ ChunkOf(w.b) \notin h[2] /\ (w.b < h[1] \/ MayRaise(w))
          /\ \E cs \in Adds(w, h) :
                Clears(w, [cs |-> cs, old |-> {c \in cs : exists[w.i][c]}, late |-> FALSE, av |-> h[3], st |-> "peeked"])
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, held, fence, inc, purger, budget, ghost, flags>>

\* It then reads the attributes: as they were, it sends the punches of the chunks that exist; if not,
\* it starts over from the ones it read.
SendClears(w) ==
    /\ w \in writes /\ w.clear.st = "peeked" /\ (w.clear.old # {} \/ w.clear.late) /\ Live(w.n)
    /\ IF ClearsReread /\ aver[w.i] # w.clear.av
       THEN Clears(w, NoClear) /\ UNCHANGED punches
       ELSE /\ Clears(w, [w.clear EXCEPT !.st = "sent"])
            /\ punches' = punches \cup {[i |-> w.i, c |-> c, lo |-> c * ChunkBytes, term |-> 0, old |-> FALSE, fl |-> {}, w |-> w.id] : c \in w.clear.old}
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, opens, opening,
                   reg, grace, rereg, fence, inc, purger, budget, ghost, flags>>
    /\ Takes(IF ClearsReread THEN {w.n} ELSE {}, w.i)

\* A clear's punch lands whenever its chunk is still at its version, its sender live or not.
LandClear(p) ==
    /\ p \in punches /\ p.term = 0
    /\ ApplyPunch(p.i, p.c, p.lo)
    /\ punches' = Refused(punches \ {p}, p.i, p.c)
    /\ writes' = Outdated({IF x.id = p.w THEN [x EXCEPT !.clear.old = @ \ {p.c}] ELSE x : x \in writes}, p.i, p.c)
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, seen, entry, opens, opening, reg, grace,
                   rereg, held, fence, inc, purger, budget, ghost>>

\* One told that a chunk had moved on, or whose node took other attributes since, starts over.
ClearAgain(w) ==
    /\ w \in writes /\ w.clear.st # "no" /\ Live(w.n)
    /\ w.clear.av # Held(w.n, w.i)[3] \/ (w.clear.st = "sent" /\ w.clear.late /\ w.clear.old = {})
    /\ Clears(w, NoClear)
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, held, fence, inc, purger, budget, ghost, flags>>

\* A raise over a gap first reads the gap, with no purge pending, and a write that needs them the
\* attributes beside it. Bytes there are a live node's claims or stale, which it cannot tell apart, so
\* it settles the file (Settle), unless the size it read covers them: then it looks again from there.
\* bad is history: the stale bytes on disk as the raise began, or as it first looked at them, which it
\* must not show. A byte that lands or whose writer dies later may show, as a write that came after.
Looked(w, h) ==
    LET found == {b \in Unseen(w, h) : data[w.i][b] = 1 /\ SettleGap}
        now == IF Unread(w, h) THEN Current(w.i) ELSE h
    IN [w EXCEPT !.look = IF \E b \in found : b >= Reach(w.n, w.i, now) THEN "dirty" ELSE "clean",
                 !.seen = IF found = {} THEN Covered(w, h) ELSE @,
                 !.fresh = @ \/ Unread(w, h),
                 !.bad = {b \in @ : data[w.i][b] = 1} \cup (Bad(w) \ w.seen)]
Look(w) ==
    /\ w \in writes /\ w.st \in {"raise", "up"} /\ w.look \notin {"dirty", "settling"} /\ Live(w.n) /\ Free(w.n, w.i)
    /\ ~gone[w.i] /\ entry[w.i] = None /\ ~MayRaise(w)
    /\ writes' = (writes \ {w}) \cup {[Looked(w, Held(w.n, w.i)) EXCEPT !.av = IF w.st = "up" THEN Held(w.n, w.i)[3] ELSE @]}
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, inc, purger, budget, ghost, flags>>
    /\ Takes(IF Unread(w, Held(w.n, w.i)) THEN {w.n} ELSE {}, w.i)

\* To settle, it puts a purge entry from the size over the chunks past it, as a truncate to the
\* same size does, but one whose drain has each node answer its mark and cut nothing, and whose
\* punches start at the highest. The transaction checks the attributes the node holds; if they
\* changed, it reads them and looks again. Once its entry is gone, its gap holds nothing stale in the
\* chunks the allocation had. One that a node sent before its lease ended may commit later, as a raise
\* may, and its write or truncate goes no further. If a truncate took the chunks it looked at, and the node
\* has the new attributes, no chunk is left past the size: it puts no entry and starts over
\* (SettlesSpace). A negative configuration replaces that with Not.
SettlesSpace == TRUE
Settle(w) ==
    /\ w \in writes /\ w.look = "dirty" /\ Free(w.n, w.i)
    /\ ~gone[w.i] /\ entry[w.i] = None
    /\ IF Held(w.n, w.i)[3] # aver[w.i] \/ (~Live(w.n) /\ w.av # aver[w.i])
       THEN /\ writes' = (writes \ {w}) \cup (IF Live(w.n) THEN {[w EXCEPT !.look = "no"]} ELSE {})
            /\ UNCHANGED <<entry, aver>>
       ELSE IF SettlesSpace /\ {c \in alloc[w.i] : size[w.i] < (c + 1) * ChunkBytes} = {}
       THEN /\ writes' = (writes \ {w}) \cup (IF Live(w.n) THEN {[w EXCEPT !.look = "no", !.seen = {}, !.fresh = FALSE]} ELSE {})
            /\ UNCHANGED <<entry, aver>>
       ELSE /\ entry' = [entry EXCEPT ![w.i] = <<size[w.i], {c \in alloc[w.i] : size[w.i] < (c + 1) * ChunkBytes}, TRUE>>]
            /\ aver' = [aver EXCEPT ![w.i] = @ + 1]
            /\ writes' = (writes \ {w}) \cup
                          (IF Live(w.n) THEN {[w EXCEPT !.look = "settling", !.seen = Covered(w, Current(w.i)), !.fresh = HoldsAttrs]} ELSE {})
    /\ UNCHANGED <<size, alloc, linked, orphan, gone, data, exists, seen, punches, opens,
                   opening, reg, grace, rereg, fence, inc, purger, budget, ghost, flags>>
    /\ Takes(IF Live(w.n) THEN {w.n} ELSE {}, w.i)

\* An extending write commits the new size with a check on the attributes it read, then
\* is acknowledged. It waits for a pending purge over its range. If the check fails, a live
\* node reads again and commits later what it still claims, which the drain cut if a truncate
\* took the byte; one whose lease ran out sends no new transaction, and its claim ends.
CommitSize(w) ==
    /\ w \in writes /\ w.st = "size" /\ Free(w.n, w.i)
    /\ IF gone[w.i]
       THEN writes' = writes \ {w} /\ UNCHANGED <<size, aver, ghost, flags>>
       ELSE /\ ~(ExtendFinishesPurge /\ Overlaps(entry[w.i], size[w.i], w.b + 1))
            /\ IF aver[w.i] # w.av
               THEN /\ writes' = IF Live(w.n) THEN (writes \ {w}) \cup {[w EXCEPT !.av = aver[w.i]]}
                                 ELSE writes \ {w}
                    /\ UNCHANGED <<size, aver, ghost, flags>>
               ELSE /\ size' = [size EXCEPT ![w.i] = Max(@, w.b + 1)]
                    /\ aver' = [aver EXCEPT ![w.i] = @ + 1]
                    /\ ghost' = [ghost EXCEPT !.acked[w.i][w.b] = TRUE]
                    /\ flags' = [flags EXCEPT !.lost = @ \/ data[w.i][w.b] = 0,
                                              !.exposed = @ \/ Exposes(data, w.i, size[w.i], w.b) \/ ShowsStale(w)]
                    /\ writes' = writes \ {w}
    /\ UNCHANGED <<alloc, linked, orphan, gone, data, exists, seen, entry, punches, opens,
                   opening, reg, grace, rereg, fence, inc, purger, budget>>
    /\ Takes(IF gone[w.i] THEN {} ELSE {w.n}, w.i)

\* A truncate may set the size the file has. A configuration whose behaviors need none replaces
\* this with NoSameSizeTruncate to stay within its budget.
SameSizeTruncate == TRUE
NoSameSizeTruncate == FALSE

\* truncate() down, or to the size it has: one transaction commits the new size, the allocation
\* cut to the new end and a purge entry from the new size over the chunks it held, merged into a
\* pending one; to the same size it cuts the bytes writes landed past it. One that frees no chunk, with
\* none pending, puts no entry, so no node is drained and each may go on holding the old size.
TruncateDown(i, s) ==
    /\ ~gone[i] /\ budget.t > 0 /\ (s < size[i] \/ (SameSizeTruncate /\ s = size[i]))
    /\ LET start == IF TruncEntryAtByte THEN s ELSE CeilChunk(s) * ChunkBytes
                  cs == {c \in alloc[i] : start < (c + 1) * ChunkBytes}
       IN \E more \in Fills(entry[i], start, cs) :
             entry' = [entry EXCEPT ![i] = IF @ = None /\ cs = {} THEN None ELSE Merge(@, start, cs \cup more)]
    /\ size' = [size EXCEPT ![i] = s]
    /\ alloc' = [alloc EXCEPT ![i] = {c \in @ : c < CeilChunk(s)}]
    /\ aver' = [aver EXCEPT ![i] = @ + 1]
    /\ ghost' = [ghost EXCEPT
                   !.cut[i] = [b \in Bytes |-> @[b] \/ (b >= s /\ data[i][b] = 1)],
                   !.acked[i] = [b \in Bytes |-> @[b] /\ b < s],
                   !.trunc[i] = Made(aver[i] + 1),
                   !.since[i] = IF HoldsAttrs /\ entry'[i] # None /\ (entry[i] = None \/ entry[i][3]) THEN aver[i] + 1 ELSE @]
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ UNCHANGED <<linked, orphan, gone, data, exists, seen, writes, punches, opens, opening, reg,
                   grace, rereg, fence, inc, purger, flags, held>>

\* truncate() up, from any node: with no purge pending it looks at its gap, and commits the size
\* once it may, again with none pending. One that finds the file as long already ends. One that a node
\* sent before its lease ended may commit later, if the attributes are those it last looked at.
TruncateUp(n, i, s) ==
    /\ ~gone[i] /\ budget.t > 0 /\ s > size[i] /\ Ready(n) /\ Free(n, i)
    /\ ~(ExtendFinishesPurge /\ entry[i] # None)
    /\ LET w0 == [id |-> MaxWrites + budget.t, n |-> n, i |-> i, b |-> s - 1, ext |-> TRUE,
                        av |-> aver[i], made |-> 0, dead |-> FALSE, look |-> "no", seen |-> {}, fresh |-> FALSE, bad |-> {}, clear |-> NoClear, st |-> "up"]
           w == IF MustLook(w0, Current(i)) THEN Looked(w0, Current(i)) ELSE [w0 EXCEPT !.bad = Bad(w0)]
       IN IF ~Looks
          THEN /\ size' = [size EXCEPT ![i] = s]
               /\ aver' = [aver EXCEPT ![i] = @ + 1]
               /\ flags' = [flags EXCEPT !.exposed = @ \/ Exposes(data, i, size[i], s)]
               /\ UNCHANGED writes
          ELSE /\ writes' = writes \cup {w}
               /\ UNCHANGED <<size, aver, flags>>
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ UNCHANGED <<alloc, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, inc, purger, ghost>>
    /\ Takes({n}, i)

CommitUp(w) ==
    /\ w \in writes /\ w.st = "up" /\ Free(w.n, w.i)
    /\ IF gone[w.i] \/ w.b < size[w.i] \/ (~Live(w.n) /\ w.av # aver[w.i])
       THEN writes' = writes \ {w} /\ UNCHANGED <<size, aver, flags>>
       ELSE /\ ~(ExtendFinishesPurge /\ entry[w.i] # None)
            /\ IF Live(w.n) THEN MayRaise(w)
               ELSE ~Looks \/ (w.look \notin {"dirty", "settling"} /\ ~MustLook(w, Current(w.i)))
            /\ IF Live(w.n) /\ Held(w.n, w.i)[3] # aver[w.i]
               THEN UNCHANGED <<writes, size, aver, flags>>
               ELSE /\ writes' = writes \ {w}
                    /\ flags' = [flags EXCEPT !.exposed = @ \/ Exposes(data, w.i, size[w.i], w.b + 1)
                                                              \/ ShowsStale([w EXCEPT !.bad = Answers(w)])]
                    /\ size' = [size EXCEPT ![w.i] = w.b + 1]
                    /\ aver' = [aver EXCEPT ![w.i] = @ + 1]
    /\ UNCHANGED <<alloc, linked, orphan, gone, data, exists, seen, entry, punches, opens,
                   opening, reg, grace, rereg, fence, inc, purger, budget, ghost>>
    /\ Takes(IF gone[w.i] \/ ~Live(w.n) THEN {} ELSE {w.n}, w.i)

\* A file with no chunk and no entry pending leaves none.
Frees(i) == \E more \in Fills(entry[i], 0, alloc[i]) :
    entry' = [entry EXCEPT ![i] = IF @ = None /\ alloc[i] = {} THEN None ELSE Merge(@, 0, alloc[i] \cup more)]
CutAll(i) == [ghost EXCEPT !.cut[i] = [b \in Bytes |-> @[b] \/ data[i][b] = 1],
                           !.acked[i] = [b \in Bytes |-> FALSE]]

\* Removing the last link makes the inode an orphan, which the owner frees once no node has
\* it open: the unlink's transaction cannot ask the owner, whose registry is not replicated, and
\* an open the owner registers between the unlink's proposal and its apply would be missed.
Unlink(i) ==
    /\ linked[i] /\ budget.u > 0
    /\ linked' = [linked EXCEPT ![i] = FALSE]
    /\ budget' = [budget EXCEPT !.u = @ - 1]
    /\ IF OrphanWhileOpen
       THEN /\ orphan' = [orphan EXCEPT ![i] = TRUE]
            /\ UNCHANGED <<gone, entry, ghost>>
       ELSE /\ gone' = [gone EXCEPT ![i] = TRUE]
            /\ Frees(i)
            /\ ghost' = CutAll(i)
            /\ UNCHANGED orphan
    /\ UNCHANGED <<size, alloc, aver, data, exists, seen, writes, punches, opens, opening, reg,
                   grace, rereg, fence, inc, purger, flags, held>>

\* The owner moves an orphan to the purge list once no node has it open, and only after
\* its grace period.
FreeOrphan(i) ==
    /\ orphan[i] /\ reg[i] = {}
    /\ ~(OrphanAfterGrace /\ grace)
    /\ orphan' = [orphan EXCEPT ![i] = FALSE]
    /\ gone' = [gone EXCEPT ![i] = TRUE]
    /\ Frees(i)
    /\ ghost' = CutAll(i)
    /\ UNCHANGED <<size, alloc, aver, linked, data, exists, seen, writes, punches, opens,
                   opening, reg, grace, rereg, fence, inc, purger, budget, flags, held>>

-----------------------------------------------------------------------------
\* Sessions, the owner and crashes.

\* The asks of the drains of is that ended, and may still arrive. One of a settle's drops nothing.
Late(asks, is) == {[a EXCEPT !.late = @ \/ a.i \in is] : a \in {x \in asks : x.i \notin is \/ x.cut}}
Forgets(n) == [purger EXCEPT !.at[n] = [i \in Inodes |-> None]]

\* The control plane commits a fence of n's session (its lease has run out, so n issues
\* nothing new), storage nodes apply it, and it is committed as acknowledged. A storage node
\* cut off from the control plane is marked down, which counts as its acknowledgment, and
\* applies the fence once it reaches the control plane again; meanwhile it still takes the
\* session's writes.
FenceCommit(n) ==
    /\ fence[n] = "live" /\ budget.f > 0
    /\ fence' = [fence EXCEPT ![n] = "committed"]
    /\ budget' = [budget EXCEPT !.f = @ - 1]
    /\ reg' = IF ReleaseOnAck THEN reg ELSE [i \in Inodes |-> reg[i] \ {n}]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, grace, rereg, inc, purger, ghost, flags, held>>

FenceApply(n) ==
    /\ fence[n] \in {"committed", "down"}
    /\ fence' = [fence EXCEPT ![n] = IF @ = "committed" THEN "applied" ELSE "acked"]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, reg, grace, rereg, inc, purger, budget, ghost, flags, held>>

\* Once acknowledged, the session leaves the table, and owners drop its opens. A MetaStore
\* transaction it sent before its lease ended can still commit: the group's leader took it before
\* its table showed the fence, and it applies after. A leader whose table shows the fence refuses
\* one (models/sessions/sessions_txn.tla), a rule the purge does not rely on: here one may come at
\* any later time.
FenceAck(n) ==
    /\ fence[n] \in {"applied", "committed"}
    /\ fence' = [fence EXCEPT ![n] = IF @ = "applied" THEN "acked" ELSE "down"]
    /\ reg' = [i \in Inodes |-> reg[i] \ {n}]
    /\ opens' = [opens EXCEPT ![n] = {}]
    /\ opening' = [opening EXCEPT ![n] = [i \in Inodes |-> "no"]]
    /\ writes' = IF fence[n] = "applied" THEN {w \in writes : w.n # n \/ w.st \in {"raise", "size", "up"}}
                 ELSE writes
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   grace, rereg, inc, budget, ghost, flags>>
    /\ purger' = Forgets(n)
    /\ held' = [held EXCEPT ![n] = [i \in Inodes |-> NoAttrs]]

\* The inode owner fails over: its open registry and its drains are lost, an answer to one names
\* a term that ended, and a grace period starts.
OwnerFailover ==
    /\ budget.o > 0
    /\ reg' = [i \in Inodes |-> {}]
    /\ grace' = TRUE
    /\ rereg' = {}
    /\ purger' = [purger EXCEPT !.drain = [i \in Inodes |-> None], !.answers = {}, !.asks = Late(@, Inodes)]
    /\ budget' = [budget EXCEPT !.o = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, fence, inc, ghost, flags, held>>

\* A live session re-registers its open files with the new owner, and marks each open whose
\* answer it awaits, which an owner that failed since may have sent.
Reregister(n) ==
    /\ grace /\ n \notin rereg /\ Live(n)
    /\ reg' = [i \in Inodes |-> IF i \in opens[n] THEN reg[i] \cup {n} ELSE reg[i]]
    /\ opening' = [opening EXCEPT ![n] = [i \in Inodes |->
                      IF opening[n][i] = "answer" THEN "changed" ELSE opening[n][i]]]
    /\ rereg' = rereg \cup {n}
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, grace, fence, inc, purger, budget, ghost, flags, held>>

\* The grace period ends once every session in the table re-registered or left it.
EndGrace ==
    /\ grace
    /\ GraceUntilReregistered => \A n \in Nodes : n \in rereg \/ Acked(n)
    /\ grace' = FALSE
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, reg, rereg, fence, inc, purger, budget, ghost, flags, held>>

\* A daemon crash loses the writes it had not yet sent. Its chunk writes already sent can still
\* land. Its successor resumes the session and the open handles under a new incarnation.
CrashDaemon(n) ==
    /\ budget.c > 0 /\ ~Acked(n)
    /\ writes' = {w \in writes : w.n # n} \cup
                 {[w EXCEPT !.dead = TRUE] : w \in {x \in writes : x.n = n /\ x.st = "land"}}
    /\ inc' = [inc EXCEPT ![n] = IF IncarnationFence THEN "fencing" ELSE "ok"]
    /\ budget' = [budget EXCEPT !.c = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, ghost, flags>>
    /\ purger' = Forgets(n)
    /\ held' = IF HoldsAttrs THEN [held EXCEPT ![n] = [i \in Inodes |-> IF i \in opens[n] \/ opening[n][i] # "no" THEN Current(i) ELSE NoAttrs]] ELSE held

\* The successor's incarnation is committed in the session table, every storage node
\* applies it and rejects the old incarnation's writes from then on, queued ones included,
\* and the version is acknowledged.
FenceIncarnation(n) ==
    /\ inc[n] = "fencing"
    /\ inc' = [inc EXCEPT ![n] = "ok"]
    /\ writes' = {w \in writes : w.n # n \/ ~w.dead}
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, purger, budget, ghost, flags, held>>

-----------------------------------------------------------------------------
\* The purger: the slot's shard leader works through the purge list, with up to
\* PurgeWindow punches of an entry in flight.
PurgeWindow == 2

\* An inode's owner, the slot's shard leader too, drains it before its entry runs: every node in
\* its open registry answers once each chunk write it sent under older attributes has returned,
\* and holds its next extension until the entry is gone. A cut's drain takes the node's claims
\* past the size; a settle's has it answer its mark, which then stays as it is. In its grace
\* period an owner does not know who has the file open, and a deleted file has no one to ask.
DrainedOf(n, i, av) == ~\E w \in writes : w.n = n /\ w.i = i /\ w.st = "land" /\ w.av < av
NodeDrained(n, i) == DrainedOf(n, i, aver[i])
Drained(i) == \/ ~DrainBeforePurge \/ gone[i]
              \/ ~(DrainAfterGrace /\ grace) /\ \A n \in reg[i] : NodeDrained(n, i)
\* A claim a settle's drain dropped is a write no commit will cover. A negative configuration replaces
\* SettleCuts with SettleCutting.
SettleCuts == FALSE
SettleCutting == TRUE
Cut(ws, i, ns) ==
    {w \in ws : ~(CutAtDrain /\ w.i = i /\ (~entry[i][3] \/ SettleCuts) /\ w.st = "size" /\ w.b >= size[i] /\ w.n \in ns)}
DropsClaim == \E w \in writes : w \notin writes' /\ entry[w.i][3]

\* The ask names the version the attributes have as the drain begins, and whether the entry is a cut.
Begun(i) == purger.drain[i] # None /\ purger.drain[i].en = entry[i]
DrainStart(i) ==
    /\ DrainInSteps /\ ~purger.on /\ entry[i] # None /\ ~gone[i]
    /\ ~(DrainAfterGrace /\ grace)
    /\ ~Begun(i)
    /\ purger' = [purger EXCEPT !.drain[i] = [en |-> entry[i], av |-> aver[i], wait |-> reg[i], mark |-> 0],
                    !.answers = IF DrainAnswerNamed THEN {a \in @ : a.i # i} ELSE @,
                    !.asks = Late(@, {i}) \cup
                             {[n |-> n, i |-> i, av |-> aver[i], cut |-> ~entry[i][3], late |-> FALSE] : n \in reg[i]}]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags, held>>

\* The owner asks a node again until it counts its answer, and an ask may arrive long after its drain
\* ended: so a node may take one twice, or first once it closed the file, opened it again and wrote. The
\* old owner's ask may come before it registers its open again with the new one. An answer with the file closed
\* claims and cuts nothing: it is no step here.
\* It answers its mark once the chunk writes it sent have returned.
DrainAnswer(k) ==
    /\ k \in purger.asks /\ (k.n \in reg[k.i] \/ k.i \in opens[k.n]) /\ Ready(k.n) /\ Free(k.n, k.i) /\ NodeDrained(k.n, k.i)
    /\ purger' = [purger EXCEPT !.at[k.n][k.i] = k,
                    !.answers = IF k.late THEN @ ELSE @ \cup {[n |-> k.n, i |-> k.i, mark |-> Mark(k.n, k.i)]}]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags, held>>

Counted(a) ==
    IF a \in purger.answers /\ purger.drain[a.i] # None /\ a.n \in purger.drain[a.i].wait
    THEN [purger EXCEPT !.drain[a.i].wait = @ \ {a.n}, !.drain[a.i].mark = Max(@, a.mark)]
    ELSE purger

\* The owner counts an answer, and its reply is lost with the connection: the node sends the answer
\* again, and may hear only once the purge ended.
DrainTake(a) ==
    /\ Counted(a) # purger /\ purger' = Counted(a)
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags, held>>

\* The claims past the size a node drops as it hears the reply to its answer to ask k: of writes sent
\* under attributes older than the ones the drain began with. A write sent before the truncate is one,
\* whenever the reply comes; a write after the purge is none, whenever the ask came, as an extension
\* waits for the purge and its node takes the attributes the truncate left first. Negative
\* configurations replace Drops with a rule that goes by the entry the reply shows, one that drops
\* at every ask, and that one with an ask taken once.
Drops(w, k) == (k.cut \/ SettleCuts) /\ w.made < k.av
DropsByEntry(w, k) == entry[k.i] # None /\ ~entry[k.i][3]
DropsAtAnAsk(w, k) == k.cut
AskRepeats == TRUE
AskedOnce == FALSE
Dropped(k) == {w \in writes : CutAtDrain /\ w.n = k.n /\ w.i = k.i /\ w.st = "size" /\ Drops(w, k)}

\* It hears the reply, and takes the file's attributes from it in the same step: a node that held
\* those with its old claims would show what a truncate cut. A claim of a write sent since the last
\* truncate is an acknowledged write that nothing cut. One the size covers needs no commit.
DrainHeard(n, i) ==
    LET k == purger.at[n][i]
        now == Counted([n |-> n, i |-> i, mark |-> Mark(n, i)])
    IN /\ k # None
       /\ purger' = [now EXCEPT !.at[n][i] = None,
                                !.asks = IF AskRepeats THEN @ ELSE {a \in @ : [a EXCEPT !.late = k.late] # k}]
       /\ writes' = writes \ Dropped(k)
       /\ flags' = [flags EXCEPT !.lost = @ \/ \E w \in Dropped(k) : w.made >= ghost.trunc[i]]
       /\ ghost' = [ghost EXCEPT !.acked[i] = [b \in Bytes |-> @[b] \/ \E w \in Dropped(k) : w.b = b /\ b < size[i] /\ data[i][b] = 1]]
       /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                      opens, opening, reg, grace, rereg, fence, inc, budget>>
       /\ Takes({n}, i)

\* A node that left the registry, its session's fence acknowledged, is waited for no more. With none
\* left the owner drops the drain and its marks: each node's claims ended as it left. A negative
\* configuration replaces Awaited with NoneAwaited.
Awaited(i) == purger.drain[i].wait \cap reg[i]
NoneAwaited(i) == {}
Answered(i) == Begun(i) /\ Awaited(i) = {}
AnswerMark(i) == IF DrainInSteps THEN (IF purger.drain[i] = None \/ reg[i] = {} THEN 0 ELSE purger.drain[i].mark)
                 ELSE SetMax({0} \cup {Mark(n, i) : n \in reg[i]})

\* A chunk whose punch gets no answer: its placement group is short of disks, or no disk left holds its newest
\* copy. A configuration names some; a punch of one never lands. A purger may leave the entry of such a punch
\* on the list and go on with its run (PurgeSkip); where a configuration replaces Skips with Skipping it may
\* leave any entry, as a slow answer looks the same. A negative configuration replaces LeavesStuck with
\* StaysStuck.
\* A punch of a chunk of Slow is answered, but late: the purger leaves its entry too, until its patience, which
\* doubles each time, exceeds the answer's time (MaxLeaves times). A negative configuration replaces
\* PatienceGrows with SamePatience.
Unanswered == {}
FirstOfTwo == {<<2, 0>>}
Slow == {}
FirstOfOne == {<<1, 0>>}
MaxLeaves == 2
PatienceGrows == TRUE
SamePatience == FALSE
Skips == FALSE
Skipping == TRUE
LeavesStuck == TRUE
StaysStuck == FALSE

\* It reads the list and takes a run of pending entries in key order, from any one up to any
\* later one: a bounded read of a long list stops early, and a read that goes on past a long
\* entry which just had its turn starts after it. It leaves out an inode whose drain has not
\* finished, and, for a while, any it left before. An entry as the purger's own record of progress left it was drained before its
\* first punch, and is not drained again: a settle's then starts past every mark.
Resumed(i) == purger.wrote = <<i, entry[i]>>
Pending == {i \in Inodes : entry[i] # None /\ (Resumed(i) \/ gone[i] \/ IF DrainInSteps THEN Answered(i) ELSE Drained(i))}
Runs == IF Skips \/ Unanswered \cup Slow # {} THEN SUBSET Pending \ {{}}
        ELSE {{i \in Pending : lo <= i /\ i <= hi} : lo, hi \in Pending} \ {{}}
Scan ==
    /\ ~purger.on
    /\ \E run \in Runs :
             /\ purger' = [purger EXCEPT !.on = TRUE, !.read = entry, !.run = run,
                              !.done = {}, !.step = 0, !.out = 0,
                              !.mark = [i \in Inodes |->
                                  IF i \in run /\ entry[i][3] /\ SettleKeepsMarks /\ ~Resumed(i)
                                  THEN AnswerMark(i) ELSE 0],
                              !.drain = [i \in Inodes |-> IF i \in run THEN None ELSE @[i]],
                              !.asks = Late(@, run)]
             /\ writes' = IF DrainInSteps THEN writes
                          ELSE {w \in writes : w.i \in run => w \in Cut(writes, w.i, reg[w.i])}
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost>>
    /\ flags' = [flags EXCEPT !.lost = @ \/ DropsClaim]
    /\ held' = IF ~HoldsAttrs \/ DrainInSteps THEN held
               ELSE [n \in Nodes |-> [i \in Inodes |->
                        IF i \in purger'.run /\ ~Resumed(i) /\ ~gone[i] /\ n \in reg[i] THEN Current(i) ELSE held[n][i]]]

\* What the purger punches of entry i: all of it, or a settle's part past the mark.
Work(i) == LET en == purger.read[i] IN <<Max(en[1], purger.mark[i]), en[2], en[3]>>

\* It sends the next punch of the lowest entry of the run it has not finished, tagged with
\* its term, while fewer than PurgeWindow are in flight, and moves to the next entry once
\* every punch of this one completed.
PurgeSend ==
    /\ purger.on /\ purger.run # purger.done
    /\ LET i == SetMin(purger.run \ purger.done)
           en == Work(i)
       IN IF purger.step < NPunches(en)
          THEN /\ purger.out < PurgeWindow
               /\ punches' = punches \cup {[i |-> i, c |-> Nth(en, purger.step),
                                            lo |-> PunchFrom(en, purger.step), term |-> purger.term, old |-> FALSE,
                                            fl |-> {n \in Nodes : Acked(n)}]}
               /\ purger' = [purger EXCEPT !.step = @ + 1, !.out = @ + 1]
          ELSE /\ purger.out = 0
               /\ purger' = [purger EXCEPT !.done = @ \cup {i}, !.step = 0]
               /\ UNCHANGED punches
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags, held>>

\* A punch of the entry it is at is not answered in time: the purger leaves the entry on the list, with its
\* punches in flight, and goes on with the rest of its run. They may land later, while the entry is pending,
\* and one may have landed whose answer is late. It may first record its progress through some of the punches
\* before the first one that did not land.
Waits(i, cs) == \E p \in punches : p.i = i /\ ~p.old /\ p.term = purger.term /\ <<i, p.c>> \in cs
PurgeSkip ==
    /\ LeavesStuck /\ purger.on /\ purger.run # purger.done
    /\ LET i == SetMin(purger.run \ purger.done)
           left == purger.run \ {i}
           en == Work(i)
           out == {p.c : p \in {q \in punches : q.i = i /\ ~q.old /\ q.term = purger.term}}
           landed == {s \in 1 .. purger.step : s < NPunches(en) /\ \A c \in out : Nth(en, s) <= c}
           slow == ~Skips /\ ~Waits(i, Unanswered)
       IN /\ slow => Waits(i, Slow) /\ (PatienceGrows => purger.left < MaxLeaves)
          /\ \E s \in {0} \cup (IF entry[i] = purger.read[i] THEN landed ELSE {}) :
                LET new == <<Nth(en, s) * ChunkBytes, {d \in en[2] : d >= Nth(en, s)}, en[3]>>
                IN /\ entry' = IF s # 0 THEN [entry EXCEPT ![i] = new] ELSE entry
                   /\ purger' = [purger EXCEPT !.run = left, !.step = 0, !.out = 0, !.on = left # {},
                                    !.wrote = IF s # 0 THEN <<i, new>> ELSE @,
                                    !.left = IF slow /\ PatienceGrows THEN @ + 1 ELSE @]
    /\ punches' = {IF p.term = purger.term THEN [p EXCEPT !.old = TRUE] ELSE p : p \in punches}
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, writes,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags, held>>

\* The purger's host gives up a punch it left before it sends another of the chunk, which so names a higher
\* oldest request: a primary that ordered that one answers a late copy of the first stale, and a new
\* primary does too, as the placement group's resend records travel with it. A negative configuration
\* replaces OldStale with OldLands.
OldStale == TRUE
OldLands == FALSE
MadeStale(p) == IF OldStale /\ ~p.old THEN {q \in punches : q.old /\ q.i = p.i /\ q.c = p.c /\ q.term = p.term} ELSE {}

\* A punch reaches its primary, which rejects it if it has seen a newer purger term. It
\* fetches the session table first if it lacks a fence acknowledged when the punch was sent.
PunchLand(p) ==
    /\ p \in punches /\ p.term # 0 /\ <<p.i, p.c>> \notin Unanswered
    /\ LET lands == ~(PurgerTermFence /\ p.term < seen[p.i][p.c]) /\ exists[p.i][p.c]
           others == punches \ ({p} \cup MadeStale(p))
       IN /\ punches' = IF lands THEN Refused(others, p.i, p.c) ELSE others
          /\ writes' = IF lands THEN Outdated(writes, p.i, p.c) ELSE writes
    /\ fence' = IF PunchFloor THEN [n \in Nodes |-> IF n \in p.fl /\ fence[n] = "down" THEN "acked" ELSE fence[n]]
                ELSE fence
    /\ IF PurgerTermFence /\ p.term < seen[p.i][p.c]
       THEN UNCHANGED <<data, exists, seen, flags>>
       ELSE /\ ApplyPunch(p.i, p.c, p.lo)
            /\ seen' = [seen EXCEPT ![p.i][p.c] = Max(@, p.term)]
    /\ purger' = IF purger.on /\ p.term = purger.term /\ ~p.old THEN [purger EXCEPT !.out = @ - 1] ELSE purger
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, entry, opens, opening, reg,
                   grace, rereg, inc, budget, ghost, held>>

\* Through a long entry it records progress: the entry, checked to still hold what it read,
\* is rewritten to start at the next chunk to punch, so a successor resumes there. It then
\* punches on, or goes back to the list, so that other entries are not held up behind all of
\* a long one. A failed check sends it back to the list.
RecordProgress ==
    /\ purger.on /\ purger.run # purger.done
    /\ ProgressAfterPunch => purger.out = 0
    /\ LET i == SetMin(purger.run \ purger.done)
           en == Work(i)
           new == <<Nth(en, purger.step) * ChunkBytes, {c \in en[2] : c >= Nth(en, purger.step)}, en[3]>>
       IN /\ 0 < purger.step /\ purger.step < NPunches(en)
          /\ IF entry[i] = purger.read[i]
             THEN /\ entry' = [entry EXCEPT ![i] = new]
                  /\ purger' \in {[purger EXCEPT !.read[i] = new, !.step = 0, !.wrote = <<i, new>>],
                                  [purger EXCEPT !.on = FALSE, !.wrote = <<i, new>>]}
             ELSE /\ purger' = [purger EXCEPT !.on = FALSE]
                  /\ UNCHANGED entry
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, writes, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags, held>>

\* Removing a run forgets the record of progress of any entry in it: the file may grow and be cut
\* to an equal entry, which is another truncate's and owes its own drain. A negative configuration
\* replaces this with ForgetFirstOnly.
Forgotten(run) == run
ForgetFirstOnly(run) == {SetMin(run)}

\* An entry the purger read and did not finish: not drained, or left. The run's removal spares it. A
\* negative configuration replaces Spared with SparedNone.
Spared(i) == purger.read[i] # None /\ i \notin purger.run
SparedNone(i) == FALSE

\* It removes the consumed run in one transaction, a range for each stretch between the entries it
\* spares, checking that each entry still holds what it read and that each gap between them is empty. A
\* failed check removes nothing, and the purger reads the list again.
RemoveRun ==
    /\ purger.on /\ purger.out = 0 /\ purger.run = purger.done
    /\ LET inRun == {i \in Inodes : \E lo, hi \in purger.run :
                        lo <= i /\ i <= hi /\ ~\E j \in Inodes : lo < j /\ j < hi /\ Spared(j)}
           ok == \A i \in inRun : entry[i] = purger.read[i]
       IN IF ~CheckedRemoval \/ ok
          THEN /\ entry' = [i \in Inodes |-> IF i \in inRun THEN None ELSE entry[i]]
               /\ writes' = {IF w.i \in inRun /\ entry[w.i] # None
                                 /\ (w.look = "settling" \/ (w.look = "dirty" /\ ~HoldsAttrs))
                              THEN [w EXCEPT !.look = "clean", !.bad = {b \in @ : data[w.i][b] = 1}]
                              ELSE w : w \in writes}
          ELSE UNCHANGED <<entry, writes>>
    /\ purger' = [purger EXCEPT !.on = FALSE,
                     !.wrote = IF @ # None /\ @[1] \in Forgotten(purger.run) THEN None ELSE @]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags, held>>

\* The purger's shard leader crashes or loses its term; the next leader, in a newer term,
\* starts again from the list, where each entry holds the progress recorded through it. A
\* punch the old one sent can still arrive. A leader whose lease lapsed, and one of whose punches
\* failed, drops its run too and starts again in the same term, its record of progress kept: its
\* later punches are sent under higher request IDs, below which a primary takes none it has not
\* taken, as it takes none of an older term. So a term here is a Raft term and a client of it.
CrashPurger ==
    /\ purger.on /\ budget.c > 0
    /\ \E kept \in {None, purger.wrote} : purger' = [purger EXCEPT !.on = FALSE, !.term = @ + 1, !.out = 0, !.wrote = kept]
    /\ budget' = [budget EXCEPT !.c = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, reg, grace, rereg, fence, inc, ghost, flags, held>>

\* A chunk's primary changes, or its store restarts: the new one has seen no purger term. Under
\* its lease rule a purger sends and resends a punch only while its lease holds, and its host
\* drops the term's client once that lease ends, so a punch of a term older than the purger's
\* was sent before the newer term read the list and dies with its connection to the old
\* primary; one of the purger's own term is resent to the new primary. Without the rule an
\* older term's punch is resent there too.
PrimaryChange(i, c) ==
    /\ budget.p > 0 /\ seen[i][c] # 0
    /\ seen' = [seen EXCEPT ![i][c] = 0]
    /\ punches' = IF PurgerLease
                  THEN {p \in punches : ~(p.i = i /\ p.c = c /\ p.term \in 1 .. purger.term - 1)}
                  ELSE punches
    /\ budget' = [budget EXCEPT !.p = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, entry, writes, opens,
                   opening, reg, grace, rereg, fence, inc, purger, ghost, flags, held>>

-----------------------------------------------------------------------------

Next ==
    \/ \E n \in Nodes, i \in Inodes : Open(n, i) \/ Close(n, i)
    \/ \E n \in Nodes, i \in Inodes, b \in WriteOffsets : StartWrite(n, i, b)
    \/ \E w \in writes : Raise(w) \/ Land(w) \/ WriteFails(w) \/ Look(w) \/ Settle(w)
                         \/ CommitSize(w) \/ CommitUp(w)
                         \/ Peek(w) \/ SendClears(w) \/ ClearAgain(w)
    \/ \E i \in Inodes, s \in TruncSizes : TruncateDown(i, s) \/ \E n \in Nodes : TruncateUp(n, i, s)
    \/ \E i \in Inodes : Unlink(i) \/ FreeOrphan(i)
    \/ \E n \in Nodes : \/ FenceCommit(n) \/ FenceApply(n) \/ FenceAck(n)
                        \/ Reregister(n) \/ CrashDaemon(n) \/ FenceIncarnation(n)
                        \/ \E i \in Inodes : Register(n, i) \/ Answer(n, i)
    \/ OwnerFailover \/ EndGrace
    \/ \E i \in Inodes : DrainStart(i) \/ \E n \in Nodes : DrainHeard(n, i)
    \/ \E k \in purger.asks : DrainAnswer(k)
    \/ \E a \in purger.answers : DrainTake(a)
    \/ Scan \/ PurgeSend \/ PurgeSkip \/ RecordProgress \/ RemoveRun \/ CrashPurger
    \/ \E p \in punches : PunchLand(p) \/ LandClear(p)
    \/ \E i \in Inodes, c \in ChunkIds : PrimaryChange(i, c)

Spec == Init /\ [][Next]_vars

\* Liveness needs the purger to keep running, and its punches and the chunk writes a drain
\* waits for to arrive, an owner's grace period to end and a fence to be acknowledged.
FairSpec ==
    /\ Spec
    /\ WF_vars(Scan) /\ WF_vars(PurgeSend) /\ WF_vars(RemoveRun)
    /\ WF_vars(\E p \in punches : PunchLand(p))
    /\ WF_vars(\E w \in writes : Land(w))
    /\ WF_vars(EndGrace) /\ \A n \in Nodes : WF_vars(Reregister(n)) /\ WF_vars(FenceApply(n)) /\ WF_vars(FenceAck(n))

\* A purger that comes back to each entry it may run, as its passes over the list do.
FairTurnsSpec == FairSpec /\ WF_vars(PurgeSkip) /\ \A i \in Inodes : SF_vars(Scan /\ i \in purger'.run)

\* Daemons are interchangeable; ci configurations check up to their permutations.
NodeSymmetry == Permutations(Nodes)

-----------------------------------------------------------------------------
\* Properties.

TypeOK ==
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]

\* An interrupted purge reruns safely: running an entry again after any prefix of its
\* punches never fails, so it ends as a single run would.
RerunSafe == ~flags.rerunFailed

\* A purge never deletes newer data: no acknowledged byte is zeroed except by a truncate
\* or unlink that cut it, and an extending write's byte is on disk when it is acknowledged.
NeverDeletesNewer == ~flags.lost

\* Once a file's purge has run, no byte a truncate or unlink cut off is non-zero on disk. In a restored
\* file the bytes that no read reaches, in chunks outside its allocation, may be.
TruncatedBytesZero ==
    \A i \in Inodes :
        entry[i] = None
            => \A b \in Bytes : ~(ghost.cut[i][b] /\ data[i][b] = 1 /\ ~Hidden(i, b))

\* An extension never exposes a byte a truncate cut off, one a write that read an older size
\* landed past the size, nor one left there before it began by a write no node will commit.
ExtensionNeverExposes == ~flags.exposed

\* A node shows its writes past the size it holds at once, so the bytes that were stale in their gap
\* as they began read as zeros there before any commit, and so do the bytes a truncate cut there since,
\* once the node holds its attributes: every node reads the gap on the disks, where they stay until the purge.
\* Once the node holds the attributes of a truncate whose purge is pending, its reads end at Served; one that
\* holds older ones does not look at the entry, so it is promised zeros up to its mark.
OwnGapReadsZeros ==
    /\ \A w \in writes : w.st = "size" /\ Live(w.n) =>
          \A b \in w.bad : \/ b < Held(w.n, w.i)[1] \/ data[w.i][b] = 0
                           \/ (b >= Served(w.n, w.i) /\ Held(w.n, w.i)[3] >= ghost.since[w.i])
    /\ \A n \in Nodes, i \in Inodes : Live(n) /\ i \in opens[n] /\ Held(n, i) = Current(i) =>
          ~\E b \in Bytes : InRange(b, size[i], Served(n, i)) /\ ghost.cut[i][b] /\ data[i][b] = 1 /\ ~Hidden(i, b)

\* A node reads its own acknowledged write to its end, though it has not committed it, if it sent it under the
\* attributes of the file's last truncate or later ones: no truncate cut it. The drain's steps tell which.
ReadsOwnWrites == DrainInSteps =>
    \A w \in writes : w.st = "size" /\ Live(w.n) /\ ~gone[w.i] /\ w.made >= ghost.trunc[w.i] =>
        w.b < size[w.i] \/ w.b < Served(w.n, w.i)

\* A drain whose steps ended has drained every node with the file open of what it sent before the drain
\* began, and heard each one's mark. A commit made since moves the version on, and leaves in flight
\* writes that are no older than the entry.
DrainStepsHold ==
    \A i \in Inodes : entry[i] # None /\ Answered(i) =>
        \A n \in reg[i] : /\ DrainedOf(n, i, purger.drain[i].av)
                          /\ entry[i][3] => Mark(n, i) <= Max(size[i], purger.drain[i].mark)

\* Every purge entry names space to free. The code's older versions cannot read one that names none, and
\* a file whose entry can't be read is stuck: no truncate of it goes through, and no extension.
EntriesNameSpace == \A i \in Inodes : entry[i] # None => NPunches(entry[i]) > 0

\* Once a deleted inode's purge has settled, none of its chunks remains.
NoChunkOfDeletedInode ==
    \A i \in Inodes : (gone[i] /\ entry[i] = None) => \A c \in ChunkIds : ~exists[i][c]

\* An orphaned inode is never freed while a live session has it open.
OrphanNotFreedWhileOpen == \A i \in Inodes : gone[i] => \A n \in Nodes : i \notin opens[n]

\* Every purge entry is eventually removed, but those whose file has a chunk that never answers.
PurgeSettles == \A i \in Inodes : (\A c \in ChunkIds : <<i, c>> \notin Unanswered) => [](entry[i] # None => <>(entry[i] = None))

=============================================================================
