-------------------------------- MODULE recall --------------------------------
\* Tier 2 cache coherence for one file (docs/design/cache-coherence.md): the
\* inode owner's open registry and cache modes, recalls and their acknowledgments, each
\* node's daemon (write-back buffer, what it last learned of the mode) and kernel (page
\* cache, attribute cache, cached and direct-I/O handles), the file's stored bytes and
\* size, session leases and fences abstracted from the sessions model, owner failover
\* with its grace period, and paused daemons whose kernels keep serving. A truncate, the
\* owner's drain of the file and the purge that zeroes the cut are here as far as they meet
\* a recall or an append (docs/design/freeing-space.md; the purge model checks them on their
\* own).
\*
\* The kernel follows Linux's fs/fuse as sim.Mount does: it holds a size and an mtime,
\* drops every page when an attribute answer it takes differs in either, reads no region
\* past its size, and drops the answer to a request sent before its attribute version
\* moved. A node has one attribute request in flight at a time, as Tier 1's second rule
\* fetches a second request's answer after both were read. A write is one step, so
\* FUSE_I_SIZE_UNSTABLE's window is left out, and a local write leaves the node's
\* attributes trusted where the kernel marks them stale, which would only drop pages sooner.
\* The step does keep what that window does to the written page: the kernel unlocks a page
\* it copied a write-through into before the WRITE is answered, so an attribute answer
\* meanwhile can drop it and a READ refill it (WrotePage). The kernel's unlock and its
\* sending of the WRITE are one step: the daemon cannot see a READ sent between them. The stored mtime is abstracted to whether each kernel
\* holds it.
\*
\* The file has one region per element of Regions; region 0 lies inside the starting
\* size and a higher one past it, so writing it extends the file. Each write gets the
\* next number, and a region holds the number of the write it last stored (0 at first).
\* An append (O_APPEND) takes the file's append key, a lock key free at its holder's fence,
\* stores at the size it read, then commits the size. A cached handle's append puts its
\* number in the kernel's page at the offset the kernel's size gave, where it compares newer
\* than any write: no property sees those bytes, which the file never had there, as wrong
\* (the window step 4 of cache-coherence.md names). A mapping's pages are the kernel's,
\* refreshed only when the node takes attributes, and its reads are checked apart from
\* read()'s. The kernel stores an answer's size and mtime before it drops the pages, and another reader can
\* get in between (OvertakenRead). A POSIX lock of the whole file (flock or fcntl, one key) carries
\* the writes its holders let go of to the next holder on any node: a release commits the
\* holder's buffered writes, and a grant drops what the node cached of the file, attributes and pages. The
\* key, the drop and the grant's answer are one step: no process relies on the lock before the last, and
\* a page filled between the first and the last holds what the last holder left or newer.
\* The session's key is the node's: other processes of the node take and let go of the lock
\* under it with no word to the owner, also while a release's commit is in flight. A commit is
\* one step, but under SplitCommit, where the daemon sends it, it lands at the owner, and its
\* answer comes back, each a step with the node's other processes writing between; so is a
\* release there: it starts, waits for its commits, and the key is freed. An unlock without
\* SplitCommit is one step. A successor's release of a key whose last writes its predecessor left
\* uncommitted is left out.
\* Each rule the design states is a BOOLEAN constant: the ci
\* and deep configurations set every one TRUE, and each negative configuration turns one off.
\*
\* Taken as one step, though the code takes several, and why that is safe or what checks it:
\* - A commit (Close, Fsync, Fdatasync, Unlock, a recall's flush) without SplitCommit: the daemon
\*   sends it, serves on, and takes its answer. Not safe by itself, so the lock configurations set
\*   SplitCommit, and the conformance traces always do; a recall's flush is one step in all.
\* - A daemon's death (CommitLost) takes its commit in flight with it. That one on its way lands at
\*   no later step is the rule sessions_txn.tla checks.
\* - A fenced node's commit on its way ends at the lock's next grant. In the code it may land until the
\*   new holder's first look at the file, which has the owner refuse it from then on. Before that
\*   look the holder shows nothing of the file, and sends of it only writes inside the size it holds, which
\*   ask nothing of the attributes (fsclient's TestTheNextHolderLooksBeforeItShowsOrExtends). The commit
\*   brings a size and an mtime and no bytes, so a landing between leaves what one before the grant would.
\* - Truncate: the daemon reads the size, then its Txn checks what it read. The read must be of the
\*   committed size, not one the node held from before (issue #370).
\* - A node's processes, handles and requests in flight: one holder, one append and one attribute
\*   request at a time. A key the node holds passes between its processes with no step here.
\* - Grant: the keys are read, then the Txn checks each key and each gap between them; the drop of
\*   the attributes marks any fetch sent before it as older, so none is taken for the grant's.
\* - OpenFirst: the owner registers and reads the attributes in one turn.
\* - An attribute read: it is served, and its answer arrives later, after another's or after a
\*   commit's. AttrReply reads storage as the answer arrives, so no answer is late, but under
\*   LateAttrs, which splits both ends of the kernel's requests and of the daemon's own reads
\*   (issue #397), and a drain's. The answer of an open is one step in all, and so is a truncate's but
\*   under TruncateAnswers: the code takes them by the rules LateAttrs checks (AttrsInOrder, CommitInOrder).
\*   A write let in beside a truncate on its way, as an O_TRUNC open's is, is left out: the cut may come after it.
\* - A setxattr or a link reads the attributes and has its Txn check them, one step (Rename), and its
\*   answer is another (OwnAnswer). A rename, whose answer brings none, is one step in all.
\* - Recalls, modes and the append key have no code yet.

EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Nodes,          \* client nodes, each a daemon and a kernel
    Regions,        \* {0}, {1} or {0, 1}
    MaxHandles,     \* handles one node can hold open on the file
    MaxWrites, MaxFailovers, MaxLost,
    MaxPauses, MaxLapses,  \* daemon pauses, and session leases that run out
    MaxResends,            \* recalls and drain asks the owner sends again
    MaxAppends,            \* O_APPEND writes, part of MaxWrites
    MaxMaps,               \* nodes on which a process maps the file
    MaxTruncates,          \* truncates to a smaller size,
    TruncSizes,            \* and the sizes, in regions, one may set
    MaxLocks,              \* grants of the file's lock
    MaxSetTimes,           \* utimes that set the mtime back to the one before a node's writes
    MaxRenames,            \* (LateAttrs) renames, links and setxattrs, which leave the size
    SplitCommit,           \* a commit is in flight while the node goes on
    LateAttrs,             \* attributes a daemon reads are served in one step and answered in a
                           \* later one, two such reads at a time
    Tier2AtStart           \* the format level brings Tier 2 from the start (else Raise)

CONSTANTS
    RecallFlush,            \* step 1: the recalled daemon flushes its buffered writes
    RecallDrop,             \* step 2: it drops the kernel's attributes, never its pages
    RecallInvalAlways,      \* step 2 is written while an attribute request is in flight too
    RecallInvalOnce,        \* step 2 is skipped while the daemon already revalidates the file
    RecallDirect,           \* step 3: its new opens use direct I/O
    RecallReval,            \* step 4: it revalidates old handles (attribute timeout 0)
    RevalCounter,           \* step 4's answers carry a new change counter as the mtime
    AttrSizeFromOwner,      \* step 4's answers carry the size read at the owner
    WriterDropsAttrs,       \* the writer answered WriteShared drops its kernel's attributes
    AnswerAfterRecall,      \* the owner answers the open or write only after the recall
    WriterMtime,            \* a daemon commits a new mtime before its first store that no close
                            \* or fsync commits, since an open answered with a mode or a recall:
                            \* a direct write or append (a recall's flush commits as a close does)
    SyncMtime,              \* an fdatasync commits a new mtime with what it stored, as an fsync does
    NoTimeoutAnswer,        \* a recall ends only by an acknowledgment or a fence
    AckNamesTerm,           \* an acknowledgment counts only in the owner term it names
    AckNamesRecall,         \* and only for the recall, by its number in the term, it names
    AttrWithinLease,        \* no attribute timeout reaches past the session lease
    EvictWaitsLease,        \* an eviction fences only once the session's lease ran out
    GraceBlocksOpens,       \* the new owner takes no new opens or writes in its grace period
    GraceUntilReregistered, \* the grace period lasts until every live session re-registered
    ReregCarriesWrote,      \* a re-registration says whether the node has written
    ReregCarriesMode,       \* and the mode it holds; a grace period's end recalls an Exclusive
                            \* holder beside other members
    RaiseRecalls,           \* the format level's raise recalls every member of a shared file
    RaiseCommits,           \* and commits a new mtime of a file open on one node
    StayWriteShared,        \* WriteShared ends only when one node still has the file open
    ReleaseCommits,         \* a last close commits the size and mtime of the node's writes
    SizeBeforeAck,          \* an extending write commits the size before it is acknowledged
    AppendKey,              \* appends take turns under the file's append key
    AppendStoreFirst,       \* an append stores its bytes before it commits the size
    KeepCacheCheck,         \* Tier 1: an open drops pages if the file changed since cached
    ReadWaitsWrite,         \* a READ waits for the WRITEs of its bytes the kernel sent before it
    OpenRecallsHolder,      \* a second node's open of an Exclusive file recalls the holder
    DropBesideDrain,        \* a recall's step 2 is written while a drain of the file runs
    SharedFlush,            \* a recall that finds a drain's flush in flight waits for it
    DrainInvalOnce,         \* a drain drops no attributes of a file the daemon already revalidates
    FlushWaitsPurge,        \* a recall's flush that extends the file waits for a pending purge
    DrainCutsPending,       \* a drain ask cuts a daemon's writes only while the file's purge is pending
    DrainPendingAtAnswer,   \* as the state that counts its answer shows, not one read before it
    DrainDrops,             \* a drain that lowers the size a kernel holds drops its attributes
    AppendWaitsPurge,       \* an append takes its key only once no purge is pending
    TruncateWaitsAppend,    \* a truncate commits only while the file's append key is free
    TruncateSetsShown,      \* a truncate to the size of the node's own uncommitted writes commits it
    GrantDropsAttrs,        \* a lock grant drops the kernel's attributes of the file
    GrantRefetches,         \* and the daemon's own: its next READ fetches them
    GrantTruncFetches,      \* and its next truncate compares against the size so fetched
    SettleSparesAsked,      \* a successor's settle of the key keeps an answer in flight
    SetBackSeen,            \* a node shows its kernel a write whose mtime a utimes set back
    ReleaseCarriesPeers,    \* a release commits again what another process of the node let go
                            \* of while its commit was in flight, before the key is free
    LostReleaseOwed,        \* a release whose commit was lost sends it again, or gives its writes
                            \* up and tells every handle, before the key is free
    AnswerClearsSent,       \* a commit's answer ends the node's claim on the writes it was sent
                            \* with, and on none acknowledged since
    AttrsInOrder,           \* attributes a daemon reads replace no newer ones it holds
    CommitInOrder,          \* nor do those a commit's answer brings
    HeldWhole,              \* a daemon holds a state the owner had: a rename's answer, which tells
                            \* the new ctime alone, moves nothing it holds
    FencedRefused,          \* no commit of a node fenced as it held the lock lands once another holds it:
                            \* the owner refuses it (models/sessions/sessions_txn.tla has how). One of a
                            \* node that held none may land at any time, if the file is as it compares
    CallMarksCut            \* the answer of a setxattr or link that landed on another node's change
                            \* marks it as a read's does, so an extension waits for its purge

\* Not modelled beside a truncate: mapped reads, whose oracle keeps a floor for a cut region
\* (hist.mfl) where a read() loses it, so a mapped read of the zeros a truncate left would count
\* as stale; a size committed after the acknowledgment; appends without their key or
\* sized before they store.
ASSUME MaxTruncates = 0 \/ (/\ MaxMaps = 0 /\ SizeBeforeAck
                            /\ MaxAppends = 0 \/ (AppendKey /\ AppendStoreFirst))
ASSUME LateAttrs => MaxAppends = 0
ASSUME MaxRenames > 0 => LateAttrs

NoPage == -1
\* No attribute request in flight. One in flight, for a read of region r that must return
\* at least fl, is "ok" until the node's attribute version moves: "local" if a write on the
\* node moved it (the window step 4 leaves open), "open" if the holder's open did, "settle" if
\* a successor's settle of the key did, else "stale".
\* rd is FALSE for a stat's, which reads nothing.
NoFetch == [st |-> "none", r |-> 0, fl |-> 0, rd |-> FALSE]
\* An append's state on its node: "took" the key (and read the size r), "stored" its bytes
\* at r, or (not AppendStoreFirst) "sized" by committing the size first; the write's number,
\* given as the bytes land, the offset ko the kernel's size gave it and whether its handle
\* is cached.
NoAppend == [st |-> "none", r |-> 0, id |-> 0, ko |-> 0, c |-> FALSE]
\* No release in flight. One is on from its start until the key is free or stays with another
\* process of the node, which holds the lock while peer is TRUE. due is "owed" while a process has
\* let go and no commit was sent since, "sent" from the commit that carries what it wrote until the
\* answer (a commit refused or lost is owed again), then "no".
NoRel == [on |-> FALSE, peer |-> FALSE, due |-> "no"]
\* No commit in flight. One is on from its send until its answer, with the write of each region
\* it was sent with, sn, the size it compares with the owner's, was, and the one it sets, to;
\* landed says that the owner took it, over that another node was granted the lock since its node's
\* fence. One with no mt sets the size alone, as the one a write past the file's allocation sends does.
NoCommit == [on |-> FALSE, landed |-> FALSE, over |-> FALSE, mt |-> FALSE, sn |-> [r \in Regions |-> 0], was |-> 0, to |-> 0]
\* (LateAttrs) Attributes, a ctime and a size, on their way to a daemon that has taken none. ans is the
\* answer to its kernel's request as it was served, or NoAttrs, and same says that its mtime is the one
\* the kernel holds; own is another read's of the daemon, as a READ's after a lease lapse, a getxattr's
\* or a chmod's, or, with call, a setxattr's or link's answer; known the last attributes it took, and
\* mk that they brought another node's change since the cut pending, so it waits for the purge; dr what the drain's read brings, whether the purge
\* was pending and the truncates left as it was served; cc the ctime a commit in flight was built on; tr
\* (TruncateAnswers) what a truncate of the node's own left as it landed, until its answer.
NoAttrs == [c |-> -1, s |-> NoPage]
NoLate == [ans |-> NoAttrs, same |-> FALSE, own |-> NoAttrs, call |-> FALSE,
           known |-> [c |-> 0, s |-> 1], mk |-> FALSE,
           dr |-> [at |-> NoAttrs, pd |-> FALSE, t |-> 0], cc |-> 0, tr |-> NoAttrs]
\* Whether a dead client's bytes are part of what is checked, and so the settles that free them: a configuration
\* that checks them replaces Settles with Settling, and every other leaves both out, to stay within its budget.
Settles == FALSE
Settling == TRUE
\* A write looks at its gap, and goes on once its settle's entry is gone, not once that is put. A negative
\* configuration replaces Looks or SettleAwaited with Not.
Looks == Settles
SettleAwaited == TRUE
Not == FALSE
\* A READ of bytes the daemon buffers waits for their flush and then reads storage, where another node's write
\* may have replaced them by the flush's answer. A negative configuration replaces ServesBuffer with ServingBuffer.
ServesBuffer == FALSE
ServingBuffer == TRUE
\* No purge pending.
NoCut == -1
\* by is the node whose settle put the entry, "none" for a truncate's, to the end of the regions it looked
\* at, and mk the highest claim a node answered the settle's drain with.
NoDrain == [on |-> FALSE, wait |-> {}, by |-> "none", to |-> 0, mk |-> 0]
Max(a, b) == IF a >= b THEN a ELSE b
Min(a, b) == IF a <= b THEN a ELSE b
SetMax(S) == IF S = {} THEN 0 ELSE CHOOSE x \in S : \A y \in S : x >= y
\* What a daemon answered in mode m learns: it buffers, opens direct, answers attribute
\* requests with timeout 0, owes an mtime commit before its next direct write (mt), and
\* has answered every attribute request with timeout 0 since it last dropped the kernel's
\* attributes (rv): not at a first open, whose LOOKUP was answered before the mode was known.
Flags(m) == CASE m = "Ex" -> [buffer |-> TRUE, direct |-> FALSE, reval |-> FALSE, mt |-> TRUE, rv |-> FALSE]
              [] m = "RS" -> [buffer |-> FALSE, direct |-> FALSE, reval |-> FALSE, mt |-> TRUE, rv |-> FALSE]
              [] m = "WS" -> [buffer |-> FALSE, direct |-> TRUE, reval |-> TRUE, mt |-> TRUE, rv |-> FALSE]
\* The number of the owner's next recall in its term. A number is reused once no recall or
\* acknowledgment of the term carries it, which the owner could not tell from a new one.
NextNo(ep, rm, am) ==
    LET used == {x.no : x \in {y \in rm : y.ep = ep}} \cup {x.no : x \in {y \in am : y.ep = ep}}
    IN CHOOSE k \in 1 .. Cardinality(used) + 1 : k \notin used /\ \A j \in 1 .. k - 1 : j \in used
ModeOf(M, W) == IF M = {} THEN "none" ELSE IF Cardinality(M) = 1 THEN "Ex"
                ELSE IF W \cap M # {} THEN "WS" ELSE "RS"

VARIABLES
    store, size,        \* storage: per region the stored write, and the committed size
    sizeq,              \* (not SizeBeforeAck) extensions acknowledged, size not yet committed
    members, wrote,     \* the owner's open registry: nodes with the file open, and those
                        \* known to have written
    mode,               \* the owner's cache mode: "none", "Ex", "RS" or "WS"
    pend,               \* the open or first write waiting on a recall, or <<>>
    epoch, grace,       \* the owner's term, and whether it is in its grace period
    rmsg, amsg,         \* recalls and acknowledgments in flight
    hc, hd,             \* per node, cached and direct-I/O handles open
    pc, attr,           \* per node, the kernel's pages and whether it trusts its attributes
    ksize, kmt,         \* per node, the kernel's size, and whether its mtime is the stored one
    kpo,                \* per node, what carries the stored mtime: the attributes its previous
                        \* cached open took ("open"), the answer in flight to its kernel ("ans");
                        \* or that it hides a write from its kernel ("owed", SetTimes)
    fetch,              \* per node, the kernel's attribute request in flight, or NoFetch
    dflags,             \* per node, what the daemon learned: buffer, direct, reval
    buf,                \* per node and region, the daemon's newest buffered write, or 0
    iw,                 \* per node, the daemon has written since it opened the file
    oq, wq,             \* per node, an open, or a first write to a region, waiting
    lease, paused,      \* per node, the session lease and whether the daemon is paused
    evicted, fenced,    \* per node, eviction requested, and fenced and acknowledged
    rereg,              \* per node, it still owes the new owner a re-registration
    tier2,              \* the owners learned the format level that brings Tier 2
    held,               \* the new owner's re-registered members holding the file Exclusive
    akey,               \* the session holding the file's append key, or "none"
    app,                \* per node, the append in progress, or NoAppend
    mp,                 \* per node, a process maps the file
    budget,             \* writes, failovers, lost messages, pauses, lapses and resends left
    hist,               \* history: acked and failed writes, close and open floors, flags
    cut,                \* the file's purge entry: the first region a truncate cut or a settle asks for, or NoCut
    drain,              \* the owner's drain of the entry: asked, and the members yet to answer
    dr,                 \* per node, the daemon's drain: "no", its "flush" in flight, or "held"
                        \* (flushed, new writes and attribute changes waiting), the term of
                        \* the owner that asked, (not DrainPendingAtAnswer) whether the purge
                        \* was pending at the ask, the size its flushed writes claim (cl), and up to
                        \* which region its last settle left other nodes' claims alone (lk)
    stale,              \* nodes that had the file open at a truncate and have not drained
                        \* since: their daemons may still hold the size from before it
    hdrop,              \* (not DropBesideDrain) nodes whose recall's step 2 a drain holds
    lk,                 \* the node holding the file's lock, or "none"
    rel,                \* (SplitCommit) the release of it in flight, or NoRel
    cm,                 \* (SplitCommit) per node, its commit in flight, or NoCommit
    mark,               \* (SplitCommit) per node, whether its daemon holds writes no commit of
                        \* the mtime carried, which its next close, fsync or release sends
    tf                  \* history: a purge zeroed a write it had not cut (lost), a daemon
                        \* served the cut bytes of a write-shared file (win), per region
                        \* the number of the last write before the purge that zeroed it, or -1
                        \* (pz), the size a truncate returned at with none committed (sz), and per
                        \* node the last write as its own last truncate or commit stored the size, or -1 (own)
VARIABLE late           \* (LateAttrs) per node, the attributes on their way, and those held

kvars == <<ksize, kmt, kpo, fetch>>
avars == <<akey, app>>
tvars == <<cut, drain, dr, stale, hdrop, tf>>
rvars == <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
           hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
           rereg, tier2, held, avars, mp, budget, hist>>
vars == <<rvars, tvars, lk, rel, cm, mark, late>>

Init ==
    /\ store = [r \in Regions |-> 0]
    /\ size = 1
    /\ sizeq = {}
    /\ members = {} /\ wrote = {} /\ mode = "none" /\ pend = <<>>
    /\ epoch = 1 /\ grace = FALSE
    /\ rmsg = {} /\ amsg = {}
    /\ hc = [n \in Nodes |-> 0] /\ hd = [n \in Nodes |-> 0]
    /\ pc = [n \in Nodes |-> [r \in Regions |-> NoPage]]
    /\ attr = [n \in Nodes |-> FALSE]
    /\ ksize = [n \in Nodes |-> 1] /\ kmt = [n \in Nodes |-> TRUE] /\ kpo = [n \in Nodes |-> {}]
    /\ fetch = [n \in Nodes |-> NoFetch]
    /\ dflags = [n \in Nodes |-> Flags("RS")]
    /\ buf = [n \in Nodes |-> [r \in Regions |-> 0]]
    /\ iw = [n \in Nodes |-> FALSE]
    /\ oq = [n \in Nodes |-> FALSE] /\ wq = [n \in Nodes |-> NoPage]
    /\ lease = [n \in Nodes |-> TRUE] /\ paused = [n \in Nodes |-> FALSE]
    /\ evicted = [n \in Nodes |-> FALSE] /\ fenced = [n \in Nodes |-> FALSE]
    /\ rereg = [n \in Nodes |-> FALSE]
    /\ tier2 = Tier2AtStart /\ held = {}
    /\ akey = "none" /\ app = [n \in Nodes |-> NoAppend]
    /\ mp = [n \in Nodes |-> FALSE]
    /\ budget = [w |-> MaxWrites, o |-> MaxFailovers, l |-> MaxLost, p |-> MaxPauses,
                 x |-> MaxLapses, r |-> MaxResends, a |-> MaxAppends, m |-> MaxMaps,
                 t |-> MaxTruncates, k |-> MaxLocks, s |-> MaxSetTimes, c |-> MaxRenames]
    /\ cut = NoCut /\ drain = NoDrain
    /\ dr = [n \in Nodes |-> [st |-> "no", ep |-> 0, pd |-> FALSE, cl |-> 0, lk |-> 0]]
    /\ stale = {} /\ hdrop = {} /\ lk = "none" /\ rel = NoRel
    /\ cm = [n \in Nodes |-> NoCommit] /\ mark = [n \in Nodes |-> FALSE]
    /\ late = [n \in Nodes |-> NoLate]
    /\ tf = [lost |-> FALSE, win |-> FALSE, pz |-> [r \in Regions |-> -1], sz |-> 0, own |-> [n \in Nodes |-> -1]]
    /\ hist = [acked |-> {}, failed |-> {}, spared |-> {}, back |-> {}, closed |-> [n \in Nodes |-> [r \in Regions |-> 0]],
               floor |-> [n \in Nodes |-> [r \in Regions |-> 0]], wr |-> [n \in Nodes |-> FALSE],
               bufd |-> [n \in Nodes |-> {}], staleWS |-> FALSE, staleCTO |-> FALSE,
               on |-> Tier2AtStart, t1 |-> 0, zero |-> FALSE,
               mfl |-> [n \in Nodes |-> [r \in Regions |-> 0]], staleMap |-> FALSE,
               staleOwn |-> FALSE, lfl |-> [n \in Nodes |-> [r \in Regions |-> 0]],
               staleLock |-> FALSE,
               mlk |-> [n \in Nodes |-> FALSE]]

\* The node's kernel holds a handle; a fenced node's applications still do.
Open(n) == hc[n] + hd[n] > 0
\* The daemon serves a request only while running, under a lease, and not fenced.
Serving(n) == ~paused[n] /\ lease[n] /\ ~fenced[n]
\* The size the daemon knows, with size s read of storage: s, or past it to its buffered writes
\* and the claim a drain's flush kept.
DSizeAt(n, s) == Max(Max(s, dr[n].cl), SetMax({r + 1 : r \in {x \in Regions : buf[n][x] # 0}}))
DSize(n) == DSizeAt(n, size)
\* A truncate's purge is pending, which a settle's is not.
CutDue == cut # NoCut /\ drain.by = "none"
\* The end of what n wrote past the size, or looked at.
Reach(n) == SetMax({size, dr[n].cl, dr[n].lk} \cup {r + 1 : r \in {x \in Regions : buf[n][x] # 0}})
\* The bytes n buffers for region r are those a commit in flight has stored.
LandedBuf(n, r) == buf[n][r] # 0 /\ cm[n].landed /\ cm[n].sn[r] = buf[n][r]
\* What the daemon reads for region r: its buffer, which a READ flushes first, but storage once a commit in
\* flight has stored it, else storage clamped to the size it knows.
DVAt(n, r, s) == IF buf[n][r] # 0 /\ (ServesBuffer \/ ~LandedBuf(n, r)) THEN buf[n][r]
                 ELSE IF buf[n][r] # 0 \/ r < Max(s, dr[n].cl) THEN store[r] ELSE 0
\* The size it last read of storage: what storage holds, but under LateAttrs.
Known(n) == IF LateAttrs THEN late[n].known.s ELSE size
DV(n, r) == DVAt(n, r, Known(n))
\* The file's attributes in storage. Each truncate, rename and setxattr moves the ctime on, whatever
\* clock it came from, and between two of them the size only grows, so the pair orders any two states.
Stored == [c |-> MaxTruncates - budget.t + MaxRenames - budget.c, s |-> size]
Newer(a, b) == a.c > b.c \/ (a.c = b.c /\ a.s > b.s)
\* What it holds once an answer brings attributes a.
Taken(n, a) == IF AttrsInOrder /\ Newer(late[n].known, a) THEN late[n].known ELSE a
\* The same with the mark of another node's change: what it held is not from, which a started from (a
\* itself for a read, the state before for a change of the node's own).
Bring(l, from, a) == [l EXCEPT !.known = a, !.mk = @ \/ l.known # from]
Take(l, from, a) == IF AttrsInOrder /\ Newer(l.known, a) THEN l ELSE Bring(l, from, a)
\* Every write acknowledged under Tier 2 and neither lost to a fence nor cut by a truncate,
\* per region: Tier 1's concurrent buffered writes end as the last flush stores them. One that landed
\* after its fence (CommitLand) is promised to no reader outside the lock: its handles were told EIO.
Newest(r) == SetMax({w.id : w \in {x \in hist.acked : x.r = r /\ x.id \notin hist.failed \cup hist.back
                                                     /\ x.id > hist.t1}})
\* What a node's mapped reads must return once it fetches attributes while it maps the file:
\* each region's newest write once Tier 2 is on.
Floors == [r \in Regions |-> IF hist.on THEN Newest(r) ELSE 0]
\* Tier 2 turns on for the file: writes acknowledged so far were Tier 1's.
TurnOn(h) == [h EXCEPT !.on = TRUE, !.t1 = IF h.on THEN @ ELSE MaxWrites - budget.w]
\* Tier 2 is on for the file, its raise's recalls answered, two nodes have the file open
\* and one of them has written to it since it opened it.
SharedWritten ==
    /\ hist.on
    /\ Cardinality({n \in Nodes : Open(n)}) >= 2
    /\ \E n \in Nodes : Open(n) /\ hist.wr[n]
\* The owner's view of nodes other than n that may cache or buffer the file.
Others(n) == members \ {n}
\* The mode once a node leaves the registry: WriteShared stays until one node is left,
\* or, with the rule off, ends once no more than one remaining member has written.
AfterLeave(M, W) ==
    IF mode = "none" THEN "none"
    ELSE IF mode = "WS" /\ Cardinality(M) >= 2
         THEN (IF ~StayWriteShared /\ Cardinality(W \cap M) <= 1 THEN "Ex" ELSE "WS")
         ELSE ModeOf(M, W)

\* The daemon's attribute answer, from size s read of storage: under revalidation (step 4) its size is read at the owner,
\* or with the rule off is the one the kernel holds, and its mtime is a change counter that
\* differs from every mtime the kernel holds, or with the rule off the stored one.
ASize(n, reval, s) == IF reval /\ ~AttrSizeFromOwner THEN ksize[n] ELSE DSizeAt(n, s)
ACounter(reval) == reval /\ RevalCounter
\* The kernel's pages once it takes the answer: all dropped iff its size or mtime differs
\* from what the kernel holds (auto_inval_data); same says that the mtime does not.
Kept(n, reval, s, same) ==
    IF ACounter(reval) \/ ~same \/ ASize(n, reval, s) # ksize[n]
    THEN [r \in Regions |-> NoPage] ELSE pc[n]
\* cur says that the answer's mtime is still the stored one.
TakeAttrs(n, reval, s, cur) ==
    /\ ksize' = [ksize EXCEPT ![n] = ASize(n, reval, s)]
    /\ kmt' = [kmt EXCEPT ![n] = cur /\ ~ACounter(reval)]
    /\ attr' = [attr EXCEPT ![n] = ~reval /\ (fetch[n].rd \/ "owed" \notin kpo[n])]
\* The daemon answers fetch f with an mtime the kernel never held, for a write whose mtime a utimes set
\* back: a read's always, a stat's only under the lock, as a stat is to see the time the utimes set.
LockedStatSeen == TRUE
ShowsOwed(n, f) == "owed" \in kpo[n] /\ (f.rd \/ (LockedStatSeen /\ lk = n))
\* An event on the node that moves its attribute version, for the reason why.
Moved(n, why) == [fetch EXCEPT ![n] = IF @.st = "ok" THEN [@ EXCEPT !.st = why] ELSE @]
\* A stored mtime commit: no kernel holds the new mtime.
MtimeMoves == kmt' = [m \in Nodes |-> FALSE] /\ kpo' = [m \in Nodes |-> {}]
\* n's own commit: its kernel's pages hold the writes it carries, so a read there is answered with the mtime its kernel
\* holds, where that was the stored one until the commit landed: the commit compares the stored times with those it
\* started from (OwnChecks), as its answer does not show another node's commit it landed on. A kernel owed an mtime lacks a
\* write though it holds the stored one (OwnOwesNone). Every drop spared matters,
\* as one between a write's fill of a page and its WRITE lets a READ put the old bytes back.
OwnChecks == TRUE
OwnOwesNone == TRUE
OwnMoves(n) == kmt' = [m \in Nodes |-> m = n /\ (kmt[n] \/ ~OwnChecks) /\ (OwnOwesNone => "owed" \notin kpo[n])] /\ kpo' = [m \in Nodes |-> {}]
\* Tier 2 turns on with no recall: the owner commits a new mtime of a file open on one
\* node, as other nodes may have cached it under Tier 1 since its holder last committed,
\* which no recall of the holder marks.
TurnOnAlone ==
    /\ hist' = TurnOn(hist)
    /\ IF RaiseCommits /\ ~hist.on /\ members # {} THEN MtimeMoves ELSE UNCHANGED <<kmt, kpo>>

\* The kernel reads region r from pages row with size ks: nothing past ks (end of file),
\* else the page it holds, else a READ through the daemon that fills the page.
ReadValAt(n, r, row, ks, s) == IF r >= ks THEN 0 ELSE IF row[r] # NoPage THEN row[r] ELSE DVAt(n, r, s)
ReadVal(n, r, row, ks) == ReadValAt(n, r, row, ks, Known(n))
NeedsDaemon(r, row, ks) == r < ks /\ row[r] = NoPage
FilledAt(n, r, row, ks, s) == IF NeedsDaemon(r, row, ks) THEN [row EXCEPT ![r] = DVAt(n, r, s)] ELSE row
Filled(n, r, row, ks) == FilledAt(n, r, row, ks, Known(n))

\* Close floors once a store at regions R supersedes them: the last store wins.
Superseded(cl, R) == [m \in Nodes |-> [r \in Regions |-> IF r \in R THEN 0 ELSE cl[m][r]]]
Buffered(n) == {r \in Regions : buf[n][r] # 0}

\* (not AppendStoreFirst) regions inside the size whose append has not stored its bytes.
Unstored == {app[m].r : m \in {x \in Nodes : app[x].st = "sized"}}

\* A read on node n returning v older than what region r stores, which n wrote.
OwnNewer(n, r, v) ==
    v < store[r] /\ store[r] \notin hist.failed /\ \E w \in hist.acked : w.id = store[r] /\ w.n = n

\* Region r stores n's own append. The kernel copied its bytes into the page its own size
\* gave, which a truncate on another node leaves past the file's end: a read whose attribute
\* answer the kernel dropped, whatever dropped it, serves the page it held at r. That page
\* can be one of cut bytes a drain left (docs/checklist/phase-7.md, A page of cut bytes
\* outlives its drain), which this exception hides until that item's oracle.
OwnAppend(n, r) == \E w \in hist.acked : w.id = store[r] /\ w.n = n /\ w.a

\* A read by the lock's holder n of region r returning v older than its lock floor, while
\* storage holds that floor or newer or no store superseded the close floor it came from: a
\* write outside the lock may land over it later, with an older number from a buffer.
StaleLock(n, r, v) ==
    /\ lk = n /\ v < hist.lfl[n][r]
    /\ \/ hist.lfl[n][r] <= store[r]
       \/ hist.lfl[n][r] <= SetMax({hist.closed[m][r] : m \in Nodes \ {n}})

\* A read on node n of region r returning v: checks the properties.
Check(n, r, v) ==
    hist' = [hist EXCEPT !.staleWS = @ \/ (SharedWritten /\ v < Newest(r)),
                         !.staleCTO = @ \/ v < hist.floor[n][r],
                         !.zero = @ \/ (v = 0 /\ r \in Unstored),
                         !.staleOwn = @ \/ OwnNewer(n, r, v),
                         !.staleLock = @ \/ StaleLock(n, r, v)]

-----------------------------------------------------------------------------
\* Reads, opens, writes and closes on a node.

\* read() on a cached handle: the kernel reads while it trusts its attributes; otherwise it
\* sends the daemon an attribute request first (AttrReply). Under revalidation the
\* attribute timeout is 0, so every read asks.
ReadCached(n, r) ==
    /\ hc[n] > 0 /\ fetch[n].st = "none"
    /\ IF attr[n]
       THEN /\ NeedsDaemon(r, pc[n], ksize[n]) => Serving(n)
            /\ Check(n, r, ReadVal(n, r, pc[n], ksize[n]))
            /\ pc' = [pc EXCEPT ![n] = Filled(n, r, pc[n], ksize[n])]
            /\ UNCHANGED fetch
       ELSE /\ fetch' = [fetch EXCEPT ![n] = [st |-> "ok", r |-> r, rd |-> TRUE,
                                              fl |-> IF SharedWritten THEN Newest(r) ELSE 0]]
            /\ UNCHANGED <<pc, hist>>
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, attr, ksize, kmt, kpo, dflags, buf, iw, oq, wq, lease, paused,
                   evicted, fenced, rereg, budget>>

\* A second reader of node n gets region r wrong under the lock while the kernel, which has stored the taken
\* answer's size ks and mtime, has yet to drop the pages (fuse_change_attributes_i lets go of fi->lock before
\* invalidate_inode_pages2): it finds the attributes current, or its own answer is discarded as overtaken, and
\* reads the page held before (issue #676). A drop still to come as a grant is answered needs no step of its
\* own: the grant has dropped those pages.
DropGap == TRUE
OvertakenRead(n, ks, s) ==
    DropGap /\ \E r \in Regions : StaleLock(n, r, ReadValAt(n, r, pc[n], ks, s))

\* The daemon answers the attribute request; the kernel takes the answer unless its
\* attribute version moved since it sent the request, then reads unless a stat sent it. A
\* read whose answer a write on its own node dropped is the window step 4 leaves open, and
\* counts for close-to-open only. Under the lock an answer a recall's or a drain's drop
\* ("stale") dropped is the same window (cache-coherence.md, Locks; #311); one an open's own
\* attributes dropped ("open") counts, as the open took fresh ones. A taken answer refreshes
\* the node's mapped pages. Under LateAttrs the answer carries what AttrServe read.
AttrReply(n) ==
    /\ fetch[n].st # "none" /\ Serving(n)
    /\ LateAttrs => late[n].ans # NoAttrs
    /\ LET f == fetch[n]
           s == IF LateAttrs THEN Taken(n, late[n].ans).s ELSE size
           owed == ShowsOwed(n, f)
           same == ~owed /\ IF LateAttrs THEN late[n].same ELSE kmt[n]
           cur == LateAttrs => "ans" \in kpo[n]
           reval == dflags[n].reval
           take == f.st = "ok"
           row == IF take THEN Kept(n, reval, s, same) ELSE pc[n]
           ks == IF take THEN ASize(n, reval, s) ELSE ksize[n]
           v == ReadValAt(n, f.r, row, ks, s)
       IN /\ pc' = [pc EXCEPT ![n] = IF f.rd THEN FilledAt(n, f.r, row, ks, s) ELSE row]
          /\ IF take THEN TakeAttrs(n, reval, s, cur) ELSE UNCHANGED <<attr, ksize, kmt>>
          /\ kpo' = [kpo EXCEPT ![n] = @ \ (IF take /\ owed THEN {"ans", "owed"} ELSE {"ans"})]
          /\ hist' = [hist EXCEPT
                 !.staleWS = @ \/ (f.rd /\ f.st # "local" /\ v < f.fl /\ v < Newest(f.r)),
                 !.staleCTO = @ \/ (f.rd /\ v < hist.floor[n][f.r]),
                 !.zero = @ \/ (f.rd /\ v = 0 /\ f.r \in Unstored),
                 !.staleOwn = @ \/ (f.rd /\ OwnNewer(n, f.r, v) /\ ~(~take /\ OwnAppend(n, f.r))),
                 !.staleLock = @ \/ (f.rd /\ f.st \in {"ok", "open", "settle"} /\ StaleLock(n, f.r, v))
                                 \/ (take /\ OvertakenRead(n, ks, s)),
                 !.mfl[n] = IF take /\ mp[n] THEN Floors ELSE @,
                 !.mlk[n] = @ \/ (take /\ mp[n] /\ lk = n)]
    /\ fetch' = [fetch EXCEPT ![n] = NoFetch]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg,
                   budget>>

\* read() on a direct-I/O handle goes to the daemon every time.
ReadDirect(n, r) ==
    /\ hd[n] > 0 /\ Serving(n)
    /\ Check(n, r, DV(n, r))
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused,
                   evicted, fenced, rereg, budget>>

OwnerFree == ~grace \/ ~GraceBlocksOpens

\* The kernel takes the attributes an open's LOOKUP brings, which a first open's daemon
\* answers before it learns the mode m, and the open answered in mode m keeps the pages
\* only with keep_cache: a cached open whose attributes equal those of the node's previous
\* cached open (Tier 1), as writes inside a write-shared file commit no mtime. Taking the
\* attributes drops the pages if they differ (auto_inval_data).
\* An open answered without keep_cache has the kernel drop the pages in the opener's own call, before any request
\* comes through its handle: the answer, the drop and that request are one step. An open answered in between, which
\* finds the attributes equal to this one's, is answered without keep_cache too, and drops the pages itself, so it is
\* an OpenMore of its own. Answered with it (KeepsAtAnswer), it reads the page this one has yet to drop (issue #681).
\* OvertakenOpen is that reading, in this open's own step: no second handle is in the state. Nor is what proves the drop
\* done: the daemon takes a request of the opener's own for it, and a RELEASE or a mapped page's WRITE is none
\* (docs/design/lock-page-drop.md).
\* A read in an older handle can still do so, as OvertakenRead: no open answer drops the page for it.
KeepsAtAnswer == FALSE
OvertakenOpen(n, m) ==
    KeepsAtAnswer /\ m # "WS" /\ "open" \notin kpo[n] /\ \E r \in Regions :
        /\ pc[n][r] # NoPage
        /\ ReadVal(n, r, pc[n], DSize(n)) < SetMax({hist.closed[m2][r] : m2 \in Nodes \ {n}})
OpenAttrs(n, m, first) ==
    LET lr == ~first /\ Flags(m).reval
    IN /\ pc' = IF ~KeepCacheCheck THEN pc
                ELSE [pc EXCEPT ![n] = IF m = "WS" \/ "open" \notin kpo[n] THEN [r \in Regions |-> NoPage]
                                       ELSE Kept(n, lr, size, kmt[n])]
       /\ ksize' = [ksize EXCEPT ![n] = ASize(n, lr, size)]
       /\ kmt' = [kmt EXCEPT ![n] = ~ACounter(lr)]
       /\ kpo' = [kpo EXCEPT ![n] = IF m # "WS" /\ ~ACounter(lr) THEN {"open"} ELSE {}]
       /\ attr' = [attr EXCEPT ![n] = ~lr]
       /\ fetch' = Moved(n, IF lk = n THEN "open" ELSE "stale")

\* A node's first handle, opened in mode m: cached unless m is WriteShared. An open the
\* owner answers with no mode (Tier 1) owes no mtime commit, as the raise commits for it.
Opened(n, m) ==
    /\ dflags' = [dflags EXCEPT ![n] = [Flags(m) EXCEPT !.mt = tier2]]
    /\ IF m = "WS"
       THEN hd' = [hd EXCEPT ![n] = @ + 1] /\ UNCHANGED hc
       ELSE hc' = [hc EXCEPT ![n] = @ + 1] /\ UNCHANGED hd
    /\ OpenAttrs(n, m, TRUE)
    /\ hist' = [hist EXCEPT !.mfl[n] = IF mp[n] THEN Floors ELSE @,
                            !.staleCTO = @ \/ OvertakenOpen(n, m),
                            !.floor[n] = [r \in Regions |->
                                            SetMax({hist.closed[m2][r] : m2 \in Nodes \ {n}})]]

\* open() of the file's first handle on n registers with the owner. A second node's open
\* of an Exclusive file recalls the holder, whose first write the owner has not seen, and
\* one of a file another node is known to have written recalls it; the open waits for the
\* recall. Otherwise the owner answers with the mode at once.
OpenFirst(n) ==
    /\ hc[n] + hd[n] = 0 /\ Serving(n) /\ OwnerFree /\ pend = <<>> /\ ~rereg[n]
    /\ LET M == members \cup {n}
           holders == {m \in Others(n) : m \in wrote \/ (OpenRecallsHolder /\ mode = "Ex")}
       IN IF ~tier2
          THEN /\ members' = M
               /\ Opened(n, "Ex")
               /\ oq' = [oq EXCEPT ![n] = FALSE]
               /\ UNCHANGED <<mode, pend, rmsg>>
          ELSE IF holders = {} \/ mode = "WS"
          THEN /\ members' = M
               /\ mode' = ModeOf(M, wrote)
               /\ Opened(n, ModeOf(M, wrote))
               /\ oq' = [oq EXCEPT ![n] = FALSE]
               /\ UNCHANGED <<pend, rmsg>>
          ELSE /\ LET no == NextNo(epoch, rmsg, amsg)
                  IN /\ pend' = [kind |-> "open", n |-> n, r |-> 0, wait |-> Others(n),
                                 q |-> mode = "Ex", no |-> no]
                     /\ rmsg' = rmsg \cup {[to |-> m, ep |-> epoch, q |-> mode = "Ex", no |-> no] :
                                           m \in Others(n)}
               /\ oq' = [oq EXCEPT ![n] = TRUE]
               /\ IF AnswerAfterRecall
                  THEN UNCHANGED <<members, mode, hc, hd, pc, attr, kvars, dflags, hist>>
                  ELSE /\ members' = M /\ mode' = "WS"
                       /\ Opened(n, "WS")
    /\ UNCHANGED <<store, size, sizeq, wrote, epoch, grace, amsg, buf, iw, wq, lease, paused,
                   evicted, fenced, rereg, budget>>

\* Another handle on a node that has the file open follows what the daemon learned; its
\* LOOKUP brings attributes as the first open's does.
OpenMore(n) ==
    /\ hc[n] + hd[n] > 0 /\ hc[n] + hd[n] < MaxHandles /\ Serving(n)
    /\ IF dflags[n].direct
       THEN hd' = [hd EXCEPT ![n] = @ + 1] /\ UNCHANGED hc
       ELSE hc' = [hc EXCEPT ![n] = @ + 1] /\ UNCHANGED hd
    /\ OpenAttrs(n, IF dflags[n].reval THEN "WS" ELSE "RS", FALSE)
    /\ hist' = [hist EXCEPT !.mfl[n] = IF mp[n] THEN Floors ELSE @,
                            !.staleCTO = @ \/ OvertakenOpen(n, IF dflags[n].reval THEN "WS" ELSE "RS")]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
                   rereg, budget>>

\* The kernel's page of region r once write id through a cached handle is answered: the
\* written bytes, or none when an attribute answer dropped the page while the WRITE was out,
\* or, unless the READ that refilled it meanwhile waited for the WRITE, the bytes the daemon
\* held before it. A buffered write is answered as it is taken.
WrotePage(n, r, id, cachedHandle, buffered) ==
    IF ~cachedHandle THEN {NoPage}
    ELSE IF buffered THEN {id}
    ELSE {id, NoPage} \cup (IF ReadWaitsWrite THEN {} ELSE {DV(n, r)})

\* A write the daemon has registered: buffered and acknowledged at once in Exclusive,
\* otherwise sent to the chunk primary; an extension commits the size before it is
\* acknowledged. A daemon writing direct first commits a new mtime if it owes one: writes
\* inside a write-shared file commit none, and a fenced writer never closes. A write through
\* a cached handle fills the kernel's page. The write's completion moves the node's attribute version and extends
\* the kernel's size. fl is what the daemon learned, as of this write. A write buffered past
\* the size while a purge is pending is cut as the truncate's are: its daemon has not
\* drained, and the drain ends its claim on the size.
DoWrite(n, r, cachedHandle, fl) ==
    LET id == MaxWrites - budget.w + 1
        buffered == fl.buffer
    IN /\ budget' = [budget EXCEPT !.w = @ - 1]
       /\ dflags' = [dflags EXCEPT ![n] = [fl EXCEPT !.mt = @ /\ buffered]]
       /\ IF ~buffered /\ WriterMtime /\ fl.mt THEN MtimeMoves
          ELSE UNCHANGED <<kmt, kpo>>
       /\ IF buffered
          THEN /\ buf' = [buf EXCEPT ![n][r] = id]
               /\ UNCHANGED <<store, size, sizeq>>
          ELSE /\ store' = [store EXCEPT ![r] = id]
               /\ IF r < size \/ SizeBeforeAck
                  THEN size' = Max(size, r + 1) /\ UNCHANGED sizeq
                  ELSE sizeq' = sizeq \cup {r} /\ UNCHANGED size
               /\ UNCHANGED buf
       /\ \E p \in WrotePage(n, r, id, cachedHandle, buffered) : pc' = [pc EXCEPT ![n][r] = p]
       /\ ksize' = [ksize EXCEPT ![n] = Max(@, r + 1)]
       /\ fetch' = Moved(n, "local")
       /\ hist' = [hist EXCEPT !.acked = @ \cup {[id |-> id, r |-> r, n |-> n, a |-> FALSE]},
                               !.failed = IF buffered /\ r >= size /\ cut # NoCut /\ n \in stale
                                          THEN @ \cup {id} ELSE @,
                               !.closed = IF buffered THEN @ ELSE Superseded(@, {r}),
                               !.wr[n] = TRUE,
                               !.bufd[n] = IF buffered THEN @ \cup {id} ELSE @]

\* The writer's daemon, answered WriteShared, drops its kernel's attributes; from then on
\* it revalidates the file.
WriterDrop(n) == attr' = IF WriterDropsAttrs THEN [attr EXCEPT ![n] = FALSE] ELSE attr
WSWriter(n) == [Flags("WS") EXCEPT !.rv = WriterDropsAttrs \/ dflags[n].rv]

\* write(): a node's first write to the file registers with the owner, which in
\* ReadShared first recalls every other member; later writes go straight on, and so does
\* a first write while the daemon holds the file Exclusive (a recall asks it later).
Write(n, r) ==
    /\ hc[n] + hd[n] > 0 /\ Serving(n) /\ budget.w > 0 /\ wq[n] = NoPage /\ app[n].st = "none"
    /\ \E cachedHandle \in {b \in BOOLEAN : IF b THEN hc[n] > 0 ELSE hd[n] > 0} :
       IF iw[n] \/ dflags[n].buffer
       THEN /\ DoWrite(n, r, cachedHandle, dflags[n])
            /\ iw' = [iw EXCEPT ![n] = TRUE]
            /\ UNCHANGED <<members, wrote, mode, pend, rmsg, wq, attr>>
       ELSE /\ OwnerFree /\ pend = <<>> /\ ~rereg[n]
            /\ IF mode = "RS" /\ Others(n) # {}
               THEN /\ LET no == NextNo(epoch, rmsg, amsg)
                       IN /\ pend' = [kind |-> "write", n |-> n, r |-> r, wait |-> Others(n),
                                      q |-> FALSE, no |-> no]
                          /\ rmsg' = rmsg \cup {[to |-> m, ep |-> epoch, q |-> FALSE, no |-> no] :
                                                m \in Others(n)}
                    /\ IF AnswerAfterRecall
                       THEN /\ wq' = [wq EXCEPT ![n] = r]
                            /\ UNCHANGED <<members, wrote, mode, dflags, iw, pc, attr, kvars,
                                           buf, store, size, sizeq, budget, hist>>
                       ELSE /\ wrote' = wrote \cup {n} /\ mode' = "WS"
                            /\ WriterDrop(n)
                            /\ iw' = [iw EXCEPT ![n] = TRUE]
                            /\ DoWrite(n, r, cachedHandle, WSWriter(n))
                            /\ UNCHANGED <<members, wq>>
               ELSE LET m == IF mode \in {"Ex", "WS"} THEN mode ELSE "Ex"
                    IN /\ wrote' = wrote \cup {n}
                       /\ IF m = "WS" THEN WriterDrop(n) ELSE UNCHANGED attr
                       /\ iw' = [iw EXCEPT ![n] = TRUE]
                       /\ DoWrite(n, r, cachedHandle, IF m = "WS" THEN WSWriter(n) ELSE Flags(m))
                       /\ UNCHANGED <<members, mode, pend, rmsg, wq>>
    /\ UNCHANGED <<epoch, grace, amsg, hc, hd, oq, lease, paused, evicted, fenced, rereg>>

\* (not SizeBeforeAck) the size of an acknowledged extension is committed.
CommitSize(r) ==
    /\ r \in sizeq
    /\ size' = Max(size, r + 1)
    /\ sizeq' = sizeq \ {r}
    /\ UNCHANGED <<store, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
                   rereg, budget, hist>>

\* The daemon writes its buffer to storage and commits the size it knows, and the mtime if
\* it held a write, extends the file or bump is TRUE.
Flushed(n) == [r \in Regions |-> IF buf[n][r] # 0 THEN buf[n][r] ELSE store[r]]
FlushBuf(n, bump) ==
    /\ store' = Flushed(n)
    /\ size' = DSize(n)
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ IF bump \/ DSize(n) > size \/ \E r \in Regions : buf[n][r] # 0
       THEN OwnMoves(n) ELSE UNCHANGED <<kmt, kpo>>

\* Close floors once n's flush stores its buffer and commits: each region holding n's own
\* write, buffered or stored, is n's floor there. Taken from what the flush must store, not
\* from store', so a release that stores nothing still owes its writes.
LetGo(n, cl) ==
    [Superseded(cl, Buffered(n)) EXCEPT ![n] =
        [r \in Regions |-> IF \E w \in hist.acked : /\ w.n = n /\ w.r = r /\ w.id = Flushed(n)[r]
                                                    /\ w.id \notin hist.failed
                           THEN Flushed(n)[r] ELSE @[r]]]

\* close() of a handle, the kernel's FLUSH and RELEASE in one; the last one flushes the buffer,
\* commits the size and mtime of a file the node wrote, and leaves the registry, and a file left
\* open on one node returns to Exclusive. A write can fall between a FLUSH and the RELEASE, or come
\* with no FLUSH after it, so the code commits at the RELEASE too, before it leaves. (not
\* ReleaseCommits) the RELEASE stores the buffer and commits nothing.
Close(n) ==
    /\ hc[n] + hd[n] > 0 /\ Serving(n) /\ fetch[n].st = "none" /\ app[n].st = "none"
    /\ dr[n].st = "no"
    /\ \E cachedHandle \in {b \in BOOLEAN : IF b THEN hc[n] > 0 ELSE hd[n] > 0} :
         IF cachedHandle THEN hc' = [hc EXCEPT ![n] = @ - 1] /\ UNCHANGED hd
                         ELSE hd' = [hd EXCEPT ![n] = @ - 1] /\ UNCHANGED hc
    /\ IF hc[n] + hd[n] = 1
       THEN /\ ~cm[n].on
            /\ IF ReleaseCommits THEN FlushBuf(n, iw[n])
               ELSE /\ store' = Flushed(n) /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
                    /\ UNCHANGED <<size, kmt, kpo>>
            /\ LET M == members \ {n}
                   W == wrote \ {n}
               IN /\ members' = M /\ wrote' = W
                  /\ mode' = AfterLeave(M, W)
            /\ iw' = [iw EXCEPT ![n] = FALSE]
            /\ hist' = [hist EXCEPT !.closed = LetGo(n, @), !.wr[n] = FALSE, !.bufd[n] = {}]
            /\ stale' = stale \ {n}
            /\ drain' = [drain EXCEPT !.wait = @ \ {n}]
       ELSE UNCHANGED <<store, size, buf, kmt, kpo, members, wrote, mode, iw, hist, stale, drain>>
    /\ UNCHANGED <<sizeq, pend, epoch, grace, rmsg, amsg, pc, attr, ksize, fetch, dflags, oq,
                   wq, lease, paused, evicted, fenced, rereg, budget>>

\* fsync() and fdatasync(): the daemon flushes its buffer and commits the size and mtime; the file
\* stays open. What it stored is a close floor: an open on another node since sees it, and a lock's
\* next holder, though this one is fenced before it lets go.
Fsync(n) ==
    /\ hc[n] + hd[n] > 0 /\ Serving(n) /\ (Buffered(n) # {} \/ DSize(n) > size) /\ ~cm[n].on
    /\ LateAttrs => dr[n].st = "no"
    /\ FlushBuf(n, TRUE)
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = LetGo(n, @)]
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg, budget>>

\* cl with what processes of n let go of, or a utimes on n commits, a floor from then on: under
\* SplitCommit the commit may be still to come, and a grant on another node, once the key is free,
\* asks for it. Of a write whose commit landed, it is what storage holds, as a writer under no lock
\* may have stored over it since.
Owes(n, cl) ==
    [cl EXCEPT ![n] = [r \in Regions |->
        LET id == IF buf[n][r] \in hist.bufd[n] THEN buf[n][r] ELSE store[r]
        IN IF \E w \in hist.acked : w.n = n /\ w.r = r /\ w.id = id /\ w.id \notin hist.failed
           THEN id ELSE @[r]]]

\* utimes() after n's writes, Tier 1 alone: the daemon flushes its buffer and commits the size with the
\* time it is given, here the mtime from before the writes, which the other kernels may still
\* hold, and counts the writes committed, so no later close moves the mtime for them. The ctime
\* moves all the same, which an open compares (kpo), and so does the count of the mtimes set
\* back: with SetBackSeen a node that finds it moved owes its kernel an mtime it does not hold (kpo's
\* "owed"), as if the stored one had moved, and gives it to its next read, or stat under the lock
\* (ShowsOwed); until then no answer has a timeout. A chmod, a rename or an xattr's change, which moves neither the mtime
\* nor the count, is left out: it asks nothing of the kernel's pages.
\* kmt is the kernel's own mtime against the stored one, so a rule comparing with what the
\* daemon last fetched, which a getxattr or a commit does with no word to the kernel, passes here
\* where it hides a write: the code compares with what its replies showed the kernel, checked by
\* TestALockCarriesAWriteWhoseMtimeWasSetBackAfterAFetchTheKernelNeverSaw.
\* Its answer ends what OwnMoves claims: the kernel takes the mtime with no page dropped, though it may have discarded the
\* answer before it, which told of another node's write. So the one it is given is no stored one, and the next read's drops
\* the pages. A negative configuration replaces the first with the second. That the kernel can discard an answer is not
\* modelled: a page it kept so is one it has yet to be shown the mtime of.
SetattrKeepsOwn == FALSE
SetattrKeptOwn == TRUE
SetTimes(n) ==
    /\ ~tier2 /\ budget.s > 0 /\ Open(n) /\ Serving(n) /\ iw[n] /\ dr[n].st = "no" /\ app[n].st = "none"
    /\ ~cm[n].on
    /\ budget' = [budget EXCEPT !.s = @ - 1]
    /\ store' = Flushed(n) /\ size' = DSize(n)
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ iw' = [iw EXCEPT ![n] = FALSE]
    /\ kmt' = [m \in Nodes |-> IF m = n THEN SetattrKeepsOwn ELSE kmt[m]]
    /\ kpo' = [m \in Nodes |-> IF SetBackSeen /\ m # n /\ kmt[m] THEN {"owed"} ELSE {}]
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = Owes(n, Superseded(@, Buffered(n)))]
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, oq, wq, lease, paused, evicted, fenced, rereg>>

\* (not SyncMtime) fdatasync() with no mtime: only a flush that extends the file commits one, with the size.
Fdatasync(n) ==
    /\ ~SyncMtime
    /\ hc[n] + hd[n] > 0 /\ Serving(n) /\ (Buffered(n) # {} \/ DSize(n) > size) /\ ~cm[n].on
    /\ LateAttrs => dr[n].st = "no"
    /\ store' = Flushed(n)
    /\ size' = DSize(n)
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ IF size' # size THEN OwnMoves(n) ELSE UNCHANGED <<kmt, kpo>>
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = LetGo(n, @)]
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg, budget>>

-----------------------------------------------------------------------------
\* Mapped pages.

\* A process on n maps the file through one of its handles; the daemon negotiates
\* FUSE_DIRECT_IO_ALLOW_MMAP, so a direct one too. The model reads the mapping only while
\* the node has the file open.
Map(n) ==
    /\ Open(n) /\ ~mp[n] /\ budget.m > 0
    /\ mp' = [mp EXCEPT ![n] = TRUE]
    /\ budget' = [budget EXCEPT !.m = @ - 1]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, hist>>

\* A read of the mapping: the kernel serves the page it holds whatever its attributes say,
\* else faults it in through the daemon; past the kernel's size the access faults.
MapRead(n, r) ==
    /\ mp[n] /\ Open(n) /\ r < ksize[n]
    /\ NeedsDaemon(r, pc[n], ksize[n]) => Serving(n)
    /\ LET v == ReadVal(n, r, pc[n], ksize[n])
       IN hist' = [hist EXCEPT !.staleMap = @ \/ (v < hist.mfl[n][r] /\ v < Newest(r)),
                               !.staleCTO = @ \/ v < hist.floor[n][r],
                               !.zero = @ \/ (v = 0 /\ r \in Unstored),
                               !.staleLock = @ \/ (hist.mlk[n] /\ StaleLock(n, r, v))]
    /\ pc' = [pc EXCEPT ![n] = Filled(n, r, pc[n], ksize[n])]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, mp, budget>>

\* stat() on a node that maps the file: the kernel fetches attributes it does not trust.
Stat(n) ==
    /\ mp[n] /\ Open(n) /\ ~attr[n] /\ fetch[n].st = "none"
    /\ fetch' = [fetch EXCEPT ![n] = [NoFetch EXCEPT !.st = "ok"]]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, ksize, kmt, kpo, dflags, buf, iw, oq, wq, lease, paused,
                   evicted, fenced, rereg, mp, budget, hist>>

-----------------------------------------------------------------------------
\* Appends.

\* write() through an O_APPEND handle on a node writing straight to storage: the daemon
\* takes the append key in a Txn that reads the size, and ignores the offset ko the
\* kernel's size gave. The kernel holds the inode lock until the write completes. A node's
\* first write registers as a first write in WriteShared does.
AppendTake(n) ==
    /\ hc[n] + hd[n] > 0 /\ Serving(n) /\ budget.a > 0 /\ wq[n] = NoPage
    /\ app[n].st = "none" /\ ~dflags[n].buffer /\ size \in Regions
    /\ ~AppendKey \/ akey = "none"
    /\ dr[n].st = "no" /\ (AppendWaitsPurge => cut = NoCut)
    /\ \E c \in {b \in BOOLEAN : IF b THEN hc[n] > 0 ELSE hd[n] > 0} :
         app' = [app EXCEPT ![n] = [st |-> "took", r |-> size, id |-> 0, ko |-> ksize[n], c |-> c]]
    /\ akey' = IF AppendKey THEN n ELSE akey
    /\ budget' = [budget EXCEPT !.a = @ - 1]
    /\ IF iw[n]
       THEN UNCHANGED <<wrote, dflags, iw, attr>>
       ELSE /\ OwnerFree /\ pend = <<>> /\ ~rereg[n] /\ mode = "WS"
            /\ wrote' = wrote \cup {n}
            /\ dflags' = [dflags EXCEPT ![n] = WSWriter(n)]
            /\ WriterDrop(n)
            /\ iw' = [iw EXCEPT ![n] = TRUE]
    /\ UNCHANGED <<store, size, sizeq, members, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   pc, kvars, buf, oq, wq, lease, paused, evicted, fenced, rereg, hist>>

\* The append is acknowledged and the key released. A cached handle's kernel copied the
\* bytes into its page at ko, not where they were stored; the write's completion moves the
\* node's attribute version and extends the kernel's size past ko.
AppendDone(n, id, cl) ==
    LET a == [app[n] EXCEPT !.id = id]
    IN /\ akey' = IF akey = n THEN "none" ELSE akey
       /\ app' = [app EXCEPT ![n] = NoAppend]
       /\ pc' = IF a.ko \in Regions
                THEN [pc EXCEPT ![n][a.ko] = IF a.c THEN a.id ELSE NoPage] ELSE pc
       /\ ksize' = [ksize EXCEPT ![n] = Max(@, a.ko + 1)]
       /\ fetch' = Moved(n, "local")
       /\ hist' = [hist EXCEPT !.acked = @ \cup {[id |-> a.id, r |-> a.r, n |-> n, a |-> TRUE]},
                               !.closed = cl, !.wr[n] = TRUE]

\* The daemon stores the append's bytes at the size it read, first committing a new mtime
\* if it owes one. No truncate has moved the size since: one waits for the key.
AppendStore(n) ==
    /\ app[n].st \in {"took", "sized"} /\ Serving(n) /\ budget.w > 0
    /\ dr[n].st = "no"
    /\ IF WriterMtime /\ dflags[n].mt
       THEN MtimeMoves /\ dflags' = [dflags EXCEPT ![n].mt = FALSE]
       ELSE UNCHANGED <<kmt, kpo, dflags>>
    /\ LET id == MaxWrites - budget.w + 1
       IN /\ budget' = [budget EXCEPT !.w = @ - 1]
          /\ store' = [store EXCEPT ![app[n].r] = id]
          /\ IF app[n].st = "sized"
             THEN AppendDone(n, id, Superseded(hist.closed, {app[n].r}))
             ELSE /\ app' = [app EXCEPT ![n].st = "stored", ![n].id = id]
                  /\ hist' = [hist EXCEPT !.closed = Superseded(@, {app[n].r})]
                  /\ UNCHANGED <<akey, pc, ksize, fetch>>
    /\ UNCHANGED <<size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   attr, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg>>

\* One Txn raises the size to at least the append's end and deletes the key. Without the
\* key it is a compare-and-set on the size read, and the loser stores again at the new size.
AppendCommit(n) ==
    /\ app[n].st = IF AppendStoreFirst THEN "stored" ELSE "took"
    /\ Serving(n)
    /\ IF ~AppendKey /\ size # app[n].r
       THEN /\ size \in Regions
            /\ app' = [app EXCEPT ![n].st = "took", ![n].r = size]
            /\ UNCHANGED <<size, akey, pc, kvars, hist>>
       ELSE /\ size' = Max(size, app[n].r + 1)
            /\ IF AppendStoreFirst THEN AppendDone(n, app[n].id, hist.closed) /\ UNCHANGED <<kmt, kpo>>
               ELSE /\ app' = [app EXCEPT ![n].st = "sized"]
                    /\ UNCHANGED <<akey, pc, kvars, hist>>
    /\ UNCHANGED <<store, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   attr, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg, budget>>

-----------------------------------------------------------------------------
\* Recalls.

\* The recalled daemon flushes its buffer, drops the kernel's attributes unless it already
\* revalidates the file (the drop moves the attribute version, so the kernel drops an answer
\* in flight and its read serves the pages it holds), opens the file with direct I/O from
\* now on and revalidates its old handles, then acknowledges, saying whether it has
\* written. Recalled from Exclusive by a second open, a daemon that has not written only
\* stops buffering, so that its first write registers, and keeps its cache: the file
\* becomes ReadShared. A drain of the file on the node shares the flush: a recall that
\* finds the drain's flush in flight waits for it, and never for the drain's answer, which
\* holds new writes and attribute changes the kernel asks for but not step 2. As every flush, it
\* waits for the node's commit in flight, which would land older bytes over it.
Recalled(n, msg) ==
    /\ msg \in rmsg /\ msg.to = n /\ Serving(n)
    /\ SharedFlush => dr[n].st # "flush"
    /\ ~cm[n].on
    /\ rmsg' = rmsg \ {msg}
    /\ LET full == ~msg.q \/ iw[n]
           flush == RecallFlush /\ dr[n].st # "flush"
           drop == /\ RecallDrop /\ full
                   /\ ~RecallInvalOnce \/ ~dflags[n].rv
                   /\ RecallInvalAlways \/ fetch[n].st = "none"
           now == drop /\ (DropBesideDrain \/ dr[n].st = "no")
       IN /\ IF flush THEN FlushBuf(n, FALSE) ELSE UNCHANGED <<store, size, buf, kmt, kpo>>
          /\ attr' = IF now THEN [attr EXCEPT ![n] = FALSE] ELSE attr
          /\ fetch' = IF now THEN Moved(n, "stale") ELSE fetch
          /\ hdrop' = IF drop /\ ~now THEN hdrop \cup {n} ELSE hdrop
          /\ hist' = IF flush
                     THEN [hist EXCEPT !.bufd[n] = {}, !.closed = Superseded(@, Buffered(n))]
                     ELSE hist
          /\ dflags' = [dflags EXCEPT ![n] = [buffer |-> FALSE,
                                              direct |-> (RecallDirect /\ full) \/ @.direct,
                                              reval |-> (RecallReval /\ full) \/ @.reval,
                                              mt |-> full \/ @.mt,
                                              rv |-> (drop /\ ((RecallReval /\ full) \/ @.reval))
                                                     \/ @.rv]]
    /\ amsg' = amsg \cup {[from |-> n, ep |-> msg.ep, no |-> msg.no, wrote |-> iw[n]]}
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, hc, hd, pc, ksize, iw, oq,
                   wq, lease, paused, evicted, fenced, rereg, budget>>

\* The owner counts an acknowledgment from a node it waits on only if it names the owner's
\* own term and the pending recall's number: a resent recall's second acknowledgment, or a
\* delayed one of a failed owner's, can arrive while a later recall is pending. It records
\* whether the node, if it still has the file open, has written.
AckRecv(a) ==
    /\ a \in amsg
    /\ amsg' = amsg \ {a}
    /\ LET counts == /\ pend # <<>> /\ a.from \in pend.wait
                     /\ (~AckNamesTerm \/ a.ep = epoch)
                     /\ (~AckNamesRecall \/ a.no = pend.no)
       IN /\ pend' = IF counts THEN [pend EXCEPT !.wait = @ \ {a.from}]
                     ELSE pend
          /\ wrote' = IF counts /\ a.wrote /\ a.from \in members THEN wrote \cup {a.from} ELSE wrote
    /\ UNCHANGED <<store, size, sizeq, members, mode, epoch, grace, rmsg, hc, hd,
                   pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
                   rereg, budget, hist>>

\* The owner sends the pending recall again to a member that has not acknowledged it
\* (every ReclaimGap); the daemon carries out a recall it already did as a no-op.
Resend(m) ==
    /\ pend # <<>> /\ m \in pend.wait /\ budget.r > 0
    /\ budget' = [budget EXCEPT !.r = @ - 1]
    /\ rmsg' = rmsg \cup {[to |-> m, ep |-> epoch, q |-> pend.q, no |-> pend.no]}
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, hist>>

\* (not NoTimeoutAnswer) the owner counts a recall as answered after a timeout alone.
TimeoutAnswer(m) ==
    /\ ~NoTimeoutAnswer /\ pend # <<>> /\ m \in pend.wait
    /\ pend' = [pend EXCEPT !.wait = @ \ {m}]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, budget, hist>>

\* Every recall answered: the open or write goes on, and the file is WriteShared once a
\* member has written.
Complete ==
    /\ pend # <<>> /\ pend.wait = {} /\ pend.kind # "raise"
    /\ pend' = <<>>
    /\ LET n == pend.n IN
       IF pend.kind = "open"
       THEN /\ oq' = [oq EXCEPT ![n] = FALSE]
            /\ IF AnswerAfterRecall /\ ~fenced[n]
               THEN /\ Serving(n)
                    /\ members' = members \cup {n}
                    /\ mode' = ModeOf(members \cup {n}, wrote)
                    /\ Opened(n, ModeOf(members \cup {n}, wrote))
               ELSE UNCHANGED <<members, mode, hc, hd, pc, attr, kvars, dflags, hist>>
            /\ UNCHANGED <<wrote, iw, wq, store, size, sizeq, buf, budget>>
       ELSE /\ wq' = [wq EXCEPT ![n] = NoPage]
            /\ IF AnswerAfterRecall /\ Open(n) /\ ~fenced[n]
               THEN LET m == ModeOf(members, wrote \cup {n})
                    IN /\ Serving(n)
                       /\ wrote' = wrote \cup {n} /\ mode' = m
                       /\ IF m = "WS" THEN WriterDrop(n) ELSE UNCHANGED attr
                       /\ iw' = [iw EXCEPT ![n] = TRUE]
                       /\ \E cachedHandle \in {b \in BOOLEAN : IF b THEN hc[n] > 0 ELSE hd[n] > 0} :
                            DoWrite(n, pend.r, cachedHandle,
                                    IF m = "WS" THEN WSWriter(n) ELSE Flags(m))
               ELSE UNCHANGED <<wrote, mode, dflags, attr, kvars, iw, store, size, sizeq, buf,
                                pc, budget, hist>>
            /\ UNCHANGED <<members, oq, hc, hd>>
    /\ UNCHANGED <<epoch, grace, rmsg, amsg, lease, paused, evicted, fenced, rereg>>

\* A recall or an acknowledgment is lost.
Lose ==
    /\ budget.l > 0
    /\ \/ \E m \in rmsg : rmsg' = rmsg \ {m} /\ UNCHANGED amsg
       \/ \E a \in amsg : amsg' = amsg \ {a} /\ UNCHANGED rmsg
    /\ budget' = [budget EXCEPT !.l = @ - 1]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, hc, hd,
                   pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
                   rereg, hist>>

-----------------------------------------------------------------------------
\* Sessions, pauses and the owner's failover.

\* A daemon pauses while its kernel and applications keep running, or runs again.
Pause(n) ==
    /\ IF paused[n] THEN UNCHANGED budget
       ELSE budget.p > 0 /\ budget' = [budget EXCEPT !.p = @ - 1]
    /\ paused' = [paused EXCEPT ![n] = ~@]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, evicted,
                   fenced, rereg, hist>>

\* The writes of n that no commit will cover once it dies or gives its claim up: those only its daemon held, and
\* those a drain's flush stored past the size. (Settles) Of the stored ones it leaves to hist.spared those below
\* the reach of another live node, which looked over them as their writer lived, or below a claim the settle under
\* way has counted: a commit may show them, as a crash may keep a write no fsync covered, and a later settle may zero
\* them (freeing-space.md, "A client that dies may leave bytes under another's mark"). Those n itself left so are
\* lost with it.
Spared(n, r) ==
    \/ \E m \in Nodes \ {n} : r < IF Settles THEN (IF fenced[m] THEN 0 ELSE Reach(m)) ELSE dr[m].cl
    \/ drain.by # "none" /\ r < drain.mk
Orphans(n) == {r \in Regions : size <= r /\ store[r] # 0 /\ (r < dr[n].cl \/ (r < Reach(n) /\ store[r] \in hist.spared))}
Gone(n) == hist.bufd[n] \cup {store[r] : r \in {x \in Orphans(n) : ~Spared(n, x)}}
Leaves(n) == IF Settles THEN {store[r] : r \in {x \in Orphans(n) : Spared(n, x)}} ELSE {}

\* The session lease ends on the client (a pause, a partition, a control-plane outage, or
\* renewals stopped by an eviction). The attribute timeouts the daemon gave the kernel
\* end with it.
LeaseEnd(n) ==
    /\ lease[n] /\ ~fenced[n] /\ budget.x > 0
    /\ budget' = [budget EXCEPT !.x = @ - 1]
    /\ lease' = [lease EXCEPT ![n] = FALSE]
    /\ attr' = IF AttrWithinLease THEN [attr EXCEPT ![n] = FALSE] ELSE attr
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, kvars, dflags, buf, iw, oq, wq, paused, evicted, fenced,
                   rereg, hist>>

\* A renewal is answered: the daemon serves again. The file's pages stay: no attribute timeout
\* outlived the lease, so the kernel asks for attributes before it serves one.
Renew(n) ==
    /\ ~lease[n] /\ ~paused[n] /\ ~evicted[n] /\ ~fenced[n]
    /\ lease' = [lease EXCEPT ![n] = TRUE]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, paused, evicted,
                   fenced, rereg, budget, hist>>

\* The owner asks the control plane to evict a member that left a recall unanswered for
\* recall_timeout; the control plane stops renewing its session.
Evict(n) ==
    /\ pend # <<>> /\ n \in pend.wait /\ ~evicted[n]
    /\ evicted' = [evicted EXCEPT ![n] = TRUE]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused,
                   fenced, rereg, budget, hist>>

\* The fence is committed and acknowledged once the session's lease has run out (or, with
\* the rule off, at once on an eviction). Owners drop its opens and count its recalls as
\* answered; its buffered writes are lost, and reported to its handles as errors, so they are a
\* floor for no later holder of the lock; the append key it held is free.
Fence(n) ==
    /\ ~fenced[n]
    /\ ~lease[n] \/ (~EvictWaitsLease /\ evicted[n])
    /\ fenced' = [fenced EXCEPT ![n] = TRUE]
    /\ LET M == members \ {n}
           W == wrote \ {n}
       IN /\ members' = M /\ wrote' = W
          /\ mode' = AfterLeave(M, W)
    /\ pend' = IF pend # <<>> /\ n \in pend.wait
               THEN [pend EXCEPT !.wait = @ \ {n}] ELSE pend
    /\ LET gone == IF Settles THEN Gone(n) ELSE hist.bufd[n]
       IN hist' = [hist EXCEPT !.failed = @ \cup gone, !.spared = (@ \ gone) \cup Leaves(n), !.bufd[n] = {},
                               !.closed[n] = [r \in Regions |-> IF @[r] \in gone THEN 0 ELSE @[r]]]
    /\ akey' = IF akey = n THEN "none" ELSE akey
    /\ stale' = stale \ {n} /\ hdrop' = hdrop \ {n}
    /\ drain' = [drain EXCEPT !.wait = @ \ {n}]
    /\ dr' = [dr EXCEPT ![n].st = "no", ![n].cl = IF Settles THEN 0 ELSE @, ![n].lk = 0]
    /\ UNCHANGED <<store, size, sizeq, epoch, grace, rmsg, amsg, hc, hd, pc, attr, kvars,
                   dflags, buf, iw, oq, wq, lease, paused, evicted, rereg, app, budget>>

\* The owner fails over: its registry and any recall in progress are lost, and the new
\* owner, in a newer term, starts a grace period. Waiting opens and writes are sent again,
\* and the purger asks the new owner for the drain.
OwnerFailover ==
    /\ budget.o > 0
    /\ drain' = [drain EXCEPT !.on = FALSE, !.wait = {}, !.mk = 0]
    /\ budget' = [budget EXCEPT !.o = @ - 1]
    /\ epoch' = epoch + 1
    /\ members' = {} /\ wrote' = {} /\ mode' = "none" /\ pend' = <<>>
    /\ grace' = TRUE
    /\ amsg' = {}
    /\ rereg' = [n \in Nodes |-> Open(n) /\ ~fenced[n]]
    /\ held' = {}
    /\ oq' = [n \in Nodes |-> FALSE]
    /\ wq' = [n \in Nodes |-> NoPage]
    /\ UNCHANGED <<store, size, sizeq, rmsg, hc, hd, pc, attr, kvars, dflags, buf, iw,
                   lease, paused, evicted, fenced, tier2, hist>>

\* A node re-registers its open file with the new owner, with whether it has written and
\* whether it holds the file Exclusive (buffering).
Reregister(n) ==
    /\ rereg[n] /\ Serving(n)
    /\ rereg' = [rereg EXCEPT ![n] = FALSE]
    /\ members' = members \cup {n}
    /\ wrote' = IF iw[n] /\ ReregCarriesWrote THEN wrote \cup {n} ELSE wrote
    /\ held' = IF dflags[n].buffer /\ ReregCarriesMode THEN held \cup {n} ELSE held
    /\ mode' = IF grace \/ ~tier2 THEN mode ELSE ModeOf(members', wrote')
    /\ UNCHANGED <<store, size, sizeq, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, tier2,
                   budget, hist>>

\* A full recall of members W, for the raise and a grace period's end.
RecallMembers(W) ==
    LET no == NextNo(epoch, rmsg, amsg)
    IN /\ pend' = [kind |-> "raise", n |-> CHOOSE x \in W : TRUE, r |-> 0, wait |-> W,
                   q |-> FALSE, no |-> no]
       /\ rmsg' = rmsg \cup {[to |-> m, ep |-> epoch, q |-> FALSE, no |-> no] : m \in W}

\* The grace period ends once every session that had the file open re-registered or was
\* fenced; the owner computes the mode from the registry, once it recalled every member
\* in full if one holds the file Exclusive beside others.
EndGrace ==
    /\ grace
    /\ GraceUntilReregistered => \A n \in Nodes : rereg[n] => fenced[n]
    /\ grace' = FALSE
    /\ held' = {}
    /\ IF tier2 /\ held \cap members # {} /\ Cardinality(members) >= 2
       THEN RecallMembers(members) /\ UNCHANGED <<mode, hist, kmt, kpo>>
       ELSE /\ mode' = IF tier2 THEN ModeOf(members, wrote) ELSE mode
            /\ IF tier2 THEN TurnOnAlone ELSE UNCHANGED <<hist, kmt, kpo>>
            /\ UNCHANGED <<pend, rmsg>>
    /\ UNCHANGED <<store, size, sizeq, members, wrote, epoch, amsg, hc, hd,
                   pc, attr, ksize, fetch, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
                   rereg, tier2, budget>>

\* The owners learn the format level that brings Tier 2. A file open on two or more nodes,
\* each of which may cache and buffer it as an Exclusive holder, has every member recalled;
\* in a grace period, the period's end does it.
Raise ==
    /\ ~tier2 /\ pend = <<>>
    /\ tier2' = TRUE
    /\ IF grace
       THEN UNCHANGED <<mode, pend, rmsg, hist, kmt, kpo>>
       ELSE IF RaiseRecalls /\ Cardinality(members) >= 2
            THEN RecallMembers(members) /\ UNCHANGED <<mode, hist, kmt, kpo>>
            ELSE /\ mode' = ModeOf(members, wrote)
                 /\ TurnOnAlone
                 /\ UNCHANGED <<pend, rmsg>>
    /\ UNCHANGED <<store, size, sizeq, members, wrote, epoch, grace, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg, held,
                   budget>>

\* The raise's recalls are answered: the mode follows from the acknowledgments.
RaiseDone ==
    /\ pend # <<>> /\ pend.kind = "raise" /\ pend.wait = {}
    /\ pend' = <<>>
    /\ mode' = ModeOf(members, wrote)
    /\ hist' = TurnOn(hist)
    /\ UNCHANGED <<store, size, sizeq, members, wrote, epoch, grace, rmsg, amsg, hc, hd, pc,
                   attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg,
                   tier2, held, budget>>

\* The kernel's attribute timeout runs out.
AttrExpire(n) ==
    /\ attr[n]
    /\ attr' = [attr EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, budget, hist>>

-----------------------------------------------------------------------------
\* Truncates, drains and the purge.

\* A negative configuration replaces the first with the second: a node's own truncate leaves it a claim on the size it set.
TruncateKeepsClaim == FALSE
TruncatedSizeKept == TRUE
\* The same for a commit whose node wrote on while it was on its way.
CommitKeepsClaim == FALSE
CommittedSizeKept == TRUE
\* A configuration that checks TruncateEndsClaim or CommitEndsClaim replaces the first with the second; every other leaves
\* the node's own truncate or commit unnoted, a state fewer.
NotesOwn == FALSE
NotesOwnTruncate == TRUE
\* The first replaced with the second, a node also truncates to the size the file has, below its own uncommitted writes, as
\* when another node's truncate has just set it: it changes the size of nothing stored, and cuts those writes.
CutsOwnAlone == FALSE
CutsOwnWrites == TRUE

\* truncate() to s regions through n's daemon: one transaction commits the size, a new mtime
\* and the purge entry, and truncate returns. It registers nothing with the owner, and waits
\* behind a drain of the file on its node. The daemon stores its buffered writes below the size first
\* and drops those past it. The size committed covers all it wrote, so it ends the node's claim on the
\* size: a lower one since is another node's, and shows at once (TruncateEndsClaim). The mtime of its
\* writes is still owed (mark). Its kernel takes the new attributes and drops every page (fuse_do_setattr). Every
\* write acknowledged past the size is cut, a buffered one on another node at that node's
\* drain, and a node that will not drain loses its claim at once. The other nodes with the file open keep the size they last read until they drain.
\* The transaction commits only while the file's append key is free, so no append is in
\* flight on a live node: one would store at an offset the truncate moved, or have stored
\* bytes it cut. A fenced appender's key is free, and the bytes it stored past the size are
\* cut. The kernel's inode lock keeps a truncate behind an append on its own node.
\* (The trace check has entry FALSE for a file with nothing past s to purge.)
TruncateTo(n, s, entry) ==
    /\ ~entry => (cut = NoCut /\ \A r \in Regions : r >= s => store[r] = 0)
    /\ Serving(n) /\ budget.t > 0 /\ s <= size /\ s < DSize(n) /\ dr[n].st = "no" /\ app[n].st = "none" /\ ~cm[n].on
    /\ TruncateWaitsAppend => akey = "none"
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ size' = s
    /\ IF entry THEN cut' = s /\ drain' = NoDrain ELSE UNCHANGED <<cut, drain>>
    /\ stale' = (stale \ {n}) \cup {m \in Nodes \ {n} : Open(m) /\ ~fenced[m]}
    /\ dr' = [m \in Nodes |-> IF m \in stale' THEN [dr[m] EXCEPT !.lk = 0]
                              ELSE [dr[m] EXCEPT !.cl = IF m = n /\ TruncateKeepsClaim THEN Min(DSizeAt(n, 0), s) ELSE 0, !.lk = 0]]
    /\ store' = [r \in Regions |-> IF r < s THEN Flushed(n)[r] ELSE store[r]]
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ pc' = [pc EXCEPT ![n] = [r \in Regions |-> NoPage]]
    /\ ksize' = [ksize EXCEPT ![n] = s]
    /\ kmt' = [m \in Nodes |-> m = n] /\ kpo' = [m \in Nodes |-> {}]
    /\ attr' = [attr EXCEPT ![n] = IF Open(n) THEN ~dflags[n].reval ELSE @]
    /\ fetch' = Moved(n, "local")
    /\ hist' = [hist EXCEPT
           !.failed = @ \cup {w.id : w \in {x \in hist.acked : x.r >= s}}
                        \cup {app[m].id : m \in {x \in Nodes : app[x].st = "stored" /\ app[x].r >= s}},
           !.bufd[n] = {},
           !.closed = Superseded(@, {r \in Regions : r >= s} \cup Buffered(n)),
           !.floor = [m \in Nodes |-> [r \in Regions |-> IF r >= s THEN 0 ELSE @[m][r]]],
           !.lfl = [m \in Nodes |-> [r \in Regions |-> IF r >= s THEN 0 ELSE @[m][r]]]]
    /\ tf' = [tf EXCEPT !.sz = 0, !.own = IF NotesOwn THEN [@ EXCEPT ![n] = MaxWrites - budget.w] ELSE @]
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg, tier2, held,
                   avars, mp, hdrop>>
Truncate(n, s) == (s < size \/ CutsOwnAlone) /\ TruncateTo(n, s, TRUE)

\* A configuration replaces the first with the second to have a truncate below the node's own uncommitted writes, and no
\* lower than the size stored, land in one step and be answered in a later one (LateAttrs).
TruncateAnswers == FALSE
TruncateAnswering == TRUE
\* The answer marks the cut as the node's transaction made it, so an extension waits for its purge. A negative
\* configuration replaces the first with the second: only where the node shows a size past the cut as the answer comes.
MarksAsSent == TRUE
MarksAsShown == FALSE

\* It lands: what TruncateTo does to storage and to the other nodes. n holds what it held until the answer.
TruncateLand(n, s) ==
    /\ TruncateAnswers /\ LateAttrs /\ late[n].tr = NoAttrs
    /\ Serving(n) /\ budget.t > 0 /\ size <= s /\ s < DSize(n) /\ dr[n].st = "no" /\ app[n].st = "none" /\ ~cm[n].on
    /\ akey = "none"
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ size' = s /\ cut' = s /\ drain' = NoDrain
    /\ stale' = (stale \ {n}) \cup {m \in Nodes \ {n} : Open(m) /\ ~fenced[m]}
    /\ dr' = [m \in Nodes |-> IF m = n \/ m \in stale' THEN dr[m] ELSE [dr[m] EXCEPT !.cl = 0, !.lk = 0]]
    /\ store' = [r \in Regions |-> IF r < s THEN Flushed(n)[r] ELSE store[r]]
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> IF r < s THEN 0 ELSE @[r]]]
    /\ kmt' = [m \in Nodes |-> FALSE] /\ kpo' = [m \in Nodes |-> {}]
    /\ hist' = [hist EXCEPT
           !.failed = @ \cup {w.id : w \in {x \in hist.acked : x.r >= s}},
           !.bufd[n] = {},
           !.closed = Superseded(@, {r \in Regions : r >= s} \cup Buffered(n)),
           !.floor = [m \in Nodes |-> [r \in Regions |-> IF r >= s THEN 0 ELSE @[m][r]]],
           !.lfl = [m \in Nodes |-> [r \in Regions |-> IF r >= s THEN 0 ELSE @[m][r]]]]
    /\ late' = [m \in Nodes |-> [late[m] EXCEPT !.mk = FALSE, !.tr = IF m = n THEN Stored' ELSE @]]
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr, ksize, fetch,
                   dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg, tier2, held,
                   avars, mp, hdrop, tf, lk, rel, cm, mark>>

\* Its answer comes. The end of n's session may have dropped the writes it cut meanwhile (CommitLost), so n may show no
\* more than the size it set. The kernel takes it as TruncateTo's, but for the mtime, which another node's commit may
\* have moved on.
TruncateAnswer(n) ==
    /\ late[n].tr # NoAttrs /\ Serving(n)
    /\ LET l == late[n]
           a == l.tr
           shows == Max(DSizeAt(n, Known(n)), dr[n].lk)
       IN /\ late' = [late EXCEPT ![n] =
                 [Take(l, l.known, a) EXCEPT !.tr = NoAttrs, !.ans = NoAttrs, !.same = FALSE, !.own = IF l.call THEN @ ELSE NoAttrs,
                                             !.mk = cut # NoCut /\ (@ \/ MarksAsSent \/ shows > a.s)]]
          /\ ksize' = [ksize EXCEPT ![n] = late'[n].known.s]
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ dr' = [dr EXCEPT ![n].cl = 0, ![n].lk = 0]
    /\ pc' = [pc EXCEPT ![n] = [r \in Regions |-> NoPage]]
    /\ attr' = [attr EXCEPT ![n] = IF Open(n) THEN ~dflags[n].reval ELSE @]
    /\ fetch' = Moved(n, "local")
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, kmt, kpo,
                   dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg, tier2, held,
                   avars, mp, budget, hist, cut, drain, stale, hdrop, tf, lk, rel, cm, mark>>

\* Until then the node's other calls that change the file wait for it: its writes behind the kernel's inode lock, its commits,
\* drains and closes behind the daemon's.
BehindTruncate == TruncateAnswers => \A n \in Nodes : late[n].tr # NoAttrs =>
    /\ ~\E w \in hist'.acked \ hist.acked : w.n = n
    /\ dr'[n].st = "no" /\ cm'[n] = cm[n] /\ hc'[n] + hd'[n] >= hc[n] + hd[n]
    /\ buf'[n] = buf[n] \/ budget'.l < budget.l

\* (not TruncateSetsShown) truncate() to the size the node's uncommitted writes reach, which is
\* the one it shows, is taken for done and returns. With the rule it commits them, as Fsync does.
TruncateShown(n) ==
    /\ ~TruncateSetsShown /\ Open(n) /\ Serving(n) /\ budget.t > 0 /\ DSize(n) > size
    /\ dr[n].st = "no" /\ ~cm[n].on
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ tf' = [tf EXCEPT !.sz = DSize(n)]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
                   rereg, tier2, held, avars, mp, hist, cut, drain, dr, stale, hdrop>>

\* Before the purger runs the entry it asks the owner to drain the file, and the owner asks
\* every member, out of its grace period; a truncate since starts the drain again.
DrainAsk ==
    /\ cut # NoCut /\ ~drain.on /\ ~grace /\ \A n \in Nodes : rereg[n] => fenced[n]
    /\ drain' = [drain EXCEPT !.on = TRUE, !.wait = members]
    /\ UNCHANGED <<rvars, cut, dr, stale, hdrop, tf>>

\* A daemon takes the owner's ask: it sends its buffered writes to storage and holds the
\* file's new writes and attribute changes (a truncate, a close's commit) until it answers.
\* An ask also comes when the owner waits for none from the node: sent again after the
\* node's answer, or for an earlier truncate, or after the purge ran.
DrainTake(n) ==
    /\ Serving(n) /\ dr[n].st = "no" /\ ~cm[n].on
    /\ \/ drain.on /\ n \in drain.wait /\ UNCHANGED budget
       \/ /\ ~(drain.on /\ n \in drain.wait) /\ Open(n) /\ budget.r > 0
          /\ budget' = [budget EXCEPT !.r = @ - 1]
    /\ dr' = [dr EXCEPT ![n] = [st |-> IF Buffered(n) # {} THEN "flush" ELSE "held",
                                ep |-> epoch, pd |-> CutDue, cl |-> @.cl, lk |-> @.lk]]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
                   rereg, tier2, held, avars, mp, hist, cut, drain, stale, hdrop, tf>>

\* The drain's flush lands. It commits no size: the writes it stored past the size keep
\* their claim on it until the answer.
DrainFlushed(n) ==
    /\ dr[n].st = "flush" /\ Serving(n)
    /\ dr' = [dr EXCEPT ![n].st = "held", ![n].cl = SetMax({@} \cup {r + 1 : r \in Buffered(n)})]
    /\ store' = [r \in Regions |-> IF buf[n][r] # 0 THEN buf[n][r] ELSE store[r]]
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ hist' = [hist EXCEPT !.bufd[n] = {},
                            !.closed = Superseded(@, {r \in Buffered(n) : r < size})]
    /\ UNCHANGED <<size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc,
                   attr, kvars, dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg, tier2,
                   held, avars, mp, budget, cut, drain, stale, hdrop, tf>>

\* The daemon answers with a read of the attributes marked drained, which the owner counts
\* in the term that asked, and takes the size from it: the reply is no step of its own here, and
\* purge.tla has what a node cuts when it is lost. The same read shows whether the
\* file's purge entry is pending: if it is, the writes past the size lose their claim and
\* the purge zeroes them; if not, the next commit covers them. A size lower than its kernel
\* holds drops the kernel's attributes, unless the daemon already revalidates the file: the
\* drop would discard a revalidating read's answer in flight, and the read serve the pages it
\* holds, as a second drop by a recall would. (not DropBesideDrain) a recall's step 2 held
\* is written now. (not DrainCutsPending) every answer cuts; (not DrainPendingAtAnswer) the
\* daemon decides from what it read at the ask.
DrainTaken(n, s, pd) ==
    LET cuts == ~DrainCutsPending \/ IF DrainPendingAtAnswer THEN pd ELSE dr[n].pd
        ds == IF cuts THEN s ELSE Max(s, dr[n].cl)
        drop == \/ DrainDrops /\ ksize[n] > ds /\ (~DrainInvalOnce \/ ~dflags[n].rv)
                \/ n \in hdrop
    IN /\ dr' = [dr EXCEPT ![n].st = "no", ![n].cl = IF cuts THEN 0 ELSE @]
       /\ attr' = IF drop THEN [attr EXCEPT ![n] = FALSE] ELSE attr
       /\ fetch' = IF drop THEN Moved(n, "stale") ELSE fetch
       /\ hdrop' = hdrop \ {n}
       /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc,
                      hd, pc, ksize, kmt, kpo, dflags, buf, iw, oq, wq, lease, paused, evicted,
                      fenced, rereg, tier2, held, avars, mp, budget, hist, cut, tf>>
DrainCounted(n) ==
    drain' = IF dr[n].ep # epoch THEN drain
             ELSE [drain EXCEPT !.wait = @ \ {n}, !.mk = IF drain.by # "none" /\ n \in drain.wait THEN Max(@, dr[n].cl) ELSE @]
DrainAnswer(n) ==
    /\ ~LateAttrs /\ dr[n].st = "held" /\ Serving(n)
    /\ DrainTaken(n, size, CutDue)
    /\ DrainCounted(n)
    /\ stale' = stale \ {n}
\* (LateAttrs) The owner has counted the read (DrainServe) before the daemon takes its answer, and
\* another truncate may have come between, whose drain the node still owes.
DrainLate(n) ==
    /\ LateAttrs /\ dr[n].st = "held" /\ late[n].dr.at # NoAttrs /\ Serving(n)
    /\ DrainTaken(n, Taken(n, late[n].dr.at).s, late[n].dr.pd)
    /\ stale' = IF late[n].dr.t = budget.t THEN stale \ {n} ELSE stale
    /\ UNCHANGED drain

\* A write past a gap that holds bytes, or a size set over them, first has the file settled, as they may be a
\* dead client's: a purge entry like a truncate's to the size the file has, whose drain has each node
\* answer the end of what it claims and cut nothing, and whose purge spares what lies below the
\* highest claim (purge.tla's Settle). to is the end of n's write, or the size it sets.
GapSettle(n, to) ==
    /\ cut = NoCut /\ Serving(n) /\ dr[n].st = "no" /\ ~cm[n].on
    /\ cut' = size /\ drain' = [NoDrain EXCEPT !.by = n, !.to = to]
    /\ UNCHANGED <<rvars, dr, stale, hdrop, tf>>

\* Every member answered or left: the purger zeroes the cut regions and removes the entry. A settle's
\* node goes on then, over the claims the purge spared.
Punch ==
    /\ cut # NoCut /\ drain.on /\ drain.wait = {}
    /\ LET from == Max(cut, drain.mk)
       IN /\ store' = [r \in Regions |-> IF r >= from THEN 0 ELSE store[r]]
          /\ tf' = [tf EXCEPT !.lost = @ \/ \E r \in Regions :
                                               r >= from /\ store[r] # 0 /\ store[r] \notin hist.failed \cup hist.spared,
                              !.pz = [r \in Regions |-> IF r >= from THEN MaxWrites - budget.w ELSE @[r]]]
    /\ dr' = [n \in Nodes |-> IF n = drain.by /\ ~fenced[n] THEN [dr[n] EXCEPT !.lk = Min(drain.mk, drain.to)] ELSE dr[n]]
    /\ cut' = NoCut
    /\ drain' = NoDrain
    /\ UNCHANGED <<size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc,
                   attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg,
                   tier2, held, avars, mp, budget, hist, stale, hdrop>>

\* A daemon that has not drained since a truncate answers a READ inside the size it last
\* read from the chunks, which hold the cut bytes until the purge: read() on a direct handle,
\* or a page the kernel fills while it trusts a size from before the truncate. The model lets
\* any such daemon do so, though one that fetched the attributes since would not. The window
\* is the design's: truncate returns before its drain (TruncateSeen).
ReadStale(n, r) ==
    /\ n \in stale /\ Serving(n) /\ r >= size /\ buf[n][r] = 0 /\ store[r] # 0
    /\ \/ hd[n] > 0 /\ UNCHANGED pc
       \/ /\ hc[n] > 0 /\ attr[n] /\ fetch[n].st = "none" /\ r < ksize[n] /\ pc[n][r] = NoPage
          /\ pc' = [pc EXCEPT ![n][r] = store[r]]
    /\ tf' = [tf EXCEPT !.win = @ \/ SharedWritten]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg,
                   tier2, held, avars, mp, budget, hist, cut, drain, dr, stale, hdrop>>

\* Its write there, straight to the chunks, is acknowledged and commits no size: the write
\* is cut as it lands, and the purge zeroes it. A daemon that drained and still holds the size from
\* before the cut would write there too, or one that holds the cut size and does not know that it is
\* another node's, and that write no truncate cut (issues #397 and #422).
WriteStale(n, r) ==
    /\ Serving(n) /\ r >= size /\ budget.w > 0 /\ dr[n].st = "no"
    /\ \/ n \in stale /\ iw[n] /\ ~dflags[n].buffer
       \/ n \notin stale /\ (r < Known(n) \/ (LateAttrs /\ cut # NoCut /\ ~late[n].mk))
    /\ Open(n) /\ wq[n] = NoPage
    /\ LET id == MaxWrites - budget.w + 1
       IN /\ budget' = [budget EXCEPT !.w = @ - 1]
          /\ store' = [store EXCEPT ![r] = id]
          /\ \E c \in {b \in BOOLEAN : IF b THEN hc[n] > 0 ELSE hd[n] > 0} :
               \E p \in WrotePage(n, r, id, c, FALSE) : pc' = [pc EXCEPT ![n][r] = p]
          /\ hist' = [hist EXCEPT !.acked = @ \cup {[id |-> id, r |-> r, n |-> n, a |-> FALSE]},
                                  !.failed = IF n \in stale THEN @ \cup {id} ELSE @, !.wr[n] = TRUE]
    /\ iw' = [iw EXCEPT ![n] = TRUE]
    /\ IF WriterMtime /\ dflags[n].mt THEN MtimeMoves ELSE UNCHANGED <<kmt, kpo>>
    /\ dflags' = [dflags EXCEPT ![n].mt = FALSE]
    /\ ksize' = [ksize EXCEPT ![n] = Max(@, r + 1)]
    /\ fetch' = Moved(n, "local")
    /\ tf' = [tf EXCEPT !.win = @ \/ SharedWritten]
    /\ UNCHANGED <<size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   attr, buf, oq, wq, lease, paused, evicted, fenced, rereg, tier2, held,
                   avars, mp, cut, drain, dr, stale, hdrop>>

\* An extension, a flush's or a write's, waits for a pending purge of the file.
PurgeFirst == size' > size => cut = NoCut \/ (~SettleAwaited /\ drain.by # "none")
\* A draining daemon holds the file's new writes, and one that took the truncate holds a
\* write past the size until the purge, where one that has not buffers it under the size it
\* last read. A settle's drain counts the writes a node sends until it answers.
HoldsWrites == \A w \in hist'.acked \ hist.acked :
                  dr[w.n].st = "no" /\ (w.r >= size /\ cut # NoCut =>
                      w.n \in stale \/ (drain.by # "none" /\ (~drain.on \/ w.n \in drain.wait)))
\* A write past the size leaves no region of its gap that holds bytes its node has not settled.
LooksFirst == \A w \in hist'.acked \ hist.acked :
                  Looks => \A r \in Regions : Reach(w.n) <= r /\ r < w.r =>
                               store[r] = 0 \/ (~SettleAwaited /\ drain.by = w.n /\ r < drain.to)

-----------------------------------------------------------------------------
\* The file's lock.

\* The key of a fenced session is free.
LockFree == IF lk = "none" THEN TRUE ELSE fenced[lk]

\* A process on n is granted the file's lock. What a read under it must return, per region
\* the node buffers nothing of that is not stored, is what other nodes last let go of there, at a
\* release or a close, as an open's floor. A read in flight began before the grant, which asks nothing of it.
\* The key names a fenced node that held it, and so has the owner refuse that node's commit from then on. A lock
\* promises nothing against a node that held none, whose commit may still land (fsclient's
\* TestAFencedWritersLateCommitUnderAnotherNodesLock). Each taking of a free key is this step, however the
\* daemon learns of it. The owners a daemon lists are no state here: one whose unlock landed with its answer lost
\* stays listed beside a free key, and a key the session then finds it took is a Grant, never a Settle.
GrantDropsPages == TRUE
Grant(n) ==
    /\ budget.k > 0 /\ LockFree /\ Open(n) /\ Serving(n) /\ fetch[n].st = "none"
    /\ lk' = n /\ rel' = NoRel
    /\ budget' = [budget EXCEPT !.k = @ - 1]
    /\ attr' = IF GrantDropsAttrs THEN [attr EXCEPT ![n] = FALSE] ELSE attr
    /\ pc' = IF GrantDropsPages THEN [pc EXCEPT ![n] = [r \in Regions |-> NoPage]] ELSE pc
    /\ hist' = [hist EXCEPT !.lfl[n] = [r \in Regions |->
                               IF buf[n][r] = 0 \/ LandedBuf(n, r) THEN SetMax({hist.closed[m][r] : m \in Nodes \ {n}})
                               ELSE 0],
                            !.mlk[n] = FALSE]
    /\ cm' = [m \in Nodes |-> IF lk # m \/ ~cm[m].on THEN cm[m]
                              ELSE IF FencedRefused THEN NoCommit ELSE [cm[m] EXCEPT !.over = TRUE]]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced,
                   rereg, tier2, held, avars, mp, tvars, mark>>

\* (not SplitCommit) The holder lets go: the daemon commits its buffered writes, the size, and the
\* mtime of a file the node wrote, as a close does, before the key is free; what it let go of is a
\* close floor.
Unlock(n) ==
    /\ ~SplitCommit /\ lk = n /\ Serving(n) /\ dr[n].st = "no" /\ app[n].st = "none"
    /\ lk' = "none"
    /\ FlushBuf(n, iw[n])
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = LetGo(n, @)]
    /\ PurgeFirst
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, iw, oq, wq, lease, paused, evicted, fenced, rereg,
                   tier2, held, avars, mp, budget, tvars, rel, cm, mark>>

\* (SplitCommit) The holder lets go: its daemon starts to release the key.
ReleaseStart(n) ==
    /\ SplitCommit /\ lk = n /\ ~rel.on /\ Serving(n) /\ app[n].st = "none"
    /\ rel' = [on |-> TRUE, peer |-> FALSE, due |-> "owed"]
    /\ hist' = [hist EXCEPT !.closed = Owes(n, @)]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, budget, tvars, lk, cm, mark>>

\* Another process of the node takes the lock while a release is in flight: the key is still
\* the node's, so nothing is asked of the owner and nothing dropped.
PeerLock(n) ==
    /\ lk = n /\ rel.on /\ ~rel.peer /\ Open(n) /\ Serving(n) /\ budget.k > 0
    /\ rel' = [rel EXCEPT !.peer = TRUE]
    /\ budget' = [budget EXCEPT !.k = @ - 1]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, hist, tvars, lk, cm, mark>>

\* And lets go of it before the release ended: the closing process still counts as a holder,
\* so this one's unlock returns with nothing sent, and the release owes its writes a commit.
\* left says that yet another process holds the lock: Next leaves it to this step and PeerLock
\* right after, and only a trace takes the two as one.
PeerUnlock(n, left) ==
    /\ lk = n /\ rel.peer /\ Serving(n) /\ app[n].st = "none"
    /\ rel' = [rel EXCEPT !.peer = left, !.due = IF ReleaseCarriesPeers THEN "owed" ELSE @]
    /\ hist' = [hist EXCEPT !.closed = Owes(n, @)]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, budget, tvars, lk, cm, mark>>

\* The key is freed once a commit of what each process let go of is answered, or none is left to
\* send; a commit sent after, of a writer under no lock, may still be in flight. Or it stays with
\* the process of the node that took the lock meanwhile, and the release is over.
MayFree(n) == rel.due = "no" \/ (rel.due = "owed" /\ ~mark[n])
ReleaseEnd(n) ==
    /\ lk = n /\ rel.on /\ Serving(n)
    /\ ~rel.peer => MayFree(n)
    /\ rel' = NoRel
    /\ lk' = IF rel.peer THEN n ELSE "none"
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, budget, hist, tvars, cm, mark>>

\* (SplitCommit) A close, an fsync or a release has the daemon send a commit of the writes the
\* node acknowledged so far and has not committed, over size w as the daemon holds it, with a
\* new mtime if mt.
CommitSend(n, w, mt) ==
    /\ SplitCommit /\ ~cm[n].on /\ mark[n] /\ Serving(n) /\ dr[n].st = "no"
    /\ cm' = [cm EXCEPT ![n] = [on |-> TRUE, landed |-> FALSE, over |-> FALSE, mt |-> mt, sn |-> buf[n], was |-> w,
                                to |-> SetMax({w, dr[n].cl} \cup {r + 1 : r \in Buffered(n)})]]
    /\ rel' = IF lk = n /\ mt /\ rel.due = "owed" THEN [rel EXCEPT !.due = "sent"] ELSE rel
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, budget, hist, tvars, lk, mark>>

\* It lands: storage takes the writes it was sent with, their size and a new mtime, if the
\* file still has the size it compares, and, one that moves the size, the ctime. It is on its way
\* whatever its node does, so it lands beside a node that stands still, whose lease ran out or whose
\* session is fenced, where a later write of another node has replaced the bytes it covers. The handles
\* of a fenced node were told EIO, which does not say that the write never happened: until another node
\* was granted the lock it held (over) it may, and is then none that was lost, unless a purge zeroed it. A
\* truncate whose purge ended since moved the ctime, which one that moves the size compares: a live node's
\* drain has seen to that, a fenced one's was waited for no more.
Compares(n) == size = cm[n].was /\ (LateAttrs /\ cm[n].to # cm[n].was => late[n].cc = Stored.c)
CutSince(n) == {r \in Regions : fenced[n] /\ cm[n].sn[r] # 0 /\ cm[n].sn[r] <= tf.pz[r]}
\* The writes of n that a drain's flush stored past the size, which the size of its commit shows: a commit
\* sent after the flush does not carry them.
Uncovered(n) == {w.id : w \in {x \in hist.acked : x.n = n /\ size <= x.r /\ x.r < cm[n].to /\ store[x.r] = x.id}}
\* A purge, a settle's too, zeroed bytes this size would show and n wrote none at or past them since: it ended
\* once n was fenced, and the entry's Txn moved the ctime the commit compares.
PurgedSince(n) == fenced[n] /\ \E r \in Regions :
    /\ size <= r /\ r < cm[n].to /\ tf.pz[r] >= 0
    /\ ~\E w \in hist.acked : w.n = n /\ r <= w.r /\ w.r < cm[n].to /\ w.id > tf.pz[r]
CommitLand(n) ==
    /\ cm[n].on /\ ~cm[n].landed /\ Compares(n)
    /\ cm[n].to # cm[n].was => ~PurgedSince(n)
    /\ cm' = [cm EXCEPT ![n].landed = TRUE]
    /\ LET S == {r \in Regions : cm[n].sn[r] # 0} \ CutSince(n)
           lost == {w.id : w \in {x \in hist.acked : x.id \in hist.failed /\ x.id > tf.pz[x.r]}}
           back == IF fenced[n] /\ ~cm[n].over THEN lost \cap ({cm[n].sn[r] : r \in S} \cup Uncovered(n)) ELSE {}
       IN /\ store' = [r \in Regions |-> IF r \notin S THEN store[r]
                                          ELSE IF fenced[n] THEN Max(store[r], cm[n].sn[r]) ELSE cm[n].sn[r]]
          /\ size' = cm[n].to
          /\ hist' = [hist EXCEPT !.closed = [Superseded(@, {r \in S : store'[r] = cm[n].sn[r]}) EXCEPT ![n] = hist.closed[n]],
                                  !.failed = @ \ back, !.back = @ \cup back,
                                  !.bufd[n] = @ \ {w.id : w \in {x \in hist.acked : x.id <= cm[n].sn[x.r]}}]
    /\ IF cm[n].mt THEN OwnMoves(n) ELSE UNCHANGED <<kmt, kpo>>
    /\ PurgeFirst
    /\ UNCHANGED <<sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, buf, iw, oq, wq, lease, paused, evicted, fenced, rereg,
                   tier2, held, avars, mp, budget, tvars, lk, rel, mark>>

\* Else the owner refuses it, and the daemon reads the size again and sends the next.
CommitRefused(n) ==
    /\ cm[n].on /\ ~cm[n].landed /\ Serving(n) /\ ~Compares(n)
    /\ cm' = [cm EXCEPT ![n] = NoCommit]
    /\ rel' = IF lk = n /\ rel.due = "sent" THEN [rel EXCEPT !.due = "owed"] ELSE rel
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, budget, hist, tvars, lk, mark>>

\* The daemon takes its answer: the node has nothing more to commit of the writes it was sent
\* with. One acknowledged since waits for the next commit. A release that found the commit in flight
\* owes no more once it leaves the node nothing to commit: a write under no lock that comes before
\* the key is free is not one it let go of. The size it stored covers every write it was sent with, so the node claims only what
\* one since reaches: a lower size is another node's, and shows at once (CommitEndsClaim).
CommitAnswer(n) ==
    /\ cm[n].on /\ cm[n].landed /\ Serving(n)
    /\ cm' = [cm EXCEPT ![n] = NoCommit]
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |->
                  IF ~AnswerClearsSent \/ @[r] = cm[n].sn[r] THEN 0 ELSE @[r]]]
    /\ mark' = [mark EXCEPT ![n] = ~cm[n].mt \/ \E r \in Regions : buf'[n][r] # 0]
    /\ rel' = IF lk = n /\ (rel.due = "sent" \/ (rel.due = "owed" /\ ~mark'[n])) THEN [rel EXCEPT !.due = "no"] ELSE rel
    /\ dr' = [dr EXCEPT ![n].cl = IF CommitKeepsClaim /\ mark'[n] THEN cm[n].to ELSE 0, ![n].lk = IF cm[n].to >= @ THEN 0 ELSE @]
    /\ tf' = IF NotesOwn THEN [tf EXCEPT !.own[n] = Max(@, SetMax({w.id : w \in {x \in hist.acked :
                                   x.n = n /\ \A r \in Regions : buf'[n][r] = 0 \/ x.id < buf'[n][r]}}))] ELSE tf
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, budget, hist, cut, drain,
                   stale, hdrop, lk>>

\* No answer comes, or a refusal: it landed or not, as the daemon that sent it died and a
\* successor adopted its mount, its session ended and a new one began, or the owner refused it. The node commits the writes again, or
\* ends its claim on them and tells every handle of the file of the loss, as a release does. A
\* successor whose predecessor died with writes past the size it had committed tells the loss
\* too, but still owes the mtime of what storage holds of them (owes), and owes it again if it
\* dies before every handle was told, with nothing written since. The claim ends for the writes a
\* drain's flush stored past the size too.
CommitLost(n, drop, owes) ==
    /\ SplitCommit /\ budget.l > 0 /\ Serving(n) /\ (cm[n].on \/ mark[n] \/ (owes /\ Open(n)))
    /\ budget' = [budget EXCEPT !.l = @ - 1]
    /\ cm' = [cm EXCEPT ![n] = NoCommit]
    /\ rel' = IF lk = n /\ rel.due = "sent"
               THEN [rel EXCEPT !.due = IF LostReleaseOwed THEN "owed" ELSE "no"] ELSE rel
    /\ IF drop
       THEN LET gone == Gone(n)
            IN /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
               /\ mark' = [mark EXCEPT ![n] = owes]
               /\ dr' = [dr EXCEPT ![n].cl = 0, ![n].lk = 0]
               /\ hist' = [hist EXCEPT !.failed = @ \cup gone, !.spared = (@ \ gone) \cup Leaves(n), !.bufd[n] = {},
                                       !.closed[n] = [r \in Regions |-> IF @[r] \in gone THEN 0 ELSE @[r]]]
       ELSE UNCHANGED <<buf, hist, mark, dr>>
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, cut, drain, stale, hdrop, tf, lk>>

\* A READ that reaches the holder's daemon with no attribute request before it: a direct
\* handle's, or a COPY_FILE_RANGE from the file through any handle. The daemon reads storage
\* up to the size it fetched since the grant, else (not GrantRefetches) the size it last gave
\* its kernel, held before the grant.
ReadUnderLock(n, r) ==
    /\ lk = n /\ Open(n) /\ Serving(n)
    /\ Check(n, r, IF GrantRefetches \/ buf[n][r] # 0 THEN DV(n, r)
                   ELSE IF r < ksize[n] THEN store[r] ELSE 0)
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused,
                   evicted, fenced, rereg, tier2, held, avars, mp, budget, tvars, lk, rel, cm, mark>>

\* A successor adopting the holder's mount settles the key it finds: it drops the kernel's
\* attributes again, as it cannot tell whether its predecessor's drop at the grant reached the
\* kernel, but (SettleSparesAsked) not while the kernel's attribute request is out, whose
\* answer it fetches after the key; a drop makes the kernel discard that answer ("settle") and
\* read on with the size and pages it held (issue #321). The code spares only a request it has
\* read and the kernel did not resend: for a resent or unread one it drops, which this action
\* leaves out, the rest of #311. Grant needs no request out, so a grant never spares.
Settle(n) ==
    /\ lk = n /\ Serving(n) /\ budget.k > 0
    /\ ~(SettleSparesAsked /\ fetch[n].st # "none")
    /\ budget' = [budget EXCEPT !.k = @ - 1]
    /\ attr' = [attr EXCEPT ![n] = FALSE]
    /\ fetch' = Moved(n, "settle")
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, ksize, kmt, kpo, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, hist, tvars, lk, rel, cm, mark>>

\* (not GrantTruncFetches) the holder's truncate to s, the size its daemon judges by, is taken
\* for a no-op and returns, while storage holds more: the previous holder's extension.
TruncateSkipped(n, s) ==
    /\ ~GrantTruncFetches /\ lk = n /\ Serving(n) /\ budget.t > 0
    /\ s < size /\ s = ksize[n]
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ hist' = [hist EXCEPT !.staleLock = TRUE]
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wq, lease, paused,
                   evicted, fenced, rereg, tier2, held, avars, mp, tvars, lk, rel, cm, mark>>

LockStep ==
    \/ \E n \in Nodes : \/ Grant(n) \/ Unlock(n) \/ Settle(n)
                        \/ ReleaseStart(n) \/ PeerLock(n) \/ PeerUnlock(n, FALSE) \/ ReleaseEnd(n)
                        \/ CommitSend(n, size, TRUE) \/ CommitLand(n)
                        \/ CommitRefused(n) \/ CommitAnswer(n)
                        \/ CommitLost(n, FALSE, FALSE) \/ \E owes \in BOOLEAN : CommitLost(n, TRUE, owes)
    \/ \E n \in Nodes, r \in Regions : ReadUnderLock(n, r)
    \/ \E n \in Nodes, s \in TruncSizes : TruncateSkipped(n, s)

-----------------------------------------------------------------------------
\* (LateAttrs) Attributes read in one step and answered in a later one.

\* Storage serves the kernel's attribute request.
AttrServe(n) ==
    /\ fetch[n].st # "none" /\ late[n].ans = NoAttrs /\ Serving(n)
    /\ late' = [late EXCEPT ![n].ans = Stored, ![n].same = kmt[n]]
    /\ kpo' = [kpo EXCEPT ![n] = @ \cup {"ans"}]
    /\ UNCHANGED <<budget, drain>>

\* It serves another read of the daemon's, and the daemon takes the answer.
OwnServe(n) ==
    /\ late[n].own = NoAttrs /\ Serving(n)
    /\ late' = [late EXCEPT ![n].own = Stored]
    /\ UNCHANGED <<kpo, budget, drain>>
OwnAnswer(n) ==
    /\ late[n].own # NoAttrs /\ Serving(n)
    /\ LET l == late[n]
           from == IF l.call THEN [l.own EXCEPT !.c = @ - 1] ELSE l.own
           t == Take(l, from, l.own)
       IN late' = [late EXCEPT ![n] =
              [t EXCEPT !.own = NoAttrs, !.call = FALSE, !.ans = IF l.call THEN NoAttrs ELSE @,
                        !.mk = cut # NoCut /\ IF l.call /\ ~CallMarksCut THEN l.mk ELSE @]]
    /\ UNCHANGED <<kpo, budget, drain>>

\* The owner serves a drained daemon's read of the attributes and counts it.
DrainServe(n) ==
    /\ dr[n].st = "held" /\ late[n].dr.at = NoAttrs /\ Serving(n)
    /\ late' = [late EXCEPT ![n].dr = [at |-> Stored, pd |-> cut # NoCut, t |-> budget.t]]
    /\ DrainCounted(n)
    /\ UNCHANGED <<kpo, budget>>

\* A rename of the file through n moves its ctime, and the daemon has its answer, which tells nothing
\* else of the file. The kernel's request is read for again. A setxattr or link moves it too, checking
\* the attributes it read, and its answer, on its way (OwnAnswer), brings them as it left them.
Rename(n) ==
    /\ budget.c > 0 /\ Serving(n)
    /\ budget' = [budget EXCEPT !.c = @ - 1]
    /\ \/ late' = [late EXCEPT ![n].ans = NoAttrs, ![n].known.c = IF HeldWhole THEN @ ELSE Stored.c + 1]
       \/ /\ HeldWhole /\ late[n].own = NoAttrs
          /\ late' = [late EXCEPT ![n].own = [Stored EXCEPT !.c = @ + 1], ![n].call = TRUE]
    /\ UNCHANGED <<kpo, drain>>

LateStep ==
    /\ LateAttrs
    /\ \E n \in Nodes : AttrServe(n) \/ OwnServe(n) \/ OwnAnswer(n) \/ DrainServe(n) \/ Rename(n)
    /\ UNCHANGED <<store, size, sizeq, members, wrote, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, ksize, kmt, fetch, dflags, buf, iw, oq, wq, lease, paused, evicted,
                   fenced, rereg, tier2, held, avars, mp, hist, cut, dr, stale, hdrop, tf,
                   lk, rel, cm, mark>>

\* What any other step leaves of them. An open brings the attributes of the moment, and has the
\* daemon read again for a request of the kernel's sent before it. So does a change of the node's
\* own (a truncate, a flush but a drain's, a grant, a write that extends the file), for both reads, and a
\* commit's answer, which brings the size as the commit left it. A setxattr's or link's answer on its
\* way is not read again. The mark counts for the cut pending alone: a node may have read of no purge
\* right before a truncate, so one of another node's takes it away.
LateAfter == [n \in Nodes |->
    LET l == late[n]
        own == \/ iw[n] /\ ~iw'[n]
               \/ lk' = n /\ lk # n
               \/ budget'.t < budget.t /\ kmt'[n]
               \/ dr[n].st # "flush" /\ budget'.l = budget.l /\ \E r \in Regions : buf[n][r] # 0 /\ buf'[n][r] = 0
               \/ size' # size /\ \E w \in hist'.acked \ hist.acked : w.n = n
        at == [c |-> l.cc, s |-> cm[n].to]
        fresh == [NoLate EXCEPT !.known = l.known, !.mk = l.mk, !.call = l.call, !.tr = l.tr,
                                !.own = IF l.call THEN l.own ELSE NoAttrs]
        next == CASE cm[n].on /\ ~cm'[n].on ->
                      IF ~cm[n].landed THEN Bring(fresh, Stored, Stored)
                      ELSE IF CommitInOrder /\ Newer(l.known, at) THEN fresh ELSE Bring(fresh, l.known, at)
                  [] cm'[n].on /\ ~cm[n].on -> [l EXCEPT !.cc = Stored.c, !.mk = @ \/ l.known # Stored]
                  [] own -> [Bring(fresh, Stored, Stored') EXCEPT !.cc = l.cc]
                  [] dr[n].st = "held" /\ dr'[n].st = "no" ->
                      LET d == [fresh EXCEPT !.own = l.own, !.cc = l.cc]
                      IN IF l.dr.at = NoAttrs THEN d ELSE Take(d, l.dr.at, l.dr.at)
                  [] hc'[n] + hd'[n] > hc[n] + hd[n] ->
                      [Bring(l, Stored', Stored') EXCEPT !.ans = NoAttrs, !.same = FALSE]
                  [] fetch[n].st # "none" /\ fetch'[n].st = "none" ->
                      [Take(l, l.ans, l.ans) EXCEPT !.ans = NoAttrs, !.same = FALSE]
                  [] OTHER -> l
    IN [next EXCEPT !.mk = cut' # NoCut /\ IF budget'.t < budget.t THEN kmt'[n] ELSE @]]
Later == late' = IF LateAttrs THEN LateAfter ELSE late

-----------------------------------------------------------------------------

Steps ==
    \/ /\ \/ /\ \/ \E n \in Nodes, r \in Regions : ReadCached(n, r) \/ ReadDirect(n, r) \/ Write(n, r)
                \/ \E n \in Nodes : \/ OpenFirst(n) \/ OpenMore(n) \/ SetTimes(n)
                                    \/ AttrReply(n)
                                    \/ Pause(n) \/ LeaseEnd(n) \/ Renew(n) \/ Evict(n)
                                    \/ AttrExpire(n) \/ TimeoutAnswer(n) \/ Resend(n)
                \/ \E a \in amsg : AckRecv(a)
                \/ \E r \in Regions : CommitSize(r)
                \/ Complete \/ Lose
             /\ UNCHANGED <<tier2, held, avars, mp>>
          \/ /\ \E n \in Nodes : AppendTake(n) \/ AppendStore(n) \/ AppendCommit(n)
             /\ UNCHANGED <<tier2, held, mp>>
          \/ /\ \/ \E n \in Nodes : Map(n) \/ Stat(n)
                \/ \E n \in Nodes, r \in Regions : MapRead(n, r)
             /\ UNCHANGED <<tier2, held, avars>>
          \/ /\ \/ \E n \in Nodes : Reregister(n)
                \/ EndGrace \/ Raise \/ RaiseDone
             /\ UNCHANGED <<avars, mp>>
       /\ UNCHANGED tvars
       /\ PurgeFirst /\ HoldsWrites /\ LooksFirst
    \/ /\ \E n \in Nodes : Close(n)
       /\ UNCHANGED <<tier2, held, avars, mp, cut, dr, hdrop, tf>>
       /\ PurgeFirst
    \/ /\ \E n \in Nodes, msg \in rmsg : Recalled(n, msg)
       /\ UNCHANGED <<tier2, held, avars, mp, cut, drain, dr, stale, tf>>
       /\ FlushWaitsPurge => PurgeFirst
    \/ /\ \E n \in Nodes : Fence(n)
       /\ UNCHANGED <<tier2, held, mp, cut, tf>>
    \/ /\ OwnerFailover
       /\ UNCHANGED <<avars, mp, cut, dr, stale, hdrop, tf>>
    \/ \E n \in Nodes : \/ \E s \in TruncSizes : Truncate(n, s)
                        \/ TruncateShown(n)
                        \/ DrainTake(n) \/ DrainFlushed(n) \/ DrainAnswer(n) \/ DrainLate(n)
                        \/ \E r \in Regions : ReadStale(n, r) \/ WriteStale(n, r)
    \/ DrainAsk \/ Punch
    \/ /\ Settles /\ Looks
       /\ \E n \in Nodes, r \in Regions :
             /\ Open(n) /\ budget.w > 0 /\ \E x \in Regions : Reach(n) <= x /\ x <= r /\ store[x] # 0
             /\ GapSettle(n, r + 1)

\* truncate() to the size the node shows, which its uncommitted writes reach, commits them as an fsync
\* does (TruncateSetsShown). TruncateHolds asks for that size from then on: a configuration that checks
\* it replaces NotesShown, and every other leaves the size unnoted, a state fewer.
NotesShown == FALSE
NotesTruncateShown == TRUE

\* An fsync commits the mtime of the node's writes, and with SyncMtime an fdatasync is one.
Syncs ==
    /\ \E n \in Nodes : \/ Fsync(n) /\ mark' = [mark EXCEPT ![n] = FALSE]
                        \/ /\ Fdatasync(n)
                           /\ mark' = [mark EXCEPT ![n] = @ /\ size' = size]
    /\ \/ UNCHANGED tf
       \/ NotesShown /\ \E n \in Nodes : DSize(n) = size' /\ size' > size /\ dr[n].st = "no" /\ tf' = [tf EXCEPT !.sz = size']
    /\ UNCHANGED <<tier2, held, avars, mp, cut, drain, dr, stale, hdrop>>
    /\ PurgeFirst

\* The mark after any other step: set by a write the node acknowledges in it, cleared by a last
\* close and a utimes.
Marked == [n \in Nodes |-> /\ SplitCommit
                           /\ \/ \E w \in hist'.acked \ hist.acked : w.n = n
                              \/ mark[n] /\ ~(iw[n] /\ ~iw'[n])]

Next == \/ /\ \/ Steps /\ mark' = Marked /\ UNCHANGED <<lk, rel, cm>>
              \/ Syncs /\ UNCHANGED <<lk, rel, cm>>
              \/ LockStep
           /\ Later
           /\ BehindTruncate
        \/ LateStep
        \/ \E n \in Nodes : TruncateAnswer(n) \/ \E s \in TruncSizes : TruncateLand(n, s)

Spec == Init /\ [][Next]_vars

\* A configuration of Tier 1 alone goes no further once the format level brings Tier 2.
Tier1Alone == ~tier2
\* One of a client's gaps goes no further once a kernel asks for attributes or holds a page but of its node's own
\* write, which no write, size or drain waits for.
Tier1Unread ==
    ~tier2 /\ \A n \in Nodes :
        /\ fetch[n].st = "none"
        /\ \A r \in Regions : pc[n][r] = NoPage \/ \E w \in hist.acked : w.n = n /\ w.id = pc[n][r]
\* The first of two truncates leaves a region, which the second may cut, and what follows the last purge is left out:
\* a configuration of the two alone stays in its budget.
CutsTwice == Tier1Alone /\ (budget.t = MaxTruncates - 1 => cut # 0 /\ size > 0) /\ (budget.t = 0 => cut # NoCut)
\* What comes before a truncate lands is its node's or another's one write, as the end of a session matters to its answer from
\* then on, and what follows its purge is left out.
AnswersLate ==
    /\ Tier1Unread
    /\ budget.t = MaxTruncates => budget.l = MaxLost /\ budget.w >= MaxWrites - 1 /\ \A n \in Nodes : ~cm[n].on
    /\ budget.t = 0 => cut # NoCut

\* A configuration about commits that outlive their node's session goes no further where none can come: its
\* only fences are of a node with a commit on its way (FencesLate, an action constraint), and it leaves a
\* state with no fence yet once every write was committed (LateAhead).
FencesLate == \A n \in Nodes : fenced'[n] /\ ~fenced[n] => cm[n].on /\ ~cm[n].landed
LateAhead == \/ budget.w > 0 \/ hist.acked = {}
             \/ \E n \in Nodes : fenced[n] \/ mark[n] \/ (cm[n].on /\ ~cm[n].landed)

\* Nodes are interchangeable; configurations check up to their permutations.
NodeSymmetry == Permutations(Nodes)

-----------------------------------------------------------------------------
\* Properties.

TypeOK ==
    /\ mode \in {"none", "Ex", "RS", "WS"}
    /\ lk \in Nodes \cup {"none"}
    /\ rel \in [on : BOOLEAN, peer : BOOLEAN, due : {"no", "owed", "sent"}]
    /\ cm \in [Nodes -> [on : BOOLEAN, landed : BOOLEAN, over : BOOLEAN, mt : BOOLEAN, sn : [Regions -> 0 .. MaxWrites],
                         was : Nat, to : Nat]]
    /\ mark \in [Nodes -> BOOLEAN]
    /\ hc \in [Nodes -> 0 .. MaxHandles] /\ hd \in [Nodes -> 0 .. MaxHandles]
    /\ store \in [Regions -> 0 .. MaxWrites]
    /\ fetch \in [Nodes -> [st : {"none", "ok", "stale", "local", "open", "settle"}, r : Regions \cup {0},
                            fl : 0 .. MaxWrites, rd : BOOLEAN]]

\* No stale read in WriteShared mode: while two nodes have the file open and one of them
\* has written, a read() on any handle returns the bytes of every write acknowledged
\* before it, or newer ones. A read whose attribute answer a write on its own node dropped
\* is left out (the window step 4 leaves open).
NoStaleReadWriteShared == ~hist.staleWS

\* Close-to-open: an open that starts after another node's close, fsync or fdatasync sees its data.
CloseToOpen == ~hist.staleCTO

\* Each acknowledged append's bytes stay at its region until a write acknowledged there
\* overwrites them or a truncate cuts them: two appends never share an offset. A truncate
\* cuts only after the acknowledgment (AppendLive).
AppendsKept ==
    \A w \in hist.acked : w.a /\ w.id \notin hist.failed =>
        \E v \in hist.acked : v.r = w.r /\ v.id = store[w.r] /\ v.id >= w.id

\* A mapped read returns every write acknowledged before its node last fetched the file's
\* attributes (a stat, an open, or a read through a cached handle whose answer the kernel
\* took), or newer: no read() through a direct handle refreshes a mapping.
MappedFresh == ~hist.staleMap

\* A lock carries the writes its holders let go of: a read by the lock's holder returns what
\* storage held of each region at the grant, which the previous holder's release committed,
\* or newer, and a truncate under the lock sets the size it asks whatever size the file had
\* when the node last looked. A read whose attribute answer a write on the node or a recall's
\* or drain's drop made the kernel discard is left out (cache-coherence.md, Locks).
LockCarriesWrites == ~hist.staleLock

\* (SplitCommit) While a release is in flight and another process of the node holds
\* the lock, the key stays the node's until a fence frees it. Once the release ended, the model
\* no longer knows which process holds it.
PeerKeepsKey == [][rel.peer /\ ~LockFree => lk' = lk]_vars

\* Every write a node acknowledged and has not committed is one it still owes a commit, unless a
\* truncate cut it or its handles were told of its loss: a close that finds nothing to commit
\* returns with every write before it committed.
UncommittedOwed ==
    \A n \in Nodes : \A w \in hist.acked :
        w.id \in hist.bufd[n] /\ w.id \notin hist.failed =>
            buf[n][w.r] >= w.id /\ (SplitCommit => mark[n])

\* A read on a node returns the bytes its own write stored there, or newer, until another
\* write is stored over them.
ReadsOwnWrites == ~hist.staleOwn

\* (LateAttrs) A daemon never holds a size older than one its kernel was shown: a read inside the
\* size a stat gave ends short of it, and a program that writes back what it read cuts the file.
\* Beside a truncate the kernel may trust the size from before it for longer.
NeverOlderThanShown ==
    LateAttrs => \A n \in Nodes : Open(n) /\ ~fenced[n] => ksize[n] <= DSizeAt(n, late[n].known.s)

\* A read never returns zeros where an append lands: the size covers an append's region
\* only once its bytes are stored.
NoAppendZeros == ~hist.zero

\* A purge never zeroes a write no truncate cut.
NeverDeletesNewer == ~tf.lost

\* Once the file's purge has run, no region past the size holds bytes, but those an append
\* in flight stored and has yet to commit the size over, which no truncate cut (AppendLive),
\* and those a drain's flush stored that its daemon's next commit covers. A fenced daemon's
\* never commit, nor does a node that gave its claim up (CommitLost), as a lost flush's (the
\* design's open question).
TruncatedBytesZero ==
    cut = NoCut => \A r \in Regions : r >= size /\ store[r] # 0 =>
                      \E n \in Nodes : \/ app[n].st = "stored" /\ app[n].id = store[r]
                                       \/ r < dr[n].cl
                                       \/ SplitCommit /\ store[r] \in hist.failed /\ store[r] > tf.pz[r]

\* A truncate that returned set the file's size: until another cuts it, the file is as long, or the
\* node has still to commit a size that is.
TruncateHolds == size >= tf.sz \/ \E n \in Nodes : DSize(n) >= tf.sz

\* A node that truncated the file and has written nothing since shows the size the file has, a lower
\* one that another node set as soon as it reads the attributes.
TruncateEndsClaim == \A n \in Nodes :
    tf.own[n] >= 0 /\ ~(\E w \in hist.acked : w.n = n /\ w.id > tf.own[n]) => DSize(n) = size

\* A node that stored the size, by a truncate or a commit, claims only what its writes since reach.
CommitEndsClaim == \A n \in Nodes :
    tf.own[n] >= 0 => DSize(n) <= Max(size, SetMax({w.r + 1 : w \in {x \in hist.acked : x.n = n /\ x.id > tf.own[n]}}))

\* No size grows over the zeros a purge left but by a write acknowledged since, at or past them.
NoRegrowOverPurge == \A r \in Regions : tf.pz[r] >= 0 /\ r < size =>
                        \E w \in hist.acked : w.id > tf.pz[r] /\ w.r >= r

\* No extension brings back bytes a truncate cut, and no commit those of a write its handles were
\* told is lost.
ExtensionNeverExposes == \A r \in Regions : r < size => store[r] \notin hist.failed

\* No truncate overtakes an append in flight on a live node: the append aims at the file's
\* end or inside it, where its commit leaves no gap before its bytes, and the bytes it
\* stored are not cut, so none is acknowledged over a cut.
AppendLive == \A n \in Nodes : app[n].st # "none" /\ ~fenced[n] =>
                 app[n].r <= size /\ app[n].id \notin hist.failed

\* A node that took a truncate, its own or at its drain, trusts no page of the bytes it cut.
\* It does not hold where the node's own write brings its kernel's size back before the next
\* attribute answer (two regions cut to nothing), and no configuration checks it there.
SeenAfterDrain == \A n \in Nodes, r \in Regions :
    ~(hc[n] > 0 /\ ~fenced[n] /\ n \notin stale /\ attr[n] /\ r < ksize[n]
      /\ pc[n][r] # NoPage /\ pc[n][r] \in hist.failed)

\* A truncate is seen at once: no daemon serves the bytes it cut from a write-shared file.
\* It does not hold, and no configuration checks it: until a node drains, its direct reads
\* inside the size it last read return the cut bytes, and its writes there are acknowledged
\* and then cut (ReadStale, WriteStale).
TruncateSeen == ~tf.win

=============================================================================
