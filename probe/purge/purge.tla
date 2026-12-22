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

EXTENDS Naturals, FiniteSets, TLC
D_(i, p_, q_) == IF TLCGet(5000 + i) = 1 THEN TRUE ELSE IF p_ = q_ THEN TRUE ELSE TLCSet(5000 + i, 1) /\ PrintT(<<"DECIDES", i>>)
ASSUME \A i_ \in 1..37 : TLCSet(5000 + i_, 0)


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
    PunchFloor              \* a primary orders a punch only once it holds every acknowledged
                            \* session-table version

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
\* A purge entry <<s, cs>> covers byte s up to the end of each chunk of cs at or past s's: the
\* chunks the file's allocation held, so a sparse file costs its purge the chunks it may hold.
Todo(en) == {c \in en[2] : (D_(35,
                           en[1] < (c + 1) * ChunkBytes
                           ,
                           TRUE                        
                           ) /\ (
                           en[1] < (c + 1) * ChunkBytes
                           ))
                                                       }
Overlaps(en, lo, hi) ==
    en # None /\ \E c \in Todo(en) : Max(en[1], c * ChunkBytes) < hi /\ lo < (c + 1) * ChunkBytes
NPunches(en) == Cardinality(Todo(en))
\* Punch k of entry en zeroes chunk Nth(en, k), the k-th of Todo(en) from 0, from byte
\* PunchFrom(en, k) to its end: one in the entry's start chunk merges the partial block holding
\* the start, the rest delete whole chunks.
Nth(en, k) == CHOOSE c \in Todo(en) : Cardinality({d \in Todo(en) : (D_(36,
                                                                    d < c
                                                                    ,
                                                                    TRUE 
                                                                    ) /\ (
                                                                    d < c
                                                                    ))
                                                                         }) = k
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
    entry,              \* the slot's purge list: inode -> <<start byte, chunk set>> or None
    writes,             \* writes in progress
    punches,            \* the purger's punches in flight
    opens,              \* node -> inodes it has open
    opening,            \* node -> inode -> "no", "sent", "answer", or "changed": an answer
                        \* a re-registration marked, as the owner that sent it may have failed
    reg,                \* the owner's open registry: inode -> nodes
    grace, rereg,       \* the owner's grace period, and who re-registered in it
    fence,              \* node -> "live", "committed", "applied" (by storage) or "acked", or
                        \* "down": acknowledged by a down mark before the storage node applied it
    inc,                \* node -> "ok", or "fencing" while a crashed daemon's writes may land
    purger,             \* the purger: [on, term, read, run, done, step, out, wrote]
    budget,             \* operations and faults left
    ghost,              \* history: per byte, cut by a truncate or unlink, junk, acknowledged
    flags               \* history: rerunFailed, lost, exposed

vars == <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes, punches,
          opens, opening, reg, grace, rereg, fence, inc, purger, budget, ghost, flags>>

Init ==
    /\ size = [i \in Inodes |-> InitSize]
    \* A create commits alloc_end 1, so a new file's first chunk needs no raise.
    /\ alloc = [i \in Inodes |-> 0 .. Max(1, CeilChunk(InitSize)) - 1]
    /\ aver = [i \in Inodes |-> 0]
    /\ linked = [i \in Inodes |-> TRUE]
    /\ orphan = [i \in Inodes |-> FALSE]
    /\ gone = [i \in Inodes |-> FALSE]
    /\ data = [i \in Inodes |-> [b \in Bytes |-> IF b < InitSize THEN 1 ELSE 0]]
    /\ exists = [i \in Inodes |-> [c \in ChunkIds |-> c < CeilChunk(InitSize)]]
    /\ seen = [i \in Inodes |-> [c \in ChunkIds |-> 0]]
    /\ entry = [i \in Inodes |-> None]
    /\ writes = {}
    /\ punches = {}
    /\ opens = [n \in Nodes |-> {}]
    /\ opening = [n \in Nodes |-> [i \in Inodes |-> "no"]]
    /\ reg = [i \in Inodes |-> {}]
    /\ grace = FALSE
    /\ rereg = {}
    /\ fence = [n \in Nodes |-> "live"]
    /\ inc = [n \in Nodes |-> "ok"]
    /\ purger = [on |-> FALSE, term |-> 1, read |-> [i \in Inodes |-> None], run |-> {},
                 done |-> {}, step |-> 0, out |-> 0, wrote |-> None]
    /\ budget = [w |-> MaxWrites, t |-> MaxTruncates, u |-> MaxUnlinks, c |-> MaxCrashes,
                 f |-> MaxFences, o |-> MaxFailovers, p |-> MaxPrimaryChanges]
    /\ ghost = [cut |-> [i \in Inodes |-> [b \in Bytes |-> FALSE]],
                junk |-> [i \in Inodes |-> [b \in Bytes |-> FALSE]],
                acked |-> [i \in Inodes |-> [b \in Bytes |-> b < InitSize]]]
    /\ flags = [rerunFailed |-> FALSE, lost |-> FALSE, exposed |-> FALSE]

Merge(old, s, cs) ==
    IF old = None \/ ~MergeEntries THEN <<s, cs>> ELSE <<Min(old[1], s), old[2] \cup cs>>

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

Exposes(d, i, lo, hi) ==
    \E b \in Bytes : InRange(b, lo, hi) /\ d[i][b] = 1 /\ (ghost.cut[i][b] \/ ghost.junk[i][b])

Live(n) == fence[n] = "live"
Acked(n) == fence[n] \in {"acked", "down"}
Ready(n) == Live(n) /\ inc[n] = "ok"

\* A write whose chunk write returned claims the size up to its byte until a commit, which is
\* the node's written mark.
Claims(n, i) == {x \in writes : (D_(5,
                                x.n = n /\ x.i = i /\ x.st = "size"
                                ,
                                TRUE    /\ x.i = i /\ x.st = "size"
                                ) /\ D_(6,
                                x.n = n /\ x.i = i /\ x.st = "size"
                                ,
                                x.n = n /\ TRUE    /\ x.st = "size"
                                ) /\ D_(7,
                                x.n = n /\ x.i = i /\ x.st = "size"
                                ,
                                x.n = n /\ x.i = i /\ TRUE         
                                ) /\ (
                                x.n = n /\ x.i = i /\ x.st = "size"
                                ))
                                                                   }

-----------------------------------------------------------------------------
\* Client operations.

\* open() sends its registration to the inode owner.
Open(n, i) ==
    /\ linked[i] /\ Ready(n) /\ i \notin opens[n] /\ opening[n][i] = "no"
    /\ opening' = [opening EXCEPT ![n][i] = "sent"]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, reg, grace, rereg, fence, inc, purger, budget, ghost, flags>>

\* The owner registers an open of a linked file, and takes none in its grace period; it
\* answers an open of an unlinked one with a failure.
Register(n, i) ==
    /\ opening[n][i] = "sent" /\ ~grace
    /\ opening' = [opening EXCEPT ![n][i] = IF linked[i] THEN "answer" ELSE "no"]
    /\ reg' = IF linked[i] THEN [reg EXCEPT ![i] = @ \cup {n}] ELSE reg
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, grace, rereg, fence, inc, purger, budget, ghost, flags>>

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
                   punches, reg, grace, rereg, fence, inc, purger, budget, ghost, flags>>

\* The last close of a file on a node. The kernel sends it only once the node's writes to
\* it have returned, and a successor sends none while its predecessor's writes may land.
\* It ends the node's claim on the size, of writes whose commit failed included.
Close(n, i) ==
    /\ i \in opens[n] /\ inc[n] = "ok"
    /\ ~\E w \in writes : w.n = n /\ w.i = i /\ ~w.dead /\ w.st # "size"
    /\ opens' = [opens EXCEPT ![n] = @ \ {i}]
    /\ reg' = [reg EXCEPT ![i] = @ \ {n}]
    /\ writes' = writes \ Claims(n, i)
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opening, grace, rereg, fence, inc, purger, budget, ghost, flags>>

\* A write of byte b starts by reading the inode. An extension (past the size, or a chunk
\* the allocation does not hold) waits while a purge of the inode is pending.
StartWrite(n, i, b) ==
    /\ i \in opens[n] /\ Ready(n) /\ budget.w > 0 /\ ~gone[i]
    /\ ~(ExtendFinishesPurge /\ entry[i] # None /\ (b >= size[i] \/ ChunkOf(b) \notin alloc[i]))
    /\ writes' = writes \cup {[id |-> budget.w, n |-> n, i |-> i, b |-> b, ext |-> b >= size[i],
                               av |-> aver[i], dead |-> FALSE,
                               st |-> IF RaiseBeforeWrite THEN "raise" ELSE "land"]}
    /\ budget' = [budget EXCEPT !.w = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, inc, purger, ghost, flags>>

AfterRaise(w) == IF RaiseBeforeWrite THEN "land" ELSE IF w.ext THEN "size" ELSE "done"
AfterLand(w) == IF w.dead THEN "done" ELSE IF ~RaiseBeforeWrite THEN "raise" ELSE IF w.ext THEN "size" ELSE "done"
Advance(w, st) == IF st = "done" THEN writes \ {w} ELSE (writes \ {w}) \cup {[w EXCEPT !.st = st]}

\* Before writing a chunk the allocation does not hold, past alloc_end or in its hole, the
\* daemon raises it in a MetaStore transaction over a range of chunks from at most the written
\* one to any later one (the code's doubling steps, and its one hole, are such ranges), and
\* commits the size its claims reach, under the check the transaction makes on the attributes.
\* A live node reads again until the check holds; one whose lease ran out sends no new
\* transaction, so its write ends when the one it built fails.
\* With DrainBeforePurge, the daemon sends its chunk write under the newest size it took,
\* which stands for a drain having handed it a truncate's new size: so a write that has
\* become an extension waits for a pending purge too.
Raise(w) ==
    /\ w \in writes /\ w.st = "raise"
    /\ LET w2 == IF DrainBeforePurge THEN [w EXCEPT !.ext = w.b >= size[w.i], !.av = aver[w.i]] ELSE w
       IN IF gone[w.i]
          THEN writes' = writes \ {w} /\ UNCHANGED <<size, alloc, aver, ghost, flags>>
          ELSE IF ChunkOf(w.b) \in alloc[w.i]
          THEN /\ ~(DrainBeforePurge /\ ExtendFinishesPurge /\ entry[w.i] # None /\ w2.ext)
               /\ writes' = (writes \ {w}) \cup {[w2 EXCEPT !.st = AfterRaise(w2)]}
               /\ UNCHANGED <<size, alloc, aver, ghost, flags>>
          ELSE IF ~Live(w.n) /\ w.av # aver[w.i]
          THEN writes' = writes \ {w} /\ UNCHANGED <<size, alloc, aver, ghost, flags>>
          ELSE LET c == Claims(w.n, w.i)
                   hi == SetMax({size[w.i]} \cup {x.b + 1 : x \in c})
               IN /\ ~(ExtendFinishesPurge /\ entry[w.i] # None)
                  /\ \E lo \in 0 .. ChunkOf(w.b), e \in ChunkOf(w.b) + 1 .. Chunks :
                        alloc' = [alloc EXCEPT ![w.i] = @ \cup lo .. e - 1]
                  /\ aver' = [aver EXCEPT ![w.i] = @ + 1]
                  /\ size' = [size EXCEPT ![w.i] = hi]
                  /\ ghost' = [ghost EXCEPT !.acked[w.i] = [b \in Bytes |-> @[b] \/ \E x \in c : x.b = b]]
                  /\ flags' = [flags EXCEPT !.lost = @ \/ \E x \in c : data[w.i][x.b] = 0,
                                            !.exposed = @ \/ Exposes(data, w.i, size[w.i], hi - 1)]
                  /\ writes' = (writes \ ({w} \cup c)) \cup
                                {[w2 EXCEPT !.st = AfterRaise(w2), !.av = aver[w.i] + 1]}
    /\ UNCHANGED <<linked, orphan, gone, data, exists, seen, entry, punches, opens, opening, reg,
                   grace, rereg, fence, inc, purger, budget>>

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
                                      !.junk[w.i][w.b] = ~w.ext /\ w.b >= size[w.i],
                                      !.acked[w.i][w.b] = ~w.ext /\ ~w.dead /\ w.b < size[w.i] /\ ~Acked(w.n)]
            /\ writes' = Advance(w, AfterLand(w))
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, seen, entry, punches, opens, opening,
                   reg, grace, rereg, fence, inc, purger, budget, flags>>

\* An extending write commits the new size with a check on the attributes it read, then
\* is acknowledged. It waits for a pending purge over its range. If the check fails, a live
\* node reads again and commits later what it still claims, which the drain cut if a truncate
\* took the byte; one whose lease ran out sends no new transaction, and its claim ends.
CommitSize(w) ==
    /\ w \in writes /\ w.st = "size"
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
                                              !.exposed = @ \/ Exposes(data, w.i, size[w.i], w.b)]
                    /\ writes' = writes \ {w}
    /\ UNCHANGED <<alloc, linked, orphan, gone, data, exists, seen, entry, punches, opens,
                   opening, reg, grace, rereg, fence, inc, purger, budget>>

\* A truncate may set the size the file has. A configuration whose behaviors need none replaces
\* this with NoSameSizeTruncate to stay within its budget.
SameSizeTruncate == TRUE
NoSameSizeTruncate == FALSE

\* truncate() down, or to the size it has: one transaction commits the new size, the allocation
\* cut to the new end and a purge entry from the new size over the chunks it held, merged into a
\* pending one; to the same size it cuts the bytes writes landed past it.
TruncateDown(i, s) ==
    /\ ~gone[i] /\ budget.t > 0 /\ (s < size[i] \/ (SameSizeTruncate /\ s = size[i]))
    /\ LET start == IF TruncEntryAtByte THEN s ELSE CeilChunk(s) * ChunkBytes
       IN entry' = [entry EXCEPT ![i] = Merge(@, start, {c \in alloc[i] : (D_(33,
                                                                          start < (c + 1) * ChunkBytes
                                                                          ,
                                                                          TRUE                        
                                                                          ) /\ (
                                                                          start < (c + 1) * ChunkBytes
                                                                          ))
                                                                                                      })]
    /\ size' = [size EXCEPT ![i] = s]
    /\ alloc' = [alloc EXCEPT ![i] = {c \in @ : (D_(34,
                                                c < CeilChunk(s)
                                                ,
                                                TRUE            
                                                ) /\ (
                                                c < CeilChunk(s)
                                                ))
                                                                }]
    /\ aver' = [aver EXCEPT ![i] = @ + 1]
    /\ ghost' = [ghost EXCEPT
                   !.cut[i] = [b \in Bytes |-> @[b] \/ (b >= s /\ data[i][b] = 1)],
                   !.acked[i] = [b \in Bytes |-> @[b] /\ b < s]]
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ UNCHANGED <<linked, orphan, gone, data, exists, seen, writes, punches, opens, opening, reg,
                   grace, rereg, fence, inc, purger, flags>>

\* truncate() up: waits for a pending purge and commits the size.
TruncateUp(i, s) ==
    /\ ~gone[i] /\ budget.t > 0 /\ s > size[i]
    /\ ~(ExtendFinishesPurge /\ entry[i] # None)
    /\ flags' = [flags EXCEPT !.exposed = @ \/ Exposes(data, i, size[i], s)]
    /\ size' = [size EXCEPT ![i] = s]
    /\ aver' = [aver EXCEPT ![i] = @ + 1]
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ UNCHANGED <<alloc, linked, orphan, gone, data, exists, seen, entry, writes, punches,
                   opens, opening, reg, grace, rereg, fence, inc, purger, ghost>>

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
            /\ entry' = [entry EXCEPT ![i] = Merge(@, 0, alloc[i])]
            /\ ghost' = CutAll(i)
            /\ UNCHANGED orphan
    /\ UNCHANGED <<size, alloc, aver, data, exists, seen, writes, punches, opens, opening, reg,
                   grace, rereg, fence, inc, purger, flags>>

\* The owner moves an orphan to the purge list once no node has it open, and only after
\* its grace period.
FreeOrphan(i) ==
    /\ orphan[i] /\ reg[i] = {}
    /\ ~(OrphanAfterGrace /\ grace)
    /\ orphan' = [orphan EXCEPT ![i] = FALSE]
    /\ gone' = [gone EXCEPT ![i] = TRUE]
    /\ entry' = [entry EXCEPT ![i] = Merge(@, 0, alloc[i])]
    /\ ghost' = CutAll(i)
    /\ UNCHANGED <<size, alloc, aver, linked, data, exists, seen, writes, punches, opens,
                   opening, reg, grace, rereg, fence, inc, purger, budget, flags>>

-----------------------------------------------------------------------------
\* Sessions, the owner and crashes.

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
                   punches, opens, opening, grace, rereg, inc, purger, ghost, flags>>

FenceApply(n) ==
    /\ fence[n] \in {"committed", "down"}
    /\ fence' = [fence EXCEPT ![n] = IF @ = "committed" THEN "applied" ELSE "acked"]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, reg, grace, rereg, inc, purger, budget, ghost, flags>>

\* Once acknowledged, the session leaves the table, and owners drop its opens. A MetaStore
\* transaction it sent before its lease ended can still commit: a router holds one for an
\* election and sends it again on its own timer.
FenceAck(n) ==
    /\ fence[n] \in {"applied", "committed"}
    /\ fence' = [fence EXCEPT ![n] = IF @ = "applied" THEN "acked" ELSE "down"]
    /\ reg' = [i \in Inodes |-> reg[i] \ {n}]
    /\ opens' = [opens EXCEPT ![n] = {}]
    /\ opening' = [opening EXCEPT ![n] = [i \in Inodes |-> "no"]]
    /\ writes' = IF fence[n] = "applied" THEN {w \in writes : (D_(4,
                                                              w.n # n \/ w.st \in {"raise", "size"}
                                                              ,
                                                              TRUE                                 
                                                              ) /\ (
                                                              w.n # n \/ w.st \in {"raise", "size"}
                                                              ))
                                                                                                   }
                 ELSE writes
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   grace, rereg, inc, purger, budget, ghost, flags>>

\* The inode owner fails over: its open registry is lost and a grace period starts.
OwnerFailover ==
    /\ budget.o > 0
    /\ reg' = [i \in Inodes |-> {}]
    /\ grace' = TRUE
    /\ rereg' = {}
    /\ budget' = [budget EXCEPT !.o = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, fence, inc, purger, ghost, flags>>

\* A live session re-registers its open files with the new owner, and marks each open whose
\* answer it awaits, which an owner that failed since may have sent.
Reregister(n) ==
    /\ grace /\ n \notin rereg /\ Live(n)
    /\ reg' = [i \in Inodes |-> IF i \in opens[n] THEN reg[i] \cup {n} ELSE reg[i]]
    /\ opening' = [opening EXCEPT ![n] = [i \in Inodes |->
                      IF opening[n][i] = "answer" THEN "changed" ELSE opening[n][i]]]
    /\ rereg' = rereg \cup {n}
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, grace, fence, inc, purger, budget, ghost, flags>>

\* The grace period ends once every session in the table re-registered or left it.
EndGrace ==
    /\ grace
    /\ GraceUntilReregistered => \A n \in Nodes : n \in rereg \/ Acked(n)
    /\ grace' = FALSE
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, reg, rereg, fence, inc, purger, budget, ghost, flags>>

\* A daemon crash loses the writes it had not yet sent. Its chunk writes already sent can still
\* land. Its successor resumes the session and the open handles under a new incarnation.
CrashDaemon(n) ==
    /\ budget.c > 0 /\ ~Acked(n)
    /\ writes' = {w \in writes : (D_(11,
                                 w.n # n
                                 ,
                                 TRUE   
                                 ) /\ (
                                 w.n # n
                                 ))
                                        } \cup
                 {[w EXCEPT !.dead = TRUE] : w \in {x \in writes : (D_(12,
                                                                   x.n = n /\ x.st = "land"
                                                                   ,
                                                                   TRUE    /\ x.st = "land"
                                                                   ) /\ D_(13,
                                                                   x.n = n /\ x.st = "land"
                                                                   ,
                                                                   x.n = n /\ TRUE         
                                                                   ) /\ (
                                                                   x.n = n /\ x.st = "land"
                                                                   ))
                                                                                           }}
    /\ inc' = [inc EXCEPT ![n] = IF IncarnationFence THEN "fencing" ELSE "ok"]
    /\ budget' = [budget EXCEPT !.c = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, purger, ghost, flags>>

\* The successor's incarnation is committed in the session table, every storage node
\* applies it and rejects the old incarnation's writes from then on, queued ones included,
\* and the version is acknowledged.
FenceIncarnation(n) ==
    /\ inc[n] = "fencing"
    /\ inc' = [inc EXCEPT ![n] = "ok"]
    /\ writes' = {w \in writes : (D_(14,
                                 w.n # n \/ ~w.dead
                                 ,
                                 TRUE              
                                 ) /\ (
                                 w.n # n \/ ~w.dead
                                 ))
                                                   }
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, purger, budget, ghost, flags>>

-----------------------------------------------------------------------------
\* The purger: the slot's shard leader works through the purge list, with up to
\* PurgeWindow punches of an entry in flight.
PurgeWindow == 2

\* It reads the list and takes a run of pending entries in key order, from any one up to any
\* later one: a bounded read of a long list stops early, and a read that goes on past a long
\* entry which just had its turn starts after it. It leaves out an inode whose drain has not
\* finished: every node that has the file open takes the new size and answers once each
\* chunk write it sent under an older size has returned, its claims past the size cut.
\* Cutting them here stands for the drain of each session not yet acknowledged, which is every
\* one the owner asks, as no claim past a pending entry's start commits before its purge.
\* An entry as the purger's own record of progress left it was drained before its first
\* punch, and is not drained again.
Drained(i) == ~(DrainBeforePurge /\ \E w \in writes : w.i = i /\ w.st = "land" /\ w.av < aver[i])
Pending == {i \in Inodes : (D_(15,
                           entry[i] # None /\ (Drained(i) \/ purger.wrote = <<i, entry[i]>>)
                           ,
                           TRUE            /\ (Drained(i) \/ purger.wrote = <<i, entry[i]>>)
                           ) /\ D_(16,
                           entry[i] # None /\ (Drained(i) \/ purger.wrote = <<i, entry[i]>>)
                           ,
                           entry[i] # None /\ (TRUE                                        )
                           ) /\ (
                           entry[i] # None /\ (Drained(i) \/ purger.wrote = <<i, entry[i]>>)
                           ))
                                                                                            }
Scan ==
    /\ ~purger.on
    /\ \E lo, hi \in Pending :
          LET run == {i \in Pending : (D_(23,
                                      lo <= i /\ i <= hi
                                      ,
                                      TRUE    /\ i <= hi
                                      ) /\ D_(24,
                                      lo <= i /\ i <= hi
                                      ,
                                      lo <= i /\ TRUE   
                                      ) /\ (
                                      lo <= i /\ i <= hi
                                      ))
                                                        }
          IN /\ lo <= hi
             /\ purger' = [purger EXCEPT !.on = TRUE, !.read = entry, !.run = run,
                                          !.done = {}, !.step = 0, !.out = 0]
             /\ writes' = IF CutAtDrain
                          THEN {w \in writes : (D_(29,
                                               ~(w.i \in run /\ w.st = "size" /\ w.b >= size[w.i]
                                                 /\ ~Acked(w.n))
                                               ,
                                               ~(TRUE        /\ w.st = "size" /\ w.b >= size[w.i]
                                                 /\ ~Acked(w.n))
                                               ) /\ D_(30,
                                               ~(w.i \in run /\ w.st = "size" /\ w.b >= size[w.i]
                                                 /\ ~Acked(w.n))
                                               ,
                                               ~(w.i \in run /\ TRUE          /\ w.b >= size[w.i]
                                                 /\ ~Acked(w.n))
                                               ) /\ D_(31,
                                               ~(w.i \in run /\ w.st = "size" /\ w.b >= size[w.i]
                                                 /\ ~Acked(w.n))
                                               ,
                                               ~(w.i \in run /\ w.st = "size" /\ TRUE            
                                                 /\ ~Acked(w.n))
                                               ) /\ D_(32,
                                               ~(w.i \in run /\ w.st = "size" /\ w.b >= size[w.i]
                                                 /\ ~Acked(w.n))
                                               ,
                                               ~(w.i \in run /\ w.st = "size" /\ w.b >= size[w.i]
                                                 /\ TRUE       )
                                               ) /\ (
                                               ~(w.i \in run /\ w.st = "size" /\ w.b >= size[w.i]
                                                 /\ ~Acked(w.n))
                                               ))
                                                                }
                          ELSE writes
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags>>

\* It sends the next punch of the lowest entry of the run it has not finished, tagged with
\* its term, while fewer than PurgeWindow are in flight, and moves to the next entry once
\* every punch of this one completed.
PurgeSend ==
    /\ purger.on /\ purger.run # purger.done
    /\ LET i == SetMin(purger.run \ purger.done)
           en == purger.read[i]
       IN IF purger.step < NPunches(en)
          THEN /\ purger.out < PurgeWindow
               /\ punches' = punches \cup {[i |-> i, c |-> Nth(en, purger.step),
                                            lo |-> PunchFrom(en, purger.step), term |-> purger.term,
                                            fl |-> {n \in Nodes : (D_(37,
                                                                  Acked(n)
                                                                  ,
                                                                  TRUE    
                                                                  ) /\ (
                                                                  Acked(n)
                                                                  ))
                                                                          }]}
               /\ purger' = [purger EXCEPT !.step = @ + 1, !.out = @ + 1]
          ELSE /\ purger.out = 0
               /\ purger' = [purger EXCEPT !.done = @ \cup {i}, !.step = 0]
               /\ UNCHANGED punches
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags>>

\* A punch reaches its primary, which rejects it if it has seen a newer purger term. It
\* fetches the session table first if it lacks a fence acknowledged when the punch was sent.
PunchLand(p) ==
    /\ p \in punches
    /\ punches' = punches \ {p}
    /\ fence' = IF PunchFloor THEN [n \in Nodes |-> IF n \in p.fl /\ fence[n] = "down" THEN "acked" ELSE fence[n]]
                ELSE fence
    /\ IF PurgerTermFence /\ p.term < seen[p.i][p.c]
       THEN UNCHANGED <<data, exists, seen, flags>>
       ELSE /\ ApplyPunch(p.i, p.c, p.lo)
            /\ seen' = [seen EXCEPT ![p.i][p.c] = Max(@, p.term)]
    /\ purger' = IF purger.on /\ p.term = purger.term THEN [purger EXCEPT !.out = @ - 1] ELSE purger
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, entry, writes, opens, opening, reg,
                   grace, rereg, inc, budget, ghost>>

\* Through a long entry it records progress: the entry, checked to still hold what it read,
\* is rewritten to start at the next chunk to punch, so a successor resumes there. It then
\* punches on, or goes back to the list, so that other entries are not held up behind all of
\* a long one. A failed check sends it back to the list.
RecordProgress ==
    /\ purger.on /\ purger.run # purger.done
    /\ ProgressAfterPunch => purger.out = 0
    /\ LET i == SetMin(purger.run \ purger.done)
           en == purger.read[i]
           new == <<Nth(en, purger.step) * ChunkBytes, {c \in en[2] : (D_(1,
                                                                      c >= Nth(en, purger.step)
                                                                      ,
                                                                      TRUE                     
                                                                      ) /\ (
                                                                      c >= Nth(en, purger.step)
                                                                      ))
                                                                                               }>>
       IN /\ 0 < purger.step /\ purger.step < NPunches(en)
          /\ IF entry[i] = en
             THEN /\ entry' = [entry EXCEPT ![i] = new]
                  /\ purger' \in {[purger EXCEPT !.read[i] = new, !.step = 0, !.wrote = <<i, new>>],
                                  [purger EXCEPT !.on = FALSE, !.wrote = <<i, new>>]}
             ELSE /\ purger' = [purger EXCEPT !.on = FALSE]
                  /\ UNCHANGED entry
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, writes, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags>>

\* It removes the consumed run with one range removal, checking that each entry still holds
\* what it read and that each gap between them is empty. A failed check removes nothing,
\* and the purger reads the list again.
RemoveRun ==
    /\ purger.on /\ purger.out = 0 /\ purger.run = purger.done
    /\ LET lo == SetMin(purger.run)
           hi == SetMax(purger.run)
           inRun == {i \in Inodes : (D_(2,
                                    lo <= i /\ i <= hi
                                    ,
                                    TRUE    /\ i <= hi
                                    ) /\ D_(3,
                                    lo <= i /\ i <= hi
                                    ,
                                    lo <= i /\ TRUE   
                                    ) /\ (
                                    lo <= i /\ i <= hi
                                    ))
                                                      }
           ok == /\ \A i \in purger.run : entry[i] = purger.read[i]
                 /\ \A i \in inRun \ purger.run : entry[i] = None
       IN entry' = IF ~CheckedRemoval \/ ok
                   THEN [i \in Inodes |-> IF i \in inRun THEN None ELSE entry[i]]
                   ELSE entry
    /\ purger' = [purger EXCEPT !.on = FALSE,
                     !.wrote = IF @ # None /\ @[1] = SetMin(purger.run) THEN None ELSE @]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, writes, punches,
                   opens, opening, reg, grace, rereg, fence, inc, budget, ghost, flags>>

\* The purger's shard leader crashes or loses its term; the next leader, in a newer term,
\* starts again from the list, where each entry holds the progress recorded through it. A
\* punch the old one sent can still arrive.
CrashPurger ==
    /\ purger.on /\ budget.c > 0
    /\ purger' = [purger EXCEPT !.on = FALSE, !.term = @ + 1, !.out = 0, !.wrote = None]
    /\ budget' = [budget EXCEPT !.c = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, seen, entry, writes,
                   punches, opens, opening, reg, grace, rereg, fence, inc, ghost, flags>>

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
                  THEN {p \in punches : (D_(8,
                                        ~(p.i = i /\ p.c = c /\ p.term < purger.term)
                                        ,
                                        ~(TRUE    /\ p.c = c /\ p.term < purger.term)
                                        ) /\ D_(9,
                                        ~(p.i = i /\ p.c = c /\ p.term < purger.term)
                                        ,
                                        ~(p.i = i /\ TRUE    /\ p.term < purger.term)
                                        ) /\ D_(10,
                                        ~(p.i = i /\ p.c = c /\ p.term < purger.term)
                                        ,
                                        ~(p.i = i /\ p.c = c /\ TRUE                )
                                        ) /\ (
                                        ~(p.i = i /\ p.c = c /\ p.term < purger.term)
                                        ))
                                                                                     }
                  ELSE punches
    /\ budget' = [budget EXCEPT !.p = @ - 1]
    /\ UNCHANGED <<size, alloc, aver, linked, orphan, gone, data, exists, entry, writes, opens,
                   opening, reg, grace, rereg, fence, inc, purger, ghost, flags>>

-----------------------------------------------------------------------------

Next ==
    \/ \E n \in Nodes, i \in Inodes : Open(n, i) \/ Close(n, i)
    \/ \E n \in Nodes, i \in Inodes, b \in WriteOffsets : StartWrite(n, i, b)
    \/ \E w \in writes : Raise(w) \/ Land(w) \/ CommitSize(w)
    \/ \E i \in Inodes, s \in TruncSizes : TruncateDown(i, s) \/ TruncateUp(i, s)
    \/ \E i \in Inodes : Unlink(i) \/ FreeOrphan(i)
    \/ \E n \in Nodes : \/ FenceCommit(n) \/ FenceApply(n) \/ FenceAck(n)
                        \/ Reregister(n) \/ CrashDaemon(n) \/ FenceIncarnation(n)
                        \/ \E i \in Inodes : Register(n, i) \/ Answer(n, i)
    \/ OwnerFailover \/ EndGrace
    \/ Scan \/ PurgeSend \/ RecordProgress \/ RemoveRun \/ CrashPurger
    \/ \E p \in punches : PunchLand(p)
    \/ \E i \in Inodes, c \in ChunkIds : PrimaryChange(i, c)

Spec == Init /\ [][Next]_vars

\* Liveness needs the purger to keep running, and its punches and the chunk writes a drain
\* waits for to arrive.
FairSpec ==
    /\ Spec
    /\ WF_vars(Scan) /\ WF_vars(PurgeSend) /\ WF_vars(RemoveRun)
    /\ WF_vars(\E p \in punches : PunchLand(p))
    /\ WF_vars(\E w \in writes : Land(w))

\* Daemons are interchangeable; ci configurations check up to their permutations.
NodeSymmetry == Permutations(Nodes)

-----------------------------------------------------------------------------
\* Properties.

TypeOK ==
    (D_(17,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ,
    /\ TRUE                               
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ) /\ D_(18,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ TRUE                                 
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ) /\ D_(19,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ TRUE                                  
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ) /\ D_(20,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ TRUE                                                                  
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ) /\ D_(21,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ TRUE                                
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ) /\ D_(22,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ,
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ TRUE                                                                  
    ) /\ (
    /\ size \in [Inodes -> 0 .. FileBytes]
    /\ alloc \in [Inodes -> SUBSET ChunkIds]
    /\ data \in [Inodes -> [Bytes -> {0, 1}]]
    /\ fence \in [Nodes -> {"live", "committed", "applied", "acked", "down"}]
    /\ inc \in [Nodes -> {"ok", "fencing"}]
    /\ opening \in [Nodes -> [Inodes -> {"no", "sent", "answer", "changed"}]]
    ))
                                                                             

\* An interrupted purge reruns safely: running an entry again after any prefix of its
\* punches never fails, so it ends as a single run would.
RerunSafe == ~flags.rerunFailed

\* A purge never deletes newer data: no acknowledged byte is zeroed except by a truncate
\* or unlink that cut it, and an extending write's byte is on disk when it is acknowledged.
NeverDeletesNewer == ~flags.lost

\* Once a file's purge has run, no byte a truncate or unlink cut off is non-zero on disk.
TruncatedBytesZero ==
    (D_(25,
    \A i \in Inodes :
        entry[i] = None
            => \A b \in Bytes : ~(ghost.cut[i][b] /\ data[i][b] = 1)
    ,
    \A i \in Inodes :
        entry[i] = None
            => \A b \in Bytes : ~(TRUE            /\ data[i][b] = 1)
    ) /\ D_(26,
    \A i \in Inodes :
        entry[i] = None
            => \A b \in Bytes : ~(ghost.cut[i][b] /\ data[i][b] = 1)
    ,
    \A i \in Inodes :
        entry[i] = None
            => \A b \in Bytes : ~(ghost.cut[i][b] /\ TRUE          )
    ) /\ (
    \A i \in Inodes :
        entry[i] = None
            => \A b \in Bytes : ~(ghost.cut[i][b] /\ data[i][b] = 1)
    ))
                                                                    

\* An extension never exposes a byte a truncate cut off, nor one a write that read an
\* older size landed past the size.
ExtensionNeverExposes == ~flags.exposed

\* Once a deleted inode's purge has settled, none of its chunks remains.
NoChunkOfDeletedInode ==
    (D_(27,
    \A i \in Inodes : (gone[i] /\ entry[i] = None) => \A c \in ChunkIds : ~exists[i][c]
    ,
    \A i \in Inodes : (TRUE    /\ entry[i] = None) => \A c \in ChunkIds : ~exists[i][c]
    ) /\ D_(28,
    \A i \in Inodes : (gone[i] /\ entry[i] = None) => \A c \in ChunkIds : ~exists[i][c]
    ,
    \A i \in Inodes : (gone[i] /\ TRUE           ) => \A c \in ChunkIds : ~exists[i][c]
    ) /\ (
    \A i \in Inodes : (gone[i] /\ entry[i] = None) => \A c \in ChunkIds : ~exists[i][c]
    ))
                                                                                       

\* An orphaned inode is never freed while a live session has it open.
OrphanNotFreedWhileOpen == \A i \in Inodes : gone[i] => \A n \in Nodes : i \notin opens[n]

\* Every purge entry is eventually removed (deep only).
PurgeSettles == \A i \in Inodes : [](entry[i] # None => <>(entry[i] = None))

=============================================================================
