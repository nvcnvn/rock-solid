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
\* read()'s. A POSIX lock of the whole file (flock or fcntl, one key) carries
\* the writes its holders let go of to the next holder on any node: a release commits the
\* holder's buffered writes, and a grant drops what the node cached of the file's attributes.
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
\* - Truncate: the daemon reads the size, then its Txn checks what it read. The read must be of the
\*   committed size, not one the node held from before (issue #370).
\* - A node's processes, handles and requests in flight: one holder, one append and one attribute
\*   request at a time. A key the node holds passes between its processes with no step here.
\* - Grant: the keys are read, then the Txn checks each key and each gap between them; the drop of
\*   the attributes marks any fetch sent before it as older, so none is taken for the grant's.
\* - An open, the owner's answer to it and the daemon's taking it, where MaxAsks is 0. With MaxAsks
\*   above 0 the ask, the owner's turn (it registers and reads the attributes in one) and the taking
\*   are steps of their own, and so is an answer to a commit that names the mode (NameMode); the
\*   commit itself is one step there too. An open answered in one step cannot meet a recall sent after
\*   its answer, so SelfTight, NumbersDecide and AnswerNamesTerm are checked by those configurations alone.
\* - A node's opens of the file: it asks for one at a time and closes no handle meanwhile.
\* - The wait of a truncate for its drain (Returned). Its bound, session_lease, is left out: past it a
\*   truncate returns with a node cut off or still writing, which acknowledges no write by then.
\* - An attribute read: it is served, and its answer arrives later, after another's or after a
\*   commit's. AttrReply reads storage as the answer arrives, so no answer is late, but under
\*   LateAttrs, which splits both ends of the kernel's requests and of the daemon's own reads
\*   (issue #397), and a drain's. The attributes an open and a truncate bring are one step in all:
\*   the code takes them by the rules LateAttrs checks (AttrsInOrder, CommitInOrder).
\* - A setxattr or a link reads the attributes and has its Txn check them, one step (Rename), and its
\*   answer is another (OwnAnswer). A rename, whose answer brings none, is one step in all.
\* - Recalls, modes and the append key have no code yet.
\*
\* - A close: the kernel's FLUSH and RELEASE, and the daemon's commit and its word to the owner that the
\*   node writes no more. A write can fall between a FLUSH and the RELEASE, so the code commits at the
\*   RELEASE (ReleaseCommits), then tells the owner: until it does, the node counts as writing and
\*   another's open recalls it.
\*
\* - A fence: the storage nodes', the owner's and the shards'. No commit or truncate of a fenced node
\*   lands after it here, so a node given the file to itself after a fence meets none. The code has that
\*   from a floor (issue #434): an answer that names a mode carries the version of the owner's session
\*   table, and the node raises its floor to it before it serves anything by the mode. Without it a
\*   fenced node's commit, still on its way, changes the size of a file another node has Exclusive.
\*   No step here carries a version yet.
\*
\* Left out: the commit of the mtime a writer of a write-shared file makes at most once a second,
\* which only drops pages sooner; an answer that says "no change", which a daemon takes nothing from; a
\* commit that a daemon sent before it died and that lands after; an append whose commit landed and
\* whose daemon died before it answered, which the successor answers from its replay record; attributes
\* that arrive late (LateAttrs) beside opens in steps, a daemon that dies or an append.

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
    MaxAsks,               \* opens whose ask and answer are messages, or 0: every open is one step
    MaxNames,              \* answers to commits that name the file's mode, as messages
    MaxRestarts,           \* daemons that die and leave their mount to a successor
    MaxOffs,               \* times Tier 2 is turned off for the file's volume (Raise turns it on again)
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
    SelfTight,              \* a node with the file open for reading alone takes steps 2 to 4 on its
                            \* own kernel before it asks to open it for writing, and no answer to a
                            \* commit ends them while it asks
    NumbersDecide,          \* an answer older than a recall or an answer the daemon took turns no
                            \* caching or buffering on
    Tier1Numbered,          \* and one that says "Tier 1" is older by its number as any other
    NumberPerTerm,          \* an owner never gives a number twice in its term, whoever closed the file since
    GraceNoChange,          \* an answer to a commit says "no change" in a grace period
    PendingNoChange,        \* and while a recall of the file is pending
    AnswerNamesTerm,        \* a daemon that re-registered takes no answer of an earlier owner's
    DropMark,               \* a successor counts a file as revalidating only once the drop of step 2
                            \* was written, not by the mode its predecessor recorded
    LossShown,              \* it shows its kernel a new mtime of a file with writes no commit carried
    MarkOutlivesMode,       \* a file stays marked so after its mode loosened, until an answer with
                            \* an attribute timeout
    TruncateWaitsDrain,     \* a truncate returns once the nodes with the file open drained it
    AnswerAfterRecall,      \* the owner answers the open only after the recall
    WriterMtime,            \* a daemon commits a new mtime before its first store that no close
                            \* or fsync commits, since an open answered with a mode or a recall:
                            \* a direct write or append (a recall's flush commits as a close does)
    SyncMtime,              \* and before an fdatasync's
    NoTimeoutAnswer,        \* a recall ends only by an acknowledgment or a fence
    AckNamesTerm,           \* an acknowledgment counts only in the owner term it names
    AckNamesRecall,         \* and only for the recall, by its number in the term, it names
    AttrWithinLease,        \* no attribute timeout reaches past the session lease
    EvictWaitsLease,        \* an eviction fences only once the session's lease ran out
    GraceBlocksOpens,       \* the new owner takes no opens in its grace period
    GraceLearnsLevel,       \* and it ends only once that owner knows whether Tier 2 is on
    GraceUntilReregistered, \* the grace period lasts until every live session re-registered
    ReregNamesWriter,       \* a re-registration says whether the node has the file open for writing
    RaiseRecalls,           \* the format level's raise recalls every member of a shared file
    RaiseCommits,           \* and commits a new mtime of a file open on one node
    StayWriteShared,        \* WriteShared ends only when one node has the file open, or none for writing
    ReleaseCommits,         \* the last write handle's close commits the size and mtime of its writes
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
    AnswerClearsSent,       \* a commit's answer ends the node's claim on the writes it was sent
                            \* with, and on none acknowledged since
    AttrsInOrder,           \* attributes a daemon reads replace no newer ones it holds
    CommitInOrder,          \* nor do those a commit's answer brings
    HeldWhole,              \* a daemon holds a state the owner had: a rename's answer, which tells
                            \* the new ctime alone, moves nothing it holds
    CallMarksCut            \* the answer of a setxattr or link that landed on another node's change
                            \* marks it as a read's does, so an extension waits for its purge

\* Not modelled beside a truncate: mapped reads, whose oracle keeps a floor for a cut region
\* (hist.mfl) where a read() loses it, so a mapped read of the zeros a truncate left would count
\* as stale; a size committed after the acknowledgment; appends without their key or
\* sized before they store.
ASSUME MaxTruncates = 0 \/ (/\ MaxMaps = 0 /\ SizeBeforeAck
                            /\ MaxAppends = 0 \/ (AppendKey /\ AppendStoreFirst))
Split == MaxAsks > 0
ASSUME Split => Tier2AtStart /\ AnswerAfterRecall
ASSUME MaxNames > 0 => Split
ASSUME MaxRestarts > 0 /\ MaxAppends > 0 => AppendKey /\ AppendStoreFirst
ASSUME LateAttrs => MaxAppends = 0
ASSUME MaxRenames > 0 => LateAttrs
ASSUME LateAttrs => ~Split /\ MaxRestarts = 0

NoPage == -1
\* No attribute request in flight. One in flight, for a read of region r that must return
\* at least fl, is "ok" until the node's attribute version moves: "local" if a write on the
\* node moved it, "look" if an open's LOOKUP of a file the daemon revalidates did (the windows step 4
\* leaves open), "open" if the holder's open did, "settle" if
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
\* landed says that the owner took it. One with no mt sets the size alone, as the one a write
\* past the file's allocation sends does.
NoCommit == [on |-> FALSE, landed |-> FALSE, mt |-> FALSE, sn |-> [r \in Regions |-> 0], was |-> 0, to |-> 0]
\* (LateAttrs) Attributes, a ctime and a size, on their way to a daemon that has taken none. ans is the
\* answer to its kernel's request as it was served, or NoAttrs, and same says that its mtime is the one
\* the kernel holds; own is another read's of the daemon, as a READ's after a lease lapse, a getxattr's
\* or a chmod's, or, with call, a setxattr's or link's answer; known the last attributes it took, and
\* mk that they brought another node's change since the cut pending, so it waits for the purge; dr what the drain's read brings, whether the purge
\* was pending and the truncates left as it was served; cc the ctime a commit in flight was built on.
NoAttrs == [c |-> -1, s |-> NoPage]
NoLate == [ans |-> NoAttrs, same |-> FALSE, own |-> NoAttrs, call |-> FALSE,
           known |-> [c |-> 0, s |-> 1], mk |-> FALSE,
           dr |-> [at |-> NoAttrs, pd |-> FALSE, t |-> 0], cc |-> 0]
\* No purge pending.
NoCut == -1
NoDrain == [on |-> FALSE, wait |-> {}]
Max(a, b) == IF a >= b THEN a ELSE b
SetMax(S) == IF S = {} THEN 0 ELSE CHOOSE x \in S : \A y \in S : x >= y
\* What a daemon answered in mode m learns: it buffers, opens direct, answers attribute
\* requests with timeout 0, owes an mtime commit before its next direct write (mt), and
\* has answered every attribute request with timeout 0 since it last dropped the kernel's
\* attributes (rv): not at a first open, whose LOOKUP was answered before the mode was known.
Flags(m) == CASE m = "Ex" -> [buffer |-> TRUE, direct |-> FALSE, reval |-> FALSE, mt |-> TRUE, rv |-> FALSE]
              [] m = "RS" -> [buffer |-> FALSE, direct |-> FALSE, reval |-> FALSE, mt |-> TRUE, rv |-> FALSE]
              [] m = "WS" -> [buffer |-> FALSE, direct |-> TRUE, reval |-> TRUE, mt |-> TRUE, rv |-> FALSE]
\* An open a node asks for: "no", "req" on its way to the owner, "wait" once the owner took it; for
\* writing if w.
NoAsk == [st |-> "no", w |-> FALSE]
\* The newest term and number a daemon has seen of the file.
NoNumber == [ep |-> 0, no |-> 0]
Older(x, l) == x.ep < l.ep \/ (x.ep = l.ep /\ x.no < l.no)
\* The number of the owner's next recall in its term. A number is reused once no recall or
\* acknowledgment of the term carries it, which the owner could not tell from a new one.
NextNo(ep, rm, am) ==
    LET used == {x.no : x \in {y \in rm : y.ep = ep}} \cup {x.no : x \in {y \in am : y.ep = ep}}
    IN CHOOSE k \in 1 .. Cardinality(used) + 1 : k \notin used /\ \A j \in 1 .. k - 1 : j \in used

VARIABLES
    store, size,        \* storage: per region the stored write, and the committed size
    sizeq,              \* (not SizeBeforeAck) extensions acknowledged, size not yet committed
    members, writers,   \* the owner's open registry: nodes with the file open, and those with it
                        \* open for writing (none counted before Tier 2)
    mode,               \* the owner's cache mode: "none", "Ex", "RS" or "WS"
    pend,               \* the open waiting on a recall, or <<>>
    epoch, grace,       \* the owner's term, and whether it is in its grace period
    rmsg, amsg,         \* recalls and acknowledgments in flight
    hc, hd,             \* per node, cached and direct-I/O handles open
    pc, attr,           \* per node, the kernel's pages and whether it trusts its attributes
    ksize, kmt,         \* per node, the kernel's size, and whether its mtime is the stored one
    kpo,                \* per node, what carries the stored mtime: the attributes its previous
                        \* cached open took ("open"), the answer in flight to its kernel ("ans")
    fetch,              \* per node, the kernel's attribute request in flight, or NoFetch
    dflags,             \* per node, what the daemon learned: buffer, direct, reval
    buf,                \* per node and region, the daemon's newest buffered write, or 0
    iw,                 \* per node, the daemon has written since it opened the file
    oq, wopen,          \* per node, the open it asks for, and whether a handle of its is open for writing
    lease, paused,      \* per node, the session lease and whether the daemon is paused
    evicted, fenced,    \* per node, eviction requested, and fenced and acknowledged
    rereg,              \* per node, it still owes the new owner a re-registration
    tier2,              \* the owners learned the format level that brings Tier 2
    ans, rno,           \* (Split) the owner's answers in flight, to an open or, naming the mode, to
                        \* a commit, and the number of the file's last recall in its term
    last,               \* (Split) per node, the newest term and number its daemon has seen
    akey,               \* the session holding the file's append key, or "none"
    app,                \* per node, the append in progress, or NoAppend
    mp,                 \* per node, a process maps the file
    budget,             \* writes, failovers, lost messages, pauses, lapses and resends left
    hist,               \* history: acked and failed writes, close and open floors, flags
    cut,                \* the file's purge entry: the first region a truncate cut, or NoCut
    drain,              \* the owner's drain of the entry: asked, and the members yet to answer
    dr,                 \* per node, the daemon's drain: "no", its "flush" in flight, or "held"
                        \* (flushed, new writes and attribute changes waiting), the term of
                        \* the owner that asked, (not DrainPendingAtAnswer) whether the purge
                        \* was pending at the ask, and the size its flushed writes claim
    stale,              \* nodes that had the file open at a truncate and have not drained
                        \* since: their daemons may still hold the size from before it
    hdrop,              \* (not DropBesideDrain) nodes whose recall's step 2 a drain holds
    lk,                 \* the node holding the file's lock, or "none"
    rel,                \* (SplitCommit) the release of it in flight, or NoRel
    cm,                 \* (SplitCommit) per node, its commit in flight, or NoCommit
    mark,               \* (SplitCommit) per node, whether its daemon holds writes no commit of
                        \* the mtime carried, which its next close, fsync or release sends
    tf                  \* history: a purge zeroed a write it had not cut (lost), a daemon
                        \* went by the size from before a truncate that returned (win), per region
                        \* the number of the last write before the purge that zeroed it, or -1
                        \* (pz), and the size a truncate returned at with none committed (sz)
VARIABLE late           \* (LateAttrs) per node, the attributes on their way, and those held

kvars == <<ksize, kmt, kpo, fetch>>
avars == <<akey, app>>
mvars == <<ans, rno, last>>
tvars == <<cut, drain, dr, stale, hdrop, tf>>
rvars == <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
           hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
           rereg, tier2, mvars, avars, mp, budget, hist>>
vars == <<rvars, tvars, lk, rel, cm, mark, late>>

Init ==
    /\ store = [r \in Regions |-> 0]
    /\ size = 1
    /\ sizeq = {}
    /\ members = {} /\ writers = {} /\ mode = "none" /\ pend = <<>>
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
    /\ oq = [n \in Nodes |-> NoAsk] /\ wopen = [n \in Nodes |-> FALSE]
    /\ lease = [n \in Nodes |-> TRUE] /\ paused = [n \in Nodes |-> FALSE]
    /\ evicted = [n \in Nodes |-> FALSE] /\ fenced = [n \in Nodes |-> FALSE]
    /\ rereg = [n \in Nodes |-> FALSE]
    /\ tier2 = Tier2AtStart /\ ans = {} /\ rno = 0 /\ last = [n \in Nodes |-> NoNumber]
    /\ akey = "none" /\ app = [n \in Nodes |-> NoAppend]
    /\ mp = [n \in Nodes |-> FALSE]
    /\ budget = [w |-> MaxWrites, o |-> MaxFailovers, l |-> MaxLost, p |-> MaxPauses,
                 x |-> MaxLapses, r |-> MaxResends, a |-> MaxAppends, m |-> MaxMaps,
                 t |-> MaxTruncates, k |-> MaxLocks, s |-> MaxSetTimes, c |-> MaxRenames,
                 n |-> MaxAsks, g |-> MaxNames, z |-> MaxRestarts, f |-> MaxOffs]
    /\ cut = NoCut /\ drain = NoDrain
    /\ dr = [n \in Nodes |-> [st |-> "no", ep |-> 0, pd |-> FALSE, cl |-> 0]]
    /\ stale = {} /\ hdrop = {} /\ lk = "none" /\ rel = NoRel
    /\ cm = [n \in Nodes |-> NoCommit] /\ mark = [n \in Nodes |-> FALSE]
    /\ late = [n \in Nodes |-> NoLate]
    /\ tf = [lost |-> FALSE, win |-> FALSE, pz |-> [r \in Regions |-> -1], sz |-> 0]
    /\ hist = [acked |-> {}, failed |-> {}, closed |-> [n \in Nodes |-> [r \in Regions |-> 0]],
               floor |-> [n \in Nodes |-> [r \in Regions |-> 0]], wr |-> [n \in Nodes |-> FALSE],
               bufd |-> [n \in Nodes |-> {}], staleWS |-> FALSE, staleCTO |-> FALSE,
               on |-> Tier2AtStart, t1 |-> 0, zero |-> FALSE,
               mfl |-> [n \in Nodes |-> [r \in Regions |-> 0]], staleMap |-> FALSE,
               staleOwn |-> FALSE, lfl |-> [n \in Nodes |-> [r \in Regions |-> 0]],
               staleLock |-> FALSE]

\* The node's kernel holds a handle; a fenced node's applications still do.
Open(n) == hc[n] + hd[n] > 0
\* The daemon serves a request only while running, under a lease, and not fenced.
Serving(n) == ~paused[n] /\ lease[n] /\ ~fenced[n]
\* The size the daemon knows, with size s read of storage: s, or past it to its buffered writes
\* and the claim a drain's flush kept.
DSizeAt(n, s) == Max(Max(s, dr[n].cl), SetMax({r + 1 : r \in {x \in Regions : buf[n][x] # 0}}))
DSize(n) == DSizeAt(n, size)
\* What the daemon reads for region r: its buffer, else storage clamped to the size it knows.
DVAt(n, r, s) == IF buf[n][r] # 0 THEN buf[n][r] ELSE IF r < Max(s, dr[n].cl) THEN store[r] ELSE 0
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
\* per region: Tier 1's concurrent buffered writes end as the last flush stores them.
Newest(r) == SetMax({w.id : w \in {x \in hist.acked : x.r = r /\ x.id \notin hist.failed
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
\* The mode of members M, those of W with the file open for writing, and once a node left them. With
\* StayWriteShared off a write-shared file is Exclusive again once one member writes it.
ModeOf(M, W) ==
    IF M = {} THEN "none" ELSE IF Cardinality(M) = 1 THEN "Ex"
    ELSE IF W \cap M = {} THEN "RS"
    ELSE IF ~StayWriteShared /\ mode = "WS" /\ Cardinality(W \cap M) = 1 THEN "Ex" ELSE "WS"
AfterLeave(M, W) == IF mode = "none" THEN "none" ELSE ModeOf(M, W)

\* The daemon's attribute answer, from size s read of storage: under revalidation (step 4) its size is read at the owner,
\* or with the rule off is the one the kernel holds, and its mtime is a change counter that
\* differs from every mtime the kernel holds, or with the rule off the stored one. A stat's
\* request and an open's LOOKUP name no handle, and are answered with the stored mtime whatever
\* the mode (rd FALSE).
ASize(n, reval, s) == IF reval /\ ~AttrSizeFromOwner THEN ksize[n] ELSE DSizeAt(n, s)
ACounter(reval, rd) == reval /\ rd /\ RevalCounter
\* The kernel's pages once it takes the answer: all dropped iff its size or mtime differs
\* from what the kernel holds (auto_inval_data); same says that the mtime does not.
Drops(n, reval, rd, s, same) == ACounter(reval, rd) \/ ~same \/ ASize(n, reval, s) # ksize[n]
Kept(n, reval, rd, s, same) == IF Drops(n, reval, rd, s, same) THEN [r \in Regions |-> NoPage] ELSE pc[n]
\* cur says that the answer's mtime is still the stored one.
TakeAttrs(n, reval, rd, s, cur) ==
    /\ ksize' = [ksize EXCEPT ![n] = ASize(n, reval, s)]
    /\ kmt' = [kmt EXCEPT ![n] = cur /\ ~ACounter(reval, rd)]
    /\ attr' = [attr EXCEPT ![n] = ~reval]
\* An event on the node that moves its attribute version, for the reason why.
Moved(n, why) == [fetch EXCEPT ![n] = IF @.st = "ok" THEN [@ EXCEPT !.st = why] ELSE @]
\* A stored mtime commit: no kernel holds the new mtime.
MtimeMoves == kmt' = [m \in Nodes |-> FALSE] /\ kpo' = [m \in Nodes |-> {}]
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
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, attr, ksize, kmt, kpo, dflags, buf, iw, oq, wopen, lease, paused,
                   evicted, fenced, rereg, budget>>

\* The daemon answers the attribute request; the kernel takes the answer unless its
\* attribute version moved since it sent the request, then reads unless a stat sent it. A
\* read whose answer a write or a LOOKUP on its own node dropped is the window step 4 leaves open,
\* and counts for close-to-open only. Under the lock an answer a recall's or a drain's drop
\* ("stale") dropped is the same window (cache-coherence.md, Locks; #311); one an open's own
\* attributes dropped ("open") counts, as the open took fresh ones. A taken answer refreshes
\* the node's mapped pages, but a stat's of a file the daemon revalidates only as it drops them: a
\* write in place moves the stored mtime at its writer's next commit. Under LateAttrs the answer
\* carries what AttrServe read.
AttrReply(n) ==
    /\ fetch[n].st # "none" /\ Serving(n)
    /\ LateAttrs => late[n].ans # NoAttrs
    /\ LET f == fetch[n]
           s == IF LateAttrs THEN Taken(n, late[n].ans).s ELSE size
           same == IF LateAttrs THEN late[n].same ELSE kmt[n]
           cur == LateAttrs => "ans" \in kpo[n]
           reval == dflags[n].reval
           take == f.st = "ok"
           row == IF take THEN Kept(n, reval, f.rd, s, same) ELSE pc[n]
           ks == IF take THEN ASize(n, reval, s) ELSE ksize[n]
           v == ReadValAt(n, f.r, row, ks, s)
       IN /\ pc' = [pc EXCEPT ![n] = IF f.rd THEN FilledAt(n, f.r, row, ks, s) ELSE row]
          /\ IF take THEN TakeAttrs(n, reval, f.rd, s, cur) ELSE UNCHANGED <<attr, ksize, kmt>>
          /\ kpo' = [kpo EXCEPT ![n] = @ \ {"ans"}]
          /\ hist' = [hist EXCEPT
                 !.staleWS = @ \/ (f.rd /\ f.st \notin {"local", "look"} /\ v < f.fl /\ v < Newest(f.r)),
                 !.staleCTO = @ \/ (f.rd /\ v < hist.floor[n][f.r]),
                 !.zero = @ \/ (f.rd /\ v = 0 /\ f.r \in Unstored),
                 !.staleOwn = @ \/ (f.rd /\ OwnNewer(n, f.r, v) /\ ~(~take /\ OwnAppend(n, f.r))),
                 !.staleLock = @ \/ (f.rd /\ f.st \in {"ok", "open", "settle"} /\ StaleLock(n, f.r, v)),
                 !.mfl[n] = IF take /\ mp[n] /\ (reval => Drops(n, reval, f.rd, s, same))
                            THEN Floors ELSE @]
    /\ fetch' = [fetch EXCEPT ![n] = NoFetch]
    /\ dflags' = [dflags EXCEPT ![n].rv = @ /\ dflags[n].reval]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg,
                   budget>>

\* read() on a direct-I/O handle goes to the daemon every time.
ReadDirect(n, r) ==
    /\ hd[n] > 0 /\ Serving(n)
    /\ Check(n, r, DV(n, r))
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused,
                   evicted, fenced, rereg, budget>>

OwnerFree == ~grace \/ ~GraceBlocksOpens

\* A node that has the file open for reading alone asks to open it for writing: before it asks, it
\* takes steps 2 to 4 of a recall on its own kernel, whatever mode it is in.
Tightens(n, w) == SelfTight /\ w /\ Open(n) /\ ~wopen[n]
Tight(fl) == [buffer |-> FALSE, direct |-> TRUE, reval |-> TRUE, mt |-> TRUE, rv |-> TRUE]
\* What an answer in mode m teaches the daemon, or in none (Tier 1), which owes no mtime commit, as
\* the raise commits for it. rv outlives the mode (MarkOutlivesMode): a recall right after an answer
\* that loosened the file would else drop the answer of a read sent before it.
Taught(m, rv) == [Flags(IF m = "none" THEN "Ex" ELSE m) EXCEPT
                     !.mt = m # "none", !.rv = rv /\ (MarkOutlivesMode \/ m = "WS")]

\* The kernel takes the attributes an open's LOOKUP brings, which the daemon answers before it
\* learns the mode: a first open's as any attributes, another's as a stat's in the mode it knows (lr).
\* Taking them drops the pages if they differ (auto_inval_data), and has the kernel discard the
\* answer of a read's request sent before ("look" where the daemon revalidates the file, a window
\* step 4 leaves open, docs/design/old-handles.md); a tightening then ends the kernel's trust.
LookupReval(n) == Open(n) /\ dflags[n].reval
Looked(n, t) ==
    LET lr == LookupReval(n)
    IN /\ ksize' = [ksize EXCEPT ![n] = ASize(n, lr, size)]
       /\ kmt' = [kmt EXCEPT ![n] = TRUE]
       /\ attr' = [attr EXCEPT ![n] = ~lr /\ ~t]
       /\ fetch' = Moved(n, IF lr THEN "look" ELSE IF lk = n THEN "open" ELSE "stale")
       /\ hist' = [hist EXCEPT !.mfl[n] = IF mp[n] /\ (lr => Drops(n, lr, FALSE, size, kmt[n])) THEN Floors ELSE @,
                               !.floor[n] = IF Open(n) THEN @
                                            ELSE [r \in Regions |-> SetMax({hist.closed[m][r] : m \in Nodes \ {n}})]]
\* The open is answered: its handle is cached unless the file is WriteShared, and it keeps the
\* pages, row, only with keep_cache: a cached open whose attributes equal those of the node's
\* previous cached open (keep, Tier 1), as writes inside a write-shared file commit no mtime.
Handle(n, w, fl, keep, row) ==
    /\ dflags' = [dflags EXCEPT ![n] = fl]
    /\ wopen' = [wopen EXCEPT ![n] = @ \/ w]
    /\ IF fl.direct THEN hd' = [hd EXCEPT ![n] = @ + 1] /\ UNCHANGED hc
                    ELSE hc' = [hc EXCEPT ![n] = @ + 1] /\ UNCHANGED hd
    /\ pc' = IF ~KeepCacheCheck THEN pc
             ELSE [pc EXCEPT ![n] = IF fl.direct \/ ~keep THEN [r \in Regions |-> NoPage] ELSE row]
\* LOOKUP and answer in one step.
Opens(n, w, m) ==
    LET t == Tightens(n, w)
        fl == Taught(m, t \/ (LookupReval(n) /\ dflags[n].rv))
    IN /\ Looked(n, t)
       /\ Handle(n, w, fl, "open" \in kpo[n], Kept(n, LookupReval(n), FALSE, size, kmt[n]))
       /\ kpo' = [kpo EXCEPT ![n] = IF fl.direct THEN {} ELSE {"open"}]

\* The registry once n's open is in it. An owner that names no mode does not count writers.
Joins(n, w) ==
    /\ members' = members \cup {n}
    /\ writers' = IF w /\ tier2 THEN writers \cup {n} ELSE writers
    /\ mode' = IF tier2 THEN ModeOf(members', writers') ELSE mode
\* n's open makes the file write-shared: every other member may cache or buffer it.
MustRecall(n, w) ==
    /\ tier2 /\ mode # "WS" /\ Others(n) # {} /\ (OpenRecallsHolder \/ mode # "Ex")
    /\ ModeOf(members \cup {n}, IF w THEN writers \cup {n} ELSE writers) = "WS"
NewNo == IF Split THEN rno + 1 ELSE NextNo(epoch, rmsg, amsg)
\* The owner recalls the file from members W, for n's open or (kind "raise") for itself.
RecallFor(kind, n, w, W) ==
    LET no == NewNo
    IN /\ pend' = [kind |-> kind, n |-> n, w |-> w, wait |-> W, no |-> no]
       /\ rmsg' = rmsg \cup {[to |-> m, ep |-> epoch, no |-> no] : m \in W}
       /\ rno' = IF Split THEN no ELSE rno
\* Whether the owner takes n's open: one request of a file at a time, a member's as any other's.
OwnerTakes(n) == OwnerFree /\ pend = <<>> /\ ~rereg[n]
AsksFor(n, w, st) == oq' = [oq EXCEPT ![n] = [st |-> st, w |-> w]]
MayOpen(n) == hc[n] + hd[n] < MaxHandles /\ Serving(n) /\ oq[n].st = "no"

\* (not Split) open() for reading, or for writing if w. The owner registers it and answers with the
\* mode, once every other member answered its recall if the open makes the file write-shared.
OpenNow(n, w) ==
    /\ ~Split /\ MayOpen(n) /\ OwnerTakes(n)
    /\ IF ~MustRecall(n, w)
       THEN /\ Joins(n, w) /\ Opens(n, w, mode')
            /\ UNCHANGED <<pend, rmsg, oq, rno>>
       ELSE /\ RecallFor("open", n, w, Others(n))
            /\ AsksFor(n, w, "wait")
            /\ IF ~AnswerAfterRecall
               THEN Joins(n, w) /\ Opens(n, w, "WS")
               ELSE /\ IF Tightens(n, w)
                       THEN /\ dflags' = [dflags EXCEPT ![n] = Tight(@)]
                            /\ IF RecallInvalOnce /\ dflags[n].rv THEN UNCHANGED <<attr, fetch>>
                               ELSE attr' = [attr EXCEPT ![n] = FALSE] /\ fetch' = Moved(n, "stale")
                       ELSE UNCHANGED <<dflags, attr, fetch>>
                    /\ UNCHANGED <<members, writers, mode, hc, hd, wopen, pc, ksize, kmt, kpo, hist>>
    /\ UNCHANGED <<store, size, sizeq, epoch, grace, amsg, buf, iw, lease, paused,
                   evicted, fenced, rereg, ans, last, budget>>

\* (Split) The LOOKUP is answered and the daemon asks the owner.
OpenAsk(n, w) ==
    /\ budget.n > 0 /\ MayOpen(n)
    /\ budget' = [budget EXCEPT !.n = @ - 1]
    /\ AsksFor(n, w, "req")
    /\ Looked(n, Tightens(n, w))
    /\ dflags' = [dflags EXCEPT ![n] = IF Tightens(n, w) THEN Tight(@) ELSE [@ EXCEPT !.rv = @ /\ LookupReval(n)]]
    /\ pc' = IF KeepCacheCheck THEN [pc EXCEPT ![n] = Kept(n, LookupReval(n), FALSE, size, kmt[n])] ELSE pc
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, kpo, buf, iw, wopen, lease, paused, evicted, fenced, rereg, mvars>>

\* The owner registers n and answers with the mode, its term and the file's recall number. The
\* answer brings the attributes the daemon compares with its previous cached open's (keep). Mode
\* "none" is the answer "Tier 1": serve the file as if alone with it.
Answers(n, w) ==
    /\ Joins(n, w)
    /\ ans' = ans \cup {[to |-> n, k |-> "open", m |-> mode', keep |-> "open" \in kpo[n], ep |-> epoch, no |-> rno]}
    /\ kpo' = [kpo EXCEPT ![n] = {"open"}]
OpenServe(n) ==
    /\ oq[n].st = "req" /\ OwnerTakes(n)
    /\ oq' = [oq EXCEPT ![n].st = "wait"]
    /\ IF MustRecall(n, oq[n].w)
       THEN RecallFor("open", n, oq[n].w, Others(n)) /\ UNCHANGED <<members, writers, mode, ans, kpo>>
       ELSE Answers(n, oq[n].w) /\ UNCHANGED <<pend, rmsg, rno>>
    /\ UNCHANGED <<store, size, sizeq, epoch, grace, amsg, hc, hd, pc, attr, ksize, kmt, fetch,
                   dflags, buf, iw, wopen, lease, paused, evicted, fenced, rereg, last, budget, hist>>

\* The daemon takes the answer. One older than what it has seen since leaves the file as it is.
TooOld(n, a) == NumbersDecide /\ Older(a, last[n]) /\ (Tier1Numbered \/ a.m # "none")
Learns(n, a) == last' = [last EXCEPT ![n] = IF Older(a, @) THEN @ ELSE [ep |-> a.ep, no |-> a.no]]
OpenTake(n, a) ==
    /\ a \in ans /\ a.to = n /\ a.k = "open" /\ Serving(n)
    /\ ans' = ans \ {a} /\ Learns(n, a) /\ oq' = [oq EXCEPT ![n] = NoAsk]
    /\ LET fl == IF TooOld(n, a) THEN dflags[n] ELSE Taught(a.m, dflags[n].rv)
       IN /\ Handle(n, oq[n].w, fl, a.keep, pc[n])
          /\ kpo' = [kpo EXCEPT ![n] = IF fl.direct THEN {} ELSE @]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   attr, ksize, kmt, fetch, buf, iw, lease, paused, evicted, fenced, rereg, rno,
                   budget, hist>>

\* The owner's answer to a commit of the size or the mtime names the mode, or says "Tier 1". In a
\* grace period, which has not heard of every member yet, and while a recall is pending, whose number
\* it would carry beside the mode the recall ends, it says "no change" instead, a step left out here.
\* Only an answer that lets the writer cache the file again changes anything. (not GraceNoChange) the
\* owner names the mode of the members it has heard of; (not PendingNoChange) it names none, which the
\* daemon takes for Tier 1.
Named == IF ~tier2 \/ pend # <<>> THEN "none" ELSE IF grace THEN ModeOf(members, writers) ELSE mode
NameMode(n) ==
    /\ budget.g > 0 /\ Named \in {"Ex", "none"}
    /\ (GraceNoChange => ~grace) /\ (PendingNoChange => pend = <<>>)
    /\ n \in members /\ wopen[n] /\ iw[n] /\ Serving(n)
    /\ budget' = [budget EXCEPT !.g = @ - 1]
    /\ ans' = ans \cup {[to |-> n, k |-> "commit", m |-> Named, keep |-> FALSE, ep |-> epoch, no |-> rno]}
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
                   rereg, rno, last, hist>>
CommitTake(n, a) ==
    /\ a \in ans /\ a.to = n /\ a.k = "commit" /\ Serving(n)
    /\ ans' = ans \ {a} /\ Learns(n, a)
    /\ dflags' = IF ~Open(n) \/ Tightens(n, oq[n].w) \/ TooOld(n, a) THEN dflags
                 ELSE [dflags EXCEPT ![n] = Taught(a.m, @.rv)]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, kvars, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg,
                   rno, budget, hist>>

\* The kernel's page of region r once write id through a cached handle is answered: the
\* written bytes, or none when an attribute answer dropped the page while the WRITE was out,
\* or, unless the READ that refilled it meanwhile waited for the WRITE, the bytes the daemon
\* held before it. A buffered write is answered as it is taken.
WrotePage(n, r, id, cachedHandle, buffered) ==
    IF ~cachedHandle THEN {NoPage}
    ELSE IF buffered THEN {id}
    ELSE {id, NoPage} \cup (IF ReadWaitsWrite THEN {} ELSE {DV(n, r)})

\* A write: buffered and acknowledged at once in Exclusive, otherwise sent to the chunk primary;
\* an extension commits the size before it is acknowledged. A daemon writing direct first commits a new mtime if it owes one: writes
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

\* write() through a handle open for writing, which asks the owner nothing. Which of the node's
\* handles are for writing is not told apart: any may be.
Write(n, r) ==
    /\ wopen[n] /\ Serving(n) /\ budget.w > 0 /\ app[n].st = "none"
    /\ \E cachedHandle \in {b \in BOOLEAN : IF b THEN hc[n] > 0 ELSE hd[n] > 0} :
          DoWrite(n, r, cachedHandle, dflags[n])
    /\ iw' = [iw EXCEPT ![n] = TRUE]
    /\ UNCHANGED <<members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd, attr, oq, wopen,
                   lease, paused, evicted, fenced, rereg>>

\* (not SizeBeforeAck) the size of an acknowledged extension is committed.
CommitSize(r) ==
    /\ r \in sizeq
    /\ size' = Max(size, r + 1)
    /\ sizeq' = sizeq \ {r}
    /\ UNCHANGED <<store, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
                   rereg, budget, hist>>

\* The daemon writes its buffer to storage and commits the size it knows, and the mtime if
\* it held a write, extends the file or bump is TRUE.
Flushed(n) == [r \in Regions |-> IF buf[n][r] # 0 THEN buf[n][r] ELSE store[r]]
FlushBuf(n, bump) ==
    /\ store' = Flushed(n)
    /\ size' = DSize(n)
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ IF bump \/ DSize(n) > size \/ \E r \in Regions : buf[n][r] # 0
       THEN MtimeMoves ELSE UNCHANGED <<kmt, kpo>>

\* Close floors once n's flush stores its buffer and commits: each region holding n's own
\* write, buffered or stored, is n's floor there. Taken from what the flush must store, not
\* from store', so a release that stores nothing still owes its writes.
LetGo(n, cl) ==
    [Superseded(cl, Buffered(n)) EXCEPT ![n] =
        [r \in Regions |-> IF \E w \in hist.acked : /\ w.n = n /\ w.r = r /\ w.id = Flushed(n)[r]
                                                    /\ w.id \notin hist.failed
                           THEN Flushed(n)[r] ELSE @[r]]]

\* close() of a handle, FLUSH and RELEASE in one. The last one open for writing flushes the buffer,
\* commits the size and the mtime of a file the node wrote and tells the owner that the node writes no
\* more (writes FALSE). (not ReleaseCommits) it stores the buffer and commits nothing. How many of its
\* handles are for writing the model does not say, as an open for writing beside another asks nothing
\* new of anyone: while one is left, any close but the last of all may be the last of those. The last
\* of all leaves the registry, and counts as having answered a pending recall. What the daemon
\* learned of the mode, the kernel's trust in its attributes and what its reads must return begin
\* anew at the next open, so a closed file keeps none of them; the mtime a node owes (mt) begins anew
\* at the next open for writing.
Close(n) ==
    /\ hc[n] + hd[n] > 0 /\ Serving(n) /\ fetch[n].st = "none" /\ app[n].st = "none"
    /\ dr[n].st = "no" /\ oq[n].st = "no"
    /\ \E cachedHandle \in {b \in BOOLEAN : IF b THEN hc[n] > 0 ELSE hd[n] > 0} :
         IF cachedHandle THEN hc' = [hc EXCEPT ![n] = @ - 1] /\ UNCHANGED hd
                         ELSE hd' = [hd EXCEPT ![n] = @ - 1] /\ UNCHANGED hc
    /\ LET end == hc[n] + hd[n] = 1
       IN \E writes \in IF wopen[n] /\ ~end THEN BOOLEAN ELSE {FALSE} :
            /\ wopen' = [wopen EXCEPT ![n] = writes]
            /\ IF end \/ (wopen[n] /\ ~writes)
               THEN /\ ~cm[n].on
                    /\ IF ReleaseCommits THEN FlushBuf(n, iw[n])
                       ELSE /\ store' = Flushed(n) /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
                            /\ UNCHANGED <<size, kmt, kpo>>
                    /\ members' = IF end THEN members \ {n} ELSE members
                    /\ rno' = IF ~NumberPerTerm /\ members' = {} THEN 0 ELSE rno
                    /\ writers' = writers \ {n}
                    /\ mode' = AfterLeave(members', writers')
                    /\ iw' = [iw EXCEPT ![n] = FALSE]
                    /\ hist' = [hist EXCEPT !.closed = LetGo(n, @), !.wr[n] = @ /\ ~end, !.bufd[n] = {},
                                            !.floor[n] = IF end THEN [r \in Regions |-> 0] ELSE @]
                    /\ dflags' = [dflags EXCEPT ![n] = IF end THEN Flags("RS") ELSE [@ EXCEPT !.mt = TRUE]]
                    /\ attr' = IF end THEN [attr EXCEPT ![n] = FALSE] ELSE attr
                    /\ stale' = IF end THEN stale \ {n} ELSE stale
                    /\ drain' = IF end THEN [drain EXCEPT !.wait = @ \ {n}] ELSE drain
                    /\ last' = IF end THEN [last EXCEPT ![n] = NoNumber] ELSE last
                    /\ pend' = IF end /\ pend # <<>> THEN [pend EXCEPT !.wait = @ \ {n}] ELSE pend
               ELSE UNCHANGED <<store, size, buf, kmt, kpo, members, writers, mode, pend, iw, hist, stale,
                                drain, last, dflags, attr, rno>>
    /\ UNCHANGED <<sizeq, epoch, grace, rmsg, amsg, pc, ksize, fetch, oq,
                   lease, paused, evicted, fenced, rereg, ans, budget>>

\* fsync(): the daemon flushes its buffer and commits the size and mtime; the file stays open.
Fsync(n) ==
    /\ hc[n] + hd[n] > 0 /\ Serving(n) /\ (Buffered(n) # {} \/ DSize(n) > size) /\ ~cm[n].on
    /\ LateAttrs => dr[n].st = "no"
    /\ FlushBuf(n, TRUE)
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = Superseded(@, Buffered(n))]
    /\ UNCHANGED <<sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, iw, oq, wopen, lease, paused, evicted, fenced, rereg, budget>>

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
\* back: with SetBackSeen a node that finds it moved gives its reads an mtime its kernel does not hold,
\* as if the stored one had moved. A chmod, a rename or an xattr's change, which moves neither the mtime
\* nor the count, is left out: it asks nothing of the kernel's pages.
\* kmt is the kernel's own mtime against the stored one, so a rule comparing with what the
\* daemon last fetched, which a getxattr or a commit does with no word to the kernel, passes here
\* where it hides a write: the code compares with what its replies showed the kernel, checked by
\* TestALockCarriesAWriteWhoseMtimeWasSetBackAfterAFetchTheKernelNeverSaw.
SetTimes(n) ==
    /\ ~tier2 /\ budget.s > 0 /\ Open(n) /\ Serving(n) /\ iw[n] /\ dr[n].st = "no" /\ app[n].st = "none"
    /\ ~cm[n].on
    /\ budget' = [budget EXCEPT !.s = @ - 1]
    /\ store' = Flushed(n) /\ size' = DSize(n)
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ iw' = [iw EXCEPT ![n] = FALSE]
    /\ kmt' = [m \in Nodes |-> ~SetBackSeen /\ m # n /\ kmt[m]] /\ kpo' = [m \in Nodes |-> {}]
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = Owes(n, Superseded(@, Buffered(n)))]
    /\ UNCHANGED <<sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, oq, wopen, lease, paused, evicted, fenced, rereg>>

\* fdatasync(): the daemon flushes its buffer, first committing a new mtime if it owes one,
\* and commits the size, with the mtime, only when the flushed writes extend it.
Fdatasync(n) ==
    /\ hc[n] + hd[n] > 0 /\ Serving(n) /\ (Buffered(n) # {} \/ DSize(n) > size) /\ ~cm[n].on
    /\ LateAttrs => dr[n].st = "no"
    /\ LET owed == SyncMtime /\ dflags[n].mt
       IN /\ store' = [r \in Regions |-> IF buf[n][r] # 0 THEN buf[n][r] ELSE store[r]]
          /\ size' = DSize(n)
          /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
          /\ IF owed \/ size' # size THEN MtimeMoves ELSE UNCHANGED <<kmt, kpo>>
          /\ dflags' = IF owed THEN [dflags EXCEPT ![n].mt = FALSE] ELSE dflags
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = Superseded(@, Buffered(n))]
    /\ UNCHANGED <<sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, iw, oq, wopen, lease, paused, evicted, fenced, rereg, budget>>

-----------------------------------------------------------------------------
\* Mapped pages.

\* A process on n maps the file through one of its handles; the daemon negotiates
\* FUSE_DIRECT_IO_ALLOW_MMAP, so a direct one too. The model reads the mapping only while
\* the node has the file open.
Map(n) ==
    /\ Open(n) /\ ~mp[n] /\ budget.m > 0
    /\ mp' = [mp EXCEPT ![n] = TRUE]
    /\ budget' = [budget EXCEPT !.m = @ - 1]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, hist>>

\* A read of the mapping: the kernel serves the page it holds whatever its attributes say,
\* else faults it in through the daemon; past the kernel's size the access faults.
MapRead(n, r) ==
    /\ mp[n] /\ Open(n) /\ r < ksize[n]
    /\ NeedsDaemon(r, pc[n], ksize[n]) => Serving(n)
    /\ LET v == ReadVal(n, r, pc[n], ksize[n])
       IN hist' = [hist EXCEPT !.staleMap = @ \/ (v < hist.mfl[n][r] /\ v < Newest(r)),
                               !.staleCTO = @ \/ v < hist.floor[n][r],
                               !.zero = @ \/ (v = 0 /\ r \in Unstored)]
    /\ pc' = [pc EXCEPT ![n] = Filled(n, r, pc[n], ksize[n])]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, mp, budget>>

\* stat() on a node that maps the file: the kernel fetches attributes it does not trust.
Stat(n) ==
    /\ mp[n] /\ Open(n) /\ ~attr[n] /\ fetch[n].st = "none"
    /\ fetch' = [fetch EXCEPT ![n] = [NoFetch EXCEPT !.st = "ok"]]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, ksize, kmt, kpo, dflags, buf, iw, oq, wopen, lease, paused,
                   evicted, fenced, rereg, mp, budget, hist>>

-----------------------------------------------------------------------------
\* Appends.

\* write() through an O_APPEND handle on a node writing straight to storage: the daemon
\* takes the append key in a Txn that reads the size, and ignores the offset ko the
\* kernel's size gave. The kernel holds the inode lock until the write completes.
AppendTake(n) ==
    /\ wopen[n] /\ Serving(n) /\ budget.a > 0
    /\ app[n].st = "none" /\ ~dflags[n].buffer /\ size \in Regions
    /\ ~AppendKey \/ akey = "none"
    /\ dr[n].st = "no" /\ (AppendWaitsPurge => cut = NoCut)
    /\ \E c \in {b \in BOOLEAN : IF b THEN hc[n] > 0 ELSE hd[n] > 0} :
         app' = [app EXCEPT ![n] = [st |-> "took", r |-> size, id |-> 0, ko |-> ksize[n], c |-> c]]
    /\ akey' = IF AppendKey THEN n ELSE akey
    /\ budget' = [budget EXCEPT !.a = @ - 1]
    /\ iw' = [iw EXCEPT ![n] = TRUE]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, kvars, dflags, buf, oq, wopen, lease, paused, evicted, fenced, rereg, hist>>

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
    /\ UNCHANGED <<size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   attr, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg>>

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
    /\ UNCHANGED <<store, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   attr, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg, budget>>

-----------------------------------------------------------------------------
\* Recalls.

\* The recalled daemon flushes its buffer, drops the kernel's attributes unless it already
\* revalidates the file (the drop moves the attribute version, so the kernel drops an answer
\* in flight and its read serves the pages it holds), opens the file with direct I/O from
\* now on and revalidates its old handles, then acknowledges. It does so at once, whatever open of
\* its own is in flight. A drain of the file on the node shares the flush: a recall that
\* finds the drain's flush in flight waits for it, and never for the drain's answer, which
\* holds new writes and attribute changes the kernel asks for but not step 2. As every flush, it
\* waits for the node's commit in flight, which would land older bytes over it.
Recalled(n, msg) ==
    /\ msg \in rmsg /\ msg.to = n /\ Serving(n)
    /\ SharedFlush => dr[n].st # "flush"
    /\ ~cm[n].on
    /\ rmsg' = rmsg \ {msg}
    /\ last' = IF Split /\ ~Older(msg, last[n]) THEN [last EXCEPT ![n] = [ep |-> msg.ep, no |-> msg.no]] ELSE last
    /\ LET flush == RecallFlush /\ dr[n].st # "flush"
           drop == /\ RecallDrop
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
          /\ dflags' = [dflags EXCEPT ![n] = IF ~Open(n) /\ oq[n].st = "no" THEN @ ELSE
                                             [buffer |-> FALSE,
                                              direct |-> RecallDirect \/ @.direct,
                                              reval |-> RecallReval \/ @.reval,
                                              mt |-> TRUE,
                                              rv |-> (drop /\ (RecallReval \/ @.reval)) \/ @.rv]]
    /\ amsg' = amsg \cup {[from |-> n, ep |-> msg.ep, no |-> msg.no]}
    /\ UNCHANGED <<sizeq, members, writers, mode, pend, epoch, grace, hc, hd, pc, ksize, iw, oq,
                   wopen, lease, paused, evicted, fenced, rereg, ans, rno, budget>>

\* The owner counts an acknowledgment from a node it waits on only if it names the owner's
\* own term and the pending recall's number: a resent recall's second acknowledgment, or a
\* delayed one of a failed owner's, can arrive while a later recall is pending.
AckRecv(a) ==
    /\ a \in amsg
    /\ amsg' = amsg \ {a}
    /\ LET counts == /\ pend # <<>> /\ a.from \in pend.wait
                     /\ (~AckNamesTerm \/ a.ep = epoch)
                     /\ (~AckNamesRecall \/ a.no = pend.no)
       IN /\ pend' = IF counts THEN [pend EXCEPT !.wait = @ \ {a.from}]
                     ELSE pend
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, epoch, grace, rmsg, hc, hd,
                   pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
                   rereg, budget, hist>>

\* The owner sends the pending recall again to a member that has not acknowledged it
\* (every ReclaimGap); the daemon carries out a recall it already did as a no-op.
Resend(m) ==
    /\ pend # <<>> /\ m \in pend.wait /\ budget.r > 0
    /\ budget' = [budget EXCEPT !.r = @ - 1]
    /\ rmsg' = rmsg \cup {[to |-> m, ep |-> epoch, no |-> pend.no]}
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, hist>>

\* (not NoTimeoutAnswer) the owner counts a recall as answered after a timeout alone.
TimeoutAnswer(m) ==
    /\ ~NoTimeoutAnswer /\ pend # <<>> /\ m \in pend.wait
    /\ pend' = [pend EXCEPT !.wait = @ \ {m}]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, budget, hist>>

\* Every recall answered: the open goes on.
Complete ==
    /\ pend # <<>> /\ pend.wait = {} /\ pend.kind = "open"
    /\ pend' = <<>>
    /\ LET n == pend.n
       IN IF Split
          THEN /\ IF fenced[n] THEN UNCHANGED <<members, writers, mode, ans, kpo>> ELSE Answers(n, pend.w)
               /\ UNCHANGED <<oq, hc, hd, wopen, pc, attr, ksize, kmt, fetch, dflags, hist>>
          ELSE /\ oq' = [oq EXCEPT ![n] = NoAsk] /\ UNCHANGED ans
               /\ IF AnswerAfterRecall /\ ~fenced[n]
                  THEN Serving(n) /\ Joins(n, pend.w) /\ Opens(n, pend.w, mode')
                  ELSE UNCHANGED <<members, writers, mode, hc, hd, wopen, pc, attr, kvars, dflags, hist>>
    /\ UNCHANGED <<store, size, sizeq, epoch, grace, rmsg, amsg, buf, iw, lease, paused, evicted,
                   fenced, rereg, rno, last, budget>>

\* A recall or an acknowledgment is lost.
Lose ==
    /\ budget.l > 0
    /\ \/ \E m \in rmsg : rmsg' = rmsg \ {m} /\ UNCHANGED amsg
       \/ \E a \in amsg : amsg' = amsg \ {a} /\ UNCHANGED rmsg
    /\ budget' = [budget EXCEPT !.l = @ - 1]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, hc, hd,
                   pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
                   rereg, hist>>

-----------------------------------------------------------------------------
\* Sessions, pauses and the owner's failover.

\* A daemon pauses while its kernel and applications keep running, or runs again.
Pause(n) ==
    /\ IF paused[n] THEN UNCHANGED budget
       ELSE budget.p > 0 /\ budget' = [budget EXCEPT !.p = @ - 1]
    /\ paused' = [paused EXCEPT ![n] = ~@]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, evicted,
                   fenced, rereg, hist>>

\* The session lease ends on the client (a pause, a partition, a control-plane outage, or
\* renewals stopped by an eviction). The attribute timeouts the daemon gave the kernel
\* end with it.
LeaseEnd(n) ==
    /\ lease[n] /\ ~fenced[n] /\ budget.x > 0
    /\ budget' = [budget EXCEPT !.x = @ - 1]
    /\ lease' = [lease EXCEPT ![n] = FALSE]
    /\ attr' = IF AttrWithinLease THEN [attr EXCEPT ![n] = FALSE] ELSE attr
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, kvars, dflags, buf, iw, oq, wopen, paused, evicted, fenced,
                   rereg, hist>>

\* A renewal is answered: the daemon serves again. The file's pages stay: no attribute timeout
\* outlived the lease, so the kernel asks for attributes before it serves one.
Renew(n) ==
    /\ ~lease[n] /\ ~paused[n] /\ ~evicted[n] /\ ~fenced[n]
    /\ lease' = [lease EXCEPT ![n] = TRUE]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, paused, evicted,
                   fenced, rereg, budget, hist>>

\* The owner asks the control plane to evict a member that left a recall unanswered for
\* recall_timeout; the control plane stops renewing its session.
Evict(n) ==
    /\ pend # <<>> /\ n \in pend.wait /\ ~evicted[n]
    /\ evicted' = [evicted EXCEPT ![n] = TRUE]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused,
                   fenced, rereg, budget, hist>>

\* The fence is committed and acknowledged once the session's lease has run out (or, with
\* the rule off, at once on an eviction). Owners drop its opens and count its recalls as
\* answered; its buffered writes are lost, and reported to its handles as errors; the
\* append key it held is free.
Fence(n) ==
    /\ ~fenced[n]
    /\ ~lease[n] \/ (~EvictWaitsLease /\ evicted[n])
    /\ fenced' = [fenced EXCEPT ![n] = TRUE]
    /\ LET M == members \ {n}
           W == writers \ {n}
       IN /\ members' = M /\ writers' = W
          /\ mode' = AfterLeave(M, W)
    /\ pend' = IF pend # <<>> /\ n \in pend.wait
               THEN [pend EXCEPT !.wait = @ \ {n}] ELSE pend
    /\ hist' = [hist EXCEPT !.failed = @ \cup hist.bufd[n], !.bufd[n] = {}]
    /\ akey' = IF akey = n THEN "none" ELSE akey
    /\ stale' = stale \ {n} /\ hdrop' = hdrop \ {n}
    /\ drain' = [drain EXCEPT !.wait = @ \ {n}]
    /\ dr' = [dr EXCEPT ![n].st = "no"]
    /\ oq' = [oq EXCEPT ![n] = NoAsk] /\ ans' = {a \in ans : a.to # n}
    /\ UNCHANGED <<store, size, sizeq, epoch, grace, rmsg, amsg, rno, last, hc, hd, pc, attr, kvars,
                   dflags, buf, iw, wopen, lease, paused, evicted, rereg, app, budget>>

\* The owner fails over: its registry and any recall in progress are lost, and the new
\* owner, in a newer term, starts a grace period. A waiting open is sent again,
\* and the purger asks the new owner for the drain. The new owner learns whether Tier 2 is on with the
\* session table its grace period waits for. (not GraceLearnsLevel) it goes by what it knew before,
\* that Tier 2 is off, until it learns better (Raise).
OwnerFailover ==
    /\ budget.o > 0
    /\ drain' = NoDrain
    /\ budget' = [budget EXCEPT !.o = @ - 1]
    /\ epoch' = epoch + 1
    /\ members' = {} /\ writers' = {} /\ mode' = "none" /\ pend' = <<>> /\ rno' = 0
    /\ grace' = TRUE
    /\ amsg' = {}
    /\ rereg' = [n \in Nodes |-> (Open(n) \/ oq[n].st # "no") /\ ~fenced[n]]
    /\ oq' = [n \in Nodes |-> IF ~Split THEN NoAsk
                              ELSE IF oq[n].st = "wait" /\ ~\E a \in ans : a.to = n /\ a.k = "open"
                              THEN [oq[n] EXCEPT !.st = "req"] ELSE oq[n]]
    /\ tier2' = (tier2 /\ GraceLearnsLevel)
    /\ UNCHANGED <<store, size, sizeq, rmsg, hc, hd, pc, attr, kvars, dflags, buf, iw, wopen, ans, last,
                   lease, paused, evicted, fenced, hist>>

\* A node re-registers its open file with the new owner, saying whether it has it open for writing.
\* From then on it takes no answer of an earlier term (AnswerNamesTerm): an open it answered is asked
\* for again. A member of before Tier 2 counts as writing.
Reregister(n) ==
    /\ rereg[n] /\ Serving(n)
    /\ rereg' = [rereg EXCEPT ![n] = FALSE]
    /\ members' = IF Open(n) THEN members \cup {n} ELSE members
    /\ writers' = IF tier2 /\ wopen[n] /\ ReregNamesWriter THEN writers \cup {n} ELSE writers
    /\ mode' = IF grace \/ ~tier2 THEN mode ELSE ModeOf(members', writers')
    /\ IF AnswerNamesTerm /\ Split
       THEN /\ ans' = {a \in ans : a.to # n}
            /\ oq' = [oq EXCEPT ![n].st = IF @ = "wait" THEN "req" ELSE @]
       ELSE UNCHANGED <<ans, oq>>
    /\ UNCHANGED <<store, size, sizeq, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   kvars, dflags, buf, iw, wopen, lease, paused, evicted, fenced, tier2,
                   rno, last, budget, hist>>

\* The grace period ends once every session that had the file open re-registered or was
\* fenced. The owner then recalls every member of a file open on two or more nodes, one of them
\* for writing: the owner before it may have died with a recall or an answer on the way.
RecallsAll(W) == Cardinality(members) >= 2 /\ W \cap members # {}
RecallMembers(W) == RecallFor("raise", CHOOSE x \in W : TRUE, FALSE, W)
EndGrace ==
    /\ grace
    /\ GraceUntilReregistered => \A n \in Nodes : rereg[n] => fenced[n]
    /\ grace' = FALSE
    /\ IF tier2 /\ RecallsAll(writers)
       THEN RecallMembers(members) /\ UNCHANGED <<mode, hist, kmt, kpo>>
       ELSE /\ mode' = IF tier2 THEN ModeOf(members, writers) ELSE mode
            /\ IF tier2 THEN TurnOnAlone ELSE UNCHANGED <<hist, kmt, kpo>>
            /\ UNCHANGED <<pend, rmsg, rno>>
    /\ UNCHANGED <<store, size, sizeq, members, writers, epoch, amsg, hc, hd,
                   pc, attr, ksize, fetch, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
                   rereg, tier2, ans, last, budget>>

\* The owners learn the format level that brings Tier 2. A file open on two or more nodes,
\* each of which may cache and buffer it as an Exclusive holder, has every member recalled, and each
\* counts as writing, as its registration did not say; in a grace period, the period's end does it.
Raise ==
    /\ ~tier2 /\ pend = <<>>
    /\ tier2' = TRUE
    /\ writers' = members
    /\ IF grace
       THEN UNCHANGED <<mode, pend, rmsg, rno, hist, kmt, kpo>>
       ELSE IF RaiseRecalls /\ RecallsAll(members)
            THEN RecallMembers(members) /\ UNCHANGED <<mode, hist, kmt, kpo>>
            ELSE /\ mode' = ModeOf(members, members)
                 /\ TurnOnAlone
                 /\ UNCHANGED <<pend, rmsg, rno>>
    /\ UNCHANGED <<store, size, sizeq, members, epoch, grace, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg, ans, last,
                   budget>>

\* Tier 2 is turned off for the file's volume, once a pending recall ended. The owner names no mode from
\* then on and each node goes back to Tier 1 as it takes such an answer. Of a read already sent nothing
\* is promised any more. Turned on again, it is raised again.
TurnOff ==
    /\ tier2 /\ ~grace /\ pend = <<>> /\ budget.f > 0
    /\ budget' = [budget EXCEPT !.f = @ - 1]
    /\ tier2' = FALSE /\ mode' = "none" /\ writers' = {}
    /\ hist' = [hist EXCEPT !.on = FALSE]
    /\ fetch' = [n \in Nodes |-> [fetch[n] EXCEPT !.fl = 0]]
    /\ UNCHANGED <<store, size, sizeq, members, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr, ksize,
                   kmt, kpo, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg, mvars>>

\* The recalls of a raise or a grace period's end are answered.
RaiseDone ==
    /\ pend # <<>> /\ pend.kind = "raise" /\ pend.wait = {}
    /\ pend' = <<>>
    /\ mode' = ModeOf(members, writers)
    /\ hist' = TurnOn(hist)
    /\ UNCHANGED <<store, size, sizeq, members, writers, epoch, grace, rmsg, amsg, hc, hd, pc,
                   attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg,
                   tier2, mvars, budget>>

\* What a daemon that gives its writes up tells every handle of n's file is lost: what it buffers, and
\* what a drain's flush stored past the size with no commit since.
Gone(n) == hist.bufd[n] \cup {store[r] : r \in {q \in Regions : /\ size <= q /\ q < dr[n].cl /\ store[q] # 0
                                                                /\ \A m \in Nodes \ {n} : dr[m].cl <= q}}

\* The daemon dies and a successor adopts its mount. What it had not committed is lost, and reported to
\* the file's handles; the mode, the handles for writing and the mark that step 2's drop was written (rv)
\* are in the state memfd. It may have died in the middle of recall msg, with the mode recorded and
\* the drop not written: the owner sends the recall again, as it does a drain's ask. Answers to its
\* predecessor never reach it, and what the kernel waits for it asks again: an open, and an append,
\* whose key the successor frees first and whose bytes, if stored, lie past the size. A commit in
\* flight landed or never does; the successor owes it again, and the mtime of what it holds (mark).
\* The kernel still has the pages of the lost writes, and may hold the stored mtime beside them, so
\* the successor shows it another (LossShown), or they would hide what another node committed since.
Restart(n) ==
    /\ budget.z > 0 /\ ~fenced[n] /\ (Open(n) \/ oq[n].st # "no")
    /\ budget' = [budget EXCEPT !.z = @ - 1, !.a = IF app[n].st = "none" THEN @ ELSE @ + 1]
    /\ \E half \in {FALSE} \cup {\E msg \in rmsg : msg.to = n} :
         dflags' = [dflags EXCEPT ![n] = [buffer |-> @.buffer /\ ~half, direct |-> @.direct \/ half,
                                          reval |-> @.reval \/ half, mt |-> tier2 \/ @.mt,
                                          rv |-> IF DropMark THEN @.rv ELSE @.reval \/ half]]
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ LET lost == Gone(n) \cup (IF app[n].st = "stored" THEN {app[n].id} ELSE {})
       IN hist' = [hist EXCEPT !.failed = @ \cup lost, !.bufd[n] = {},
                               !.closed[n] = [r \in Regions |-> IF @[r] \in lost THEN 0 ELSE @[r]]]
    /\ app' = [app EXCEPT ![n] = NoAppend] /\ akey' = IF akey = n THEN "none" ELSE akey
    /\ dr' = [dr EXCEPT ![n].st = "no", ![n].cl = 0]
    /\ cm' = [cm EXCEPT ![n] = NoCommit]
    /\ rel' = IF lk = n /\ rel.due = "sent" THEN [rel EXCEPT !.due = "owed"] ELSE rel
    /\ kpo' = [kpo EXCEPT ![n] = {}]
    /\ kmt' = [kmt EXCEPT ![n] = @ /\ ~(LossShown /\ (mark[n] \/ (~SplitCommit /\ iw[n])))]
    /\ oq' = [oq EXCEPT ![n].st = IF @ = "wait" /\ (pend = <<>> \/ pend.n # n) THEN "req" ELSE @]
    /\ ans' = {a \in ans : a.to # n} /\ last' = [last EXCEPT ![n] = NoNumber]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, ksize, fetch, iw, wopen, lease, paused, evicted, fenced, rereg,
                   tier2, rno, mp, cut, drain, stale, hdrop, tf, lk, mark>>

\* The kernel's attribute timeout runs out.
AttrExpire(n) ==
    /\ attr[n]
    /\ attr' = [attr EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, budget, hist>>

-----------------------------------------------------------------------------
\* Truncates, drains and the purge.

\* truncate() to s regions through n's daemon: one transaction commits the size, a new mtime
\* and the purge entry, and truncate returns once the file is drained (Returned). It registers
\* nothing with the owner, and waits behind a drain of the file on its node. The daemon drops its buffered writes past the
\* size; its kernel takes the new attributes and drops every page (fuse_do_setattr). They are trusted
\* here as a stat's are; the code answers a regular file's SETATTR with no timeout, which trusts less. Every
\* write acknowledged past the size is cut, a buffered one on another node at that node's
\* drain, and a node that will not drain loses its claim at once. The other nodes with the file open keep the size they last read until they drain.
\* The transaction commits only while the file's append key is free, so no append is in
\* flight on a live node: one would store at an offset the truncate moved, or have stored
\* bytes it cut. A fenced appender's key is free, and the bytes it stored past the size are
\* cut. The kernel's inode lock keeps a truncate behind an append on its own node.
\* (The trace check has entry FALSE for a file with nothing past s to purge.)
TruncateTo(n, s, entry) ==
    /\ ~entry => (cut = NoCut /\ \A r \in Regions : r >= s => store[r] = 0)
    /\ Serving(n) /\ budget.t > 0 /\ s < size /\ dr[n].st = "no" /\ app[n].st = "none" /\ ~cm[n].on
    /\ TruncateWaitsAppend => akey = "none"
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ size' = s
    /\ IF entry THEN cut' = s /\ drain' = NoDrain ELSE UNCHANGED <<cut, drain>>
    /\ stale' = (stale \ {n}) \cup {m \in Nodes \ {n} : Open(m) /\ ~fenced[m]}
    /\ dr' = [m \in Nodes |-> IF m \in stale' THEN dr[m] ELSE [dr[m] EXCEPT !.cl = 0]]
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> IF r >= s THEN 0 ELSE @[r]]]
    /\ pc' = [pc EXCEPT ![n] = [r \in Regions |-> NoPage]]
    /\ ksize' = [ksize EXCEPT ![n] = s]
    /\ kmt' = [m \in Nodes |-> m = n] /\ kpo' = [m \in Nodes |-> {}]
    /\ attr' = [attr EXCEPT ![n] = IF Open(n) THEN ~dflags[n].reval ELSE @]
    /\ fetch' = Moved(n, "local")
    /\ dflags' = [dflags EXCEPT ![n].rv = @ /\ dflags[n].reval]
    /\ hist' = [hist EXCEPT
           !.failed = @ \cup {w.id : w \in {x \in hist.acked : x.r >= s}}
                        \cup {app[m].id : m \in {x \in Nodes : app[x].st = "stored" /\ app[x].r >= s}},
           !.closed = Superseded(@, {r \in Regions : r >= s}),
           !.floor = [m \in Nodes |-> [r \in Regions |-> IF r >= s THEN 0 ELSE @[m][r]]],
           !.lfl = [m \in Nodes |-> [r \in Regions |-> IF r >= s THEN 0 ELSE @[m][r]]]]
    /\ tf' = [tf EXCEPT !.sz = 0]
    /\ UNCHANGED <<store, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   iw, oq, wopen, lease, paused, evicted, fenced, rereg, tier2, mvars,
                   avars, mp, hdrop>>
Truncate(n, s) == TruncateTo(n, s, TRUE)

\* (not TruncateSetsShown) truncate() to the size the node's uncommitted writes reach, which is
\* the one it shows, is taken for done and returns. With the rule it commits them, as Fsync does.
TruncateShown(n) ==
    /\ ~TruncateSetsShown /\ Open(n) /\ Serving(n) /\ budget.t > 0 /\ DSize(n) > size
    /\ dr[n].st = "no" /\ ~cm[n].on
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ tf' = [tf EXCEPT !.sz = DSize(n)]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
                   rereg, tier2, mvars, avars, mp, hist, cut, drain, dr, stale, hdrop>>

\* Before the purger runs the entry it asks the owner to drain the file, and the owner asks
\* every member, out of its grace period; a truncate since starts the drain again.
DrainAsk ==
    /\ cut # NoCut /\ ~drain.on /\ ~grace /\ \A n \in Nodes : rereg[n] => fenced[n]
    /\ drain' = [on |-> TRUE, wait |-> members]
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
                                ep |-> epoch, pd |-> cut # NoCut, cl |-> @.cl]]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
                   rereg, tier2, mvars, avars, mp, hist, cut, drain, stale, hdrop, tf>>

\* The drain's flush lands. It commits no size: the writes it stored past the size keep
\* their claim on it until the answer.
DrainFlushed(n) ==
    /\ dr[n].st = "flush" /\ Serving(n)
    /\ dr' = [dr EXCEPT ![n].st = "held", ![n].cl = SetMax({@} \cup {r + 1 : r \in Buffered(n)})]
    /\ store' = [r \in Regions |-> IF buf[n][r] # 0 THEN buf[n][r] ELSE store[r]]
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
    /\ hist' = [hist EXCEPT !.bufd[n] = {},
                            !.closed = Superseded(@, {r \in Buffered(n) : r < size})]
    /\ UNCHANGED <<size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc,
                   attr, kvars, dflags, iw, oq, wopen, lease, paused, evicted, fenced, rereg, tier2,
                   mvars, avars, mp, budget, cut, drain, stale, hdrop, tf>>

\* The daemon answers with a read of the attributes marked drained, which the owner counts
\* in the term that asked, and takes the size from it. The same read shows whether the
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
       /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                      hd, pc, ksize, kmt, kpo, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                      fenced, rereg, tier2, mvars, avars, mp, budget, hist, cut, tf>>
DrainCounted(n) == drain' = IF dr[n].ep = epoch THEN [drain EXCEPT !.wait = @ \ {n}] ELSE drain
DrainAnswer(n) ==
    /\ ~LateAttrs /\ dr[n].st = "held" /\ Serving(n)
    /\ DrainTaken(n, size, cut # NoCut)
    /\ DrainCounted(n)
    /\ stale' = stale \ {n}
\* (LateAttrs) The owner has counted the read (DrainServe) before the daemon takes its answer, and
\* another truncate may have come between, whose drain the node still owes.
DrainLate(n) ==
    /\ LateAttrs /\ dr[n].st = "held" /\ late[n].dr.at # NoAttrs /\ Serving(n)
    /\ DrainTaken(n, Taken(n, late[n].dr.at).s, late[n].dr.pd)
    /\ stale' = IF late[n].dr.t = budget.t THEN stale \ {n} ELSE stale
    /\ UNCHANGED drain

\* Every member answered or left: the purger zeroes the cut regions and removes the entry.
Punch ==
    /\ cut # NoCut /\ drain.on /\ drain.wait = {}
    /\ store' = [r \in Regions |-> IF r >= cut THEN 0 ELSE store[r]]
    /\ tf' = [tf EXCEPT !.lost = @ \/ \E r \in Regions :
                                         r >= cut /\ store[r] # 0 /\ store[r] \notin hist.failed,
                        !.pz = [r \in Regions |-> IF r >= cut THEN MaxWrites - budget.w ELSE @[r]]]
    /\ cut' = NoCut
    /\ drain' = NoDrain
    /\ UNCHANGED <<size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc,
                   attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg,
                   tier2, mvars, avars, mp, budget, hist, dr, stale, hdrop>>

\* The last truncate may have returned: every node that had the file open drained it.
Returned == TruncateWaitsDrain => cut = NoCut \/ (drain.on /\ drain.wait = {})

\* A daemon that has not drained since a truncate answers a READ inside the size it last
\* read from the chunks, which hold the cut bytes until the purge: read() on a direct handle,
\* or a page the kernel fills while it trusts a size from before the truncate. The model lets
\* any such daemon do so, though one that fetched the attributes since would not. The window
\* ends as the truncate returns (TruncateSeen).
ReadStale(n, r) ==
    /\ n \in stale /\ Serving(n) /\ r >= size /\ buf[n][r] = 0 /\ store[r] # 0
    /\ \/ hd[n] > 0 /\ UNCHANGED pc
       \/ /\ hc[n] > 0 /\ attr[n] /\ fetch[n].st = "none" /\ r < ksize[n] /\ pc[n][r] = NoPage
          /\ pc' = [pc EXCEPT ![n][r] = store[r]]
    /\ tf' = [tf EXCEPT !.win = @ \/ Returned]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg,
                   tier2, mvars, avars, mp, budget, hist, cut, drain, dr, stale, hdrop>>

\* Its write there, straight to the chunks, is acknowledged and commits no size: the write
\* is cut as it lands, and the purge zeroes it. A daemon that drained and still holds the size from
\* before the cut would write there too, or one that holds the cut size and does not know that it is
\* another node's, and that write no truncate cut (issues #397 and #422).
WriteStale(n, r) ==
    /\ Serving(n) /\ r >= size /\ budget.w > 0 /\ dr[n].st = "no" /\ wopen[n]
    /\ \/ n \in stale /\ ~dflags[n].buffer
       \/ n \notin stale /\ (r < Known(n) \/ (LateAttrs /\ cut # NoCut /\ ~late[n].mk))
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
    /\ tf' = [tf EXCEPT !.win = @ \/ Returned]
    /\ UNCHANGED <<size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd,
                   attr, buf, oq, wopen, lease, paused, evicted, fenced, rereg, tier2, mvars,
                   avars, mp, cut, drain, dr, stale, hdrop>>

\* An extension, a flush's or a write's, waits for a pending purge of the file.
PurgeFirst == size' > size => cut = NoCut
\* A draining daemon holds the file's new writes, and one that took the truncate holds a
\* write past the size until the purge, where one that has not buffers it under the size it
\* last read.
HoldsWrites == \A w \in hist'.acked \ hist.acked :
                  dr[w.n].st = "no" /\ (w.r >= size /\ cut # NoCut => w.n \in stale)

-----------------------------------------------------------------------------
\* The file's lock.

\* The key of a fenced session is free.
LockFree == IF lk = "none" THEN TRUE ELSE fenced[lk]

\* A process on n is granted the file's lock. What a read under it must return, per region
\* the node buffers nothing of, is what other nodes last let go of there, at a release or a
\* close, as an open's floor. A read in flight began before the grant, which asks nothing of it.
Grant(n) ==
    /\ budget.k > 0 /\ LockFree /\ Open(n) /\ Serving(n) /\ fetch[n].st = "none"
    /\ lk' = n /\ rel' = NoRel
    /\ budget' = [budget EXCEPT !.k = @ - 1]
    /\ attr' = IF GrantDropsAttrs THEN [attr EXCEPT ![n] = FALSE] ELSE attr
    /\ hist' = [hist EXCEPT !.lfl[n] = [r \in Regions |->
                               IF buf[n][r] = 0 THEN SetMax({hist.closed[m][r] : m \in Nodes \ {n}})
                               ELSE 0]]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced,
                   rereg, tier2, mvars, avars, mp, tvars, cm, mark>>

\* (not SplitCommit) The holder lets go: the daemon commits its buffered writes, the size, and the
\* mtime of a file the node wrote, as a close does, before the key is free; what it let go of is a
\* close floor.
Unlock(n) ==
    /\ ~SplitCommit /\ lk = n /\ Serving(n) /\ dr[n].st = "no" /\ app[n].st = "none"
    /\ lk' = "none"
    /\ FlushBuf(n, iw[n])
    /\ hist' = [hist EXCEPT !.bufd[n] = {}, !.closed = LetGo(n, @)]
    /\ PurgeFirst
    /\ UNCHANGED <<sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, iw, oq, wopen, lease, paused, evicted, fenced, rereg,
                   tier2, mvars, avars, mp, budget, tvars, rel, cm, mark>>

\* (SplitCommit) The holder lets go: its daemon starts to release the key.
ReleaseStart(n) ==
    /\ SplitCommit /\ lk = n /\ ~rel.on /\ Serving(n) /\ app[n].st = "none"
    /\ rel' = [on |-> TRUE, peer |-> FALSE, due |-> "owed"]
    /\ hist' = [hist EXCEPT !.closed = Owes(n, @)]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, budget, tvars, lk, cm, mark>>

\* Another process of the node takes the lock while a release is in flight: the key is still
\* the node's, so nothing is asked of the owner and nothing dropped.
PeerLock(n) ==
    /\ lk = n /\ rel.on /\ ~rel.peer /\ Open(n) /\ Serving(n) /\ budget.k > 0
    /\ rel' = [rel EXCEPT !.peer = TRUE]
    /\ budget' = [budget EXCEPT !.k = @ - 1]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, hist, tvars, lk, cm, mark>>

\* And lets go of it before the release ended: the closing process still counts as a holder,
\* so this one's unlock returns with nothing sent, and the release owes its writes a commit.
PeerUnlock(n) ==
    /\ lk = n /\ rel.peer /\ Serving(n) /\ app[n].st = "none"
    /\ rel' = [rel EXCEPT !.peer = FALSE, !.due = IF ReleaseCarriesPeers THEN "owed" ELSE @]
    /\ hist' = [hist EXCEPT !.closed = Owes(n, @)]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, budget, tvars, lk, cm, mark>>

\* The key is freed once a commit of what each process let go of is answered, or none is left to
\* send; a commit sent after, of a writer under no lock, may still be in flight. Or it stays with
\* the process of the node that took the lock meanwhile, and the release is over.
MayFree(n) == rel.due = "no" \/ (rel.due = "owed" /\ ~mark[n])
ReleaseEnd(n) ==
    /\ lk = n /\ rel.on /\ Serving(n)
    /\ ~rel.peer => MayFree(n)
    /\ rel' = NoRel
    /\ lk' = IF rel.peer THEN n ELSE "none"
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, budget, hist, tvars, cm, mark>>

\* (SplitCommit) A close, an fsync or a release has the daemon send a commit of the writes the
\* node acknowledged so far and has not committed, over size w as the daemon holds it, with a
\* new mtime if mt.
CommitSend(n, w, mt) ==
    /\ SplitCommit /\ ~cm[n].on /\ mark[n] /\ Serving(n) /\ dr[n].st = "no"
    /\ cm' = [cm EXCEPT ![n] = [on |-> TRUE, landed |-> FALSE, mt |-> mt, sn |-> buf[n], was |-> w,
                                to |-> SetMax({w, dr[n].cl} \cup {r + 1 : r \in Buffered(n)})]]
    /\ rel' = IF lk = n /\ mt /\ rel.due = "owed" THEN [rel EXCEPT !.due = "sent"] ELSE rel
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, budget, hist, tvars, lk, mark>>

\* It lands: storage takes the writes it was sent with, their size and a new mtime, if the
\* file still has the size it compares, and, one that moves the size, the ctime.
Compares(n) == size = cm[n].was /\ (LateAttrs /\ cm[n].to # cm[n].was => late[n].cc = Stored.c)
CommitLand(n) ==
    /\ cm[n].on /\ ~cm[n].landed /\ Serving(n) /\ Compares(n)
    /\ cm' = [cm EXCEPT ![n].landed = TRUE]
    /\ LET S == {r \in Regions : cm[n].sn[r] # 0}
       IN /\ store' = [r \in Regions |-> IF r \in S THEN cm[n].sn[r] ELSE store[r]]
          /\ size' = cm[n].to
          /\ hist' = [hist EXCEPT !.closed = [Superseded(@, S) EXCEPT ![n] = hist.closed[n]],
                                  !.bufd[n] = @ \ {w.id : w \in {x \in hist.acked : x.id <= cm[n].sn[x.r]}}]
    /\ IF cm[n].mt THEN MtimeMoves ELSE UNCHANGED <<kmt, kpo>>
    /\ PurgeFirst
    /\ UNCHANGED <<sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc, hd, pc, attr,
                   ksize, fetch, dflags, buf, iw, oq, wopen, lease, paused, evicted, fenced, rereg,
                   tier2, mvars, avars, mp, budget, tvars, lk, rel, mark>>

\* Else the owner refuses it, and the daemon reads the size again and sends the next.
CommitRefused(n) ==
    /\ cm[n].on /\ ~cm[n].landed /\ Serving(n) /\ ~Compares(n)
    /\ cm' = [cm EXCEPT ![n] = NoCommit]
    /\ rel' = IF lk = n /\ rel.due = "sent" THEN [rel EXCEPT !.due = "owed"] ELSE rel
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, budget, hist, tvars, lk, mark>>

\* The daemon takes its answer: the node has nothing more to commit of the writes it was sent
\* with. One acknowledged since waits for the next commit.
CommitAnswer(n) ==
    /\ cm[n].on /\ cm[n].landed /\ Serving(n)
    /\ cm' = [cm EXCEPT ![n] = NoCommit]
    /\ rel' = IF lk = n /\ rel.due = "sent" THEN [rel EXCEPT !.due = "no"] ELSE rel
    /\ buf' = [buf EXCEPT ![n] = [r \in Regions |->
                  IF ~AnswerClearsSent \/ @[r] = cm[n].sn[r] THEN 0 ELSE @[r]]]
    /\ mark' = [mark EXCEPT ![n] = ~cm[n].mt \/ \E r \in Regions : buf'[n][r] # 0]
    /\ dr' = [dr EXCEPT ![n].cl = IF mark'[n] THEN @ ELSE 0]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, budget, hist, cut, drain,
                   stale, hdrop, tf, lk>>

\* No answer comes, or a refusal: it landed or not, as the daemon that sent it died and a
\* successor adopted its mount, or the owner refused it. The node commits the writes again, or
\* ends its claim on them and tells every handle of the file of the loss, as a release does. A
\* successor whose predecessor died with writes past the size it had committed tells the loss
\* too, but still owes the mtime of what storage holds of them (owes), and owes it again if it
\* dies before every handle was told, with nothing written since. The claim ends for the writes a
\* drain's flush stored past the size too.
CommitLost(n, drop, owes) ==
    /\ SplitCommit /\ budget.l > 0 /\ Serving(n) /\ (cm[n].on \/ mark[n] \/ (owes /\ Open(n)))
    /\ budget' = [budget EXCEPT !.l = @ - 1]
    /\ cm' = [cm EXCEPT ![n] = NoCommit]
    /\ rel' = IF lk = n /\ rel.due = "sent" THEN [rel EXCEPT !.due = "owed"] ELSE rel
    /\ IF drop
       THEN LET gone == Gone(n)
            IN /\ buf' = [buf EXCEPT ![n] = [r \in Regions |-> 0]]
               /\ mark' = [mark EXCEPT ![n] = owes]
               /\ dr' = [dr EXCEPT ![n].cl = 0]
               /\ hist' = [hist EXCEPT !.failed = @ \cup gone, !.bufd[n] = {},
                                       !.closed[n] = [r \in Regions |-> IF @[r] \in gone THEN 0 ELSE @[r]]]
       ELSE UNCHANGED <<buf, hist, mark, dr>>
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, attr, kvars, dflags, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, cut, drain, stale, hdrop, tf, lk>>

\* A READ that reaches the holder's daemon with no attribute request before it: a direct
\* handle's, or a COPY_FILE_RANGE from the file through any handle. The daemon reads storage
\* up to the size it fetched since the grant, else (not GrantRefetches) the size it last gave
\* its kernel, held before the grant.
ReadUnderLock(n, r) ==
    /\ lk = n /\ Open(n) /\ Serving(n)
    /\ Check(n, r, IF GrantRefetches \/ buf[n][r] # 0 THEN DV(n, r)
                   ELSE IF r < ksize[n] THEN store[r] ELSE 0)
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused,
                   evicted, fenced, rereg, tier2, mvars, avars, mp, budget, tvars, lk, rel, cm, mark>>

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
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg,
                   hc, hd, pc, ksize, kmt, kpo, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, hist, tvars, lk, rel, cm, mark>>

\* (not GrantTruncFetches) the holder's truncate to s, the size its daemon judges by, is taken
\* for a no-op and returns, while storage holds more: the previous holder's extension.
TruncateSkipped(n, s) ==
    /\ ~GrantTruncFetches /\ lk = n /\ Serving(n) /\ budget.t > 0
    /\ s < size /\ s = ksize[n]
    /\ budget' = [budget EXCEPT !.t = @ - 1]
    /\ hist' = [hist EXCEPT !.staleLock = TRUE]
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg,
                   amsg, hc, hd, pc, attr, kvars, dflags, buf, iw, oq, wopen, lease, paused,
                   evicted, fenced, rereg, tier2, mvars, avars, mp, tvars, lk, rel, cm, mark>>

LockStep ==
    \/ \E n \in Nodes : \/ Grant(n) \/ Unlock(n) \/ Settle(n)
                        \/ ReleaseStart(n) \/ PeerLock(n) \/ PeerUnlock(n) \/ ReleaseEnd(n)
                        \/ CommitSend(n, size, TRUE) \/ CommitLand(n) \/ CommitRefused(n) \/ CommitAnswer(n)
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
    /\ UNCHANGED <<store, size, sizeq, members, writers, mode, pend, epoch, grace, rmsg, amsg, hc,
                   hd, pc, attr, ksize, kmt, fetch, dflags, buf, iw, oq, wopen, lease, paused, evicted,
                   fenced, rereg, tier2, mvars, avars, mp, hist, cut, dr, stale, hdrop, tf,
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
               \/ dr[n].st # "flush" /\ \E r \in Regions : buf[n][r] # 0 /\ buf'[n][r] = 0
               \/ size' # size /\ \E w \in hist'.acked \ hist.acked : w.n = n
        at == [c |-> l.cc, s |-> cm[n].to]
        fresh == [NoLate EXCEPT !.known = l.known, !.mk = l.mk, !.call = l.call,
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
                \/ \E n \in Nodes : \/ SetTimes(n)
                                    \/ AttrReply(n)
                                    \/ Pause(n) \/ LeaseEnd(n) \/ Renew(n) \/ Evict(n)
                                    \/ AttrExpire(n) \/ TimeoutAnswer(n) \/ Resend(n)
                \/ \E a \in amsg : AckRecv(a)
                \/ \E r \in Regions : CommitSize(r)
                \/ Lose
             /\ UNCHANGED <<tier2, mvars, avars, mp>>
          \/ /\ \/ \E n \in Nodes, w \in BOOLEAN : OpenNow(n, w)
                \/ Complete
                \/ /\ Split
                   /\ \/ \E n \in Nodes, w \in BOOLEAN : OpenAsk(n, w)
                      \/ \E n \in Nodes : OpenServe(n) \/ NameMode(n)
                      \/ \E a \in ans : OpenTake(a.to, a) \/ CommitTake(a.to, a)
             /\ UNCHANGED <<tier2, avars, mp>>
          \/ /\ \E n \in Nodes : AppendTake(n) \/ AppendStore(n) \/ AppendCommit(n)
             /\ UNCHANGED <<tier2, mvars, mp>>
          \/ /\ \/ \E n \in Nodes : Map(n) \/ Stat(n)
                \/ \E n \in Nodes, r \in Regions : MapRead(n, r)
             /\ UNCHANGED <<tier2, mvars, avars>>
          \/ /\ \/ \E n \in Nodes : Reregister(n)
                \/ EndGrace \/ Raise \/ RaiseDone \/ TurnOff
             /\ UNCHANGED <<avars, mp>>
       /\ UNCHANGED tvars
       /\ PurgeFirst /\ HoldsWrites
    \/ /\ \E n \in Nodes : Close(n)
       /\ UNCHANGED <<tier2, avars, mp, cut, dr, hdrop, tf>>
       /\ PurgeFirst
    \/ /\ \E n \in Nodes, msg \in rmsg : Recalled(n, msg)
       /\ UNCHANGED <<tier2, avars, mp, cut, drain, dr, stale, tf>>
       /\ FlushWaitsPurge => PurgeFirst
    \/ /\ \E n \in Nodes : Fence(n)
       /\ UNCHANGED <<tier2, mp, cut, tf>>
    \/ /\ OwnerFailover
       /\ UNCHANGED <<avars, mp, cut, dr, stale, hdrop, tf>>
    \/ \E n \in Nodes : \/ \E s \in TruncSizes : Truncate(n, s)
                        \/ TruncateShown(n)
                        \/ DrainTake(n) \/ DrainFlushed(n) \/ DrainAnswer(n) \/ DrainLate(n)
                        \/ \E r \in Regions : ReadStale(n, r) \/ WriteStale(n, r)
    \/ DrainAsk \/ Punch

\* truncate() to the size the node shows, which its uncommitted writes reach, commits them as an fsync
\* does (TruncateSetsShown). TruncateHolds asks for that size from then on: a configuration that checks
\* it replaces NotesShown, and every other leaves the size unnoted, a state fewer.
NotesShown == FALSE
NotesTruncateShown == TRUE

\* An fsync commits the mtime of the node's writes, an fdatasync only when it commits one.
Syncs ==
    /\ \E n \in Nodes : \/ Fsync(n) /\ mark' = [mark EXCEPT ![n] = FALSE]
                        \/ /\ Fdatasync(n)
                           /\ mark' = [mark EXCEPT ![n] = @ /\ ~(size' # size \/ (SyncMtime /\ dflags[n].mt))]
    /\ \/ UNCHANGED tf
       \/ NotesShown /\ \E n \in Nodes : DSize(n) = size' /\ size' > size /\ dr[n].st = "no" /\ tf' = [tf EXCEPT !.sz = size']
    /\ UNCHANGED <<tier2, mvars, avars, mp, cut, drain, dr, stale, hdrop>>
    /\ PurgeFirst

\* The mark after any other step: set by a write the node acknowledges in it, cleared by a last
\* close and a utimes.
Marked == [n \in Nodes |-> /\ SplitCommit
                           /\ \/ \E w \in hist'.acked \ hist.acked : w.n = n
                              \/ mark[n] /\ ~(iw[n] /\ ~iw'[n])]

Next == \/ /\ \/ Steps /\ mark' = Marked /\ UNCHANGED <<lk, rel, cm>>
              \/ Syncs /\ UNCHANGED <<lk, rel, cm>>
              \/ \E n \in Nodes : Restart(n)
              \/ LockStep
           /\ Later
        \/ LateStep

Spec == Init /\ [][Next]_vars

\* A configuration of Tier 1 alone goes no further once the format level brings Tier 2.
Tier1Alone == ~tier2

\* Nodes are interchangeable; configurations check up to their permutations.
NodeSymmetry == Permutations(Nodes)

-----------------------------------------------------------------------------
\* Properties.

TypeOK ==
    /\ mode \in {"none", "Ex", "RS", "WS"}
    /\ lk \in Nodes \cup {"none"}
    /\ rel \in [on : BOOLEAN, peer : BOOLEAN, due : {"no", "owed", "sent"}]
    /\ cm \in [Nodes -> [on : BOOLEAN, landed : BOOLEAN, mt : BOOLEAN, sn : [Regions -> 0 .. MaxWrites],
                         was : Nat, to : Nat]]
    /\ mark \in [Nodes -> BOOLEAN]
    /\ hc \in [Nodes -> 0 .. MaxHandles] /\ hd \in [Nodes -> 0 .. MaxHandles]
    /\ wopen \in [Nodes -> BOOLEAN] /\ \A n \in Nodes : wopen[n] => Open(n)
    /\ oq \in [Nodes -> [st : {"no", "req", "wait"}, w : BOOLEAN]]
    /\ store \in [Regions -> 0 .. MaxWrites]
    /\ fetch \in [Nodes -> [st : {"none", "ok", "stale", "local", "look", "open", "settle"}, r : Regions \cup {0},
                            fl : 0 .. MaxWrites, rd : BOOLEAN]]

\* No stale read in WriteShared mode: while two nodes have the file open and one of them
\* has written, a read() on any handle returns the bytes of every write acknowledged
\* before it, or newer ones. A read whose attribute answer a write or a LOOKUP on its own node
\* dropped is left out (the windows step 4 leaves open).
NoStaleReadWriteShared == ~hist.staleWS

\* Close-to-open: an open that starts after another node's close sees that close's data.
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
\* when the node last looked. A read whose attribute answer a write on the node, a recall's
\* or drain's drop, or a LOOKUP of a file the daemon revalidates made the kernel discard is left
\* out (cache-coherence.md, Locks).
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

\* No size grows over the zeros a purge left but by a write acknowledged since, at or past them.
NoRegrowOverPurge == \A r \in Regions : tf.pz[r] >= 0 /\ r < size =>
                        \E w \in hist.acked : w.id > tf.pz[r] /\ w.r >= r

\* No extension brings back bytes a truncate cut.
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

\* A truncate is seen once it returned: no daemon then goes by the size from before it. Until a node
\* drains, its direct reads inside the size it last read return the cut bytes, and its writes there
\* are acknowledged and then cut (ReadStale, WriteStale; of the buffered ones, HoldsWrites asks the
\* same).
TruncateSeen == ~tf.win

\* Reached: a write-shared file, every open and write of the configuration done.
NotWriteSharedAtTheEnd == ~(mode = "WS" /\ pend = <<>> /\ budget.w = 0 /\ budget.o = 0 /\ budget.z = 0)

=============================================================================
