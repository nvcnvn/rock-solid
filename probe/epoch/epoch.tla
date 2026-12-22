------------------------------- MODULE epoch -------------------------------
\* The epoch change protocol of docs/design/epochs.md, "Epoch changes and failure
\* detection": placement tables numbering each PG's intervals, requests checked
\* against their PG's interval, peering across every interval since the last
\* activated one, missing lists, versions merged on the version below them,
\* incarnation fencing of client writes, resent client writes answered from a
\* resend table, per-node-pair read leases counted on two clocks per node, and
\* Raft leader fortification on the same leases.
\*
\* Each element of Bugs removes or breaks one rule; a negative configuration
\* sets one and names the property it must violate.

EXTENDS Integers, Sequences, FiniteSets, TLC
D_(i, p_, q_) == IF TLCGet(5000 + i) = 1 THEN TRUE ELSE IF p_ = q_ THEN TRUE ELSE TLCSet(5000 + i, 1) /\ PrintT(<<"DECIDES", i>>)
ASSUME \A i_ \in 1..307 : TLCSet(5000 + i_, 0)


CONSTANTS
    Node,       \* storage nodes 1..N; node n starts with disk n
    PG,         \* placement groups
    Chunk,      \* chunks
    ChunkPG,    \* [Chunk -> PG]
    Blocks,     \* [Chunk -> Nat]: blocks per chunk
    MinLive,    \* [PG -> Nat]: the pool's min_live in interval 1
    Maint,      \* [PG -> BOOLEAN]: the pool lets a member be marked maintenance
    InitMem,    \* [PG -> Seq(Node)]: interval 1's members, primary first
    MaxSend,    \* times a client sends one write
    MaxTable,   \* tables the control plane commits
    Spare,      \* tables beyond a plan's changes: renewals and folds of activation reports
    MaxCounter, \* a chunk's counter limit within one interval (2^32 - 1 in the code)
    MaxFormat,  \* disks formatted again
    MaxRestart, \* process restarts per node
    MaxTerm,    \* Raft terms
    MaxFault,   \* clock and network faults
    Moves,      \* control-plane changes enabled with no plans, and "fold"
    Plans,      \* set of [free, m, w, f, t, k, s (, n)]: with free, any change in
                \* Moves at any time, up to n tables, otherwise the membership changes
                \* m in order; w the client writes, Seq([c, blk, whole, inc, re,
                \* after]); f the faults and flags enabled; t the time bound; k the
                \* faults; s the spare tables, Spare unless the plan says
    Clocks,     \* TRUE: two clocks per node; FALSE: lease expiry left open
    RawRates,   \* [Node -> SUBSET Nat]: CLOCK_MONOTONIC_RAW's rate, per mille of real time
    Slews,      \* [Node -> SUBSET Int]: CLOCK_BOOTTIME's slew, per mille of the raw rate
    MaxTime,    \* real time bound, in units of 10 ms
    TornLists,  \* TRUE: a crash may tear a write: Peer may find members holding part of a later version (U),
                \* and a replay may hold a torn version in doubt (TornDoubts)
    Bugs

\* Lease constants of docs/design/epochs.md "Lease time", in units of 10 ms and,
\* as clock rates are, per mille; margins and rate bounds are in parts per
\* million, as the code keeps them.
Lease == 400          \* primary_lease, 4 s
Drift == 10           \* lease_drift, 1%
RateGap == 10         \* rate_gap, 100 ms
HB == 100             \* heartbeat period, 1 s
RateWindow == 1000    \* rate_window, 10 s
PPM == 1000000
DriftPPM == Drift * 1000
MaxMargin == 500000   \* max_margin, 50%
ResumeMargin == HB * 1000 \* core.ResumeThreshold, 1 s, in clock readings
L1000 == Lease * 1000 \* a lease in clock readings (rate per mille times units)

Bug(b) == b \in Bugs
Max(S) == CHOOSE x \in S : \A y \in S : y <= x
Min(S) == CHOOSE x \in S : \A y \in S : x <= y
Newest(S) == IF S = {} THEN 0 ELSE Max(S)
Ceil(a, b) == (a + b - 1) \div b

\* A version k.n packs interval k and counter n; 0 is the absent chunk.
Ver(k, n) == k * 8 + n
IvOfV(v) == v \div 8
Cnt(v) == v % 8

\* A PG's widest membership, leaving members included: replica.go's maxMembers.
MaxMembers == 8
MaxDisk == Cardinality(Node) + MaxFormat
Disk == 1..MaxDisk
NoMiss == -1
NoRcv == [v |-> 0, k |-> 0, cut |-> 0]
NoWin == [w |-> FALSE, w1s |-> 0, w1r |-> 0, w1g |-> 0, B |-> 0,
          lg |-> FALSE, a |-> FALSE, as |-> 0, asB |-> 0, ag |-> 0, am |-> DriftPPM,
          ep |-> 0, lastg |-> 0, lr |-> 0, has |-> FALSE, rn |-> 0]
NoPr == [iv |-> 0, act |-> FALSE, srv |-> FALSE, since |-> 0, ask |-> FALSE]
Off == [on |-> FALSE, x |-> 0, rn |-> 0, ep |-> 0, s |-> 0, sB |-> 0]
NoFort == [l |-> 0, ep |-> 0]
Quorum == Cardinality(Node) \div 2 + 1
Infinity == MaxTime + 1

VARIABLES
    \* Control plane and tables
    tbl,      \* Seq([PG -> [iv, la, gu, sp]]): every committed table; sp: its pool's splits; gu: the PG's give-ups,
              \* each [k, cs, drop]: the interval it covers the PG's intervals up to, the
              \* chunks it may lose, and whether members revert them
    ivs,      \* [PG -> Seq([mem: Seq(Disk), st: [Disk -> mark], lv: SUBSET Disk, ml: Nat])]:
              \* each interval's members, leaving members and min_live
    reqIv,    \* [PG -> Nat]: the interval whose primary asked for a new one
    reports,  \* set of [p, k, s]: activation reports on heartbeats, possibly late or repeated, from a table
              \* whose pool split s times
    recd,     \* set of [p, k, s]: recovered reports on heartbeats, possibly late or repeated
    plan,     \* the planned membership changes of this behavior
    step,     \* the next planned change
    \* Nodes and disks
    ep,       \* [Node -> Nat]: the table each node holds
    dnode,    \* [Disk -> Node \cup {0}]: the node hosting a disk, 0 once its log is gone
    ddisk,    \* [Node -> Disk]: each node's disk
    dhost,    \* [Disk -> Node \cup {0}]: the node a disk ID was last on, whose address outlives a format
    fmts,     \* disks formatted again so far
    full,     \* SUBSET Disk: disks whose log has no room for a decision, even in the reserve segment lent to decisions
    stale,    \* nodes cut off from the control plane, which adopt no new table
    run,      \* [Node -> Nat]: process incarnation
    rsIv,     \* [Node -> [PG -> Nat]]: the interval a restarted primary may not peer in
    dlog,     \* [Disk -> [Chunk -> SUBSET Nat]]: versions in each disk's log
    rcv,      \* [Disk -> [Chunk -> [v, k, cut]]]: the version a disk's last recovery of a chunk was logged under, its interval, and that of the last one from another disk or leaving only its own interval's versions
    miss,     \* [Disk -> [Chunk -> Int]]: persisted missing list
    persIv,   \* [Disk -> [PG -> Nat]]: the interval whose missing list a disk persisted
    drp,      \* [Disk -> SUBSET [c, v]]: versions a store dropped at a decision its disk persisted
    rdrp,     \* [Disk -> SUBSET [c, v]]: versions a replay drops at a decision marker, mapped until a restart
    ldrp,     \* [Disk -> SUBSET [c, v]]: gated versions a store dropped of a PG that left its disk, or with
              \* IgnoreImageFlag at an image entry, until a restart
    mrecv,    \* [Disk -> SUBSET [p, k, ent, se]]: with ActivateBeforeDurable, lists not yet durable
    gat,      \* [Disk -> SUBSET [c, v]]: versions a store keeps gated, unsettled, after a restart or a lost lead
    failed,   \* [Disk -> SUBSET [c, v]]: versions of its current intervals a member refused or
              \* failed, in memory only
    ids,      \* [Disk -> SUBSET [c, v, w]]: the disk's resend table, the write each version it logged took
    wm,       \* [Disk -> SUBSET 1..Len(Writes)]: the writes at or below their session's trimmed watermark
    dbt,      \* [Disk -> [Chunk -> Nat]]: the newest version of each chunk a replay left in doubt, 0 for none,
              \* until the disk persists a decision of its PG
    lost,     \* [Disk -> SUBSET PG]: the PGs whose peering the disk answers as lost, since a replay passed a
              \* record it could not read, until it persists a decision of each
    rot,      \* [Disk -> SUBSET [c, b, v, w]]: block b of chunk c, whose record at version v on the disk
              \* holds the bytes of version w, 0 for none readable (read repair)
    fix,      \* [Disk -> SUBSET [c, b, v, w]]: answers in flight to the disk's read repair of its bad copy
              \* of block b at v, each a member's copy, w's bytes, that the asker took
    \* Primaries
    pr,       \* [Node -> [PG -> [iv, act, srv, since, ask]]]; ask: the interval ended under it
    pv,       \* [Node -> [Chunk -> Nat]]: newest version a primary ordered
    pin,      \* [Node -> SUBSET [w, hold, dup]]: client writes a primary holds unordered; dup:
              \* the version of the write pending at the primary when it arrived, 0 for none
    known,    \* [Node -> [PG -> Nat]]: newest incarnation of the session a primary has seen
    sf,       \* SUBSET Node: the nodes holding the session table that fences write 1's session
    cf,       \* SUBSET Node: the nodes that copied from a source holding that table, or from
              \* one that copied so, and order no client write until the table reaches them
    dec,      \* set of [p, k, n, r, kept, gone, ims, torn, unf, ol, fs]: peering decisions; gone: per chunk
              \* the gated versions of the primary the decision drops; ims: per chunk the
              \* members whose image is the kept version once they settled; unf: the chunks
              \* left with no source; ol: the chunks its activation listed on the primary's disk;
              \* fs: per unfound chunk the disks up in a peered past interval that the interval left
    act,      \* set of [p, k, r]: activated intervals
    \* Data path
    rm,       \* set of replicated writes in flight or delivered (kept, so duplicated)
    vers,     \* set of [c, v, w, on, blk, n, r]: every version ordered (on: merged on)
    ackd,     \* set of [c, v]: versions acknowledged to the client
    wst,      \* [1..Len(Writes) -> 0..2]: unsent, sent, acknowledged
    sends,    \* [1..Len(Writes) -> Nat]
    dmn,      \* 1 while the client daemon's first incarnation runs, 2 after its successor starts
    bad,      \* set of names: completions and keeps the properties forbid, seen when they happen
    lsrc,     \* set of [c, v]: acknowledged versions a lost record took from their last clean copy (ghost)
    pend,     \* subset of vers: versions whose client a primary's process has yet to answer
    refd,     \* subset of vers: versions a primary refused that its store keeps gated, unmapped
    ownw,     \* subset of vers: versions whose record on their primary's own disk is not durable yet
    \* Leases
    gr,       \* [Node -> [Node -> [ep, live, fg, on, tR, tB]]]: grantor side
    hl,       \* [Node -> [Node -> NoWin]]: holder side
    rw,       \* [Node -> BOOLEAN]: in the restart wait
    \* Clocks (constant when Clocks is FALSE)
    now, raw, boot, rawR, bootR, slew, runId, frz, suspAt, rstAt,
    rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs, faults,
    \* Raft
    rterm, rlead, fort, fby, xfer, xto, xt

ctlVars == <<tbl, ivs, reqIv, reports, recd, plan, step>>
nodeVars == <<ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, dlog, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv, gat, failed, ids, wm, rot, fix>>
priVars == <<pr, pv, pin, known, sf, cf, dec, act>>
dataVars == <<rm, vers, ackd, wst, sends, dmn, bad, lsrc, pend, refd, ownw>>
leaseVars == <<gr, hl, rw>>
clockVars == <<now, raw, boot, rawR, bootR, slew, runId, frz, suspAt, rstAt,
               rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs, faults>>
raftVars == <<rterm, rlead, fort, fby, xfer, xto, xt>>
vars == <<ctlVars, nodeVars, priVars, dataVars, leaseVars, clockVars, raftVars>>

-----------------------------------------------------------------------------
\* Views of tables and intervals

Writes == plan.w
\* The plan's Raft group, with a voter on every node.
Raft == "raft" \in plan.f
\* Recovery reads former disks (FormerSources) only in traces and plans that set
\* "formers": the reads at every retry take the other configurations past their
\* time budget.
Formers == "formers" \in plan.f

Range(s) == {s[j] : j \in 1..Len(s)}
Mem(p, i) == Range(ivs[p][i].mem)
St(p, i, d) == ivs[p][i].st[d]
UpIn(p, i) == {d \in Mem(p, i) : (D_(116,
                                 St(p, i, d) = "up"
                                 ,
                                 TRUE              
                                 ) /\ (
                                 St(p, i, d) = "up"
                                 ))
                                                   }
LiveCnt(p, i) == Cardinality({d \in Mem(p, i) : (D_(121,
                                                St(p, i, d) # "down"
                                                ,
                                                TRUE                
                                                ) /\ (
                                                St(p, i, d) # "down"
                                                ))
                                                                    })
UpSeq(p, i) == SelectSeq(ivs[p][i].mem, LAMBDA d : St(p, i, d) = "up")
PrimDisk(p, i) ==
    LET m == ivs[p][i].mem
        J == {j \in 1..Len(m) : (D_(127,
                                St(p, i, m[j]) = "up"
                                ,
                                TRUE                 
                                ) /\ (
                                St(p, i, m[j]) = "up"
                                ))
                                                     }
    IN IF J = {} THEN 0 ELSE m[Min(J)]
PrimNode(p, i) == IF PrimDisk(p, i) = 0 THEN 0 ELSE dnode[PrimDisk(p, i)]
IvAt(n, p) == tbl[ep[n]][p].iv
LaAt(n, p) == tbl[ep[n]][p].la
GuMax(G) == IF G = {} THEN 0 ELSE Max({g.k : g \in G})
GuAt(n, p) == GuMax(tbl[ep[n]][p].gu)
Cur(p) == tbl[Len(tbl)][p].iv
GU(p) == GuMax(tbl[Len(tbl)][p].gu)
MinLiveOf(p, i) == ivs[p][i].ml
ChunksOf(p) == {c \in Chunk : (D_(149,
                              ChunkPG[c] = p
                              ,
                              TRUE          
                              ) /\ (
                              ChunkPG[c] = p
                              ))
                                            }
Running(n) == frz[n] = "run"
\* Every interval in (from, to] had n as its primary.
KeptPrimary(n, p, from, to) == \A i \in from + 1..to : PrimNode(p, i) = n

Leads(n, p) ==
    /\ pr[n][p].iv # 0
    /\ pr[n][p].iv = IvAt(n, p)
    /\ PrimNode(p, IvAt(n, p)) = n

-----------------------------------------------------------------------------
\* Lease time

RateRaw(n) == IF frz[n] = "run" THEN rawR[n] ELSE 0
RateBoot(n) == IF frz[n] \in {"run", "susp"} THEN bootR[n] ELSE 0
\* The first time at which a clock running at rate rt gains need more.
Until(need, rt) == IF need <= 0 THEN now ELSE IF rt = 0 THEN Infinity ELSE now + Ceil(need, rt)

\* The holder ends a lease when either clock shows the lease less its margin,
\* and less the longest suspend that may end with no Resumed.
HolderEnd(h, g) ==
    LET x == hl[h][g]
        left == (Lease * (PPM - x.am)) \div 1000 - IF Bug("NoResumeMargin") THEN 0 ELSE ResumeMargin
        tr == Until(left - (raw[h] - x.as), RateRaw(h))
        tb == Until(left - (boot[h] - x.asB), RateBoot(h))
    IN IF Bug("HolderSlowerClock") THEN Max({tr, tb}) ELSE Min({tr, tb})

\* The grantor keeps a grant until both clocks show the whole lease.
GrantEnd(g, h) ==
    LET y == gr[g][h]
        tr == Until(L1000 - (raw[g] - y.tR), RateRaw(g))
        tb == Until(L1000 - (boot[g] - y.tB), RateBoot(g))
    IN IF Bug("GrantorFasterClock") THEN Min({tr, tb}) ELSE Max({tr, tb})

LeaseOK(h, g) ==
    IF Clocks THEN hl[h][g].a /\ HolderEnd(h, g) > now
    ELSE hl[h][g].has

GrantLive(g, h) ==
    IF Clocks THEN gr[g][h].on /\ GrantEnd(g, h) > now
    ELSE gr[g][h].live

\* A grant the grantor still knows of: a restart forgets them.
GrantKnown(g, h) == GrantLive(g, h) /\ ~gr[g][h].fg

\* Whether the holder needs the grantor's lease: it leads a PG the grantor is
\* a live member of, or, in a plan that checks the Raft group alone, every
\* member asks every other, leader or not, as a loop asks every loop hosting a
\* member of its replicas' groups.
Needs(h, g) ==
    /\ h # g
    /\ IF Raft THEN TRUE
       ELSE \E p \in PG : Leads(h, p) /\ g \in {dnode[d] : d \in UpIn(p, IvAt(h, p))}

-----------------------------------------------------------------------------
\* Properties' views

\* A primary serves a PG's reads: it activated, or an interval that kept it
\* as primary followed one it activated; the interval has at least min_live
\* live members, since peering skips one with fewer; and it holds a lease from
\* each other live member, having handled every peer message that waited for it.
Reading(n, p) ==
    /\ Leads(n, p)
    /\ pr[n][p].srv
    /\ LiveCnt(p, IvAt(n, p)) >= MinLiveOf(p, IvAt(n, p)) \/ Bug("ReadBelowMinLive")
    /\ Running(n)
    /\ arrived[n] = {} \/ Bug("ReadsBeforePeerMessages")
    /\ \A d \in UpIn(p, IvAt(n, p)) :
         /\ dnode[d] # 0
         /\ dnode[d] = n \/ LeaseOK(n, dnode[d])

\* The Raft leader serves lease reads while a quorum of the voters that
\* fortified it, itself included, give unexpired leases in the same support
\* epoch, and it has not handed leadership over.
RaftReads(n) ==
    /\ Raft
    /\ rlead[n]
    /\ Running(n)
    /\ ~xfer[n] \/ Bug("TransferKeepsLease")
    /\ Cardinality({n} \cup {v \in Node \ {n} :
                     (D_(181,
                     fby[n][v] >= 0 /\ LeaseOK(n, v) /\ hl[n][v].ep = fby[n][v]
                     ,
                     TRUE           /\ LeaseOK(n, v) /\ hl[n][v].ep = fby[n][v]
                     ) /\ D_(182,
                     fby[n][v] >= 0 /\ LeaseOK(n, v) /\ hl[n][v].ep = fby[n][v]
                     ,
                     fby[n][v] >= 0 /\ TRUE          /\ hl[n][v].ep = fby[n][v]
                     ) /\ D_(183,
                     fby[n][v] >= 0 /\ LeaseOK(n, v) /\ hl[n][v].ep = fby[n][v]
                     ,
                     fby[n][v] >= 0 /\ LeaseOK(n, v) /\ TRUE                   
                     ) /\ (
                     fby[n][v] >= 0 /\ LeaseOK(n, v) /\ hl[n][v].ep = fby[n][v]
                     ))
                                                                               }) >= Quorum

ActDecs == {x \in dec : (D_(185,
                        [p |-> x.p, k |-> x.k, r |-> x.r] \in act
                        ,
                        TRUE                                     
                        ) /\ (
                        [p |-> x.p, k |-> x.k, r |-> x.r] \in act
                        ))
                                                                 }
\* A give-up loses what the intervals it covers held of the chunks it records,
\* so the properties hold such a chunk's acknowledged version, and one an
\* activated interval kept, only above them; AllAckedV and EverCommitAt count
\* the rest too, as what a read may return. The one loss the design accepts
\* beside a give-up is a version a peering found in doubt on every member up
\* in its interval and whole on none, as rot or a crash on each copy of its
\* last record leaves it: the properties count it as given up.
GivenUp(c, i) == \E g \in tbl[Len(tbl)][ChunkPG[c]].gu : c \in g.cs /\ g.k >= i
LostOnEveryCopy(c, v) == \E x \in dec : x.p = ChunkPG[c] /\ v \in x.dl[c]
AllAckedV(c) == {y.v : y \in {z \in ackd : (D_(200,
                                           z.c = c
                                           ,
                                           TRUE   
                                           ) /\ (
                                           z.c = c
                                           ))
                                                  }}
AckedV(c) == {v \in AllAckedV(c) : (D_(202,
                                   ~GivenUp(c, IvOfV(v)) /\ ~LostOnEveryCopy(c, v)
                                   ,
                                   TRUE                  /\ ~LostOnEveryCopy(c, v)
                                   ) /\ D_(203,
                                   ~GivenUp(c, IvOfV(v)) /\ ~LostOnEveryCopy(c, v)
                                   ,
                                   ~GivenUp(c, IvOfV(v)) /\ TRUE                  
                                   ) /\ (
                                   ~GivenUp(c, IvOfV(v)) /\ ~LostOnEveryCopy(c, v)
                                   ))
                                                                                  }

RECURSIVE Chain(_, _)
\* The versions a version's bytes rest on, following each merge to its base.
Chain(c, v) ==
    IF v = 0 THEN {}
    ELSE LET R == {r \in vers : (D_(204,
                                r.c = c /\ r.v = v
                                ,
                                TRUE    /\ r.v = v
                                ) /\ D_(205,
                                r.c = c /\ r.v = v
                                ,
                                r.c = c /\ TRUE   
                                ) /\ (
                                r.c = c /\ r.v = v
                                ))
                                                  }
         IN IF R = {} THEN {v} ELSE {v} \cup Chain(c, (CHOOSE r \in R : TRUE).on)

BlkOf(c, v) == (CHOOSE r \in vers : r.c = c /\ r.v = v).blk
WOf(c, v) == (CHOOSE r \in vers : r.c = c /\ r.v = v).w
\* Per block, the newest version that wrote it.
Content(c, S) == [b \in 1..Blocks[c] |-> Newest({v \in S : (D_(207,
                                                           BlkOf(c, v) = b
                                                           ,
                                                           TRUE           
                                                           ) /\ (
                                                           BlkOf(c, v) = b
                                                           ))
                                                                          })]

\* Versions committed: acknowledged in their interval, or kept by an activated
\* interval's peering.
EverCommitAt(c) ==
    {[v |-> u, at |-> IvOfV(u)] : u \in AllAckedV(c)}
    \cup {[v |-> x.kept[c], at |-> x.k] : x \in {y \in ActDecs : (D_(208,
                                                                 y.p = ChunkPG[c] /\ y.kept[c] # 0
                                                                 ,
                                                                 TRUE             /\ y.kept[c] # 0
                                                                 ) /\ D_(209,
                                                                 y.p = ChunkPG[c] /\ y.kept[c] # 0
                                                                 ,
                                                                 y.p = ChunkPG[c] /\ TRUE         
                                                                 ) /\ (
                                                                 y.p = ChunkPG[c] /\ y.kept[c] # 0
                                                                 ))
                                                                                                  }}
CommitAt(c) == {u \in EverCommitAt(c) : (D_(211,
                                        ~GivenUp(c, u.at) /\ ~LostOnEveryCopy(c, u.v)
                                        ,
                                        TRUE              /\ ~LostOnEveryCopy(c, u.v)
                                        ) /\ D_(212,
                                        ~GivenUp(c, u.at) /\ ~LostOnEveryCopy(c, u.v)
                                        ,
                                        ~GivenUp(c, u.at) /\ TRUE                    
                                        ) /\ (
                                        ~GivenUp(c, u.at) /\ ~LostOnEveryCopy(c, u.v)
                                        ))
                                                                                     }

-----------------------------------------------------------------------------
\* Initial state

\* A plan's raw rates: with "exact" every clock runs at real time, with
\* "fast" node 3 alone runs at the fastest rate of RawRates.
PlanRates(n) ==
    IF "exact" \in plan.f THEN {1000}
    ELSE IF "fast" \in plan.f THEN IF n = 3 THEN {Max(RawRates[3])} ELSE {1000}
    ELSE RawRates[n]

\* With lease expiry left open, interval 1's primaries start with their grants.
InitGrant(g, h) ==
    ~Clocks /\ g # h /\ \E p \in PG : InitMem[p][1] = h /\ \E j \in 1..Len(InitMem[p]) : InitMem[p][j] = g

InitIv(p) ==[mem |-> InitMem[p], st |-> [d \in Disk |-> IF d \in Node THEN "up" ELSE "down"], lv |-> {},
             ml |-> MinLive[p]]

Init ==
    /\ tbl = <<[p \in PG |-> [iv |-> 1, la |-> 1, gu |-> {}, sp |-> 0]]>>
    /\ ivs = [p \in PG |-> <<InitIv(p)>>]
    /\ reqIv = [p \in PG |-> 0]
    /\ plan \in Plans
    /\ step = 1
    /\ reports = {}
    /\ recd = {}
    /\ ep = [n \in Node |-> 1]
    /\ dnode = [d \in Disk |-> IF d \in Node THEN d ELSE 0]
    /\ ddisk = [n \in Node |-> n]
    /\ dhost = [d \in Disk |-> IF d \in Node THEN d ELSE 0]
    /\ fmts = 0
    /\ full = {}
    /\ stale = IF "stale2" \in plan.f THEN {2} ELSE {}
    /\ run = [n \in Node |-> 1]
    /\ rsIv = [n \in Node |-> [p \in PG |-> 0]]
    /\ dlog = [d \in Disk |-> [c \in Chunk |-> {}]]
    /\ rcv = [d \in Disk |-> [c \in Chunk |-> NoRcv]]
    /\ miss = [d \in Disk |-> [c \in Chunk |-> NoMiss]]
    /\ persIv = [d \in Disk |-> [p \in PG |-> IF d \in Node THEN 1 ELSE 0]]
    /\ drp = [d \in Disk |-> {}]
    /\ rdrp = [d \in Disk |-> {}]
    /\ ldrp = [d \in Disk |-> {}]
    /\ mrecv = [d \in Disk |-> {}]
    /\ gat = [d \in Disk |-> {}]
    /\ failed = [d \in Disk |-> {}]
    /\ ids = [d \in Disk |-> {}]
    /\ dbt = [d \in Disk |-> [c \in Chunk |-> 0]]
    /\ lost = [d \in Disk |-> {}]
    /\ wm = [d \in Disk |-> {}]
    /\ rot = [d \in Disk |-> {}]
    /\ fix = [d \in Disk |-> {}]
    /\ pr = [n \in Node |-> [p \in PG |->
              IF InitMem[p][1] = n THEN [NoPr EXCEPT !.iv = 1, !.act = TRUE, !.srv = TRUE, !.since = 1]
              ELSE NoPr]]
    /\ pv = [n \in Node |-> [c \in Chunk |-> 0]]
    /\ pin = [n \in Node |-> {}]
    /\ known = [n \in Node |-> [p \in PG |-> 0]]
    /\ sf = {}
    /\ cf = {}
    /\ dec = {[p |-> p, k |-> 1, n |-> InitMem[p][1], r |-> 1, kept |-> [c \in Chunk |-> 0],
                gone |-> [c \in ChunksOf(p) |-> {}], ims |-> [c \in ChunksOf(p) |-> {}], unf |-> {}, ol |-> {},
                dl |-> [c \in Chunk |-> {}], fs |-> [c \in Chunk |-> {}]] : p \in PG}
    /\ act = {[p |-> p, k |-> 1, r |-> 1] : p \in PG}
    /\ rm = {}
    /\ vers = {}
    /\ ackd = {}
    /\ wst = [i \in 1..Len(Writes) |-> 0]
    /\ sends = [i \in 1..Len(Writes) |-> 0]
    /\ dmn = 1
    /\ bad = {}
    /\ lsrc = {}
    /\ pend = {}
    /\ refd = {}
    /\ ownw = {}
    /\ gr = [g \in Node |-> [h \in Node |->
              [ep |-> 1, live |-> InitGrant(g, h), fg |-> FALSE, on |-> FALSE, tR |-> 0, tB |-> 0]]]
    /\ hl = [h \in Node |-> [g \in Node |-> [NoWin EXCEPT !.has = InitGrant(g, h), !.ep = 1]]]
    /\ rw = [n \in Node |-> FALSE]
    /\ now = 0
    /\ raw = [n \in Node |-> 0]
    /\ boot = [n \in Node |-> 0]
    /\ rawR \in [Node -> UNION {RawRates[n] : n \in Node} \cup {1000}]
    /\ \A n \in Node : rawR[n] \in PlanRates(n)
    /\ slew \in [Node -> UNION {Slews[n] : n \in Node} \cup {0}]
    /\ \A n \in Node : slew[n] \in IF "exact" \in plan.f \/ "fast" \in plan.f THEN {0} ELSE Slews[n]
    /\ bootR = [n \in Node |-> (rawR[n] * (1000 + slew[n])) \div 1000]
    /\ runId = [n \in Node |-> 1]
    /\ frz = [n \in Node |-> "run"]
    /\ suspAt = [n \in Node |-> 0]
    /\ rstAt = [n \in Node |-> [r |-> 0, b |-> 0]]
    /\ rq = [h \in Node |-> [g \in Node |-> Off]]
    /\ gm = [g \in Node |-> [h \in Node |-> Off]]
    /\ hbm = [g \in Node |-> [h \in Node |-> Off]]
    /\ lastAsk = [h \in Node |-> [g \in Node |-> -1]]
    /\ lastHb = [g \in Node |-> [h \in Node |-> -1]]
    /\ net = [h \in Node |-> [g \in Node |-> "ok"]]
    /\ arrived = [n \in Node |-> {}]
    /\ dirty = [h \in Node |-> [g \in Node |-> FALSE]]
    /\ hs = [h \in Node |-> [g \in Node |-> -1]]
    /\ faults = 0
    /\ rterm = [n \in Node |-> IF Raft THEN 1 ELSE 0]
    /\ rlead = [n \in Node |-> Raft /\ n = 1]
    /\ fort = [n \in Node |-> NoFort]
    /\ fby = [n \in Node |-> [v \in Node |-> -1]]
    /\ xfer = [n \in Node |-> FALSE]
    /\ xto = 0
    /\ xt = 0

-----------------------------------------------------------------------------
\* Control plane: each change commits one table.

Commit(t) == /\ Len(tbl) < IF plan.free THEN plan.n ELSE MaxTable
             /\ tbl' = Append(tbl, t)

\* A new interval of each PG in ps, with members from f[p].
NewIntervals(ps, f) ==
    /\ Commit([p \in PG |-> IF p \in ps THEN [tbl[Len(tbl)][p] EXCEPT !.iv = Cur(p) + 1]
                            ELSE tbl[Len(tbl)][p]])
    /\ ivs' = [p \in PG |-> IF p \in ps THEN Append(ivs[p], f[p]) ELSE ivs[p]]

\* A disk whose log is full is not marked up: its heartbeat says so.
Allowed(p, d, from, to) ==
    \/ from = "up" /\ to = "down"
    \/ from = "down" /\ to = "up" /\ dnode[d] # 0 /\ d \notin full
    \/ from = "up" /\ to = "maint" /\ Maint[p]
    \/ from = "maint" /\ to = "up" /\ dnode[d] # 0 /\ d \notin full
    \/ from = "maint" /\ to = "down"

\* A change of the pool's min_live starts a new interval of the PG.
SetMinLive(p, to) ==
    /\ NewIntervals({p}, [q \in PG |-> [ivs[p][Cur(p)] EXCEPT !.ml = to]])
    /\ UNCHANGED <<reqIv, reports, recd>>

\* Marking a disk down, up or in maintenance starts a new interval of every PG
\* it belongs to; a maintenance mark ends at its deadline as down when the disk
\* does not heartbeat. With ExpiryKeepsInterval that end keeps the interval.
MarkDisk(d, to) ==
    /\ LET ps == {p \in PG : (D_(263,
                             d \in Mem(p, Cur(p)) /\ Allowed(p, d, St(p, Cur(p), d), to)
                             ,
                             TRUE                 /\ Allowed(p, d, St(p, Cur(p), d), to)
                             ) /\ D_(264,
                             d \in Mem(p, Cur(p)) /\ Allowed(p, d, St(p, Cur(p), d), to)
                             ,
                             d \in Mem(p, Cur(p)) /\ TRUE                               
                             ) /\ (
                             d \in Mem(p, Cur(p)) /\ Allowed(p, d, St(p, Cur(p), d), to)
                             ))
                                                                                        }
           y == [p \in PG |-> [ivs[p][Cur(p)] EXCEPT !.st[d] = to]]
       IN /\ ps # {}
          /\ IF Bug("ExpiryKeepsInterval") /\ to = "down" /\ \E p \in ps : St(p, Cur(p), d) = "maint"
             THEN /\ Commit(tbl[Len(tbl)])
                  /\ ivs' = [p \in PG |-> IF p \in ps THEN [ivs[p] EXCEPT ![Cur(p)] = y[p]] ELSE ivs[p]]
             ELSE NewIntervals(ps, y)
    /\ UNCHANGED <<reqIv, reports, recd>>

\* A refill replaces a member with another disk in one table only once the
\* disk is gone. A member down, up or in maintenance may hold the last copy of
\* a version, so its refill or move is an Add, which keeps it as a leaving
\* member until a recovered report removes it, however long it is down, or its
\* disk is gone. With RefillSoleHolder a refill deletes a member merely down;
\* with ReplaceUp a member up or in maintenance goes in the table that adds its
\* replacement.
Replace(p, old, new) ==
    /\ old \in Mem(p, Cur(p))
    /\ old \notin ivs[p][Cur(p)].lv
    /\ \/ dnode[old] = 0
       \/ St(p, Cur(p), old) = "down" /\ Bug("RefillSoleHolder")
       \/ St(p, Cur(p), old) # "down" /\ Bug("ReplaceUp")
    /\ new \notin Mem(p, Cur(p))
    /\ dnode[new] # 0
    /\ LET m == ivs[p][Cur(p)].mem
           j == CHOOSE j \in 1..Len(m) : m[j] = old
       IN NewIntervals({p}, [q \in PG |->
            [ivs[p][Cur(p)] EXCEPT !.mem = [m EXCEPT ![j] = new], !.st[new] = "up"]])
    /\ UNCHANGED <<reqIv, reports, recd>>

Without(m, S) == SelectSeq(m, LAMBDA d : d \notin S)

\* A move adds the new member and marks the old one leaving, so the PG is one
\* member wider until Remove. The refill of a member merely down is the same
\* change, and takes the old member behind the others, so that it does not lead
\* on its return while one of them is up. Either parks any member not leaving,
\* at any time, beside other leaving members, up to MaxMembers: the code moves
\* an up member only once the PG recovered, or off a disk at its log reserve,
\* whose member takes no copy so that the PG never recovers. With SwapFull a
\* move of an up member deletes it in the table that adds its replacement.
Add(p, old, new) ==
    LET x == ivs[p][Cur(p)]
        down == St(p, Cur(p), old) = "down"
        swap == ~down /\ Bug("SwapFull")
    IN /\ old \in Mem(p, Cur(p)) \ x.lv
       /\ new \notin Mem(p, Cur(p))
       /\ dnode[new] # 0
       /\ Len(x.mem) < MaxMembers
       /\ NewIntervals({p}, [q \in PG |->
            [x EXCEPT !.mem = IF down THEN Without(@, {old}) \o <<new, old>>
                              ELSE IF swap THEN Without(@, {old}) \o <<new>>
                              ELSE Append(@, new),
                      !.st[new] = "up", !.lv = IF swap THEN @ ELSE @ \cup {old}]])
       /\ UNCHANGED <<reqIv, reports, recd>>

\* A PG's number in a table whose pool split s times. A split doubles the pool's
\* pg_count, and PG q's halves are 2q and 2q + 1. Where a plan splits, both PGs
\* are of one pool: PGs 1 and 2 are numbers 0 and 1 before the split and, after
\* it, the halves holding their chunks, 2 * 0 + 1 and 2 * 1 + 0. The other
\* halves hold no chunk, so the model leaves them out.
Num(s, p) == p - 1 + s
Sp(p) == tbl[Len(tbl)][p].sp

\* A report names its PG by number in the reporter's table. The leader drops
\* one from a table older than its pool's last split; with ReportAcrossSplit it
\* takes it for the PG that number names now.
Rep(n, p, k) == [p |-> p, k |-> k, s |-> tbl[ep[n]][p].sp]
For(r, p) == Num(r.s, r.p) = Num(Sp(p), p) /\ (r.s = Sp(p) \/ Bug("ReportAcrossSplit"))

\* A recovered report for the PG's current interval; a late one, for an earlier
\* interval, does nothing, nor does one of an interval a member asked to end: a
\* restart since the report may have dropped a record that rotted, which the next
\* interval's peering finds while the leaving member is still a source.
\* RemovePastAsk takes it.
Reported(p) == /\ \E r \in recd : For(r, p) /\ (r.k = Cur(p) \/ Bug("AcceptOldReport"))
               /\ reqIv[p] # Cur(p) \/ Bug("RemovePastAsk")

\* The leader removes the leaving members on a recovered report.
Remove(p) ==
    LET x == ivs[p][Cur(p)]
    IN /\ x.lv # {}
       /\ Reported(p) \/ Bug("RemoveBeforeRecovered")
       /\ NewIntervals({p}, [q \in PG |-> [x EXCEPT !.mem = Without(@, x.lv), !.lv = {}]])
       /\ UNCHANGED <<reqIv, reports, recd>>

\* A leaving member whose disk left the pool goes with no report, the others
\* staying: with DropAllLeaving, every leaving member goes with it.
Drop(p) ==
    LET x == ivs[p][Cur(p)]
        out == {d \in x.lv : (D_(272,
                             dnode[d] = 0
                             ,
                             TRUE        
                             ) /\ (
                             dnode[d] = 0
                             ))
                                         }
        R == IF Bug("DropAllLeaving") THEN x.lv ELSE out
    IN /\ out # {}
       /\ NewIntervals({p}, [q \in PG |-> [x EXCEPT !.mem = Without(@, R), !.lv = @ \ R]])
       /\ UNCHANGED <<reqIv, reports, recd>>

\* A leaving member l that is up takes the place of a missing member, one marked
\* down or whose disk is gone, and is an ordinary member from then on. A member
\* whose disk is gone goes; one merely down may hold the last copy of a version,
\* so it stays as a leaving member, or with RefillSoleHolder goes too. With
\* StayKeepsInterval the table keeps the interval.
Stay(p, l, out) ==
    LET x == ivs[p][Cur(p)]
        y == IF dnode[out] = 0 \/ Bug("RefillSoleHolder")
             THEN [x EXCEPT !.mem = Without(@, {out}), !.lv = @ \ {l}]
             ELSE [x EXCEPT !.mem = Without(@, {out}) \o <<out>>, !.lv = (@ \ {l}) \cup {out}]
    IN /\ l \in x.lv
       /\ out \in Mem(p, Cur(p)) \ x.lv
       /\ St(p, Cur(p), out) = "down" \/ dnode[out] = 0
       /\ St(p, Cur(p), l) = "up"
       /\ IF Bug("StayKeepsInterval")
          THEN /\ Commit(tbl[Len(tbl)])
               /\ ivs' = [ivs EXCEPT ![p][Cur(p)] = y]
          ELSE NewIntervals({p}, [q \in PG |-> y])
       /\ UNCHANGED <<reqIv, reports, recd>>

\* One table can make several of a PG's changes at once, in one interval: marks
\* of its members, and those of Replace, Add, Remove, Drop and Stay. A leaving
\* disk that returns and takes a missing member's place, or two members refilled
\* together, are one interval, where those actions make two. Each rule of theirs
\* holds of the table as a whole: a member goes only with its disk gone, or
\* leaving on a recovered report; one that stops leaving is up. An up member
\* newly leaves only as a move, beside a member the table adds, or as a narrow,
\* while none was leaving; a member always stays that is not leaving. With
\* ParkUnpaired neither holds, so a table can park every member.
Refill(p, mem, marks, lv) ==
    LET x == ivs[p][Cur(p)]
        was == Mem(p, Cur(p))
        to(d) == marks[CHOOSE j \in 1..Len(mem) : mem[j] = d]
        y == [x EXCEPT !.mem = mem, !.st = [d \in Disk |-> IF d \in Range(mem) THEN to(d) ELSE @[d]], !.lv = lv]
    IN /\ Len(mem) <= MaxMembers
       /\ lv \subseteq Range(mem)
       /\ \/ /\ x.lv = {} \/ Cardinality({d \in lv \ x.lv : (D_(284,
                                                            to(d) # "down"
                                                            ,
                                                            TRUE          
                                                            ) /\ (
                                                            to(d) # "down"
                                                            ))
                                                                          }) <= Cardinality(Range(mem) \ was)
             /\ Range(mem) \ lv # {}
          \/ Bug("ParkUnpaired")
       /\ \A d \in was \ Range(mem) : dnode[d] = 0 \/ (d \in x.lv /\ Reported(p))
       /\ \A d \in Range(mem) \ was : dnode[d] # 0 /\ to(d) = "up" /\ d \notin lv
       /\ \A d \in Range(mem) \cap was : to(d) = St(p, Cur(p), d) \/ Allowed(p, d, St(p, Cur(p), d), to(d))
       /\ \A d \in (x.lv \cap Range(mem)) \ lv : to(d) = "up"
       /\ NewIntervals({p}, [q \in PG |-> y])
       /\ UNCHANGED <<reqIv, reports, recd>>

\* Moving the primary: the first two members swap.
Rotate(p) ==
    /\ LET m == ivs[p][Cur(p)].mem
       IN /\ Len(m) >= 2
          /\ NewIntervals({p}, [q \in PG |->
               [ivs[p][Cur(p)] EXCEPT !.mem = <<m[2], m[1]>> \o SubSeq(m, 3, Len(m))]])
    /\ UNCHANGED <<reqIv, reports, recd>>

\* A primary that restarted, or whose chunk counter ran out, gets a new interval.
Renew(p) ==
    /\ reqIv[p] = Cur(p)
    /\ NewIntervals({p}, [q \in PG |-> ivs[p][Cur(p)]])
    /\ reqIv' = [reqIv EXCEPT ![p] = 0]
    /\ UNCHANGED <<reports, recd>>

\* The leader folds an activation report, possibly late, into a table that
\* starts no interval.
Fold(p, k) ==
    /\ "fold" \in Moves
    /\ k <= Cur(p)
    /\ k > tbl[Len(tbl)][p].la
    /\ \E r \in reports : For(r, p) /\ r.k = k
    /\ Commit([tbl[Len(tbl)] EXCEPT ![p].la = Max({k, tbl[Len(tbl)][p].la})])
    /\ UNCHANGED <<ivs, reqIv, reports, recd>>

\* An operator's edit orders a PG's members anew, and the table that holds it
\* carries at most one mark a disk reached since the last one, changing as
\* MarkDisk's does: one interval, where Rotate and MarkDisk make two. A move's
\* members stay as they are. With EditKeepsInterval the table keeps the interval.
Edit(p, mem, marks) ==
    LET x == ivs[p][Cur(p)]
        to(d) == marks[CHOOSE j \in 1..Len(mem) : mem[j] = d]
        y == [x EXCEPT !.mem = mem, !.st = [d \in Disk |-> IF d \in Range(mem) THEN to(d) ELSE @[d]]]
    IN /\ x.lv = {}
       /\ Len(mem) = Len(x.mem)
       /\ Range(mem) = Range(x.mem)
       /\ \A d \in Range(mem) : to(d) = St(p, Cur(p), d) \/ Allowed(p, d, St(p, Cur(p), d), to(d))
       /\ Cardinality({d \in Range(mem) : (D_(6,
                                          to(d) # St(p, Cur(p), d)
                                          ,
                                          TRUE                    
                                          ) /\ (
                                          to(d) # St(p, Cur(p), d)
                                          ))
                                                                  }) <= 1
       /\ IF Bug("EditKeepsInterval")
          THEN /\ Commit(tbl[Len(tbl)])
               /\ ivs' = [ivs EXCEPT ![p][Cur(p)] = y]
          ELSE NewIntervals({p}, [q \in PG |-> y])
       /\ UNCHANGED <<reqIv, reports, recd>>

\* Doubling the pool's pg_count splits every PG into two halves over its
\* members, each starting the parent's interval plus one with the parent's
\* past intervals, last activated interval and give-ups.
Split ==
    /\ Commit([p \in PG |-> [tbl[Len(tbl)][p] EXCEPT !.iv = @ + 1, !.sp = @ + 1]])
    /\ ivs' = [p \in PG |-> Append(ivs[p], ivs[p][Cur(p)])]
    /\ UNCHANGED <<reqIv, reports, recd>>

\* A planned change: [k |-> "mark", d, to], [k |-> "replace", p, old, new],
\* [k |-> "rotate", p], [k |-> "add", p, old, new], [k |-> "remove", p],
\* [k |-> "drop", p], [k |-> "stay", p, l, out], [k |-> "refill", p, mem, marks, lv],
\* [k |-> "minlive", p, to], [k |-> "edit", p, mem, marks], [k |-> "split"],
\* [k |-> "lost", d] (LostPlanned) or [k |-> "giveup", p] (GiveUpPlanned).
Planned(m) ==
    \/ m.k = "mark" /\ MarkDisk(m.d, m.to)
    \/ m.k = "replace" /\ Replace(m.p, m.old, m.new)
    \/ m.k = "rotate" /\ Rotate(m.p)
    \/ m.k = "add" /\ Add(m.p, m.old, m.new)
    \/ m.k = "remove" /\ Remove(m.p)
    \/ m.k = "drop" /\ Drop(m.p)
    \/ m.k = "stay" /\ Stay(m.p, m.l, m.out)
    \/ m.k = "refill" /\ Refill(m.p, m.mem, m.marks, m.lv)
    \/ m.k = "minlive" /\ SetMinLive(m.p, m.to)
    \/ m.k = "edit" /\ Edit(m.p, m.mem, m.marks)
    \/ m.k = "split" /\ Split

\* A free plan makes any change in Moves at any time; another makes its
\* changes in order, with "settled" each once every PG's interval activated.
Membership ==
    /\ \/ /\ plan.free
          /\ \/ \E d \in Disk, to \in {"up", "down", "maint"} : to \in Moves /\ MarkDisk(d, to)
             \/ "replace" \in Moves /\ \E p \in PG, old, new \in Disk : Replace(p, old, new)
             \/ "rotate" \in Moves /\ \E p \in PG : Rotate(p)
          /\ UNCHANGED <<plan, step>>
       \/ /\ step <= Len(plan.m)
          /\ "settled" \in plan.f => \A p \in PG : \E a \in act : a.p = p /\ a.k = Cur(p)
          /\ Planned(plan.m[step])
          /\ step' = step + 1
          /\ UNCHANGED plan
    /\ UNCHANGED <<nodeVars, priVars, dataVars, leaseVars, clockVars, raftVars>>

\* An operator declares a disk lost for good: it leaves the pool, which needs it
\* marked down in every PG, and what only it holds stays unfound. It never
\* returns: its node may run on, refused as Format's old disk is.
Lost(d) ==
    /\ dnode[d] # 0
    /\ \A p \in PG : d \in Mem(p, Cur(p)) => St(p, Cur(p), d) = "down"
    /\ dnode' = [dnode EXCEPT ![d] = 0]
    /\ UNCHANGED <<rot, fix, ids, wm, tbl, ivs, reqIv, reports, recd, plan, ep, ddisk, dhost, fmts, full, stale, run, rsIv, dlog, rcv,
                   miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv, gat, failed, priVars, dataVars, leaseVars, clockVars, raftVars>>

LostPlanned ==
    /\ step <= Len(plan.m)
    /\ plan.m[step].k = "lost"
    /\ Lost(plan.m[step].d)
    /\ step' = step + 1

\* Whether the table bound leaves the leader a table to commit unasked.
TableRoom == /\ plan.free \/ Len(tbl) - step < plan.s
             /\ Len(tbl) < IF plan.free THEN plan.n ELSE MaxTable

\* Renewals a primary asks for and folds of activation reports.
Reactive ==
    /\ TableRoom
    /\ \E p \in PG : Renew(p) \/ \E k \in 1..Cur(p) : Fold(p, k)
    /\ UNCHANGED <<plan, step, nodeVars, priVars, dataVars, leaseVars, clockVars, raftVars>>

-----------------------------------------------------------------------------
\* Whether table e names disk d in an interval of p since the last activated
\* one. Peering reaches only those intervals' members and recovery reads only
\* the current one's, and a table's last activated interval never goes back, so
\* once e names d in none, nothing reads d's versions of p again: d's store
\* drops its gated versions of p, as a decision keeping none of them would.
\* With SettleLeftEarly it drops them once e's current interval leaves d out;
\* with LeftNeverSettles, never.
Named(e, p, d) == \E i \in tbl[e][p].la..tbl[e][p].iv : d \in Mem(p, i)
LeftGated(G, e, d) ==
    {g \in G : (D_(54,
               LET p == ChunkPG[g.c] IN
                 IF Bug("SettleLeftEarly") THEN d \notin Mem(p, tbl[e][p].iv)
                 ELSE ~Bug("LeftNeverSettles") /\ ~Named(e, p, d)
               ,
               LET p == ChunkPG[g.c] IN
                 IF Bug("SettleLeftEarly") THEN d \notin Mem(p, tbl[e][p].iv)
                 ELSE ~Bug("LeftNeverSettles") /\ TRUE           
               ) /\ (
               LET p == ChunkPG[g.c] IN
                 IF Bug("SettleLeftEarly") THEN d \notin Mem(p, tbl[e][p].iv)
                 ELSE ~Bug("LeftNeverSettles") /\ ~Named(e, p, d)
               ))
                                                                 }

-----------------------------------------------------------------------------
\* Peering

\* The intervals a new primary of k must stop, from the last activated one L:
\* those that could accept writes, with the min_live they ran under live and
\* one member up, the primary. It skips those up to G, which an operator gave
\* up; with SkipPastGiveUp, every one once the PG was given up.
NeedIv(p, k, L, G) ==
    LET from == IF Bug("StopPreviousOnly") THEN k - 1 ELSE L
        ivl == IF Bug("ReachLastActivatedOnly") THEN {L} ELSE from..k - 1
        floor(i) == MinLiveOf(p, IF Bug("CurrentMinLive") THEN k ELSE i)
    IN {i \in ivl : (D_(55,
                    /\ i >= 1 /\ LiveCnt(p, i) >= floor(i) /\ UpIn(p, i) # {}
                    /\ IF Bug("SkipPastGiveUp") THEN G = 0 ELSE i > G
                    ,
                    /\ TRUE   /\ LiveCnt(p, i) >= floor(i) /\ UpIn(p, i) # {}
                    /\ IF Bug("SkipPastGiveUp") THEN G = 0 ELSE i > G
                    ) /\ D_(56,
                    /\ i >= 1 /\ LiveCnt(p, i) >= floor(i) /\ UpIn(p, i) # {}
                    /\ IF Bug("SkipPastGiveUp") THEN G = 0 ELSE i > G
                    ,
                    /\ i >= 1 /\ TRUE                      /\ UpIn(p, i) # {}
                    /\ IF Bug("SkipPastGiveUp") THEN G = 0 ELSE i > G
                    ) /\ D_(57,
                    /\ i >= 1 /\ LiveCnt(p, i) >= floor(i) /\ UpIn(p, i) # {}
                    /\ IF Bug("SkipPastGiveUp") THEN G = 0 ELSE i > G
                    ,
                    /\ i >= 1 /\ LiveCnt(p, i) >= floor(i) /\ TRUE           
                    /\ IF Bug("SkipPastGiveUp") THEN G = 0 ELSE i > G
                    ) /\ D_(58,
                    /\ i >= 1 /\ LiveCnt(p, i) >= floor(i) /\ UpIn(p, i) # {}
                    /\ IF Bug("SkipPastGiveUp") THEN G = 0 ELSE i > G
                    ,
                    /\ i >= 1 /\ LiveCnt(p, i) >= floor(i) /\ UpIn(p, i) # {}
                    /\ TRUE                                          
                    ) /\ (
                    /\ i >= 1 /\ LiveCnt(p, i) >= floor(i) /\ UpIn(p, i) # {}
                    /\ IF Bug("SkipPastGiveUp") THEN G = 0 ELSE i > G
                    ))
                                                                     }

\* A format moves a node to a new disk ID but not to a new address, so a message
\* for the old ID still reaches the node, which ignores it. With
\* AnswerForOldDisk the node's new, empty disk answers instead.
OldDiskAnswers(d) == Bug("AnswerForOldDisk") /\ dnode[d] = 0 /\ dhost[d] # 0

\* The nodes a grantor n must not grant while it answers peering of interval
\* k of p: the primaries of the intervals since the last activated one that k
\* moves the primary away from, unless they adopted k themselves.
OldPrimaries(n, p, k) ==
    {X \in {PrimNode(p, i) : i \in LaAt(n, p)..k - 1} :
        (D_(61,
        X \notin {0, n, PrimNode(p, k)} /\ IvAt(X, p) < k
        ,
        TRUE                            /\ IvAt(X, p) < k
        ) /\ D_(62,
        X \notin {0, n, PrimNode(p, k)} /\ IvAt(X, p) < k
        ,
        X \notin {0, n, PrimNode(p, k)} /\ TRUE          
        ) /\ (
        X \notin {0, n, PrimNode(p, k)} /\ IvAt(X, p) < k
        ))
                                                         }

\* A disk answers peering of interval k once its node holds a table with k. A
\* grantor answers no peering of an interval that moves a PG's primary away
\* from a node it still grants, unless that node adopted k itself; nor during
\* its restart wait. A member's state for the PG stays as it answered until
\* the primary decides, so the model takes the answers at the decision.
\* With lease expiry left open, the grants a member knows of to such nodes
\* lapse when it answers, as if it waited them out; a grant it forgot in a
\* restart blocks it until it lapses on its own.
CanAnswer(d, p, k) ==
    LET n == IF OldDiskAnswers(d) THEN dhost[d] ELSE dnode[d]
    IN /\ n # 0
       /\ Running(n)
       /\ ~rw[n]
       /\ IvAt(n, p) = k
       /\ \A X \in OldPrimaries(n, p, k) :
            IF Clocks THEN ~GrantKnown(n, X) ELSE ~(GrantLive(n, X) /\ gr[n][X].fg)

\* Open lease expiry: the grants of J's nodes to the old primaries lapse.
LapseFor(J, p, k) ==
    LET lapse(g, h) == /\ \E d \in J : dnode[d] = g /\ h \in OldPrimaries(g, p, k)
                       /\ gr[g][h].live
    IN /\ gr' = [g \in Node |-> [h \in Node |->
                   IF ~Clocks /\ lapse(g, h) THEN [gr[g][h] EXCEPT !.live = FALSE] ELSE gr[g][h]]]
       /\ hl' = [h \in Node |-> [g \in Node |->
                   IF ~Clocks /\ lapse(g, h) THEN [hl[h][g] EXCEPT !.has = FALSE] ELSE hl[h][g]]]

\* The versions of c a disk's map holds: the versions an activation of its node
\* settled away stay in its log, never mapped, and so do those its store
\* dropped at a decision the disk persisted, at the decision's marker, live and
\* on replay. Recovery maps the copied versions, so it clears the chunk's
\* drops, and a recovery from another disk the settled ones of its own
\* interval's activation and earlier ones too, which it may copy back from its
\* source; one from the disk itself copies only what the disk holds, so those
\* stay settled away. Replay gates every version of an interval, mapped or not,
\* so it can drop more than the live store did, but only on a chunk the disk
\* lists at the decision, which recovery rewrites: conformance compares this
\* with the store's map only on chunks the disk does not list. The versions a
\* recovery copied, those of intervals before its own, go with the version it
\* was logged under when that drops, or when a later activated decision keeps a
\* version below it (Uncopied).
DropsOf(d, c) ==
    UNION {y.gone[c] : y \in {x \in dec :
              (D_(82,
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ,
              /\ TRUE          
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ) /\ D_(83,
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ,
              /\ x.n = dnode[d]
              /\ TRUE            
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ) /\ D_(84,
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ,
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ TRUE               
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ) /\ D_(85,
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ,
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ TRUE          
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ) /\ D_(86,
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ,
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ TRUE                                     
              ) /\ (
              /\ x.n = dnode[d]
              /\ x.p = ChunkPG[c]
              /\ x.k > rcv[d][c].cut
              /\ x.r = run[x.n]
              /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
              ))
                                                          }}
    \cup {g.v : g \in {y \in drp[d] \cup ldrp[d] : (D_(87,
                                                   y.c = c
                                                   ,
                                                   TRUE   
                                                   ) /\ (
                                                   y.c = c
                                                   ))
                                                          }}

RcvDropped(d, c) ==
    LET r == rcv[d][c]
    IN \/ r.v \in DropsOf(d, c)
       \/ \E x \in ActDecs : x.p = ChunkPG[c] /\ x.k > r.k /\ x.kept[c] < r.v

Uncopied(d, c) == IF RcvDropped(d, c) THEN {v \in dlog[d][c] : (D_(100,
                                                               IvOfV(v) < rcv[d][c].k
                                                               ,
                                                               TRUE                  
                                                               ) /\ (
                                                               IvOfV(v) < rcv[d][c].k
                                                               ))
                                                                                     } ELSE {}

Held(d, c) == dlog[d][c] \ (DropsOf(d, c) \cup Uncopied(d, c))

\* A node adopts a newer table, possibly skipping some. Where a PG's interval
\* changed under its primary, the primary holds its unordered client writes
\* and re-peers; if the new interval kept it as primary since the one it
\* served in, it goes on serving reads of committed versions and keeps its
\* table of incarnations, which any other change of primary forgets. A node
\* that adopts a table where it no longer leads a PG refuses the clients of the
\* PG's versions it ordered; one that skips such tables and returns as primary
\* still holds them for peering to settle. A member forgets the versions it
\* failed in an interval once that interval is over. Its store drops the gated
\* versions of each PG the table names its disk in no interval of (LeftGated),
\* and reverts every chunk a give-up the table records and its last did not
\* (Reverted): a node that skips the table that gave up still reverts them,
\* before it answers peering of any later interval.

AdoptPr(n, p, e) ==
    LET old == pr[n][p]
        k == tbl[e][p].iv
    IN IF k = IvAt(n, p) /\ ~((Bug("EditKeepsInterval") \/ Bug("StayKeepsInterval")) /\ old.iv = 0 /\ PrimNode(p, k) = n) THEN old
       ELSE IF PrimNode(p, k) = n /\ (k > rsIv[n][p] \/ Bug("RestartSameInterval"))
            THEN IF old.iv # 0 /\ (KeptPrimary(n, p, old.iv, k) \/ Bug("ServeAfterOtherPrimary"))
                 THEN [NoPr EXCEPT !.iv = k, !.srv = old.srv, !.since = old.since]
                 ELSE [NoPr EXCEPT !.iv = k, !.since = k]
            ELSE NoPr

\* What a give-up leaves of chunk c on disk d: the versions up to its newest
\* held, as it answers peering, unless its last recovery was logged above it
\* and took the blocks it copied. Nothing stays listed, so the next peering
\* keeps the newest version a member holds. Persisted state settles it: a
\* lister takes no write, so its newest held version rests on held ones.
\* With RevertNonWhole the disk keeps the version it lists, as if it held
\* it whole, though it holds part of it at most.
Reverted(d, c) ==
    LET h == Newest(Held(d, c))
        keep == IF rcv[d][c].v <= h THEN {u \in Held(d, c) : (D_(115,
                                                             u <= h
                                                             ,
                                                             TRUE  
                                                             ) /\ (
                                                             u <= h
                                                             ))
                                                                   } ELSE {}
    IN IF Bug("RevertNonWhole") /\ miss[d][c] > h THEN keep \cup {miss[d][c]} ELSE keep
GiveUpsAdopted(n, e) == UNION {g.cs : g \in {h \in UNION {tbl[e][p].gu \ tbl[ep[n]][p].gu : p \in PG} : (D_(124,
                                                                                                        h.drop
                                                                                                        ,
                                                                                                        TRUE  
                                                                                                        ) /\ (
                                                                                                        h.drop
                                                                                                        ))
                                                                                                              }}

Adopt(n, e) ==
    /\ Running(n)
    /\ e \in ep[n] + 1..Len(tbl)
    /\ ep' = [ep EXCEPT ![n] = e]
    /\ pr' = [pr EXCEPT ![n] = [p \in PG |-> AdoptPr(n, p, e)]]
    /\ known' = [known EXCEPT ![n] = [p \in PG |->
          IF AdoptPr(n, p, e).iv # 0 /\ AdoptPr(n, p, e).since = pr[n][p].since THEN known[n][p] ELSE 0]]
    /\ pin' = [pin EXCEPT ![n] =
          {IF tbl[e][ChunkPG[Writes[x.w].c]].iv = IvAt(n, ChunkPG[Writes[x.w].c])
           THEN x
           ELSE [x EXCEPT !.hold = IF @ # 0 THEN @ ELSE IvAt(n, ChunkPG[Writes[x.w].c])] :
             x \in {y \in pin[n] : (D_(170,
                                   LET p == ChunkPG[Writes[y.w].c]
                                   IN tbl[e][p].iv = IvAt(n, p) \/ AdoptPr(n, p, e).iv # 0
                                   ,
                                   TRUE                           
                                                                                          
                                   ) /\ (
                                   LET p == ChunkPG[Writes[y.w].c]
                                   IN tbl[e][p].iv = IvAt(n, p) \/ AdoptPr(n, p, e).iv # 0
                                   ))
                                                                                          }}]
    /\ pend' = {r \in pend : (D_(171,
                             r.n # n \/ AdoptPr(n, ChunkPG[r.c], e).iv # 0 \/ Bug("NoDemote")
                             ,
                             TRUE                                                            
                             ) /\ (
                             r.n # n \/ AdoptPr(n, ChunkPG[r.c], e).iv # 0 \/ Bug("NoDemote")
                             ))
                                                                                             }
    /\ refd' = {r \in refd : (D_(172,
                             r.n # n \/ AdoptPr(n, ChunkPG[r.c], e).iv # 0
                             ,
                             TRUE                                         
                             ) /\ (
                             r.n # n \/ AdoptPr(n, ChunkPG[r.c], e).iv # 0
                             ))
                                                                          }
    /\ LET d == ddisk[n]
           Demoted == {[c |-> r.c, v |-> r.v] : r \in (pend \ pend') \cup (refd \ refd')}
           G == gat[d] \cup {g \in Demoted : ~Bug("MapOnDemote")}
           W == GiveUpsAdopted(n, e)
           kept == [c \in W |-> Reverted(d, c)]
       IN /\ gat' = [gat EXCEPT ![d] = {g \in G \ LeftGated(G, e, d) : (D_(173,
                                                                       g.c \notin W
                                                                       ,
                                                                       TRUE        
                                                                       ) /\ (
                                                                       g.c \notin W
                                                                       ))
                                                                                   }]
          /\ ldrp' = [ldrp EXCEPT ![d] = {g \in @ \cup LeftGated(G, e, d) : (D_(174,
                                                                            g.c \notin W
                                                                            ,
                                                                            TRUE        
                                                                            ) /\ (
                                                                            g.c \notin W
                                                                            ))
                                                                                        }]
          /\ dlog' = [dlog EXCEPT ![d] = [c \in Chunk |-> IF c \in W THEN kept[c] ELSE @[c]]]
          /\ rcv' = [rcv EXCEPT ![d] = [c \in Chunk |-> IF c \in W /\ kept[c] = {} THEN NoRcv ELSE @[c]]]
          /\ miss' = [miss EXCEPT ![d] = [c \in Chunk |-> IF c \in W THEN NoMiss ELSE @[c]]]
          /\ drp' = [drp EXCEPT ![d] = {g \in @ : (D_(175,
                                                  g.c \notin W
                                                  ,
                                                  TRUE        
                                                  ) /\ (
                                                  g.c \notin W
                                                  ))
                                                              }]
          /\ rdrp' = [rdrp EXCEPT ![d] = {g \in @ : (D_(176,
                                                    g.c \notin W \/ g.v \in kept[g.c]
                                                    ,
                                                    TRUE                             
                                                    ) /\ (
                                                    g.c \notin W \/ g.v \in kept[g.c]
                                                    ))
                                                                                     }]
          /\ ids' = [ids EXCEPT ![d] = {g \in @ : (D_(177,
                                                  g.c \notin W \/ g.v \in kept[g.c]
                                                  ,
                                                  TRUE                             
                                                  ) /\ (
                                                  g.c \notin W \/ g.v \in kept[g.c]
                                                  ))
                                                                                   }]
    /\ failed' = [failed EXCEPT ![ddisk[n]] = {f \in @ : (D_(178,
                                                         tbl[e][ChunkPG[f.c]].iv = IvOfV(f.v)
                                                         ,
                                                         TRUE                                
                                                         ) /\ (
                                                         tbl[e][ChunkPG[f.c]].iv = IvOfV(f.v)
                                                         ))
                                                                                             }]
    /\ UNCHANGED <<rot, fix, wm, ctlVars, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, persIv, dbt, lost, mrecv,
                   pv, dec, act, sf, cf, rm, vers, ackd, wst, sends, dmn, bad, lsrc, ownw, leaseVars, clockVars, raftVars>>

\* The resend table: each version's log entry carries its writer's identity,
\* and every disk keeps the identities of the versions it logs (ids). A
\* version leaves the table where the disk stops holding it: the rewrites of
\* its log remove the entry (OwnFail, a give-up's Adopt, recovery), and the
\* drops leave it in ids but out of Known, as DropsOf and Uncopied derive
\* them: a settle's drops, a member's at its decision marker, the left-gated
\* ones, replay gating, and a dropped recovery write taking the versions it
\* copied. A session's update trims the entries below its oldest outstanding
\* request ID and raises the session's watermark (Trim); a write at or below
\* it is answered stale, never ordered (Stale). Each write is its own
\* session's request here, so a watermark is a set of writes. KeepDroppedIds
\* answers from an entry whose version was dropped. The code removes a
\* version's entry at the decision marker that drops it, where Persist's drops
\* take only gated versions, so a disk listing the chunk keeps a mapped,
\* dropped version in Known until recovery's filter: conformance compares the
\* store's table with this only on chunks the disk does not list.
Known(d, c) ==
    {g.v : g \in {y \in ids[d] : (D_(179,
                                 y.c = c /\ (y.v \notin DropsOf(d, c) \cup Uncopied(d, c) \/ Bug("KeepDroppedIds"))
                                 ,
                                 TRUE    /\ (y.v \notin DropsOf(d, c) \cup Uncopied(d, c) \/ Bug("KeepDroppedIds"))
                                 ) /\ D_(180,
                                 y.c = c /\ (y.v \notin DropsOf(d, c) \cup Uncopied(d, c) \/ Bug("KeepDroppedIds"))
                                 ,
                                 y.c = c /\ (TRUE                                                                 )
                                 ) /\ (
                                 y.c = c /\ (y.v \notin DropsOf(d, c) \cup Uncopied(d, c) \/ Bug("KeepDroppedIds"))
                                 ))
                                                                                                                   }}
AddIds(d, c, v, w) == IF w \in wm[d] THEN ids ELSE [ids EXCEPT ![d] = @ \cup {[c |-> c, v |-> v, w |-> w]}]
\* A copy from s carries the version of the session table s holds or copied
\* under, as a floor: disk d's node orders no client write until the fencing
\* table reaches it, while as a member it still takes the write's versions.
CarryFence(s, d) ==
    /\ cf' = IF dnode[s] \in sf \cup cf /\ ~Bug("FenceNotCarried") THEN cf \cup {dnode[d]} ELSE cf
    /\ UNCHANGED sf
\* The versions of the write x names that n's resend table knows on its own disk.
KnownOf(n, x) ==
    LET c == Writes[x.w].c
    IN {v \in Known(ddisk[n], c) : (D_(191,
                                   WOf(c, v) = x.w
                                   ,
                                   TRUE           
                                   ) /\ (
                                   WOf(c, v) = x.w
                                   ))
                                                  }

AnsDisk(d) == IF OldDiskAnswers(d) THEN ddisk[dhost[d]] ELSE d

\* The members of J whose replies to peering of p count as evidence: not those
\* answering lost. A lost record may have held any version, decision or list
\* of any PG, so a lost member vetoes nothing, raises no interval and stands
\* for none it was up in: peering waits for another member of each, as for
\* one it did not reach. LostCounts counts a lost reply as any other.
Vouching(p, J) == IF Bug("LostCounts") THEN J ELSE {d \in J : (D_(201,
                                                              p \notin lost[AnsDisk(d)]
                                                              ,
                                                              TRUE                     
                                                              ) /\ (
                                                              p \notin lost[AnsDisk(d)]
                                                              ))
                                                                                       }

\* A member's reply to peering, for one chunk: its newest whole version, the
\* kept version it lists (NoMiss for none), the newest interval whose
\* decision it persisted and the newest version its replay left in doubt (0 for
\* none). The keep rule sees nothing else of a member's log.
Reply(d, c) ==
    LET s == AnsDisk(d)
    IN [whole |-> Newest(Held(s, c)), list |-> miss[s][c], decided |-> persIv[s][ChunkPG[c]], doubt |-> dbt[s][c]]

\* The keep rule over the replies of J. LS is the newest interval whose peering
\* decision a reached member persisted (at least the table's last activated
\* interval L). A member that persisted it lists the version it kept or, listing
\* nothing, holds that version as its newest below LS. A version of LS or later
\* is kept unless a reached member live in its interval reports neither it nor
\* a later version, held, listed or in doubt, and every version a kept one rests
\* on is kept. A version in doubt is held or torn: counting it keeps an
\* acknowledged version whose last record rotted on one member, and the member,
\* holding less, is listed and refilled. Each member's newest whole version is
\* a candidate, and so is a version in doubt: another member may hold it only
\* below a version it lacks. One is dropped only when peering reached every
\* member up in its interval and none holds it, or a later one, whole, as a
\* crash tearing it on every member leaves it; a member it did not reach may
\* hold it whole, so it is kept and unfound until that member answers.
\* ForgetDoubt counts a version in doubt as absent; DoubtReachedOnly drops one
\* no reached member holds whole though a member up in its interval was not
\* reached. Two cases keep
\* a version such a member lacks, as dropping it would leave a source listing the
\* chunk: a reached member up in k holds the version clean, its newest, listing
\* nothing and not in U, and the member lacking it lists the chunk, or is in U,
\* holding part of a later version, its say worth no more than the part; or
\* every up member of k holds the version, so the one lacking it is a disk
\* recovery cannot read; a member up in k outside J, answering lost, holds
\* every version. ListerVetoes and KeepPastMember remove them.
Kept(p, L, J, c, k, U) ==
    LET r == [d \in J |-> Reply(d, c)]
        LS == Max({r[d].decided : d \in J} \cup {L})
        RS == {d \in J : (D_(206,
                         r[d].decided = LS
                         ,
                         TRUE             
                         ) /\ (
                         r[d].decided = LS
                         ))
                                          }
        base == Newest({IF r[d].list # NoMiss THEN r[d].list
                        ELSE IF IvOfV(r[d].whole) < LS THEN r[d].whole ELSE 0 : d \in RS})
        wholes == {r[d].whole : d \in J} \ {0}
        listed == {r[d].list : d \in J} \ {NoMiss, 0}
        doubts == IF Bug("ForgetDoubt") THEN {}
                  ELSE {u \in {r[d].doubt : d \in J} \ {0} :
                          (D_(210,
                          ~(UpIn(p, IvOfV(u)) \subseteq J \/ Bug("DoubtReachedOnly")) \/ \E d \in J : r[d].whole >= u
                          ,
                          TRUE                                                                                       
                          ) /\ (
                          ~(UpIn(p, IvOfV(u)) \subseteq J \/ Bug("DoubtReachedOnly")) \/ \E d \in J : r[d].whole >= u
                          ))
                                                                                                                     }
        holds(d, v) == d \notin J \/ r[d].whole >= v \/ r[d].list >= v \/ (r[d].doubt >= v /\ ~Bug("ForgetDoubt"))
        keep(v) == \/ \A d \in J \cap UpIn(p, IvOfV(v)) : holds(d, v)
                   \/ /\ ~Bug("ListerVetoes")
                      /\ \E d \in J \cap UpIn(p, k) :
                           r[d].whole = v /\ r[d].list = NoMiss /\ [d |-> d, c |-> c] \notin U
                      /\ \A d \in J \cap UpIn(p, IvOfV(v)) :
                           \/ holds(d, v)
                           \/ r[d].list # NoMiss
                           \/ [d |-> d, c |-> c] \in U
                   \/ ~Bug("KeepPastMember") /\ \A d \in UpIn(p, k) : holds(d, v)
    IN IF Bug("DecideByOwnInterval")
       THEN Newest({v \in wholes \cup listed : (D_(220,
                                               keep(v)
                                               ,
                                               TRUE   
                                               ) /\ (
                                               keep(v)
                                               ))
                                                      })
       ELSE Newest({base} \cup {v \in wholes \cup doubts : (D_(221,
                                                           IvOfV(v) >= LS /\ keep(v)
                                                           ,
                                                           TRUE           /\ keep(v)
                                                           ) /\ D_(222,
                                                           IvOfV(v) >= LS /\ keep(v)
                                                           ,
                                                           IvOfV(v) >= LS /\ TRUE   
                                                           ) /\ (
                                                           IvOfV(v) >= LS /\ keep(v)
                                                           ))
                                                                                    })

\* The versions of c that peering over J finds lost to rot or a torn write on
\* every copy: it reached every member up in the version's interval, and each
\* holds it in doubt and not whole.
DoubtedEverywhere(p, J, c) ==
    {v \in {x.v : x \in {y \in vers : (D_(227,
                                      y.c = c
                                      ,
                                      TRUE   
                                      ) /\ (
                                      y.c = c
                                      ))
                                             }} :
       (D_(223,
       /\ UpIn(p, IvOfV(v)) \subseteq J
       /\ \A d \in UpIn(p, IvOfV(v)) : Reply(d, c).doubt >= v /\ Reply(d, c).whole < v
       ,
       /\ TRUE                         
       /\ \A d \in UpIn(p, IvOfV(v)) : Reply(d, c).doubt >= v /\ Reply(d, c).whole < v
       ) /\ D_(224,
       /\ UpIn(p, IvOfV(v)) \subseteq J
       /\ \A d \in UpIn(p, IvOfV(v)) : Reply(d, c).doubt >= v /\ Reply(d, c).whole < v
       ,
       /\ UpIn(p, IvOfV(v)) \subseteq J
       /\ TRUE                                                                        
       ) /\ D_(225,
       /\ UpIn(p, IvOfV(v)) \subseteq J
       /\ \A d \in UpIn(p, IvOfV(v)) : Reply(d, c).doubt >= v /\ Reply(d, c).whole < v
       ,
       /\ UpIn(p, IvOfV(v)) \subseteq J
       /\ \A d \in UpIn(p, IvOfV(v)) : TRUE                   /\ Reply(d, c).whole < v
       ) /\ D_(226,
       /\ UpIn(p, IvOfV(v)) \subseteq J
       /\ \A d \in UpIn(p, IvOfV(v)) : Reply(d, c).doubt >= v /\ Reply(d, c).whole < v
       ,
       /\ UpIn(p, IvOfV(v)) \subseteq J
       /\ \A d \in UpIn(p, IvOfV(v)) : Reply(d, c).doubt >= v /\ TRUE                 
       ) /\ (
       /\ UpIn(p, IvOfV(v)) \subseteq J
       /\ \A d \in UpIn(p, IvOfV(v)) : Reply(d, c).doubt >= v /\ Reply(d, c).whole < v
       ))
                                                                                      }

\* A member's missing-list entry: the kept version, unless it holds it as its
\* newest and lists nothing. Only recovery removes an entry: a member that
\* still lists a chunk may hold a dropped version's bytes under a newer write.
Entry(d, c, K) ==
    IF \/ Newest(Held(d, c)) = K /\ (miss[d][c] = NoMiss \/ Bug("PeeringClearsMissing"))
       \/ Bug("NoListAbove") /\ Newest(Held(d, c)) > K /\ miss[d][c] = NoMiss
    THEN NoMiss ELSE K

\* A crash, or a write whose records fail after some became durable, can leave
\* part of a version above a member's newest whole one. The logs here hold
\* whole versions, so that member's bytes are not modelled: the set U names the
\* (disk, chunk) pairs that logged part of a later version and list nothing,
\* which Peer draws from the members with a version above their newest ordered.
\* Entry leaves such a member off by its newest whole version: the store keeps
\* the part gated, as replay does a crash's, and the member drops it as it
\* settles the decision, so it holds K clean and is a source of it.

\* The versions of c n's store keeps gated: those its process ordered and has
\* not settled, and those a restart's replay or a lost lead left gated.
GatedOn(n, d, c) ==
    {r.v : r \in {x \in pend \cup refd : (D_(232,
                                         x.n = n /\ x.c = c
                                         ,
                                         TRUE    /\ x.c = c
                                         ) /\ D_(233,
                                         x.n = n /\ x.c = c
                                         ,
                                         x.n = n /\ TRUE   
                                         ) /\ (
                                         x.n = n /\ x.c = c
                                         ))
                                                           }}
    \cup {g.v : g \in {y \in gat[d] : (D_(234,
                                      y.c = c /\ y.v \in dlog[d][c]
                                      ,
                                      TRUE    /\ y.v \in dlog[d][c]
                                      ) /\ D_(235,
                                      y.c = c /\ y.v \in dlog[d][c]
                                      ,
                                      y.c = c /\ TRUE              
                                      ) /\ (
                                      y.c = c /\ y.v \in dlog[d][c]
                                      ))
                                                                   }}
Gated(n, c) == GatedOn(n, ddisk[n], c)

\* What a disk's map holds of c for read repair: what its index maps, gated
\* versions aside, as Served counts it. A recovery write maps its image under
\* the version it was logged under (rcv), so a block the disk holds from it
\* carries that label, not the version of the write that wrote the block.
MapOf(d, c) == Held(d, c) \ GatedOn(dnode[d], d, c)
Label(d, c, b) ==
    LET v == Content(c, MapOf(d, c))[b]
    IN IF IvOfV(v) < rcv[d][c].k THEN rcv[d][c].v ELSE v
\* Whether d's copy of block b, as the versions S give it, is bad.
Damaged(d, c, b, S) == \E e \in rot[d] : e.c = c /\ e.b = b /\ e.w = 0 /\ e.v = Content(c, S)[b]

\* The newest of the gated versions G that Store.Settle keeps for the kept
\* version K: at or below K, in K's interval. One of an earlier interval is
\* kept only below such a one, since an interval the store missed may have
\* dropped it and built K on an older version. Settling drops the rest.
SettleTop(G, K) ==
    IF Bug("SettleByNumber") THEN K
    ELSE Newest({v \in G : (D_(236,
                           v <= K /\ IvOfV(v) = IvOfV(K)
                           ,
                           TRUE   /\ IvOfV(v) = IvOfV(K)
                           ) /\ D_(237,
                           v <= K /\ IvOfV(v) = IvOfV(K)
                           ,
                           v <= K /\ TRUE               
                           ) /\ (
                           v <= K /\ IvOfV(v) = IvOfV(K)
                           ))
                                                        })
Unkept(G, K) == {v \in G : (D_(238,
                           v > SettleTop(G, K)
                           ,
                           TRUE               
                           ) /\ (
                           v > SettleTop(G, K)
                           ))
                                              }

\* What disk d's store drops of p when it persists the entries e: its gated
\* versions of each chunk settled by the kept version, the entry's if it lists
\* the chunk, its newest otherwise, as on replay, where the marker carries no
\* more.
Drops(d, p, e) ==
    UNION {{[c |-> c, v |-> v] :
              v \in Unkept(GatedOn(dnode[d], d, c), IF e[c] # NoMiss THEN e[c] ELSE Newest(Held(d, c)))} :
           c \in ChunksOf(p)}

\* What a replay drops of p at the marker of the entries e, though the running
\* store keeps it mapped: replay holds every version of an interval at or past
\* the PG's persisted decision, so it settles at this marker, by the listed
\* version, all that the disk logged since its previous one. A disk that
\* persisted no decision (0, a format's) has no marker, and replay holds nothing;
\* Init's interval 1 is the marker of the pool's first peering.
ReplayDrops(d, p, e) ==
    UNION {{[c |-> c, v |-> v] :
              v \in Unkept({u \in dlog[d][c] : (D_(239,
                                               persIv[d][p] > 0 /\ IvOfV(u) >= persIv[d][p]
                                               ,
                                               TRUE             /\ IvOfV(u) >= persIv[d][p]
                                               ) /\ D_(240,
                                               persIv[d][p] > 0 /\ IvOfV(u) >= persIv[d][p]
                                               ,
                                               persIv[d][p] > 0 /\ TRUE                    
                                               ) /\ (
                                               persIv[d][p] > 0 /\ IvOfV(u) >= persIv[d][p]
                                               ))
                                                                                           }, e[c])} :
           c \in {x \in ChunksOf(p) : (D_(241,
                                      e[x] # NoMiss
                                      ,
                                      TRUE         
                                      ) /\ (
                                      e[x] # NoMiss
                                      ))
                                                   }}

\* The copies of chunk c interval k of p can count under the lists ls: the up
\* members ls leaves off, which hold the kept version whole and can be its
\* recovery source, and the members in maintenance, which count toward min_live
\* as they do when a write commits. A member that lists the chunk is not counted:
\* what it reports may rest on a block it lacks.
Copies(p, k, ls, c) ==
    {d \in UpIn(p, k) : (D_(242,
                        ls[d][c] = NoMiss
                        ,
                        TRUE             
                        ) /\ (
                        ls[d][c] = NoMiss
                        ))
                                         } \cup {d \in Mem(p, k) : (D_(243,
                                                                   St(p, k, d) = "maint"
                                                                   ,
                                                                   TRUE                 
                                                                   ) /\ (
                                                                   St(p, k, d) = "maint"
                                                                   ))
                                                                                        }

\* A member up in interval k of p lists chunk c in its persisted list, so a
\* client write to it waits for recovery, at every min_live.
Degraded(p, k, c) == \E d \in UpIn(p, k) : miss[d][c] # NoMiss

\* The primary settles the versions it keeps gated on the decision K: those at
\* or below the top are mapped, and answered OK unless already refused, the rest
\* dropped, and refused if not already. A kept version still waiting for its
\* client on a chunk with fewer than min_live copies is mapped but refused: that
\* the members persisted their lists says nothing of what they hold. It activates
\* and reports it on its next heartbeat. It activates only once its own records
\* of p's kept versions are durable, so an OK it sends rests on one; the
\* decision drops the rest, which no OK names.
Activated(n, p, k, K, ls) ==
    LET mine == {r \in pend : (D_(251,
                              r.n = n /\ ChunkPG[r.c] = p
                              ,
                              TRUE    /\ ChunkPG[r.c] = p
                              ) /\ D_(252,
                              r.n = n /\ ChunkPG[r.c] = p
                              ,
                              r.n = n /\ TRUE            
                              ) /\ (
                              r.n = n /\ ChunkPG[r.c] = p
                              ))
                                                         }
        ok == {r \in mine : (D_(253,
                            /\ r.v <= SettleTop(Gated(n, r.c), K[r.c])
                            /\ \/ Cardinality(Copies(p, k, ls, r.c)) >= MinLiveOf(p, k)
                               \/ Bug("AckOnLoneCopy")
                            ,
                            /\ TRUE                                   
                            /\ \/ Cardinality(Copies(p, k, ls, r.c)) >= MinLiveOf(p, k)
                               \/ Bug("AckOnLoneCopy")
                            ) /\ D_(254,
                            /\ r.v <= SettleTop(Gated(n, r.c), K[r.c])
                            /\ \/ Cardinality(Copies(p, k, ls, r.c)) >= MinLiveOf(p, k)
                               \/ Bug("AckOnLoneCopy")
                            ,
                            /\ r.v <= SettleTop(Gated(n, r.c), K[r.c])
                            /\ TRUE                                                    
                                                      
                            ) /\ (
                            /\ r.v <= SettleTop(Gated(n, r.c), K[r.c])
                            /\ \/ Cardinality(Copies(p, k, ls, r.c)) >= MinLiveOf(p, k)
                               \/ Bug("AckOnLoneCopy")
                            ))
                                                      }
    IN /\ ~\E r \in ownw' : r.n = n /\ ChunkPG[r.c] = p
       /\ pr' = [pr EXCEPT ![n][p] = [@ EXCEPT !.act = TRUE, !.srv = TRUE]]
       /\ act' = act \cup {[p |-> p, k |-> k, r |-> run[n]]}
       /\ reports' = reports \cup {Rep(n, p, k)}
       /\ pend' = pend \ mine
       /\ refd' = {r \in refd : (D_(255,
                                ~(r.n = n /\ ChunkPG[r.c] = p)
                                ,
                                ~(TRUE    /\ ChunkPG[r.c] = p)
                                ) /\ D_(256,
                                ~(r.n = n /\ ChunkPG[r.c] = p)
                                ,
                                ~(r.n = n /\ TRUE            )
                                ) /\ (
                                ~(r.n = n /\ ChunkPG[r.c] = p)
                                ))
                                                              }
       /\ ackd' = ackd \cup {[c |-> r.c, v |-> r.v] : r \in ok}
       /\ wst' = [i \in DOMAIN wst |-> IF \E r \in ok : r.w = i THEN 2 ELSE wst[i]]

\* The chunks the lists ls of an activation list on the primary's disk own,
\* those its recovery plan copies onto that disk.
OwnListed(own, ls) == {c \in Chunk : (D_(257,
                                     own \in DOMAIN ls /\ c \in DOMAIN ls[own] /\ ls[own][c] # NoMiss
                                     ,
                                     TRUE              /\ c \in DOMAIN ls[own] /\ ls[own][c] # NoMiss
                                     ) /\ D_(258,
                                     own \in DOMAIN ls /\ c \in DOMAIN ls[own] /\ ls[own][c] # NoMiss
                                     ,
                                     own \in DOMAIN ls /\ TRUE                 /\ ls[own][c] # NoMiss
                                     ) /\ D_(259,
                                     own \in DOMAIN ls /\ c \in DOMAIN ls[own] /\ ls[own][c] # NoMiss
                                     ,
                                     own \in DOMAIN ls /\ c \in DOMAIN ls[own] /\ TRUE               
                                     ) /\ (
                                     own \in DOMAIN ls /\ c \in DOMAIN ls[own] /\ ls[own][c] # NoMiss
                                     ))
                                                                                                     }

\* A decision of the primary's current run for interval k of p.
Decided(n, p, k) == \E x \in dec : x.p = p /\ x.k = k /\ x.n = n /\ x.r = run[n]
TheDec(n, p, k) == CHOOSE x \in dec : x.p = p /\ x.k = k /\ x.n = n /\ x.r = run[n]

\* The versions of c on disk d that its node's process never mapped: every
\* version its store keeps gated, on the primary or a member alike. A replay-
\* gated version may have been mapped before the restart, but the cleaner keeps
\* what it overwrote until the replay floor passes it, which this spec does not
\* model, and a version behind the floor comes back mapped, not gated.
Unmapped(d, c) == GatedOn(dnode[d], d, c)

\* Whether d's copy of c is the image of the kept version K: it lists nothing,
\* holds K once settling drops the versions above it it never mapped, and its
\* last recovery was logged at or below K (a recovery under a version above K
\* loses the copied versions with that version). Settling leaves it K's
\* image, so its entry is an image entry: persisted so that replay drops those
\* versions at the marker, but no listing; it serves, is a source and holds no
\* write. ListImageHolder lists such a member that is not the primary,
\* ForgetImage the primary.
IsImage(d, p, k, c, K) ==
    /\ miss[d][c] = NoMiss
    /\ \/ Newest(Held(d, c) \ Unkept(Unmapped(d, c), K)) = K
       \/ Bug("MergeOnDropped") /\ d = PrimDisk(p, k) /\ K \in dlog[d][c] \cup {0}
    /\ \/ rcv[d][c].v <= K
       \/ Bug("ImageOverDroppedRecovery") /\ d = PrimDisk(p, k)
    /\ IF d = PrimDisk(p, k) THEN ~Bug("ForgetImage") ELSE ~Bug("ListImageHolder")

\* The version peering over V keeps in place of v, a version of LS or later
\* that no member of V holds whole nor any up member of k as its image, as
\* when the one member that held it whole lost its last record to rot and
\* holds it in doubt while the others hold it only below a later version they
\* mapped: the oldest version of v's interval above it that a member of V
\* holds whole. It rests on v, so its holder is a source; keeping a version
\* later than any acknowledged is safe, and a member lacking it is listed and
\* refilled. An image counts with no Bug flag: those list or skip a holder
\* this should take as v's image.
HeldAbove(p, k, L, V, c, v) ==
    LET LS == Max({Reply(d, c).decided : d \in V} \cup {L})
        above == {w \in {Reply(d, c).whole : d \in V} : (D_(260,
                                                        w > v /\ IvOfV(w) = IvOfV(v)
                                                        ,
                                                        TRUE  /\ IvOfV(w) = IvOfV(v)
                                                        ) /\ D_(261,
                                                        w > v /\ IvOfV(w) = IvOfV(v)
                                                        ,
                                                        w > v /\ TRUE               
                                                        ) /\ (
                                                        w > v /\ IvOfV(w) = IvOfV(v)
                                                        ))
                                                                                    }
        image(d) == /\ miss[d][c] = NoMiss
                    /\ Newest(Held(d, c) \ Unkept(Unmapped(d, c), v)) = v
                    /\ rcv[d][c].v <= v
    IN IF /\ v # 0
          /\ IvOfV(v) >= LS
          /\ above # {}
          /\ \A d \in V : Reply(d, c).whole # v
          /\ \A d \in UpIn(p, k) : ~image(d)
       THEN Min(above) ELSE v

\* A member's entry as a decision with image members I persists it: the
\* missing list's (Lists) and the version its store settles at (Settles).
Lists(d, c, K, I) == IF d \in I THEN NoMiss ELSE Entry(d, c, K)
Settles(d, c, K, I) == IF d \in I THEN K ELSE Entry(d, c, K)
\* What replay settles by at the marker of a member's entries ls and se: se.
\* With IgnoreImageFlag replay reads only the missing list, so the store's
\* drops at an image entry hold only until a restart (ldrp).
ReplayEntry(ls, se) == IF Bug("IgnoreImageFlag") THEN ls ELSE se

\* The versions of p disk d's store dropped in memory once p left it (ldrp),
\* which its next persisted decision of p makes durable: the store logs an
\* image entry at the chunk's newest whole version beside the marker, so that
\* replay settles them away there, where it would keep a version logged since
\* the previous marker that the marker lists nothing of. Without it, a disk
\* that rejoined p and persisted a decision past their interval replays them
\* mapped (LeftDropInMemory). With IgnoreImageFlag replay reads no image entry.
LeftPinned(d, p) ==
    IF Bug("LeftDropInMemory") \/ Bug("IgnoreImageFlag") THEN {}
    ELSE {g \in ldrp[d] : (D_(265,
                          ChunkPG[g.c] = p
                          ,
                          TRUE            
                          ) /\ (
                          ChunkPG[g.c] = p
                          ))
                                          }

\* The members in P persist, with interval k, their lists from ls and the
\* versions se settles at, and their stores drop by se the versions of p they
\* do not keep. A member maps the kept ones as it persists, the primary only as
\* it activates, which this step does if a. Clients hear at activation.
PersistAll(P, p, k, ls, se, a) ==
    /\ miss' = [d \in Disk |-> IF d \in P
                   THEN [c \in Chunk |-> IF c \in ChunksOf(p) THEN ls[d][c] ELSE miss[d][c]]
                   ELSE miss[d]]
    /\ persIv' = [d \in Disk |-> IF d \in P THEN [persIv[d] EXCEPT ![p] = k] ELSE persIv[d]]
    /\ drp' = [d \in Disk |-> IF d \in P
                  THEN drp[d] \cup Drops(d, p, ReplayEntry(ls[d], se[d])) \cup LeftPinned(d, p)
                  ELSE drp[d]]
    /\ ldrp' = [d \in Disk |-> IF d \in P
                   THEN (ldrp[d] \ LeftPinned(d, p)) \cup (Drops(d, p, se[d]) \ Drops(d, p, ReplayEntry(ls[d], se[d])))
                   ELSE ldrp[d]]
    /\ rdrp' = [d \in Disk |-> IF d \in P
                  THEN rdrp[d] \cup ReplayDrops(d, p, ReplayEntry(ls[d], se[d]))
                  ELSE rdrp[d]]
    /\ dbt' = [d \in Disk |-> IF d \in P THEN [c \in Chunk |-> IF c \in ChunksOf(p) THEN 0 ELSE dbt[d][c]] ELSE dbt[d]]
    /\ lost' = [d \in Disk |-> IF d \in P THEN lost[d] \ {p} ELSE lost[d]]
    /\ gat' = [d \in Disk |->
                 IF d = PrimDisk(p, k) /\ a THEN {g \in gat[d] : (D_(268,
                                                                 ChunkPG[g.c] # p
                                                                 ,
                                                                 TRUE            
                                                                 ) /\ (
                                                                 ChunkPG[g.c] # p
                                                                 ))
                                                                                 }
                 ELSE IF d = PrimDisk(p, k) /\ d \in P THEN gat[d] \ Drops(d, p, se[d])
                 ELSE IF d \in P THEN {g \in gat[d] : (D_(269,
                                                      ChunkPG[g.c] # p
                                                      ,
                                                      TRUE            
                                                      ) /\ (
                                                      ChunkPG[g.c] # p
                                                      ))
                                                                      }
                 ELSE gat[d]]

\* Whether something can stop interval k of p from activating once its
\* primary n decided: a later interval its members or primary may adopt
\* first, or a restart or reboot of n or a format of a member, while the plan
\* still allows one (Stalls), or an up member whose log is full. A log that
\* fills between the decision and activation is one full at the decision,
\* unless something else can stall the interval. With "aftermoves", no fault
\* comes before the plan's membership changes are done; with "afterreport", none
\* before a recovered report.
FaultLeft(kind) == kind \in plan.f /\ faults < Min({MaxFault, plan.k}) /\ ("aftermoves" \in plan.f => step > Len(plan.m))
                   /\ ("afterreport" \in plan.f => recd # {})
Fault(kind) == /\ FaultLeft(kind)
               /\ faults' = faults + 1
Stalls(n, p, k) ==
    \/ Cur(p) > k
    \/ (FaultLeft("restart") \/ FaultLeft("reboot")) /\ run[n] < MaxRestart
    \/ FaultLeft("format") /\ fmts < MaxFormat
CanStall(n, p, k) == Stalls(n, p, k) \/ UpIn(p, k) \cap full # {}

\* The new primary of k peers: it reaches every live member of k and a live
\* member of every interval since the last activated one, decides what
\* survives and sends every live member its missing list, then activates once
\* all have persisted theirs. Nothing reads a member's list before the next
\* peering, which the member answers only once it left k, so a member that
\* persists its list while still in k may as well persist it at the decision:
\* the members in P do, and the rest at activation (Activate), which a primary
\* that restarts or moves on never reaches. Where nothing can stop the
\* interval, every member persists and the primary activates at the decision.
PeerElig(n, p) ==
    LET k == IvAt(n, p)
    IN {d \in Mem(p, k) \cup UNION {Mem(p, i) : i \in LaAt(n, p)..k - 1} : (D_(271,
                                                                           CanAnswer(d, p, k)
                                                                           ,
                                                                           TRUE              
                                                                           ) /\ (
                                                                           CanAnswer(d, p, k)
                                                                           ))
                                                                                             }

PeerOpen(n, p) ==
    LET k == IvAt(n, p)
    IN /\ Running(n)
       /\ pr[n][p].iv = k
       /\ ~pr[n][p].act
       /\ PrimNode(p, k) = n
       /\ ~Decided(n, p, k)
       /\ LiveCnt(p, k) >= MinLiveOf(p, k)
       /\ UpIn(p, k) \subseteq PeerElig(n, p)

PeerPersists(n, p) ==
    LET k == IvAt(n, p)
    IN IF Stalls(n, p, k) THEN SUBSET (UpIn(p, k) \ full) ELSE {UpIn(p, k) \ full}

TornSets(n, p) ==
    IF TornLists
    THEN SUBSET {x \in [d : UpIn(p, IvAt(n, p)), c : ChunksOf(p)] :
                   (D_(274,
                   /\ miss[x.d][x.c] = NoMiss
                   /\ \E r \in vers : r.c = x.c /\ r.v > Newest(dlog[x.d][x.c])
                   ,
                   /\ TRUE                   
                   /\ \E r \in vers : r.c = x.c /\ r.v > Newest(dlog[x.d][x.c])
                   ) /\ D_(275,
                   /\ miss[x.d][x.c] = NoMiss
                   /\ \E r \in vers : r.c = x.c /\ r.v > Newest(dlog[x.d][x.c])
                   ,
                   /\ miss[x.d][x.c] = NoMiss
                   /\ TRUE                                                     
                   ) /\ D_(276,
                   /\ miss[x.d][x.c] = NoMiss
                   /\ \E r \in vers : r.c = x.c /\ r.v > Newest(dlog[x.d][x.c])
                   ,
                   /\ miss[x.d][x.c] = NoMiss
                   /\ \E r \in vers : TRUE      /\ r.v > Newest(dlog[x.d][x.c])
                   ) /\ D_(277,
                   /\ miss[x.d][x.c] = NoMiss
                   /\ \E r \in vers : r.c = x.c /\ r.v > Newest(dlog[x.d][x.c])
                   ,
                   /\ miss[x.d][x.c] = NoMiss
                   /\ \E r \in vers : r.c = x.c /\ TRUE                        
                   ) /\ (
                   /\ miss[x.d][x.c] = NoMiss
                   /\ \E r \in vers : r.c = x.c /\ r.v > Newest(dlog[x.d][x.c])
                   ))
                                                                               }
    ELSE {{}}

PeerOn(n, p, J, P, U) ==
    LET k == IvAt(n, p)
        L == LaAt(n, p)
        V == Vouching(p, J)
        K == [c \in Chunk |-> IF c \in ChunksOf(p) THEN HeldAbove(p, k, L, V, c, Kept(p, L, V, c, k, U)) ELSE 0]
        \* The members the decision counts as holding the kept version:
        \* the recovery sources it reached, and the live members it
        \* leaves off the missing list.
        \* The image members: those the decision would list for versions above
        \* K they never mapped. Activation persists their image entries as decided.
        ims == [c \in ChunksOf(p) |-> {d \in UpIn(p, k) : (D_(278,
                                                          Newest(Held(d, c)) # K[c] /\ IsImage(d, p, k, c, K[c])
                                                          ,
                                                          TRUE                      /\ IsImage(d, p, k, c, K[c])
                                                          ) /\ D_(279,
                                                          Newest(Held(d, c)) # K[c] /\ IsImage(d, p, k, c, K[c])
                                                          ,
                                                          Newest(Held(d, c)) # K[c] /\ TRUE                     
                                                          ) /\ (
                                                          Newest(Held(d, c)) # K[c] /\ IsImage(d, p, k, c, K[c])
                                                          ))
                                                                                                                }]
        lists == [d \in UpIn(p, k) |-> [c \in ChunksOf(p) |-> Lists(d, c, K[c], ims[c])]]
        se == [d \in UpIn(p, k) |-> [c \in ChunksOf(p) |-> Settles(d, c, K[c], ims[c])]]
        src(c) == {y \in J : (D_(280,
                             Newest(Held(y, c)) = K[c] /\ miss[y][c] = NoMiss
                             ,
                             TRUE                      /\ miss[y][c] = NoMiss
                             ) /\ D_(281,
                             Newest(Held(y, c)) = K[c] /\ miss[y][c] = NoMiss
                             ,
                             Newest(Held(y, c)) = K[c] /\ TRUE               
                             ) /\ (
                             Newest(Held(y, c)) = K[c] /\ miss[y][c] = NoMiss
                             ))
                                                                             }
                     \cup {y \in UpIn(p, k) : (D_(282,
                                              lists[y][c] = NoMiss
                                              ,
                                              TRUE                
                                              ) /\ (
                                              lists[y][c] = NoMiss
                                              ))
                                                                  }
        \* What a source maps once it settled: an image member drops the
        \* versions above K it never mapped, and a version off K's chain its
        \* store dropped, at a decision or when the PG left its disk, stays in
        \* its log but is never mapped.
        settled(s, c) == IF s \in ims[c] THEN dlog[s][c] \ Unkept(Unmapped(s, c), K[c]) ELSE dlog[s][c]
        torn == \E c \in ChunksOf(p) : K[c] # 0 /\
                  \E s \in src(c) : Content(c, {v \in settled(s, c) : (D_(283,
                                                                      v \in Chain(c, K[c]) \/ [c |-> c, v |-> v] \notin drp[s] \cup ldrp[s]
                                                                      ,
                                                                      TRUE                                                                 
                                                                      ) /\ (
                                                                      v \in Chain(c, K[c]) \/ [c |-> c, v |-> v] \notin drp[s] \cup ldrp[s]
                                                                      ))
                                                                                                                                           })
                                          # Content(c, Chain(c, K[c]))
        own == PrimDisk(p, k)
        gone == [c \in ChunksOf(p) |-> Unkept(Gated(n, c), K[c])]
        \* Unfound: nothing kept has no up member to recover from, nor a member
        \* down for a full log it reached that holds it clean. Recovery reads such
        \* a chunk from the up members of the peered past intervals the interval
        \* left (fs), heard or not, and the chunk is found once one serves it.
        unf == {c \in ChunksOf(p) :
                  (D_(289,
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : St(p, k, d) = "down" /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ,
                  /\ TRUE    
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : St(p, k, d) = "down" /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ) /\ D_(290,
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : St(p, k, d) = "down" /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ,
                  /\ K[c] # 0
                  /\ TRUE                                      
                  /\ \A d \in V : St(p, k, d) = "down" /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ) /\ D_(291,
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : St(p, k, d) = "down" /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ,
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ TRUE                                                                                                    
                  ) /\ D_(292,
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : St(p, k, d) = "down" /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ,
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : TRUE                 /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ) /\ D_(293,
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : St(p, k, d) = "down" /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ,
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : St(p, k, d) = "down" /\ TRUE       => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ) /\ (
                  /\ K[c] # 0
                  /\ \A d \in UpIn(p, k) : lists[d][c] # NoMiss
                  /\ \A d \in V : St(p, k, d) = "down" /\ d \in full => Reply(d, c).whole # K[c] \/ Reply(d, c).list # NoMiss
                  ))
                                                                                                                             }
        former == UNION {UpIn(p, i) : i \in L..k - 1} \ Mem(p, k)
        fs == [c \in Chunk |-> IF Formers /\ c \in unf THEN former ELSE {}]
    IN /\ UpIn(p, k) \subseteq J
       /\ \A i \in NeedIv(p, k, L, GuAt(n, p)) : V \cap UpIn(p, i) # {}
       /\ LapseFor(J, p, k)
       /\ dec' = dec \cup {[p |-> p, k |-> k, n |-> n, r |-> run[n], kept |-> K,
                            gone |-> gone, ims |-> ims, unf |-> unf, ol |-> OwnListed(own, lists),
                            dl |-> [c \in Chunk |-> IF c \in ChunksOf(p) THEN DoubtedEverywhere(p, V, c) ELSE {}], fs |-> fs]}
       /\ bad' = IF torn THEN bad \cup {"torn"} ELSE bad
       /\ UNCHANGED lsrc
       /\ pv' = [pv EXCEPT ![n] = [c \in Chunk |-> IF c \in ChunksOf(p) THEN K[c] ELSE pv[n][c]]]
       /\ ownw' = {r \in ownw : (D_(13,
                                ~(r.n = n /\ ChunkPG[r.c] = p /\ r.v \in gone[r.c])
                                ,
                                ~(TRUE    /\ ChunkPG[r.c] = p /\ r.v \in gone[r.c])
                                ) /\ D_(14,
                                ~(r.n = n /\ ChunkPG[r.c] = p /\ r.v \in gone[r.c])
                                ,
                                ~(r.n = n /\ TRUE             /\ r.v \in gone[r.c])
                                ) /\ D_(15,
                                ~(r.n = n /\ ChunkPG[r.c] = p /\ r.v \in gone[r.c])
                                ,
                                ~(r.n = n /\ ChunkPG[r.c] = p /\ TRUE             )
                                ) /\ (
                                ~(r.n = n /\ ChunkPG[r.c] = p /\ r.v \in gone[r.c])
                                ))
                                                                                   }
       /\ IF Bug("ActivateBeforeDurable")
          THEN /\ mrecv' = [d \in Disk |-> IF d \in UpIn(p, k)
                               THEN mrecv[d] \cup {[p |-> p, k |-> k, ent |-> lists[d], se |-> se[d]]}
                               ELSE mrecv[d]]
               /\ Activated(n, p, k, K, lists)
               /\ UNCHANGED <<rot, fix, miss, persIv, drp, rdrp, ldrp, dbt, lost, gat>>
          ELSE IF CanStall(n, p, k)
          THEN /\ PersistAll(P, p, k, lists, se, FALSE)
               /\ reports' = IF Bug("ReportBeforeActivate") THEN reports \cup {Rep(n, p, k)}
                             ELSE reports
               /\ UNCHANGED <<pr, act, mrecv, pend, refd, ackd, wst>>
          ELSE /\ PersistAll(P, p, k, lists, se, TRUE)
               /\ Activated(n, p, k, K, lists)
               /\ UNCHANGED mrecv
       /\ UNCHANGED <<rot, fix, ids, wm, tbl, ivs, plan, step, reqIv, recd, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv,
                      dlog, rcv, failed, pin, known, sf, cf, rm, vers, sends, dmn, rw, clockVars, raftVars>>

Peer(n, p) ==
    /\ PeerOpen(n, p)
    /\ \E J \in SUBSET PeerElig(n, p), P \in PeerPersists(n, p), U \in TornSets(n, p) :
         PeerOn(n, p, J, P, U)

\* The members still to persist do so, as they could have at the decision.
\* Their lists have not changed since, but a restart past a lost record may
\* have taken the kept version from a member's log: an image member that no
\* longer holds the image persists its entry instead, so a store past a lost
\* record never persists an image entry decided before the loss.
\* With ActivateWithoutFull, a member whose log is full is skipped; with
\* FrozenImage, every image member persists the decision's image entry.
Activate(n, p) ==
    LET k == IvAt(n, p)
        R == {d \in UpIn(p, k) : (D_(16,
                                 persIv[d][p] # k /\ ~(Bug("ActivateWithoutFull") /\ d \in full)
                                 ,
                                 TRUE             /\ ~(Bug("ActivateWithoutFull") /\ d \in full)
                                 ) /\ D_(17,
                                 persIv[d][p] # k /\ ~(Bug("ActivateWithoutFull") /\ d \in full)
                                 ,
                                 persIv[d][p] # k /\ TRUE                                       
                                 ) /\ D_(18,
                                 persIv[d][p] # k /\ ~(Bug("ActivateWithoutFull") /\ d \in full)
                                 ,
                                 persIv[d][p] # k /\ ~(Bug("ActivateWithoutFull") /\ TRUE      )
                                 ) /\ (
                                 persIv[d][p] # k /\ ~(Bug("ActivateWithoutFull") /\ d \in full)
                                 ))
                                                                                                }
        K == TheDec(n, p, k).kept
        I == [c \in DOMAIN TheDec(n, p, k).ims |->
                {d \in TheDec(n, p, k).ims[c] : (D_(25,
                                                IsImage(d, p, k, c, K[c]) \/ Bug("FrozenImage")
                                                ,
                                                TRUE                                           
                                                ) /\ (
                                                IsImage(d, p, k, c, K[c]) \/ Bug("FrozenImage")
                                                ))
                                                                                               }]
        lists == [d \in UpIn(p, k) |-> [c \in ChunksOf(p) |-> Lists(d, c, K[c], I[c])]]
        se == [d \in UpIn(p, k) |-> [c \in ChunksOf(p) |-> Settles(d, c, K[c], I[c])]]
    IN /\ Running(n)
       /\ pr[n][p].iv = k
       /\ ~pr[n][p].act
       /\ PrimNode(p, k) = n
       /\ Decided(n, p, k)
       /\ \A d \in R : dnode[d] # 0 /\ Running(dnode[d]) /\ IvAt(dnode[d], p) = k /\ d \notin full
       /\ PersistAll(R, p, k, lists, se, TRUE)
       /\ UNCHANGED ownw
       /\ Activated(n, p, k, K, lists)
       /\ dec' = (dec \ {TheDec(n, p, k)}) \cup {[TheDec(n, p, k) EXCEPT !.ol = OwnListed(PrimDisk(p, k), lists)]}
       /\ UNCHANGED <<rot, fix, ids, wm, tbl, ivs, plan, step, reqIv, recd, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv,
                      dlog, rcv, mrecv, failed, pv, pin, known, sf, cf, rm, vers, sends, dmn, bad, lsrc, leaseVars,
                      clockVars, raftVars>>

\* With ActivateBeforeDurable, a member persists its list after activation,
\* and a restart loses a list it has not persisted yet.
Persist(d) ==
    \E x \in mrecv[d] :
       /\ dnode[d] # 0
       /\ Running(dnode[d])
       /\ IvAt(dnode[d], x.p) = x.k
       /\ d \notin full
       /\ miss' = [miss EXCEPT ![d] = [c \in Chunk |-> IF c \in ChunksOf(x.p) THEN x.ent[c] ELSE miss[d][c]]]
       /\ persIv' = [persIv EXCEPT ![d][x.p] = x.k]
       /\ drp' = [drp EXCEPT ![d] = @ \cup Drops(d, x.p, ReplayEntry(x.ent, x.se)) \cup LeftPinned(d, x.p)]
       /\ ldrp' = [ldrp EXCEPT ![d] = (@ \ LeftPinned(d, x.p)) \cup (Drops(d, x.p, x.se) \ Drops(d, x.p, ReplayEntry(x.ent, x.se)))]
       /\ rdrp' = [rdrp EXCEPT ![d] = @ \cup ReplayDrops(d, x.p, ReplayEntry(x.ent, x.se))]
       /\ dbt' = [dbt EXCEPT ![d] = [c \in Chunk |-> IF c \in ChunksOf(x.p) THEN 0 ELSE dbt[d][c]]]
       /\ lost' = [lost EXCEPT ![d] = @ \ {x.p}]
       /\ gat' = [gat EXCEPT ![d] = {g \in @ : (D_(60,
                                               ChunkPG[g.c] # x.p
                                               ,
                                               TRUE              
                                               ) /\ (
                                               ChunkPG[g.c] # x.p
                                               ))
                                                                 }]
       /\ mrecv' = [mrecv EXCEPT ![d] = mrecv[d] \ {x}]
       /\ UNCHANGED <<rot, fix, ids, wm, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, dlog, rcv, failed, priVars,
                      dataVars, leaseVars, clockVars, raftVars>>

\* A disk's log runs out of room for good, the reserve segment lent to
\* decisions included: neither the cleaner nor a checkpoint frees a segment, so
\* its store logs no decision and refuses writes (FullRefuses). Its node runs
\* on and answers peering. With "aimed" only disk 1 fills, with "aimed2" disk 2.
Fill(d) ==
    /\ d \notin full
    /\ "aimed" \in plan.f => d = 1
    /\ "aimed2" \in plan.f => d = 2
    /\ dnode[d] # 0
    /\ Fault("fill")
    /\ full' = full \cup {d}
    /\ UNCHANGED <<rot, fix, ctlVars, ep, dnode, ddisk, dhost, fmts, stale, run, rsIv, dlog, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost,
                   mrecv, gat, failed, ids, wm, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR, slew, runId,
                   frz, suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs, raftVars>>

\* A store whose log is full says so in its heartbeat, and the detector marks
\* the disk down as stalled: the next interval of every PG it is up in leaves it
\* out, and Allowed keeps it from the up mark while it stays full. Its gated
\* versions wait for its PGs to refill it elsewhere. Its log reads fine, so it
\* stays a recovery source of what it holds clean (FullSources). With
\* NoFullFail the detector ignores the stall, and the PG waits for the disk's
\* list.
FailFull(d) ==
    /\ ~Bug("NoFullFail")
    /\ d \in full
    /\ \E p \in PG : d \in UpIn(p, Cur(p))
    /\ TableRoom
    /\ MarkDisk(d, "down")
    /\ UNCHANGED <<plan, step, nodeVars, priVars, dataVars, leaseVars, clockVars, raftVars>>

\* The disks to try bringing back: the members down or in maintenance whose
\* disks are not gone.
Candidates(p) == {d \in Mem(p, Cur(p)) : (D_(63,
                                         St(p, Cur(p), d) # "up" /\ dnode[d] # 0
                                         ,
                                         TRUE                    /\ dnode[d] # 0
                                         ) /\ D_(64,
                                         St(p, Cur(p), d) # "up" /\ dnode[d] # 0
                                         ,
                                         St(p, Cur(p), d) # "up" /\ TRUE        
                                         ) /\ (
                                         St(p, Cur(p), d) # "up" /\ dnode[d] # 0
                                         ))
                                                                                }

\* A PG is stopped when its current interval has not activated and an interval
\* its peering needs has no member left.
Stopped(p) ==
    /\ ~\E a \in act : a.p = p /\ a.k = Cur(p)
    /\ \E i \in NeedIv(p, Cur(p), tbl[Len(tbl)][p].la, GU(p)) : \A d \in UpIn(p, i) : dnode[d] = 0

\* The chunks the activated peering of the current interval left unfound.
Unfound(p) == UNION {x.unf : x \in {y \in ActDecs : (D_(80,
                                                    y.p = p /\ y.k = Cur(p)
                                                    ,
                                                    TRUE    /\ y.k = Cur(p)
                                                    ) /\ D_(81,
                                                    y.p = p /\ y.k = Cur(p)
                                                    ,
                                                    y.p = p /\ TRUE        
                                                    ) /\ (
                                                    y.p = p /\ y.k = Cur(p)
                                                    ))
                                                                           }}

\* An operator gives up what a PG's intervals up to its current one k held, as
\* Ceph's mark_unfound_lost revert does. The leader commits it in the PG's
\* entry, in a new interval of the same members whose peering skips those up
\* to k, and records with k the chunks it may lose: every chunk of the PG if k
\* has not activated, since peering cannot tell which chunks the skipped
\* intervals wrote, else the chunks k's peering left unfound, which every node
\* reverts on adopting the first table that holds the record (Adopt), so that
\* peering keeps the newest version a member holds whole. It is refused while the PG has a candidate,
\* and unless the PG is stopped or k left chunks unfound. With GiveUpFound it
\* takes any activated interval and gives up every chunk; with
\* GiveUpWithCandidate it ignores candidates; with GiveUpNotStopped it takes an
\* interval that has not activated though its peering can still reach every
\* interval it needs.
GiveUpDrops(p) == IF Bug("GiveUpFound") THEN ChunksOf(p) ELSE Unfound(p)

GiveUp(p, k) ==
    LET open == ~\E a \in act : a.p = p /\ a.k = k
    IN /\ k = Cur(p)
       /\ Candidates(p) = {} \/ Bug("GiveUpWithCandidate")
       /\ \/ Stopped(p)
          \/ Unfound(p) # {}
          \/ Bug("GiveUpFound") /\ ~open
          \/ Bug("GiveUpNotStopped") /\ open
       /\ Commit([tbl[Len(tbl)] EXCEPT ![p].iv = k + 1,
                    ![p].gu = @ \cup {[k |-> k, cs |-> IF open THEN ChunksOf(p) ELSE GiveUpDrops(p), drop |-> ~open]}])
       /\ ivs' = [ivs EXCEPT ![p] = Append(@, @[k])]
       /\ UNCHANGED <<reqIv, reports, recd, plan, nodeVars, priVars, dataVars, leaseVars, clockVars, raftVars>>

GiveUpPlanned ==
    /\ step <= Len(plan.m)
    /\ plan.m[step].k = "giveup"
    /\ GiveUp(plan.m[step].p, Cur(plan.m[step].p))
    /\ step' = step + 1


\* Recovery is a write the primary orders: it reads the kept version's blocks
\* from a member that holds it, then orders a write of them to a member that
\* lists the chunk. The real write carries only the blocks no write of the
\* interval ordered before it covers, so the member's own writes of the
\* interval stay on top; the model keeps the source's versions up to the kept
\* one under their own numbers, which Content reads the same way. Neither
\* takes a version of its own: the real write is logged under rv, the newest
\* version the interval ordered before it, or the kept one, and goes only to
\* the members that list the chunk, so peering keeps or drops it with rv: rcv
\* records rv, and the copied versions go when rv drops (Uncopied). A target
\* takes it only once it logged rv, as its primary sends it a chunk's versions
\* in order and it refuses the recovery after any failed version of the
\* interval. What the read returns never changes, since the source lists
\* nothing and a new interval stops the write, so the model takes the read
\* with the write and lets "at", the newest version the primary had ordered
\* when it read, be any since it activated. With RecoveryCoversAtRead, the
\* primary picks the blocks at the read, so the writes ordered between the
\* read and the write are overwritten. The source lists nothing: the read
\* returns what its map holds, which MergeOnDropped lets hold a version above
\* the kept one of an earlier interval, mapped and dropped. A chunk no member
\* keeps anything of needs no source. With
\* RecoverFromListed, a primary that lists a chunk for what it lacks is a
\* source too, and its image holds what it logged above the kept version; with
\* RecoverNoSource, a chunk something was kept of needs none, so the write
\* clears the list with no read. With RecoveryReadOldDisk, a read for a source
\* formatted again is answered by its node's new, empty disk, and taken for the
\* kept version. The write carries the source's watermarks for the PG and its
\* resend table's entries for the chunk at or below the kept version, those
\* of overwritten versions too, and the target drops its own entries for the
\* chunk whose versions the write does not leave on it; KeepDroppedIds keeps
\* them. With RecoveryForgetsIds the write carries no entry or watermark, with
\* RecoveryLiveOnly only the entries of the versions the chunk's live map
\* reads, and with RecoveryWholeRange the source's whole table for the PG, from
\* a source other than the target.
\*
\* A member down only because its log is full is a source too, of a chunk its
\* PG's decision found (FullSources): its log reads fine. It settled nothing
\* of the decision, so a read from it serves only a chunk whose kept version
\* it holds as its newest, keeping nothing of it gated, as a replay after a
\* restart may (FullServes). With FullNoSource recovery reads from no such
\* member.
FullServes(n, p, k, e, c) ==
    /\ St(p, k, e) = "down"
    /\ e \in full
    /\ dnode[e] # 0
    /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
    /\ GatedOn(dnode[e], e, c) = {}

FullSources(n, p, c) ==
    LET k == IvAt(n, p)
    IN IF Bug("FullNoSource") \/ ~Decided(n, p, k) THEN {}
       ELSE {e \in Mem(p, k) : (D_(110,
                               c \notin TheDec(n, p, k).unf /\ FullServes(n, p, k, e, c)
                               ,
                               TRUE                         /\ FullServes(n, p, k, e, c)
                               ) /\ D_(111,
                               c \notin TheDec(n, p, k).unf /\ FullServes(n, p, k, e, c)
                               ,
                               c \notin TheDec(n, p, k).unf /\ TRUE                     
                               ) /\ (
                               c \notin TheDec(n, p, k).unf /\ FullServes(n, p, k, e, c)
                               ))
                                                                                        }

\* A chunk the decision left unfound is read, at every retry, from the disks
\* up in a past interval it peered that its interval left (FormerSources),
\* whether or not the decision heard them, as peering waits for none of them: a
\* removed member's copy may be the one left whole when rot took every member's
\* unseen. A read from it names the kept version and serves only while the disk
\* holds it as its newest, gated or not: a former that restarts gates it for
\* good, as it persists no later decision of the PG. With FormerNoSource
\* recovery reads from no such disk, and with FormerGatedNoSource from none
\* that holds the version gated.
FormerSources(n, p, c) ==
    LET k == IvAt(n, p)
    IN IF Bug("FormerNoSource") \/ ~Decided(n, p, k) THEN {}
       ELSE {e \in TheDec(n, p, k).fs[c] : (D_(117,
                                           /\ dnode[e] # 0
                                           /\ miss[e][c] = NoMiss
                                           /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
                                           /\ Bug("FormerGatedNoSource") => GatedOn(dnode[e], e, c) = {}
                                           ,
                                           /\ TRUE        
                                           /\ miss[e][c] = NoMiss
                                           /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
                                           /\ Bug("FormerGatedNoSource") => GatedOn(dnode[e], e, c) = {}
                                           ) /\ D_(118,
                                           /\ dnode[e] # 0
                                           /\ miss[e][c] = NoMiss
                                           /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
                                           /\ Bug("FormerGatedNoSource") => GatedOn(dnode[e], e, c) = {}
                                           ,
                                           /\ dnode[e] # 0
                                           /\ TRUE               
                                           /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
                                           /\ Bug("FormerGatedNoSource") => GatedOn(dnode[e], e, c) = {}
                                           ) /\ D_(119,
                                           /\ dnode[e] # 0
                                           /\ miss[e][c] = NoMiss
                                           /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
                                           /\ Bug("FormerGatedNoSource") => GatedOn(dnode[e], e, c) = {}
                                           ,
                                           /\ dnode[e] # 0
                                           /\ miss[e][c] = NoMiss
                                           /\ TRUE                                        
                                           /\ Bug("FormerGatedNoSource") => GatedOn(dnode[e], e, c) = {}
                                           ) /\ D_(120,
                                           /\ dnode[e] # 0
                                           /\ miss[e][c] = NoMiss
                                           /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
                                           /\ Bug("FormerGatedNoSource") => GatedOn(dnode[e], e, c) = {}
                                           ,
                                           /\ dnode[e] # 0
                                           /\ miss[e][c] = NoMiss
                                           /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
                                           /\ TRUE                                                      
                                           ) /\ (
                                           /\ dnode[e] # 0
                                           /\ miss[e][c] = NoMiss
                                           /\ Newest(Held(e, c)) = TheDec(n, p, k).kept[c]
                                           /\ Bug("FormerGatedNoSource") => GatedOn(dnode[e], e, c) = {}
                                           ))
                                                                                                        }

Sources(n, p, c) == UpIn(p, IvAt(n, p)) \cup FullSources(n, p, c) \cup FormerSources(n, p, c)

\* A chunk the decision left unfound is read from each member down for a full
\* log at every retry, before activation and after, and a read that serves the
\* kept version finds it, with that member its source (FullSources): a full
\* member the decision did not reach, its node slow or cut off, still serves
\* what it holds clean. Neither the decision nor activation waits for it. A read
\* that serves anything else takes the member out for the interval; the model
\* needs no record of it, as nothing settles a full member's gated versions,
\* so it serves no better later. With FullOnlyAtDecision only the decision
\* counts a full member. A read from a former disk that serves the kept
\* version finds the chunk the same way (FormerSources).
FullLate(n, p, c, d) ==
    LET k == IvAt(n, p)
        x == TheDec(n, p, k)
    IN /\ Running(n)
       /\ Leads(n, p)
       /\ Decided(n, p, k)
       /\ c \in x.unf
       /\ \/ ~Bug("FullOnlyAtDecision") /\ d \in Mem(p, k) /\ FullServes(n, p, k, d, c)
          \/ d \in FormerSources(n, p, c)
       /\ Running(dnode[d])
       /\ dec' = (dec \ {x}) \cup {[x EXCEPT !.unf = @ \ {c}]}
       /\ UNCHANGED <<ctlVars, nodeVars, pr, pv, pin, known, sf, cf, act, dataVars, leaseVars, clockVars, raftVars>>

\* A recovery write logs its copies of the chunk's versions of intervals before
\* k afresh: a bad copy of one is gone.
Rewritten(d, c, k) == rot' = [rot EXCEPT ![d] = {e \in @ : (D_(147,
                                                           e.c # c \/ IvOfV(e.v) >= k
                                                           ,
                                                           TRUE                      
                                                           ) /\ (
                                                           e.c # c \/ IvOfV(e.v) >= k
                                                           ))
                                                                                     }]

RecoverFrom(n, p, c, d, m, rv) ==
    LET k == IvAt(n, p)
        K == miss[d][c]
    IN /\ Running(n)
       /\ Leads(n, p)
       /\ pr[n][p].act
       /\ c \in ChunksOf(p)
       /\ d \in UpIn(p, k)
       /\ dnode[d] # 0
       /\ Running(dnode[d])
       /\ IvAt(dnode[d], p) = k
       /\ K # NoMiss
       /\ IvOfV(rv) # k \/ rv \in dlog[d][c]
       /\ m \in Sources(n, p, c)
       /\ \E at \in {Ver(k, 0)} \cup {v \in Ver(k, 1)..pv[n][c] : (D_(196,
                                                                  IvOfV(v) = k
                                                                  ,
                                                                  TRUE        
                                                                  ) /\ (
                                                                  IvOfV(v) = k
                                                                  ))
                                                                              } :
            LET old == Bug("RecoveryReadOldDisk") /\ dnode[m] = 0 /\ dhost[m] # 0
                s == IF old THEN ddisk[dhost[m]] ELSE m
            IN /\ dnode[s] # 0
               /\ Running(dnode[s])
               /\ \/ K = 0
                  \/ miss[s][c] = NoMiss
                  \/ s = PrimDisk(p, k) /\ Bug("RecoverFromListed")
                  \/ Bug("RecoverNoSource")
               /\ K = 0 \/ K \in dlog[s][c] \/ old \/ Bug("RecoverNoSource")
               /\ at = Ver(k, 0) \/ Bug("RecoveryCoversAtRead")
               /\ dlog' = [dlog EXCEPT ![d][c] =
                             {v \in Held(s, c) : (D_(192,
                                                 v <= K \/ Bug("RecoverFromListed")
                                                 ,
                                                 TRUE                              
                                                 ) /\ (
                                                 v <= K \/ Bug("RecoverFromListed")
                                                 ))
                                                                                   }
                             \cup {v \in dlog[d][c] : (D_(193,
                                                      IvOfV(v) = k /\ (v <= at \/ ~Bug("RecoveryCoversAtRead"))
                                                      ,
                                                      TRUE         /\ (v <= at \/ ~Bug("RecoveryCoversAtRead"))
                                                      ) /\ D_(194,
                                                      IvOfV(v) = k /\ (v <= at \/ ~Bug("RecoveryCoversAtRead"))
                                                      ,
                                                      IvOfV(v) = k /\ (TRUE                                   )
                                                      ) /\ (
                                                      IvOfV(v) = k /\ (v <= at \/ ~Bug("RecoveryCoversAtRead"))
                                                      ))
                                                                                                               }]
               /\ LET W == wm[d] \cup IF Bug("RecoveryForgetsIds") THEN {} ELSE {i \in wm[s] : (D_(158,
                                                                                               ChunkPG[Writes[i].c] = p
                                                                                               ,
                                                                                               TRUE                    
                                                                                               ) /\ (
                                                                                               ChunkPG[Writes[i].c] = p
                                                                                               ))
                                                                                                                       }
                      live == {Content(c, dlog'[d][c])[b] : b \in 1..Blocks[c]}
                      E == IF Bug("RecoveryForgetsIds") THEN {}
                           ELSE IF Bug("RecoveryLiveOnly") THEN {g \in ids[s] : (D_(161,
                                                                                g.c = c /\ g.v \in live
                                                                                ,
                                                                                TRUE    /\ g.v \in live
                                                                                ) /\ D_(162,
                                                                                g.c = c /\ g.v \in live
                                                                                ,
                                                                                g.c = c /\ TRUE        
                                                                                ) /\ (
                                                                                g.c = c /\ g.v \in live
                                                                                ))
                                                                                                       }
                           ELSE IF Bug("RecoveryWholeRange") THEN {g \in ids[s] : (D_(163,
                                                                                  s # d /\ ChunkPG[g.c] = p /\ g.v \in Held(s, g.c)
                                                                                  ,
                                                                                  TRUE  /\ ChunkPG[g.c] = p /\ g.v \in Held(s, g.c)
                                                                                  ) /\ D_(164,
                                                                                  s # d /\ ChunkPG[g.c] = p /\ g.v \in Held(s, g.c)
                                                                                  ,
                                                                                  s # d /\ TRUE             /\ g.v \in Held(s, g.c)
                                                                                  ) /\ D_(165,
                                                                                  s # d /\ ChunkPG[g.c] = p /\ g.v \in Held(s, g.c)
                                                                                  ,
                                                                                  s # d /\ ChunkPG[g.c] = p /\ TRUE                
                                                                                  ) /\ (
                                                                                  s # d /\ ChunkPG[g.c] = p /\ g.v \in Held(s, g.c)
                                                                                  ))
                                                                                                                                   }
                           ELSE {g \in ids[s] : (D_(166,
                                                g.c = c /\ g.v <= K /\ g.v \in Held(s, c)
                                                ,
                                                TRUE    /\ g.v <= K /\ g.v \in Held(s, c)
                                                ) /\ D_(167,
                                                g.c = c /\ g.v <= K /\ g.v \in Held(s, c)
                                                ,
                                                g.c = c /\ TRUE     /\ g.v \in Held(s, c)
                                                ) /\ D_(168,
                                                g.c = c /\ g.v <= K /\ g.v \in Held(s, c)
                                                ,
                                                g.c = c /\ g.v <= K /\ TRUE              
                                                ) /\ (
                                                g.c = c /\ g.v <= K /\ g.v \in Held(s, c)
                                                ))
                                                                                         }
                      own == {g \in ids[d] : (D_(169,
                                             g.c # c \/ g.v \in dlog'[d][c] \/ Bug("KeepDroppedIds")
                                             ,
                                             TRUE                                                   
                                             ) /\ (
                                             g.c # c \/ g.v \in dlog'[d][c] \/ Bug("KeepDroppedIds")
                                             ))
                                                                                                    }
                  IN /\ wm' = [wm EXCEPT ![d] = W]
                     /\ ids' = [ids EXCEPT ![d] = {g \in own \cup E : (D_(195,
                                                                      g.w \notin W
                                                                      ,
                                                                      TRUE        
                                                                      ) /\ (
                                                                      g.w \notin W
                                                                      ))
                                                                                  }]
               /\ rcv' = [rcv EXCEPT ![d][c] = [v |-> rv, k |-> k, cut |-> IF s # d \/ \A v \in dlog'[d][c] : IvOfV(v) = k THEN k ELSE @.cut]]
               /\ CarryFence(s, d)
       /\ miss' = [miss EXCEPT ![d][c] = NoMiss]
       /\ drp' = [drp EXCEPT ![d] = {g \in @ : (D_(197,
                                               g.c # c
                                               ,
                                               TRUE   
                                               ) /\ (
                                               g.c # c
                                               ))
                                                      }]
       /\ rdrp' = [rdrp EXCEPT ![d] = {g \in @ : (D_(198,
                                                 g.c # c
                                                 ,
                                                 TRUE   
                                                 ) /\ (
                                                 g.c # c
                                                 ))
                                                        }]
       /\ ldrp' = [ldrp EXCEPT ![d] = {g \in @ : (D_(199,
                                                 g.c # c
                                                 ,
                                                 TRUE   
                                                 ) /\ (
                                                 g.c # c
                                                 ))
                                                        }]
       /\ Rewritten(d, c, k)
       /\ UNCHANGED <<fix, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, persIv, dbt, lost, mrecv, gat, failed,
                      pr, pv, pin, known, dec, act, dataVars, leaseVars, clockVars, raftVars>>

Recover(n, p, c, d) ==
    /\ Running(n)
    /\ Leads(n, p)
    /\ miss[d][c] # NoMiss
    /\ \E m \in Sources(n, p, c) : RecoverFrom(n, p, c, d, m, pv[n][c])

\* A primary's copy of a recovery write onto its own disk is a gated write of
\* that disk, landing once its records are durable, and the primary may have
\* left the interval x.k it ordered the copy in by then, the copy still gated.
\* The three steps below are what such a copy does to a chunk the disk still
\* lists; one that lands to a later version before the next decision reads
\* nothing that decision reads. They change no rule of Recover, which takes the
\* copy at once, so only traces and plans that set "late" take them: each plan
\* only ci or negative configurations use whose configurations stay within the
\* time budget with them. Left off are EditPlans, HeldLiveRotPlans, LeftDownPlans,
\* ListerAnswer and SplitPlans, whose configurations they take past it,
\* AskPlans and ResendPlans, already past it, the plans a deep or heavy
\* configuration shares, and GiveUpStoppedPlans and HideClockPlans, whose
\* configurations enable none of them in any state they reach.
\* OwnCopy is x, the primary's activated decision of its current run it ordered
\* the copy under, onto its disk as x.k's primary, which x's activation listed
\* for the chunk, and on which no copy of x.k landed yet: the recovery plan
\* copies onto no other disk, once.
OwnCopy(n, c, x) ==
    /\ "late" \in plan.f
    /\ Running(n)
    /\ x \in dec
    /\ x.n = n /\ x.r = run[n] /\ c \in ChunksOf(x.p)
    /\ [p |-> x.p, k |-> x.k, r |-> x.r] \in act
    /\ ddisk[n] = PrimDisk(x.p, x.k)
    /\ c \in x.ol
    /\ rcv[ddisk[n]][c].k # x.k
    /\ miss[ddisk[n]][c] # NoMiss

\* A copy to version 0, of a chunk x kept nothing of, landing after the primary
\* took its disk's reply for a later interval still punches the chunk: the disk
\* keeps only the versions of x.k and later, the copy's own writes and those
\* over it. Like any recovery it clears a listing no later than x.k: one a
\* later decision persisted on the disk stays. Unlike Recover to a kept 0, it
\* sets no rcv: every version it leaves is of x.k or later, which the
\* decisions after rcv's cut drop as they would.
RecoverLate(n, c, x) ==
    LET d == ddisk[n]
    IN /\ OwnCopy(n, c, x)
       /\ x.kept[c] = 0
       /\ IvAt(n, x.p) > x.k
       /\ dlog' = [dlog EXCEPT ![d][c] = {v \in @ : (D_(213,
                                                    IvOfV(v) >= x.k
                                                    ,
                                                    TRUE           
                                                    ) /\ (
                                                    IvOfV(v) >= x.k
                                                    ))
                                                                   }]
       /\ ids' = [ids EXCEPT ![d] = {g \in @ : (D_(214,
                                               g.c # c \/ g.v \in dlog'[d][c]
                                               ,
                                               TRUE                          
                                               ) /\ (
                                               g.c # c \/ g.v \in dlog'[d][c]
                                               ))
                                                                             }]
       /\ miss' = IF persIv[d][x.p] <= x.k THEN [miss EXCEPT ![d][c] = NoMiss] ELSE miss
       /\ UNCHANGED <<rot, fix, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, rcv, persIv, drp, rdrp,
                      ldrp, dbt, lost, mrecv, gat, failed, wm, priVars, dataVars, leaseVars, clockVars, raftVars>>

\* Whether a decision after x keeps its copy to v, as Store.Settle keeps a
\* gated version the spec's Unkept leaves: the primary's next activated
\* decision of its run, or the newest one its disk persisted, of an interval
\* after x.k, whichever primary made it, as the disk settles its gated copy at
\* that decision once the copy's records are durable.
CopyKept(n, c, x, v) ==
    LET Y == {y \in dec : (D_(215,
                          y.n = n /\ y.p = x.p /\ y.r = run[n] /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ,
                          TRUE    /\ y.p = x.p /\ y.r = run[n] /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ) /\ D_(216,
                          y.n = n /\ y.p = x.p /\ y.r = run[n] /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ,
                          y.n = n /\ TRUE      /\ y.r = run[n] /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ) /\ D_(217,
                          y.n = n /\ y.p = x.p /\ y.r = run[n] /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ,
                          y.n = n /\ y.p = x.p /\ TRUE         /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ) /\ D_(218,
                          y.n = n /\ y.p = x.p /\ y.r = run[n] /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ,
                          y.n = n /\ y.p = x.p /\ y.r = run[n] /\ TRUE      /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ) /\ D_(219,
                          y.n = n /\ y.p = x.p /\ y.r = run[n] /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ,
                          y.n = n /\ y.p = x.p /\ y.r = run[n] /\ y.k > x.k /\ TRUE                                     
                          ) /\ (
                          y.n = n /\ y.p = x.p /\ y.r = run[n] /\ y.k > x.k /\ [p |-> x.p, k |-> y.k, r |-> y.r] \in act
                          ))
                                                                                                                        }
        y == CHOOSE y \in Y : \A z \in Y : y.k <= z.k
        k == persIv[ddisk[n]][x.p]
    IN \/ Y # {} /\ v \notin Unkept({v}, y.kept[c])
       \/ k > x.k /\ \E z \in dec : z.p = x.p /\ z.k = k /\ v \notin Unkept({v}, z.kept[c])

\* A copy to version v, read from s, mapped as RecoverFrom writes it, over the
\* disk's versions of x.k and later. Like Recover's, s is an up member of x.k
\* holding the kept version, never the primary's own disk. Of those, what a later decision dropped
\* stays dropped: Store.Settle never maps a write it dropped, and replay drops
\* it again at the marker.
CopyMaps(n, c, x, v, s) ==
    LET d == ddisk[n]
        p == x.p
        W == wm[d] \cup {i \in wm[s] : (D_(228,
                                       ChunkPG[Writes[i].c] = p
                                       ,
                                       TRUE                    
                                       ) /\ (
                                       ChunkPG[Writes[i].c] = p
                                       ))
                                                               }
        E == {g \in ids[s] : (D_(229,
                             g.c = c /\ g.v <= v /\ g.v \in Held(s, c)
                             ,
                             TRUE    /\ g.v <= v /\ g.v \in Held(s, c)
                             ) /\ D_(230,
                             g.c = c /\ g.v <= v /\ g.v \in Held(s, c)
                             ,
                             g.c = c /\ TRUE     /\ g.v \in Held(s, c)
                             ) /\ D_(231,
                             g.c = c /\ g.v <= v /\ g.v \in Held(s, c)
                             ,
                             g.c = c /\ g.v <= v /\ TRUE              
                             ) /\ (
                             g.c = c /\ g.v <= v /\ g.v \in Held(s, c)
                             ))
                                                                      }
    IN /\ OwnCopy(n, c, x)
       /\ v = x.kept[c] \/ (IvOfV(v) = x.k /\ \E r \in vers : r.c = c /\ r.v = v)
       /\ IF x.kept[c] = 0 THEN s = d
          ELSE s \in UpIn(p, x.k) /\ s # d /\ x.kept[c] \in Held(s, c)
       /\ dlog' = [dlog EXCEPT ![d][c] = {u \in dlog[s][c] \ Uncopied(s, c) : (D_(244,
                                                                              u <= v
                                                                              ,
                                                                              TRUE  
                                                                              ) /\ (
                                                                              u <= v
                                                                              ))
                                                                                    }
                                        \cup {u \in @ : (D_(245,
                                                        IvOfV(u) >= x.k
                                                        ,
                                                        TRUE           
                                                        ) /\ (
                                                        IvOfV(u) >= x.k
                                                        ))
                                                                       }]
       /\ wm' = [wm EXCEPT ![d] = W]
       /\ ids' = [ids EXCEPT ![d] = {g \in {u \in @ : (D_(247,
                                                      u.c # c \/ u.v \in dlog'[d][c]
                                                      ,
                                                      TRUE                          
                                                      ) /\ (
                                                      u.c # c \/ u.v \in dlog'[d][c]
                                                      ))
                                                                                    } \cup E : (D_(246,
                                                                                               g.w \notin W
                                                                                               ,
                                                                                               TRUE        
                                                                                               ) /\ (
                                                                                               g.w \notin W
                                                                                               ))
                                                                                                           }]
       /\ rcv' = [rcv EXCEPT ![d][c] = [v |-> v, k |-> x.k,
                                        cut |-> IF s # d \/ \A u \in dlog'[d][c] : IvOfV(u) >= x.k THEN x.k ELSE @.cut]]
       /\ drp' = [drp EXCEPT ![d] = {g \in @ : (D_(248,
                                               g.c # c \/ IvOfV(g.v) >= x.k
                                               ,
                                               TRUE                        
                                               ) /\ (
                                               g.c # c \/ IvOfV(g.v) >= x.k
                                               ))
                                                                           }]
       /\ rdrp' = [rdrp EXCEPT ![d] = {g \in @ : (D_(249,
                                                 g.c # c \/ IvOfV(g.v) >= x.k
                                                 ,
                                                 TRUE                        
                                                 ) /\ (
                                                 g.c # c \/ IvOfV(g.v) >= x.k
                                                 ))
                                                                             }]
       /\ ldrp' = [ldrp EXCEPT ![d] = {g \in @ : (D_(250,
                                                 g.c # c \/ IvOfV(g.v) >= x.k
                                                 ,
                                                 TRUE                        
                                                 ) /\ (
                                                 g.c # c \/ IvOfV(g.v) >= x.k
                                                 ))
                                                                             }]
       /\ CarryFence(s, d)
       /\ Rewritten(d, c, x.k)
       /\ UNCHANGED <<fix, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, persIv, dbt, lost, mrecv, gat,
                      failed, pr, pv, pin, known, dec, act, dataVars, leaseVars, clockVars, raftVars>>

\* A copy that CopyKept maps at that decision: the disk stays listed, the
\* decision's listing being of a later interval than the copy. A copy the
\* decision drops stays gated and goes.
RecoverOver(n, c, x, v, s) ==
    /\ CopyKept(n, c, x, v)
    /\ CopyMaps(n, c, x, v, s)
    /\ UNCHANGED miss

\* A copy of x's kept version still gated, the PG having left x.k, when its node
\* restarts: replay maps a version of an interval before the disk's persisted
\* decision, and the copy's recovered entry clears a listing no later than x.k,
\* so a disk whose newest decision is x.k's holds the kept version clean. The
\* code maps it only at replay; the step stands for it while the node may still
\* restart or reboot. With ReplayClearsLaterList it also clears a later
\* decision's listing.
RecoverReplay(n, c, x, s) ==
    LET d == ddisk[n]
    IN /\ (FaultLeft("restart") \/ FaultLeft("reboot")) /\ run[n] < MaxRestart
       /\ Cur(x.p) > x.k
       /\ persIv[d][x.p] = x.k \/ Bug("ReplayClearsLaterList")
       /\ x.kept[c] # 0
       /\ CopyMaps(n, c, x, x.kept[c], s)
       /\ miss' = [miss EXCEPT ![d][c] = NoMiss]

\* A primary that activated reports, on its next heartbeat, that every member
\* of its interval but a leaving one is up and lists nothing. The model sends
\* the report only while a member leaves, the one time the leader reads it.
ReportRecovered(n, p) ==
    LET k == IvAt(n, p)
        x == ivs[p][k]
    IN /\ Running(n)
       /\ Leads(n, p)
       /\ pr[n][p].act
       /\ x.lv # {}
       /\ Rep(n, p, k) \notin recd
       /\ \A d \in Mem(p, k) \ x.lv : St(p, k, d) = "up" /\ \A c \in ChunksOf(p) : miss[d][c] = NoMiss
       /\ recd' = recd \cup {Rep(n, p, k)}
       /\ UNCHANGED <<tbl, ivs, reqIv, reports, plan, step, nodeVars, priVars, dataVars, leaseVars,
                      clockVars, raftVars>>

\* No version of the PG waits for a member or the primary's own log.
Quiet(n, p) == ~\E r \in pend : r.n = n /\ ChunkPG[r.c] = p

\* A primary whose interval a failed version ended asks for the next once
\* nothing of the PG waits.
AskNext(n, p) ==
    LET k == IvAt(n, p)
    IN /\ Running(n)
       /\ Leads(n, p)
       /\ pr[n][p].ask
       /\ ~Bug("NeverAsk")
       /\ reqIv[p] # k
       /\ Quiet(n, p)
       /\ reqIv' = [reqIv EXCEPT ![p] = k]
       /\ UNCHANGED <<tbl, ivs, plan, step, reports, recd, nodeVars, priVars, dataVars, leaseVars, clockVars, raftVars>>

\* A restarted node that adopted a table newer than the one it restarted on
\* asks for the next interval too, a primary before it peers: the code treats
\* the first table a new process takes as the one it restarted on. It changes
\* no rule, so only traces and ci-late-ask, whose plans set "lateask", take it.
\* With "heard" too, no restart asks at once (RestartState) but here, as the leader
\* hears it: it may commit a removal in between, on a report from before the restart.
RestartAsk(n, p) ==
    LET k == IvAt(n, p)
    IN /\ "lateask" \in plan.f
       /\ Running(n)
       /\ Leads(n, p) \/ (ddisk[n] \in Mem(p, k) /\ (PrimNode(p, k) # n \/ rsIv[n][p] = k))
       /\ run[n] > 1
       /\ ~pr[n][p].act
       /\ ~Decided(n, p, k)
       /\ k = Cur(p)
       /\ reqIv[p] # k
       /\ reqIv' = [reqIv EXCEPT ![p] = k]
       /\ UNCHANGED <<tbl, ivs, plan, step, reports, recd, nodeVars, priVars, dataVars, leaseVars, clockVars, raftVars>>

\* A primary whose chunk counter ran out lets its pending writes complete,
\* then asks for a new interval.
CounterOut(n, p) ==
    LET k == IvAt(n, p)
    IN /\ Running(n)
       /\ Leads(n, p)
       /\ pr[n][p].act
       /\ reqIv[p] # k
       /\ \E x \in pin[n] : LET c == Writes[x.w].c IN
            ChunkPG[c] = p /\ IvOfV(pv[n][c]) = k /\ Cnt(pv[n][c]) = MaxCounter
       /\ Quiet(n, p)
       /\ reqIv' = [reqIv EXCEPT ![p] = k]
       /\ UNCHANGED <<tbl, ivs, plan, step, reports, recd, nodeVars, priVars, dataVars, leaseVars, clockVars, raftVars>>

-----------------------------------------------------------------------------
\* Client writes. The client sends each write to the primary of its newest
\* table, on a connection to that process; a daemon's successor reissues its
\* writes, and its connection's hello names its incarnation. A write that
\* reaches the process late is the same as one the process holds unordered,
\* so a write reaches its process when sent.

Pre(i) ==
    LET w == Writes[i]
    IN /\ w.after # 0 => wst[w.after] = 2
       /\ w.inc = 1 => dmn = 1
       /\ w.inc = 2 => dmn = 2
       /\ w.re # 0 => wst[w.re] # 2

\* The primary takes a client write tagged with an interval at least the one
\* its term began in, and a restarted primary one of the interval it restarted
\* on, which it holds until a later interval's peering; the code refuses that
\* write before its first table and holds it only while asking, which the hold
\* covers, as it only adds behaviours. Once the hello of incarnation 2 reached
\* it, it refuses every write of incarnation 1. A write sent while a version of
\* it is pending at the primary is that version's duplicate (dup).
Send(i) ==
    LET w == Writes[i]
        p == ChunkPG[w.c]
        n == PrimNode(p, Cur(p))
        P == {r.v : r \in {r \in pend : (D_(266,
                                        r.w = i /\ r.n = n
                                        ,
                                        TRUE    /\ r.n = n
                                        ) /\ D_(267,
                                        r.w = i /\ r.n = n
                                        ,
                                        r.w = i /\ TRUE   
                                        ) /\ (
                                        r.w = i /\ r.n = n
                                        ))
                                                          }}
    IN /\ wst[i] # 2
       /\ sends[i] < MaxSend
       /\ Pre(i)
       /\ n # 0
       /\ Running(n)
       /\ wst' = [wst EXCEPT ![i] = 1]
       /\ sends' = [sends EXCEPT ![i] = @ + 1]
       /\ IF /\ \/ pr[n][p].iv # 0 /\ Cur(p) >= pr[n][p].since
                \/ pr[n][p].iv = 0 /\ rsIv[n][p] = Cur(p)
             /\ w.inc = 0 \/ w.inc >= known[n][p]
          THEN /\ pin' = [pin EXCEPT ![n] = @ \cup {[w |-> i, hold |-> 0, dup |-> IF P = {} THEN 0 ELSE Max(P)]}]
               /\ known' = [known EXCEPT ![n][p] = Max({@, w.inc})]
          ELSE UNCHANGED <<pin, known>>
       /\ UNCHANGED <<ctlVars, nodeVars, pr, pv, dec, act, sf, cf, rm, vers, ackd, dmn, bad, lsrc, pend, refd, ownw,
                      leaseVars, clockVars, raftVars>>

\* The first daemon dies; its successor starts.
Die ==
    /\ "die" \in plan.f
    /\ dmn = 1
    /\ dmn' = 2
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, rm, vers, ackd, wst, sends, bad, lsrc, pend, refd, ownw,
                   leaseVars, clockVars, raftVars>>

\* With "fence", the session table that fences write 1's session, committed
\* once the client's lease ended, reaches each node at its own time; with
\* "fence1", it reaches node 1 alone, which keeps a plan within its budget. Its
\* primary then refuses the write and its members its versions, and its disk
\* drops the session's resend entries and watermark, which only take room
\* where the write is refused. A write sent before the lease ended may still
\* reach a primary that has not applied the table, which orders it unless its
\* resend table knows it; so a copy from a source holding the fence, whose
\* entries are gone, carries the table's version as a floor (CarryFence): its
\* target orders no client write until the table reaches it, and
\* FenceNotCarried lets it order first. Restart keeps sf and cf, as the code
\* must: a store keeps its floor in memory alone, so a restarted one may order
\* no client write until it holds a table at least as new as the floor it lost,
\* as the committed table a fetch brings is.
ApplyFence(n) ==
    /\ "fence" \in plan.f \/ ("fence1" \in plan.f /\ n = 1)
    /\ n \notin sf
    /\ sf' = sf \cup {n}
    /\ ids' = [ids EXCEPT ![ddisk[n]] = {g \in @ : (D_(270,
                                                   g.w # 1
                                                   ,
                                                   TRUE   
                                                   ) /\ (
                                                   g.w # 1
                                                   ))
                                                          }]
    /\ wm' = [wm EXCEPT ![ddisk[n]] = @ \ {1}]
    /\ UNCHANGED <<rot, fix, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, dlog, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv,
                   gat, failed, pr, pv, pin, known, cf, dec, act, dataVars, leaseVars, clockVars, raftVars>>

\* Whether a held or fenced write must be refused when it is ordered. One on an
\* unfound chunk is too: its primary lists the chunk, so the write would wait
\* for ever for a recovery with no source.
Fenced(n, x) ==
    LET w == Writes[x.w]
        p == ChunkPG[w.c]
    IN \/ ~Bug("FenceOnArrivalOnly") /\ w.inc # 0 /\ w.inc < known[n][p]
       \/ x.w = 1 /\ n \in sf \cup cf
       \/ ~Bug("ReorderAfterOtherPrimary") /\ x.hold # 0 /\ ~KeptPrimary(n, p, x.hold, IvAt(n, p))
       \/ ~Bug("WriteOnUnfound") /\ w.c \in TheDec(n, p, IvAt(n, p)).unf

LoggedByAll(r, logs) == \A d \in UpIn(ChunkPG[r.c], IvOfV(r.v)) : r.v \in logs[d][r.c]

\* The primary acknowledges a version to the client once every member live in
\* its interval logged it, its own record of it is durable, and it acknowledged
\* the chunk's earlier versions: the store maps committed versions in version
\* order and answers clients after, though its own records may become durable
\* out of that order, as a write covering part of a block waits for its base.
AnswerAs(r, heard) ==
    /\ r \in pend
    /\ r \notin ownw
    /\ Running(r.n)
    /\ LoggedByAll(r, dlog)
    /\ ~\E x \in pend : x.n = r.n /\ x.c = r.c /\ x.v < r.v
    /\ ackd' = ackd \cup {[c |-> r.c, v |-> r.v]}
    /\ wst' = IF heard THEN [wst EXCEPT ![r.w] = 2] ELSE wst
    /\ pend' = pend \ {r}
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, rm, vers, sends, dmn, bad, lsrc, refd, ownw, leaseVars, clockVars, raftVars>>
Answer(r) == AnswerAs(r, TRUE)

\* With "lose", the answer is lost on the way: the client never hears of it
\* and may send the write again.
LoseAnswer(r) ==
    /\ "lose" \in plan.f
    /\ AnswerAs(r, FALSE)

\* The active primary orders a client write: the chunk's next version, merged
\* on the newest version it holds that peering did not drop. A write waits while
\* any up member lists the chunk, until recovery clears its list (Degraded). The
\* primary's own: the one copy a write surely lands on is the primary's, so a
\* version logged by members that list the chunk alone, its clean copies down
\* when the next peering keeps it, would leave none clean. Another member's: a
\* version the clean copies log and that member does not is dropped by a
\* peering their being down leaves to it, beside members in maintenance, which
\* keeps one below it that they no longer hold clean. ListerOrders lets a
\* primary that lists the chunk order a whole-block write, and MergeBeforeKept
\* beside it a partial one. NoDegradedHold orders while another member lists the chunk,
\* and WriteOnLister, the rule before #116, unless the chunk has fewer than
\* min_live copies as Copies counts them.
\* A write sent again whose identity the primary's resend table knows is not
\* ordered (Reanswer); NoResendTable orders it again.
\* A partial write is not merged on a bad copy of its block (read repair
\* replaces it first); MergeOnRot merges it, the new version's block then
\* holding no version's bytes.
Order(n, x) ==
    LET w == Writes[x.w]
        c == w.c
        p == ChunkPG[c]
        k == IvAt(n, p)
        own == ddisk[n]
        cur == pv[n][c]
        v == IF IvOfV(cur) = k THEN cur + 1 ELSE Ver(k, 1)
        y == TheDec(n, p, k)
        on == IF w.whole THEN cur ELSE Newest(Held(own, c) \ y.gone[c])
        r == [c |-> c, v |-> v, w |-> x.w, on |-> on, blk |-> w.blk, n |-> n, r |-> run[n]]
        logs == [dlog EXCEPT ![own][c] = @ \cup {v}]
    IN /\ Running(n)
       /\ x \in pin[n]
       /\ Leads(n, p)
       /\ pr[n][p].act
       /\ ~pr[n][p].ask \/ Bug("OrderPastFailed")
       /\ own = PrimDisk(p, k)
       /\ ~Fenced(n, x)
       /\ sends[x.w] = 1 \/ KnownOf(n, x) = {} \/ Bug("NoResendTable")
       /\ x.w \notin wm[own]
       /\ \A d \in UpIn(p, k) :
             miss[d][c] # NoMiss =>
                IF d = own THEN Bug("ListerOrders") /\ (w.whole \/ Bug("MergeBeforeKept"))
                ELSE \/ Bug("NoDegradedHold")
                     \/ Bug("WriteOnLister") /\ Cardinality(Copies(p, k, miss, c)) >= MinLiveOf(p, k)
       /\ Cnt(v) <= MaxCounter
       /\ w.whole \/ ~Damaged(own, c, w.blk, Held(own, c) \ y.gone[c]) \/ Bug("MergeOnRot")
       /\ rot' = IF w.whole \/ ~Damaged(own, c, w.blk, Held(own, c) \ y.gone[c]) THEN rot
                 ELSE [rot EXCEPT ![own] = @ \cup {[c |-> c, b |-> w.blk, v |-> v, w |-> on]}]
       /\ pin' = [pin EXCEPT ![n] = @ \ {x}]
       /\ pv' = [pv EXCEPT ![n][c] = v]
       /\ vers' = vers \cup {r}
       /\ dlog' = logs
       /\ ids' = AddIds(own, c, v, x.w)
       /\ rm' = rm \cup {[p |-> p, c |-> c, v |-> v, e |-> ep[n], iv |-> k, from |-> n, r |-> run[n], to |-> d] :
                          d \in UpIn(p, k) \ {own}}
       /\ pend' = pend \cup {r}
       /\ ownw' = ownw \cup {r}
       /\ UNCHANGED <<fix, wm, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv, gat, failed,
                      pr, known, sf, cf, dec, act, ackd, wst, sends, dmn, bad, lsrc, refd, leaseVars, clockVars, raftVars>>

\* A write sent again that an earlier attempt took effect for is answered with
\* that attempt's version, not ordered, when the primary would order it: after
\* the same holds, and once that version is mapped, so a resend of a pending one
\* waits for its outcome. A duplicate of a pending version is answered with that
\* version's OK once it is acknowledged, whatever the primary's state by then:
\* the code holds it beside the version and answers it with the version's
\* answer, though the primary may since have adopted a table, the write been
\* fenced or the chunk degraded. A version peering dropped has left Known, so
\* its write is ordered afresh. ResendAtOnce answers before the version is
\* mapped.
\* With "lose", this answer too can be lost, while the client may send again.
ReanswerAs(n, x, heard) ==
    LET c == Writes[x.w].c
        p == ChunkPG[c]
        k == IvAt(n, p)
        own == ddisk[n]
        V == KnownOf(n, x)
    IN /\ ~Bug("NoResendTable")
       /\ Running(n)
       /\ x \in pin[n]
       /\ sends[x.w] > 1
       /\ V # {}
       /\ \/ x.dup = Max(V) /\ [c |-> c, v |-> Max(V)] \in ackd
          \/ /\ Leads(n, p)
             /\ pr[n][p].act
             /\ ~pr[n][p].ask
             /\ own = PrimDisk(p, k)
             /\ ~Fenced(n, x)
             /\ ~Degraded(p, k, c)
       /\ Max(V) \notin Gated(n, c) \/ Bug("ResendAtOnce")
       /\ pin' = [pin EXCEPT ![n] = @ \ {x}]
       /\ ackd' = ackd \cup {[c |-> c, v |-> Max(V)]}
       /\ wst' = IF heard THEN [wst EXCEPT ![x.w] = 2] ELSE wst
       /\ UNCHANGED <<ctlVars, nodeVars, pr, pv, known, sf, cf, dec, act, rm, vers, sends, dmn, bad, lsrc, pend, refd, ownw,
                      leaseVars, clockVars, raftVars>>
Reanswer(n, x) == ReanswerAs(n, x, TRUE)
\* A lost answer to the last send allowed is left out: the client could do
\* nothing with it.
LoseReanswer(n, x) ==
    /\ "lose" \in plan.f
    /\ sends[x.w] < MaxSend
    /\ ReanswerAs(n, x, FALSE)

\* A write at or below its session's watermark on the primary's disk is
\* answered stale and never ordered: its client heard an earlier attempt's
\* answer before an update trimmed it, so it takes the stale answer as final.
Stale(n, x) ==
    /\ Running(n)
    /\ x \in pin[n]
    /\ x.w \in wm[ddisk[n]]
    /\ pin' = [pin EXCEPT ![n] = @ \ {x}]
    /\ bad' = IF wst[x.w] = 2 THEN bad ELSE bad \cup {"stale"}
    /\ UNCHANGED lsrc
    /\ UNCHANGED <<ctlVars, nodeVars, pr, pv, known, sf, cf, dec, act, rm, vers, ackd, wst, sends, dmn, pend, refd, ownw,
                   leaseVars, clockVars, raftVars>>

\* With "trim", an update of a write's session, which names the oldest request
\* ID it still has outstanding, reaches a disk once the client heard the
\* write's answer: the disk removes the write's entries and raises the
\* session's watermark past it. TrimOnAnswer trims once the write is answered,
\* heard or not; NoWatermark removes the entries and keeps no watermark.
Trim(d, i) ==
    /\ "trim" \in plan.f
    /\ dnode[d] # 0
    /\ \/ wst[i] = 2
       \/ Bug("TrimOnAnswer") /\ \E y \in ackd : WOf(y.c, y.v) = i
    /\ IF Bug("NoWatermark")
       THEN /\ \E g \in ids[d] : g.w = i
            /\ UNCHANGED wm
       ELSE /\ i \notin wm[d]
            /\ wm' = [wm EXCEPT ![d] = @ \cup {i}]
    /\ ids' = [ids EXCEPT ![d] = {g \in @ : (D_(41,
                                            g.w # i
                                            ,
                                            TRUE   
                                            ) /\ (
                                            g.w # i
                                            ))
                                                   }]
    /\ UNCHANGED <<rot, fix, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, dlog, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv,
                   gat, failed, priVars, dataVars, leaseVars, clockVars, raftVars>>

\* The primary refuses a write it may not order; the client retries.
Refuse(n, x) ==
    /\ Running(n)
    /\ x \in pin[n]
    /\ Leads(n, ChunkPG[Writes[x.w].c])
    /\ pr[n][ChunkPG[Writes[x.w].c]].act
    /\ Fenced(n, x)
    /\ pin' = [pin EXCEPT ![n] = @ \ {x}]
    /\ UNCHANGED <<ctlVars, nodeVars, pr, pv, known, sf, cf, dec, act, dataVars,
                   leaseVars, clockVars, raftVars>>

\* A member accepts a write tagged with its PG's current interval.
Accepts(d, m) ==
    LET k == IvAt(dnode[d], m.p)
    IN IF Bug("CompareMemberLists") THEN UpSeq(m.p, k) = UpSeq(m.p, m.iv)
       ELSE IF Bug("CompareTableEpochs") THEN ep[dnode[d]] = m.e
       ELSE k = m.iv

\* A member logs a chunk's writes in the order its primary sent them,
\* skipping those it refuses for an interval it left. It logs none at or above a version it failed in this
\* interval, so no chunk gets a gap, unless a restart made it forget. A
\* delivered write stays in the network, so it may arrive again.
Deliver(m) ==
    LET d == m.to
        logs == [dlog EXCEPT ![d][m.c] = @ \cup {m.v}]
        r == CHOOSE x \in vers : x.c = m.c /\ x.v = m.v /\ x.n = m.from /\ x.r = m.r
    IN /\ dnode[d] # 0
       /\ Running(dnode[d])
       /\ d \notin full
       /\ m.v \notin dlog[d][m.c]
       /\ Accepts(d, m)
       /\ [c |-> m.c, v |-> m.v] \notin failed[d]
       /\ r.w # 1 \/ dnode[d] \notin sf
       /\ \/ Bug("LogOutOfOrder")
          \/ \A m2 \in rm : (/\ m2.to = d /\ m2.c = m.c /\ m2.from = m.from /\ m2.r = m.r
                             /\ m2.v < m.v /\ Accepts(d, m2))
                              => \/ m2.v \in dlog[d][m.c]
                                 \/ Bug("LogPastFailed") /\ [c |-> m.c, v |-> m2.v] \in failed[d]
       /\ dlog' = logs
       /\ ids' = AddIds(d, m.c, m.v, r.w)
       /\ bad' = IF IvAt(dnode[d], m.p) > m.iv THEN bad \cup {"late"} ELSE bad
       /\ UNCHANGED lsrc
       /\ UNCHANGED <<rot, fix, wm, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv, gat, failed,
                      priVars, rm, vers, ackd, wst, sends, dmn, pend, refd, ownw, leaseVars, clockVars, raftVars>>

\* The primary's own record of a version it ordered becomes durable, in the run
\* that ordered it, since a restart forgets the rest, in any order.
OwnLogged(r) ==
    /\ r \in ownw
    /\ Running(r.n)
    /\ ownw' = ownw \ {r}
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, rm, vers, ackd, wst, sends, dmn, bad, lsrc, pend, refd,
                   leaseVars, clockVars, raftVars>>

\* The primary hears a member refuse the version m carries. If it has yet to
\* answer the version, it refuses its client and those of the chunk's later
\* versions, whose bytes may rest on it, and the interval it was ordered in ends;
\* peering decides whether they stay. A version already answered changes nothing.
RefusalHeard(m) ==
    LET r == CHOOSE x \in vers : x.c = m.c /\ x.v = m.v /\ x.n = m.from /\ x.r = m.r
    IN /\ LET out == IF r \notin pend THEN {}
                      ELSE IF Bug("FailOnlyOne") THEN {r}
                      ELSE {x \in pend : (D_(76,
                                         x.n = m.from /\ x.r = m.r /\ x.c = m.c /\ x.v >= m.v
                                         ,
                                         TRUE         /\ x.r = m.r /\ x.c = m.c /\ x.v >= m.v
                                         ) /\ D_(77,
                                         x.n = m.from /\ x.r = m.r /\ x.c = m.c /\ x.v >= m.v
                                         ,
                                         x.n = m.from /\ TRUE      /\ x.c = m.c /\ x.v >= m.v
                                         ) /\ D_(78,
                                         x.n = m.from /\ x.r = m.r /\ x.c = m.c /\ x.v >= m.v
                                         ,
                                         x.n = m.from /\ x.r = m.r /\ TRUE      /\ x.v >= m.v
                                         ) /\ D_(79,
                                         x.n = m.from /\ x.r = m.r /\ x.c = m.c /\ x.v >= m.v
                                         ,
                                         x.n = m.from /\ x.r = m.r /\ x.c = m.c /\ TRUE      
                                         ) /\ (
                                         x.n = m.from /\ x.r = m.r /\ x.c = m.c /\ x.v >= m.v
                                         ))
                                                                                             }
          IN /\ pend' = pend \ out
             /\ refd' = refd \cup out
       /\ pr' = IF r \in pend /\ pr[m.from][m.p].iv = m.iv
                THEN [pr EXCEPT ![m.from][m.p].ask = TRUE] ELSE pr
       /\ UNCHANGED <<rot, fix, ids, wm, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, dlog, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv, gat,
                      pv, pin, known, sf, cf, dec, act, rm, vers, ackd, wst, sends, dmn, bad, lsrc, ownw,
                      leaseVars, now, raw, boot, rawR, bootR, slew, runId, frz, suspAt, rstAt,
                      rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs, raftVars>>

\* A member refuses a version m carries, of its current interval, and records it
\* failed.
Refused(m) ==
    /\ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    /\ failed' = [failed EXCEPT ![m.to] = @ \cup {[c |-> m.c, v |-> m.v]}]
    /\ RefusalHeard(m)

\* A member refuses a version of its current interval it has not logged, or
\* fails to log it.
MemberFail(m) ==
    /\ dnode[m.to] # 0
    /\ Running(dnode[m.to])
    /\ m.v \notin dlog[m.to][m.c]
    /\ IvAt(dnode[m.to], m.p) = m.iv
    /\ Fault("mfail")
    /\ Refused(m)

\* A member whose log is full refuses a version of its current interval, with
\* no fault of its own: the store fails writes it has no room for.
FullRefuses(m) ==
    /\ m.to \in full
    /\ dnode[m.to] # 0
    /\ Running(dnode[m.to])
    /\ m.v \notin dlog[m.to][m.c]
    /\ IvAt(dnode[m.to], m.p) = m.iv
    /\ UNCHANGED faults
    /\ Refused(m)

\* A member that moved on to a later interval of the PG refuses a version of an
\* earlier one, logged or not, as it accepts only its current interval's, and
\* the primary hears the refusal as any other, maybe after the member went down.
\* A node formatted since refuses so what the primary sends its old disk too, as
\* the old disk's address is the node's. The member records no failure: that
\* interval is over for it. Every plan that moves a member on while a write is in
\* flight reaches it, which takes the liveness configurations past their time
\* budget, so only traces and the plans that set "past", those whose
\* configurations stay within it, take it.
PastRefuses(m) ==
    /\ "past" \in plan.f
    /\ dhost[m.to] # 0
    /\ IvAt(dhost[m.to], m.p) > m.iv
    /\ RefusalHeard(m)
    /\ UNCHANGED <<failed, faults>>

\* The node of a disk formatted again still holds a table with the old disk in
\* the interval. It is no member of that interval, so it refuses what the
\* primary sends the old disk, needing no fault of its own.
GoneRefuses(m) ==
    /\ dnode[m.to] = 0 \/ Bug("GoneWhileUp")
    /\ dhost[m.to] # 0
    /\ Running(dhost[m.to])
    /\ IvAt(dhost[m.to], m.p) = m.iv
    /\ Refused(m)
    /\ UNCHANGED faults

\* It refuses a recovery write for the old disk too. As a failed version does,
\* the refusal ends the interval at the primary, which refuses the chunk's
\* versions ordered after the recovery write, and the next interval recovers
\* the chunk.
GoneRefusesRecovery(n, c, d) ==
    LET p == ChunkPG[c]
        k == IvAt(n, p)
    IN /\ Running(n)
       /\ Leads(n, p)
       /\ pr[n][p].act
       /\ d \in UpIn(p, k)
       /\ miss[d][c] # NoMiss
       /\ dnode[d] = 0
       /\ dhost[d] # 0
       /\ Running(dhost[d])
       /\ IvAt(dhost[d], p) = k
       /\ \E at \in {Ver(k, 0)} \cup {v \in Ver(k, 1)..pv[n][c] : (D_(148,
                                                                  IvOfV(v) = k
                                                                  ,
                                                                  TRUE        
                                                                  ) /\ (
                                                                  IvOfV(v) = k
                                                                  ))
                                                                              } :
            LET out == {x \in pend : (D_(128,
                                     x.n = n /\ x.r = run[n] /\ x.c = c /\ x.v > at
                                     ,
                                     TRUE    /\ x.r = run[n] /\ x.c = c /\ x.v > at
                                     ) /\ D_(129,
                                     x.n = n /\ x.r = run[n] /\ x.c = c /\ x.v > at
                                     ,
                                     x.n = n /\ TRUE         /\ x.c = c /\ x.v > at
                                     ) /\ D_(130,
                                     x.n = n /\ x.r = run[n] /\ x.c = c /\ x.v > at
                                     ,
                                     x.n = n /\ x.r = run[n] /\ TRUE    /\ x.v > at
                                     ) /\ D_(131,
                                     x.n = n /\ x.r = run[n] /\ x.c = c /\ x.v > at
                                     ,
                                     x.n = n /\ x.r = run[n] /\ x.c = c /\ TRUE    
                                     ) /\ (
                                     x.n = n /\ x.r = run[n] /\ x.c = c /\ x.v > at
                                     ))
                                                                                   }
            IN /\ pend' = pend \ out
               /\ refd' = refd \cup out
       /\ pr' = [pr EXCEPT ![n][p].ask = TRUE]
       /\ UNCHANGED <<ctlVars, nodeVars, pv, pin, known, sf, cf, dec, act, rm, vers, ackd, wst, sends, dmn, bad, lsrc, ownw,
                      leaseVars, clockVars, raftVars>>

\* A version's record on the primary's own log fails before it is durable, by a
\* disk error or a crash, after it went out to members, while the primary is
\* still in its interval or has not decided its next one: peering answers only
\* once a disk's records are durable or failed. The primary refuses
\* its client and ends the interval. A version already refused to its client,
\* as a member refused an earlier one (Refused), fails as a pending one does.
\* A node that adopted a table where it no longer leads the PG refused the
\* client and gated the version (Adopt); its record fails until a later
\* interval of the PG is decided. Only the newest
\* version on its log fails: a record that fails below a later logged one,
\* reported as held whole up to the failure, is not modelled. A full log fails
\* it with no fault of its own, as FullRefuses a member's.
OwnFail(n, r) ==
    LET p == ChunkPG[r.c]
        own == ddisk[n]
        g == [c |-> r.c, v |-> r.v]
    IN /\ r.n = n
       /\ r \in ownw
       /\ Running(n)
       /\ \/ /\ r \in pend \cup refd
             /\ \/ pr[n][p].iv = IvOfV(r.v)
                \/ ~Decided(n, p, pr[n][p].iv)
             /\ Leads(n, p)
          \/ /\ g \in gat[own]
             /\ ~\E x \in dec : x.p = p /\ x.k > IvOfV(r.v)
       /\ Newest(dlog[own][r.c]) = r.v
       /\ \/ own \in full /\ UNCHANGED faults
          \/ Fault("ownfail")
       /\ dlog' = [dlog EXCEPT ![own][r.c] = @ \ {r.v}]
       /\ ids' = [ids EXCEPT ![own] = {x \in @ : (D_(159,
                                                 x.c # r.c \/ x.v # r.v
                                                 ,
                                                 TRUE                  
                                                 ) /\ (
                                                 x.c # r.c \/ x.v # r.v
                                                 ))
                                                                       }]
       /\ gat' = [gat EXCEPT ![own] = @ \ {g}]
       /\ pend' = pend \ {r}
       /\ refd' = refd \ {r}
       /\ ownw' = ownw \ {r}
       /\ pr' = IF Leads(n, p) THEN [pr EXCEPT ![n][p].ask = TRUE] ELSE pr
       /\ UNCHANGED <<rot, fix, wm, ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv, failed,
                      pv, pin, known, sf, cf, dec, act, rm, vers, ackd, wst, sends, dmn, bad, lsrc,
                      leaseVars, now, raw, boot, rawR, bootR, slew, runId, frz, suspAt, rstAt,
                      rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs, raftVars>>

-----------------------------------------------------------------------------
\* Leases with expiry left open (Clocks = FALSE). A grant sets the holder's
\* lease, and a lapse ends both, so a holder never outlives its grant.

CanGrant(g, h) ==
    /\ ~rw[g]
    /\ \/ ep[h] >= ep[g]
       \/ Bug("FreshGrantNoTableCheck") /\ ~GrantLive(g, h)

NewEp(g, h) ==
    IF GrantLive(g, h) /\ ~gr[g][h].fg THEN gr[g][h].ep
    ELSE IF Bug("NoEpochBump") /\ ~gr[g][h].fg THEN gr[g][h].ep
    ELSE gr[g][h].ep + 1

OpenGrant(g, h) ==
    /\ ~Clocks
    /\ Needs(h, g)
    /\ CanGrant(g, h)
    /\ ~(GrantLive(g, h) /\ hl[h][g].has /\ ~gr[g][h].fg)
    /\ gr' = [gr EXCEPT ![g][h] = [@ EXCEPT !.ep = NewEp(g, h), !.live = TRUE, !.fg = FALSE]]
    /\ hl' = [hl EXCEPT ![h][g] = [@ EXCEPT !.has = TRUE, !.ep = NewEp(g, h)]]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, rw, clockVars, raftVars>>

\* The restart wait outlasts every grant the node forgot, and the node
\* answers no peering during it, so with lease expiry left open a restart
\* lapses them at once (Restart). Without the wait they lapse on their own.
OpenLapse(g, h) ==
    /\ ~Clocks
    /\ gr[g][h].live
    /\ gr[g][h].fg
    /\ gr' = [gr EXCEPT ![g][h].live = FALSE]
    /\ hl' = [hl EXCEPT ![h][g].has = FALSE]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, rw, clockVars, raftVars>>

-----------------------------------------------------------------------------
\* Leases with two clocks per node (Clocks = TRUE). Messages on a pair whose
\* network is "ok" are delivered when sent, so time passes only when no
\* message or due request waits; on a "slow" pair they wait any time, and on
\* a "cut" pair they are lost.

PairUp(h, g) == net[h][g] # "cut"
PairOK(h, g) == net[h][g] = "ok" /\ Running(h) /\ Running(g)

AskDue(h, g) ==
    LET x == hl[h][g] IN
    /\ Needs(h, g)
    /\ ~rw[h]
    /\ ~rq[h][g].on
    /\ ~gm[g][h].on
    /\ lastAsk[h][g] < now
    /\ \/ ~x.w
       \/ x.B = 0 /\ raw[h] - x.w1r >= RateGap * 1000
       \/ x.B # 0 /\ ~LeaseOK(h, g)
       \/ now >= lastAsk[h][g] + HB

HbDue(g, h) == gr[g][h].on /\ now >= lastHb[g][h] + HB

WaitOver(n) ==
    /\ raw[n] - rstAt[n].r >= L1000
    /\ boot[n] - rstAt[n].b >= L1000

\* On an "ok" pair, a message is due as soon as its receiver runs, and a
\* request or heartbeat as soon as its sender does.
Urgent ==
    \E h, g \in Node :
       \/ net[h][g] = "ok" /\
          \/ rq[h][g].on /\ Running(g)
          \/ gm[g][h].on /\ Running(h)
          \/ hbm[g][h].on /\ Running(h)
          \/ AskDue(h, g) /\ Running(h)
          \/ HbDue(g, h) /\ Running(g)
       \/ rw[h] /\ Running(h) /\ WaitOver(h)

\* Ceil(10^k * a, b) by long division, one decimal digit at a time: TLC's
\* integers are 32-bit, and PPM * a overflows once a window spans 21 ms of
\* readings, where no product here passes 10 * b or 10^k * (a \div b).
RECURSIVE CeilScaled(_, _, _)
CeilScaled(a, b, k) ==
    IF k = 0 THEN Ceil(a, b) ELSE 10^k * (a \div b) + CeilScaled(10 * (a % b), b, k - 1)

\* a * k > PPM * b, without forming either product, from a * k split as
\* PPM * q + r with 0 <= r < 2 * PPM, for a, k and b of any sign.
OverPPM(a, k, b) ==
    LET a1 == a \div 1000
        a0 == a % 1000
        k1 == k \div 1000
        k0 == k % 1000
        m == a1 * k0 + a0 * k1
    IN a1 * k1 + m \div 1000 + Ceil(1000 * (m % 1000) + a0 * k0, PPM) > b

\* The bound on the grantor's raw rate over the holder's, from the window's
\* first grant and this one, in parts per million, rounded up. A ratio of 200
\* or more, which gives no lease and only a frozen holder sees, is kept at
\* 200, so that every product of a bound fits TLC's integers.
Bound(x, s, gx) ==
    IF s - x.w1r <= 0 THEN x.B
    ELSE IF gx - x.w1g <= 0 THEN 1
    ELSE IF (gx - x.w1g) \div (s - x.w1r) >= 200 THEN 200 * PPM
    ELSE CeilScaled(gx - x.w1g, s - x.w1r, 6)

Margin(B) ==
    IF Bug("MarginExact") THEN Max({DriftPPM, PPM - CeilScaled(PPM, Max({B, PPM}), 6)})
    ELSE IF Bug("WidenPastTwoDrift") THEN DriftPPM + Max({0, B - (PPM + 2 * DriftPPM)})
    ELSE DriftPPM + Max({0, B - (PPM + DriftPPM \div 2)})

\* The step check: the grantor's raw clock moved further since the last grant
\* than the margin of the lease taken from it allows. A grant that gave no
\* lease, before the first bound, has nothing to check, and a margin of a
\* whole lease or more allows any move.
Trips(x, gx, r) ==
    /\ x.lg
    /\ x.a \/ Bug("CheckBeforeBound")
    /\ IF Bug("StepHalfDrift") THEN OverPPM(x.as - r, PPM + DriftPPM \div 2, x.ag - gx)
       ELSE OverPPM(gx - x.ag, Max({0, PPM - x.am}), r - x.as)

\* A window restarts at a new run ID, which every process start and reboot
\* draws, or a raw reading below the last.
NewWindow(x, m) ==
    \/ ~x.w
    \/ m.rn # x.rn /\ ~Bug("NoRunWindow")
    \/ m.x < x.lastg

\* Ending every lease and window: on Resumed, or a step-check trip.
EndAll(h) == [hl EXCEPT ![h] = [g \in Node |-> [NoWin EXCEPT !.ep = hl[h][g].ep]]]

\* Whether grant or heartbeat m from g trips the holder's step check.
GrantTrips(h, g, m) ==
    ~Bug("NoStepCheck") /\ (hl[h][g].rn = m.rn \/ Bug("NoRunWindow")) /\ Trips(hl[h][g], m.x, raw[h])
HbTrips(h, g, m) == ~Bug("StepOnGrantsOnly") /\ GrantTrips(h, g, m)

\* A trip on a pair a fault touched ends the holder's other leases too, so
\* property 10 no longer holds for its other pairs.
Detected(h, g, trip) ==
    IF trip /\ dirty[h][g] THEN [dirty EXCEPT ![h] = [x \in Node |-> TRUE]] ELSE dirty

\* The holder's leases after grant m from g: the step check, then the window,
\* the bound, the margin and the lease, taken only once there is a bound. A
\* grant arriving more than rate_window of the holder's raw clock after the
\* last one starts a new window too.
AfterGrant(h, g, m) ==
    LET x == hl[h][g]
        r == raw[h]
        trip == GrantTrips(h, g, m)
        nw == NewWindow(x, m) \/ r - x.lr > RateWindow * 1000
        B == IF nw THEN 0 ELSE Bound(x, m.s, m.x)
        mg == IF B = 0 THEN DriftPPM ELSE Margin(B)
        lease == (B # 0 \/ Bug("LeaseBeforeBound")) /\ mg < MaxMargin
    IN IF trip THEN EndAll(h)
       ELSE [hl EXCEPT ![h][g] =
              [w |-> TRUE,
               w1s |-> IF nw THEN m.s ELSE x.w1s, w1r |-> IF nw THEN r ELSE x.w1r,
               w1g |-> IF nw THEN m.x ELSE x.w1g, B |-> B,
               lg |-> TRUE, a |-> lease, as |-> m.s, asB |-> m.sB, ag |-> m.x, am |-> mg,
               ep |-> m.ep, lastg |-> m.x, lr |-> r, has |-> FALSE, rn |-> m.rn]]

\* The holder's leases after a heartbeat m from g, which carries g's raw clock
\* and run ID. A heartbeat that starts a new window also ends the lease from
\* g's previous run: the step check spans no runs, so it cannot show that the
\* holder stood still meanwhile.
AfterHb(h, g, m) ==
    LET x == hl[h][g]
    IN IF HbTrips(h, g, m) THEN EndAll(h)
       ELSE IF NewWindow(x, m) /\ (x.w \/ x.a)
       THEN [hl EXCEPT ![h][g] = [@ EXCEPT !.w = FALSE, !.B = 0, !.lastg = m.x,
                                           !.a = @ /\ Bug("KeepLeaseOnNewRun")]]
       ELSE [hl EXCEPT ![h][g].lastg = Max({m.x, x.lastg})]

\* A grant the grantor gives now, answering a request sent at holder clock
\* readings s and sB.
GrantMsg(g, h, s, sB) == [on |-> TRUE, x |-> raw[g], rn |-> runId[g], ep |-> NewEp(g, h),
                          s |-> s, sB |-> sB]
Granted(g, h) == [gr EXCEPT ![g][h] = [ep |-> NewEp(g, h), live |-> FALSE, fg |-> FALSE, on |-> TRUE,
                                       tR |-> raw[g], tB |-> boot[g]]]

HbMsg(g) == [Off EXCEPT !.on = TRUE, !.x = raw[g], !.rn = runId[g]]

\* The round trips and heartbeats due at one instant on "ok" pairs all happen
\* before time passes; they run in the order of their pairs (holder, grantor).
Due(h, g) == PairOK(h, g) /\ (AskDue(h, g) \/ HbDue(g, h))
First(h, g) == \A h2, g2 \in Node : (h2 * 16 + g2 < h * 16 + g) => ~Due(h2, g2)

\* On an "ok" pair a request, its grant and its arrival take no time, so the
\* round trip is one step.
RoundTrip(h, g) ==
    /\ Clocks
    /\ PairOK(h, g)
    /\ AskDue(h, g)
    /\ First(h, g)
    /\ lastAsk' = [lastAsk EXCEPT ![h][g] = now]
    /\ hs' = IF hs[h][g] = -1 /\ ~dirty[h][g] THEN [hs EXCEPT ![h][g] = now] ELSE hs
    /\ IF CanGrant(g, h)
       THEN /\ gr' = Granted(g, h)
            /\ hl' = AfterGrant(h, g, GrantMsg(g, h, raw[h], boot[h]))
            /\ dirty' = Detected(h, g, GrantTrips(h, g, GrantMsg(g, h, raw[h], boot[h])))
            /\ lastHb' = [lastHb EXCEPT ![g][h] = now]
       ELSE /\ dirty' = [dirty EXCEPT ![h][g] = TRUE]
            /\ UNCHANGED <<gr, hl, lastHb>>
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, rw, now, raw, boot, rawR, bootR, slew,
                   runId, frz, suspAt, rstAt, rq, gm, hbm, net, arrived, faults, raftVars>>

\* On an "ok" pair a heartbeat arrives as it is sent.
Beat(g, h) ==
    /\ Clocks
    /\ PairOK(h, g)
    /\ HbDue(g, h)
    /\ First(h, g)
    /\ hl' = AfterHb(h, g, HbMsg(g))
    /\ dirty' = Detected(h, g, HbTrips(h, g, HbMsg(g)))
    /\ lastHb' = [lastHb EXCEPT ![g][h] = now]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, gr, rw, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, rq, gm, hbm, lastAsk, net, arrived, hs,
                   faults, raftVars>>

\* On a "slow" pair, or to or from a stopped node, each message is its own
\* step and may wait any time.
Ask(h, g) ==
    /\ Clocks
    /\ Running(h)
    /\ PairUp(h, g)
    /\ ~PairOK(h, g)
    /\ AskDue(h, g)
    /\ rq' = [rq EXCEPT ![h][g] = [Off EXCEPT !.on = TRUE, !.s = raw[h], !.sB = boot[h]]]
    /\ lastAsk' = [lastAsk EXCEPT ![h][g] = now]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, gm, hbm, lastHb, net, arrived, dirty, hs, faults,
                   raftVars>>

\* The grantor grants once the holder reported a table at least as new as its
\* own; a grant after a lapse or a restart takes a new support epoch.
Grant(g, h) ==
    /\ Clocks
    /\ rq[h][g].on
    /\ Running(g)
    /\ PairUp(h, g)
    /\ CanGrant(g, h)
    /\ gr' = Granted(g, h)
    /\ gm' = [gm EXCEPT ![g][h] = GrantMsg(g, h, rq[h][g].s, rq[h][g].sB)]
    /\ rq' = [rq EXCEPT ![h][g] = Off]
    /\ lastHb' = [lastHb EXCEPT ![g][h] = now]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, hl, rw, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, hbm, lastAsk, net, arrived, dirty, hs, faults,
                   raftVars>>

GrantRefused(g, h) ==
    /\ Clocks
    /\ rq[h][g].on
    /\ Running(g)
    /\ ~CanGrant(g, h)
    /\ rq' = [rq EXCEPT ![h][g] = Off]
    /\ dirty' = [dirty EXCEPT ![h][g] = TRUE]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, gm, hbm, lastAsk, lastHb, net, arrived, hs,
                   faults, raftVars>>

SendHb(g, h) ==
    /\ Clocks
    /\ Running(g)
    /\ PairUp(h, g)
    /\ ~PairOK(h, g)
    /\ HbDue(g, h)
    /\ hbm' = [hbm EXCEPT ![g][h] = HbMsg(g)]
    /\ lastHb' = [lastHb EXCEPT ![g][h] = now]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, rq, gm, lastAsk, net, arrived, dirty, hs,
                   faults, raftVars>>

\* arrived[h] holds the grantors whose messages waited for h across a stop in
\* place; h reads again once it has handled all of them.
RecvGrant(h, g) ==
    /\ Clocks
    /\ gm[g][h].on
    /\ Running(h)
    /\ PairUp(h, g)
    /\ gm' = [gm EXCEPT ![g][h] = Off]
    /\ arrived' = IF hbm[g][h].on THEN arrived ELSE [arrived EXCEPT ![h] = @ \ {g}]
    /\ hl' = AfterGrant(h, g, gm[g][h])
    /\ dirty' = Detected(h, g, GrantTrips(h, g, gm[g][h]))
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, gr, rw, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, rq, hbm, lastAsk, lastHb, net, hs,
                   faults, raftVars>>

RecvHb(h, g) ==
    /\ Clocks
    /\ hbm[g][h].on
    /\ Running(h)
    /\ PairUp(h, g)
    /\ hbm' = [hbm EXCEPT ![g][h] = Off]
    /\ arrived' = IF gm[g][h].on THEN arrived ELSE [arrived EXCEPT ![h] = @ \ {g}]
    /\ hl' = AfterHb(h, g, hbm[g][h])
    /\ dirty' = Detected(h, g, HbTrips(h, g, hbm[g][h]))
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, gr, rw, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, rq, gm, lastAsk, lastHb, net, hs,
                   faults, raftVars>>

EndWait(n) ==
    /\ Clocks
    /\ rw[n]
    /\ Running(n)
    /\ WaitOver(n)
    /\ rw' = [rw EXCEPT ![n] = FALSE]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, gr, hl, clockVars, raftVars>>

\* Real time advances to the next time something is due.
Deadlines ==
    {HB * (now \div HB + 1)}
    \cup {IF hl[h][g].a THEN HolderEnd(h, g) ELSE Infinity : h, g \in Node}
    \cup {IF gr[g][h].on THEN GrantEnd(g, h) ELSE Infinity : g, h \in Node}
    \cup {IF rw[n] THEN Max({Until(L1000 - (raw[n] - rstAt[n].r), RateRaw(n)),
                             Until(L1000 - (boot[n] - rstAt[n].b), RateBoot(n))})
          ELSE Infinity : n \in Node}
    \cup {IF hl[h][g].w /\ hl[h][g].B = 0
          THEN Until(RateGap * 1000 - (raw[h] - hl[h][g].w1r), RateRaw(h)) ELSE Infinity : h, g \in Node}
    \cup {IF lastAsk[h][g] >= 0 THEN lastAsk[h][g] + HB ELSE Infinity : h, g \in Node}
    \cup {IF lastHb[g][h] >= 0 THEN lastHb[g][h] + HB ELSE Infinity : g, h \in Node}



-----------------------------------------------------------------------------
\* Faults

\* The nodes faults hit: in a handover of PG 2, its primary (node 2) and its
\* grantor (node 3). In a Raft plan, partitions cut the first leader's links.
Target(n) == "stale2" \in plan.f => n \in {2, 3}

\* A node cut off from the control plane still reaches its peers but adopts
\* no new table: node 2 from the start with "stale2", or from any time with
\* "isolate2".
Isolate(n) ==
    /\ n = 2
    /\ "isolate2" \in plan.f
    /\ stale = {}
    /\ stale' = {n}
    /\ UNCHANGED <<rot, fix, ids, wm, ctlVars, ep, dnode, ddisk, dhost, fmts, full, run, rsIv, dlog, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv, gat, failed,
                   priVars, dataVars, leaseVars, clockVars, raftVars>>

Taint(n) ==[h \in Node |-> [g \in Node |-> dirty[h][g] \/ h = n \/ g = n]]

\* A suspend stops the raw clock while CLOCK_BOOTTIME gains the sleep.
Suspend(n) ==
    /\ Clocks
    /\ Running(n)
    /\ Fault("susp")
    /\ frz' = [frz EXCEPT ![n] = "susp"]
    /\ suspAt' = [suspAt EXCEPT ![n] = boot[n]]
    /\ dirty' = Taint(n)
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
                   slew, runId, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived, hs, raftVars>>

\* On resume CLOCK_BOOTTIME has gained the sleep, possibly up to 1 s short,
\* and the loop delivers Resumed, which ends every lease the node holds and
\* draws a new run ID. With "hide", a sleep under 1 s may gain nothing and
\* deliver no Resumed, as when the kernel counts it in whole seconds; as every
\* suspend here lasts whole seconds, one of exactly 1 s stands for it.
Wake(n) ==
    /\ Clocks
    /\ frz[n] = "susp"
    /\ boot[n] - suspAt[n] > 1
    /\ \/ /\ \E cut \in {0, Min({boot[n] - suspAt[n] - 1, HB * 1000})} :
               boot' = [boot EXCEPT ![n] = @ - cut]
          /\ hl' = IF Bug("NoEndOnResume") THEN hl ELSE EndAll(n)
          /\ runId' = [runId EXCEPT ![n] = @ + 1]
       \/ /\ "hide" \in plan.f
          /\ boot[n] - suspAt[n] <= HB * bootR[n]
          /\ boot' = [boot EXCEPT ![n] = suspAt[n]]
          /\ UNCHANGED <<hl, runId>>
    /\ frz' = [frz EXCEPT ![n] = "run"]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, gr, rw, now, raw, rawR, bootR, slew,
                   suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs,
                   faults, raftVars>>

\* A VM pause freezes every clock; "pause" changes the VMClock marker, "stop"
\* (a kvm-clock guest stopped in place) does not. With "stop2", only the
\* holder, node 2, stops in place, and only its grantor, node 3, pauses.
Freeze(n, kind) ==
    /\ Clocks
    /\ Running(n)
    /\ "stop2" \in plan.f => (kind = "stop") = (n = 2)
    /\ Fault(kind)
    /\ frz' = [frz EXCEPT ![n] = kind]
    /\ dirty' = Taint(n)
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
                   slew, runId, suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived, hs,
                   raftVars>>

\* A paused VM continues. After a marker change the loop delivers Resumed,
\* which ends the node's leases and draws a new run ID.
\* After a stop in place, the messages queued for it arrive ahead of any
\* request sent after them. The model leaves out a stop in place that no
\* queued grantor message spans (docs/design/roadmap.md, open question on kvm-clock
\* stops).
Thaw(n) ==
    /\ Clocks
    /\ frz[n] \in {"pause", "stop"}
    /\ frz[n] = "stop" =>
         \A g \in Node : LeaseOK(n, g) => (hbm[g][n].on \/ gm[g][n].on)
    /\ frz' = [frz EXCEPT ![n] = "run"]
    /\ hl' = IF frz[n] = "pause" /\ ~Bug("NoEndOnResume") THEN EndAll(n) ELSE hl
    /\ runId' = IF frz[n] = "pause" THEN [runId EXCEPT ![n] = @ + 1] ELSE runId
    /\ arrived' = [arrived EXCEPT ![n] =
                     IF frz[n] = "stop" THEN {g \in Node : (D_(1,
                                                           hbm[g][n].on \/ gm[g][n].on
                                                           ,
                                                           TRUE                       
                                                           ) /\ (
                                                           hbm[g][n].on \/ gm[g][n].on
                                                           ))
                                                                                      } ELSE {}]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, gr, rw, now, raw, boot, rawR, bootR,
                   slew, suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, dirty, hs,
                   faults, raftVars>>

\* A grantor's raw rate steps up by lease_drift / 2. The margin's headroom
\* bounds the total rise after measurement, not the number of steps: a step
\* on a rate already stepped passes it, and the holder's step check
\* may then end its leases, so it taints the node's pairs.
RateStep(n) ==
    /\ Clocks
    /\ Fault("step")
    /\ rawR' = [rawR EXCEPT ![n] = @ + Drift \div 2 - 1]
    /\ bootR' = [bootR EXCEPT ![n] = @ + Drift \div 2 - 1]
    /\ dirty' = IF rawR[n] \in PlanRates(n) THEN dirty ELSE Taint(n)
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, now, raw, boot, slew,
                   runId, frz, suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived,
                   hs, raftVars>>

NetFault(h, g, to) ==
    /\ Clocks
    /\ h < g
    /\ net[h][g] # to
    /\ IF to = "ok" THEN UNCHANGED faults ELSE Fault(to)
    /\ net' = [net EXCEPT ![h][g] = to, ![g][h] = to]
    /\ IF to = "cut"
       THEN /\ rq' = [rq EXCEPT ![h][g] = Off, ![g][h] = Off]
            /\ gm' = [gm EXCEPT ![h][g] = Off, ![g][h] = Off]
            /\ hbm' = [hbm EXCEPT ![h][g] = Off, ![g][h] = Off]
       ELSE UNCHANGED <<rq, gm, hbm>>
    /\ dirty' = [dirty EXCEPT ![h][g] = TRUE, ![g][h] = TRUE]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, lastAsk, lastHb, arrived, hs, raftVars>>

\* A process restart forgets everything but the disk, the table and the Raft
\* term, and draws a new run ID. A restarted node asks for a new interval of
\* each PG it is a member of, so that a decision settles the versions its
\* replay gated even where the PG would stay in its interval. Replay gates the
\* versions of an interval at or past the PG's persisted decision, and none
\* where the disk persisted no decision (a format's 0), and drops at once those
\* of a PG its table names the disk in no interval of. Such a drop is in memory
\* only: replay gates the version again, unless a checkpoint passed its record
\* (ck), which drops it for good. A replay cannot tell a record a block of which
\* rotted from a torn one when no later header vouches for it, a version logged
\* since the disk's last decision marker: it ends the log there, dropping that
\* record and every one logged after it from the log and its resend table, and
\* the disk reports their versions in doubt (dbt) until it persists their PG's
\* next decision, across later restarts too (DoubtInMemory forgets it at the
\* next one). The model keeps no log order across chunks, so the cut drops a
\* rotted newest version and, of each chunk, any versions logged since its PG's
\* decision from some version on (Cuts). With TornLists, a write the crash, or the
\* primary's own failed write before it, tore on the disk is in doubt the same
\* way (TornDoubts). With "stop2",
\* only node 3 restarts; with "aimed", only node 2; with "aimed1", only node 1;
\* with "last", only once the plan's changes are all made.
TopRotted(d, header) ==
    {c \in Chunk : (D_(33,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ,
                   LET v == Newest(dlog[d][c])
                  IN /\ TRUE 
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ) /\ D_(34,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ TRUE                             
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ) /\ D_(35,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ TRUE                                                                 
                   ) /\ D_(36,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : TRUE    /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ) /\ D_(37,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ TRUE    /\ e.w = 0 /\ (e.b = 0) = header
                   ) /\ D_(38,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ TRUE    /\ (e.b = 0) = header
                   ) /\ D_(39,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ,
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ TRUE              
                   ) /\ (
                   LET v == Newest(dlog[d][c])
                  IN /\ v # 0
                     /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
                     /\ \E e \in rot[d] : e.c = c /\ e.v = v /\ e.w = 0 /\ (e.b = 0) = header
                   ))
                                                                                             }
Doubtful(d) == TopRotted(d, FALSE)
HeaderRotted(d) == TopRotted(d, TRUE)

\* The versions of c disk d logged since its PG's last decision marker.
Undecided(d, c) == {v \in dlog[d][c] : (D_(40,
                                       IvOfV(v) >= persIv[d][ChunkPG[c]]
                                       ,
                                       TRUE                             
                                       ) /\ (
                                       IvOfV(v) >= persIv[d][ChunkPG[c]]
                                       ))
                                                                        }

\* The cuts a replay of disk d may make: k[c] is the oldest version of c it
\* drops, 0 for none, and it drops some only if it drops a rotted newest one.
Cuts(d) ==
    IF Doubtful(d) = {} THEN {[c \in Chunk |-> 0]}
    ELSE {k \in [Chunk -> {0} \cup UNION {Undecided(d, c) : c \in Chunk}] :
            (D_(47,
            /\ \A c \in Chunk : k[c] \in {0} \cup Undecided(d, c)
            /\ (\E c \in Chunk : k[c] # 0) => \E c \in Doubtful(d) : k[c] # 0
            ,
            /\ TRUE                                              
            /\ (\E c \in Chunk : k[c] # 0) => \E c \in Doubtful(d) : k[c] # 0
            ) /\ D_(48,
            /\ \A c \in Chunk : k[c] \in {0} \cup Undecided(d, c)
            /\ (\E c \in Chunk : k[c] # 0) => \E c \in Doubtful(d) : k[c] # 0
            ,
            /\ \A c \in Chunk : k[c] \in {0} \cup Undecided(d, c)
            /\ TRUE                                                          
            ) /\ (
            /\ \A c \in Chunk : k[c] \in {0} \cup Undecided(d, c)
            /\ (\E c \in Chunk : k[c] # 0) => \E c \in Doubtful(d) : k[c] # 0
            ))
                                                                             }

\* The versions of c a replay of disk d, its log L after the replay, may find
\* torn: a client version of an interval the disk was an up member of, at or
\* past its last decision marker, above every version it logged.
TornDoubts(d, c, L) ==
    IF TornLists
    THEN {v \in {x.v : x \in {y \in vers : (D_(52,
                                           y.c = c
                                           ,
                                           TRUE   
                                           ) /\ (
                                           y.c = c
                                           ))
                                                  }} :
            (D_(49,
            /\ v > Newest(L)
            /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
            /\ d \in UpIn(ChunkPG[c], IvOfV(v))
            ,
            /\ TRUE         
            /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
            /\ d \in UpIn(ChunkPG[c], IvOfV(v))
            ) /\ D_(50,
            /\ v > Newest(L)
            /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
            /\ d \in UpIn(ChunkPG[c], IvOfV(v))
            ,
            /\ v > Newest(L)
            /\ TRUE                             
            /\ d \in UpIn(ChunkPG[c], IvOfV(v))
            ) /\ D_(51,
            /\ v > Newest(L)
            /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
            /\ d \in UpIn(ChunkPG[c], IvOfV(v))
            ,
            /\ v > Newest(L)
            /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
            /\ TRUE                            
            ) /\ (
            /\ v > Newest(L)
            /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
            /\ d \in UpIn(ChunkPG[c], IvOfV(v))
            ))
                                               }
    ELSE {}

\* Disk e holds a clean copy of c's acknowledged writes, up or down: it lists
\* nothing of c and holds their bytes with no later version above them but
\* ones its store dropped, never mapped, as an image member's. A member
\* holding them only under a later write that peering drops is listed, and
\* serves them only once recovery rewrote the chunk.
CleanCopy(e, c) ==
    LET want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
        got == Content(c, dlog[e][c] \ Uncopied(e, c))
        dropped == {g.v : g \in {y \in drp[e] \cup ldrp[e] : (D_(53,
                                                             y.c = c
                                                             ,
                                                             TRUE   
                                                             ) /\ (
                                                             y.c = c
                                                             ))
                                                                    }}
    IN /\ miss[e][c] = NoMiss
       /\ Newest(dlog[e][c] \ dropped) <= Newest(AckedV(c))
       /\ \A b \in 1..Blocks[c] : got[b] >= want[b]

\* With "lostrec", a replay may pass a record it cannot read whose LSN a later
\* header vouches for: a version of a chunk, which the disk loses with every
\* later version of that chunk, as their bytes may rest on its blocks. A record
\* whose header rotted (RotHeader) is passed so too, its first sector the proof. The
\* disk cannot tell what else the record held, so it answers peering of every
\* PG as lost (Vouching) until it persists that PG's next decision; a
\* checkpoint that passes the record before then is not modelled, as for dbt.
\* LostReplayClears ends it for each PG whose decision the disk persisted
\* before the restart, as a decision marker replayed past the record would.
NoLost == [c |-> 0, v |-> 0]
LostRecords(d) ==
    {NoLost} \cup IF "lostrec" \in plan.f THEN UNION {{[c |-> c, v |-> v] : v \in dlog[d][c]} : c \in Chunk} ELSE {}

RestartState(n) ==
    /\ run' = [run EXCEPT ![n] = @ + 1]
    /\ pr' = [pr EXCEPT ![n] = [p \in PG |->
               IF Bug("RestartSameInterval") /\ PrimNode(p, IvAt(n, p)) = n
               THEN [NoPr EXCEPT !.iv = IvAt(n, p), !.since = IvAt(n, p)]
               ELSE NoPr]]
    /\ rsIv' = [rsIv EXCEPT ![n] = [p \in PG |->
                 IF PrimNode(p, IvAt(n, p)) = n THEN IvAt(n, p) ELSE rsIv[n][p]]]
    /\ reqIv' = [p \in PG |->
                  IF /\ ddisk[n] \in Mem(p, IvAt(n, p)) /\ IvAt(n, p) = Cur(p)
                     /\ "heard" \notin plan.f
                     /\ IF PrimNode(p, IvAt(n, p)) = n
                        THEN ~Bug("RestartSameInterval") /\ ~Bug("RestartNoAsk")
                        ELSE ~Bug("MemberNoAsk")
                  THEN Cur(p) ELSE reqIv[p]]
    /\ pin' = [pin EXCEPT ![n] = {}]
    /\ known' = [known EXCEPT ![n] = [p \in PG |-> 0]]
    /\ mrecv' = [mrecv EXCEPT ![ddisk[n]] = {}]
    /\ \E k \in Cuts(ddisk[n]), X \in IF HeaderRotted(ddisk[n]) = {} \/ Bug("HeaderRotUnseen") THEN LostRecords(ddisk[n])
                                     ELSE {[c |-> c, v |-> Newest(dlog[ddisk[n]][c])] : c \in HeaderRotted(ddisk[n])} :
       LET d == ddisk[n]
           top(c) == Newest(dlog[d][c])
           hdr(c, v) == Bug("HeaderRotUnseen") /\ c \in HeaderRotted(d) /\ v = top(c)
           gone(c, v) == (k[c] # 0 /\ v >= k[c]) \/ (c = X.c /\ v >= X.v) \/ hdr(c, v)
       IN /\ dlog' = [dlog EXCEPT ![d] = [c \in Chunk |-> {v \in dlog[d][c] : (D_(138,
                                                                              ~gone(c, v)
                                                                              ,
                                                                              TRUE       
                                                                              ) /\ (
                                                                              ~gone(c, v)
                                                                              ))
                                                                                         }]]
          /\ lost' = IF X = NoLost THEN lost
                     ELSE IF Bug("LostReplayClears") THEN [lost EXCEPT ![d] = {p \in PG : (D_(139,
                                                                                          persIv[d][p] = 0
                                                                                          ,
                                                                                          TRUE            
                                                                                          ) /\ (
                                                                                          persIv[d][p] = 0
                                                                                          ))
                                                                                                          }]
                     ELSE [lost EXCEPT ![d] = PG]
          /\ lsrc' = IF /\ X # NoLost
                        /\ AckedV(X.c) # {}
                        /\ CleanCopy(d, X.c)
                        /\ \A e \in Disk \ {d} : ~CleanCopy(e, X.c)
                     THEN lsrc \cup {[c |-> X.c, v |-> Newest(AckedV(X.c))]}
                     ELSE lsrc
          \* torn is bound by \E rather than LET: TLC evaluates a LET that reads a
          \* primed variable again at each use, here once for each candidate t.
          /\ \E torn \in {[c \in Chunk |-> {0} \cup TornDoubts(d, c, dlog'[d][c])]} :
             \E t \in [Chunk -> UNION {torn[c] : c \in Chunk}] :
               /\ \A c \in Chunk : t[c] \in torn[c]
               /\ dbt' = [dbt EXCEPT ![d] = [c \in Chunk |-> Max({IF Bug("DoubtInMemory") THEN 0 ELSE dbt[d][c], t[c]} \cup (IF k[c] # 0 THEN {Newest({v \in dlog[d][c] : (D_(140,
                                                                                                                                                                          v >= k[c] /\ ~hdr(c, v)
                                                                                                                                                                          ,
                                                                                                                                                                          TRUE      /\ ~hdr(c, v)
                                                                                                                                                                          ) /\ D_(141,
                                                                                                                                                                          v >= k[c] /\ ~hdr(c, v)
                                                                                                                                                                          ,
                                                                                                                                                                          v >= k[c] /\ TRUE      
                                                                                                                                                                          ) /\ (
                                                                                                                                                                          v >= k[c] /\ ~hdr(c, v)
                                                                                                                                                                          ))
                                                                                                                                                                                                 })} ELSE {}))]]
          /\ ids' = [ids EXCEPT ![d] = {g \in @ : (D_(142,
                                                  ~gone(g.c, g.v)
                                                  ,
                                                  TRUE           
                                                  ) /\ (
                                                  ~gone(g.c, g.v)
                                                  ))
                                                                 }]
          /\ rot' = [rot EXCEPT ![d] = {e \in @ : (D_(143,
                                                  ~gone(e.c, e.v)
                                                  ,
                                                  TRUE           
                                                  ) /\ (
                                                  ~gone(e.c, e.v)
                                                  ))
                                                                 }]
    /\ \E ck \in IF ldrp[ddisk[n]] = {} THEN {FALSE} ELSE BOOLEAN :
       LET d == ddisk[n]
           K == IF ck THEN ldrp[d] ELSE {}
           G == (gat[d] \cup {g \in [c : Chunk, v : UNION {dlog'[d][c] : c \in Chunk}] :
                                (D_(112,
                                /\ g.v \in dlog'[d][g.c]
                                /\ persIv[d][ChunkPG[g.c]] > 0
                                /\ IvOfV(g.v) >= persIv[d][ChunkPG[g.c]]
                                /\ ~Bug("MapOnReplay")
                                ,
                                /\ TRUE                 
                                /\ persIv[d][ChunkPG[g.c]] > 0
                                /\ IvOfV(g.v) >= persIv[d][ChunkPG[g.c]]
                                /\ ~Bug("MapOnReplay")
                                ) /\ D_(113,
                                /\ g.v \in dlog'[d][g.c]
                                /\ persIv[d][ChunkPG[g.c]] > 0
                                /\ IvOfV(g.v) >= persIv[d][ChunkPG[g.c]]
                                /\ ~Bug("MapOnReplay")
                                ,
                                /\ g.v \in dlog'[d][g.c]
                                /\ TRUE                       
                                /\ IvOfV(g.v) >= persIv[d][ChunkPG[g.c]]
                                /\ ~Bug("MapOnReplay")
                                ) /\ D_(114,
                                /\ g.v \in dlog'[d][g.c]
                                /\ persIv[d][ChunkPG[g.c]] > 0
                                /\ IvOfV(g.v) >= persIv[d][ChunkPG[g.c]]
                                /\ ~Bug("MapOnReplay")
                                ,
                                /\ g.v \in dlog'[d][g.c]
                                /\ persIv[d][ChunkPG[g.c]] > 0
                                /\ TRUE                                 
                                /\ ~Bug("MapOnReplay")
                                ) /\ (
                                /\ g.v \in dlog'[d][g.c]
                                /\ persIv[d][ChunkPG[g.c]] > 0
                                /\ IvOfV(g.v) >= persIv[d][ChunkPG[g.c]]
                                /\ ~Bug("MapOnReplay")
                                ))
                                                      }) \ K
       IN /\ gat' = [gat EXCEPT ![d] = G \ LeftGated(G, ep[n], d)]
          /\ drp' = [drp EXCEPT ![d] = (IF Bug("ReplayForgetsDrops") THEN {} ELSE @ \cup rdrp[d]) \cup K]
          /\ ldrp' = [ldrp EXCEPT ![d] = LeftGated(G, ep[n], d)]
    /\ rdrp' = [rdrp EXCEPT ![ddisk[n]] = {}]
    /\ failed' = [failed EXCEPT ![ddisk[n]] = {}]
    /\ pend' = {r \in pend : (D_(144,
                             r.n # n
                             ,
                             TRUE   
                             ) /\ (
                             r.n # n
                             ))
                                    }
    /\ refd' = {r \in refd : (D_(145,
                             r.n # n
                             ,
                             TRUE   
                             ) /\ (
                             r.n # n
                             ))
                                    }
    /\ ownw' = {r \in ownw : (D_(146,
                             r.n # n
                             ,
                             TRUE   
                             ) /\ (
                             r.n # n
                             ))
                                    }
    /\ rw' = [rw EXCEPT ![n] = Clocks /\ ~Bug("NoRestartWait")]
    /\ rlead' = [rlead EXCEPT ![n] = FALSE]
    /\ fort' = [fort EXCEPT ![n] = NoFort]
    /\ fby' = [fby EXCEPT ![n] = [v \in Node |-> -1]]
    /\ xfer' = [xfer EXCEPT ![n] = FALSE]
    /\ runId' = [runId EXCEPT ![n] = @ + 1]

MayRestart(n) ==
    /\ "stop2" \in plan.f => n = 3
    /\ "last" \in plan.f => step > Len(plan.m)
    /\ "aimed" \in plan.f => n = 2
    /\ "aimed1" \in plan.f => n = 1
    /\ run[n] < MaxRestart

Restart(n) ==
    /\ Fault("restart")
    /\ Running(n)
    /\ MayRestart(n)
    /\ RestartState(n)
    /\ LET waited == ~Clocks /\ ~Bug("NoRestartWait") IN
       /\ gr' = [gr EXCEPT ![n] = [h \in Node |->
                  [gr[n][h] EXCEPT !.fg = TRUE, !.live = @ /\ ~waited]]]
       /\ hl' = [h \in Node |->
                  IF h = n THEN [g \in Node |-> NoWin]
                  ELSE [hl[h] EXCEPT ![n].has = @ /\ ~waited]]
    /\ rstAt' = [rstAt EXCEPT ![n] = [r |-> raw[n], b |-> boot[n]]]
    /\ dirty' = Taint(n)
    /\ UNCHANGED <<fix, wm, tbl, ivs, plan, step, reports, recd, ep, dnode, ddisk, dhost, fmts, full, stale, rcv, miss, persIv,
                   pv, dec, act, sf, cf, rm, vers, ackd, wst, sends, dmn, bad,
                   now, raw, boot, rawR, bootR, slew, frz, suspAt, rq, gm, hbm,
                   lastAsk, lastHb, net, arrived, hs, rterm, xto, xt>>

\* A reboot restarts the process and both clocks near 0, with a raw rate 2%
\* off its old one. The node is down for at least a
\* heartbeat first (BootUp): a reboot takes seconds, which the restart wait
\* relies on, since the new boot's clocks may run faster than the holders
\* measured the old one.
Reboot(n) ==
    /\ Clocks
    /\ Running(n)
    /\ run[n] < MaxRestart
    /\ Fault("reboot")
    /\ RestartState(n)
    /\ gr' = [gr EXCEPT ![n] = [h \in Node |-> [gr[n][h] EXCEPT !.fg = TRUE, !.on = FALSE]]]
    /\ hl' = [hl EXCEPT ![n] = [g \in Node |-> NoWin]]
    /\ \E dr \in {-20, 20} :
         /\ rawR' = [rawR EXCEPT ![n] = @ + dr]
         /\ bootR' = [bootR EXCEPT ![n] = ((rawR[n] + dr) * (1000 + slew[n])) \div 1000]
    /\ raw' = [raw EXCEPT ![n] = 0]
    /\ boot' = [boot EXCEPT ![n] = 0]
    /\ rstAt' = [rstAt EXCEPT ![n] = [r |-> 0, b |-> 0]]
    /\ dirty' = Taint(n)
    /\ frz' = [frz EXCEPT ![n] = "boot"]
    /\ suspAt' = [suspAt EXCEPT ![n] = now]
    /\ UNCHANGED <<fix, wm, tbl, ivs, plan, step, reports, recd, ep, dnode, ddisk, dhost, fmts, full, stale, rcv, miss, persIv,
                   pv, dec, act, sf, cf, rm, vers, ackd, wst, sends, dmn, bad,
                   now, slew, rq, gm, hbm, lastAsk, lastHb, net, arrived,
                   hs, rterm, xto, xt>>

BootUp(n) ==
    /\ frz[n] = "boot"
    /\ now >= suspAt[n] + HB \/ Bug("InstantReboot")
    /\ frz' = [frz EXCEPT ![n] = "run"]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
                   slew, runId, suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs,
                   faults, raftVars>>

\* A disk formatted again draws a new log ID, which the control plane treats
\* as a new, empty disk; the old disk ID stays down. With "aimed", only node
\* 1's disk.
Format(n) ==
    /\ Fault("format")
    /\ Running(n)
    /\ "aimed" \in plan.f => n = 1
    /\ fmts < MaxFormat
    /\ fmts' = fmts + 1
    /\ failed' = [failed EXCEPT ![ddisk[n]] = {}]
    /\ IF Bug("KeepDiskId")
       THEN LET d == ddisk[n] IN
            /\ dlog' = [dlog EXCEPT ![d] = [c \in Chunk |-> {}]]
            /\ rcv' = [rcv EXCEPT ![d] = [c \in Chunk |-> NoRcv]]
            /\ miss' = [miss EXCEPT ![d] = [c \in Chunk |-> NoMiss]]
            /\ persIv' = [persIv EXCEPT ![d] = [p \in PG |-> 0]]
            /\ drp' = [drp EXCEPT ![d] = {}]
            /\ rdrp' = [rdrp EXCEPT ![d] = {}]
            /\ ldrp' = [ldrp EXCEPT ![d] = {}]
            /\ dbt' = [dbt EXCEPT ![d] = [c \in Chunk |-> 0]]
            /\ lost' = [lost EXCEPT ![d] = {}]
            /\ mrecv' = [mrecv EXCEPT ![d] = {}]
            /\ UNCHANGED <<rot, fix, dnode, ddisk, dhost>>
       ELSE LET x == Cardinality(Node) + fmts + 1 IN
            /\ dnode' = [dnode EXCEPT ![x] = n, ![ddisk[n]] = 0]
            /\ ddisk' = [ddisk EXCEPT ![n] = x]
            /\ dhost' = [dhost EXCEPT ![x] = n]
            /\ UNCHANGED <<rot, fix, dlog, rcv, miss, persIv, drp, rdrp, ldrp, dbt, lost, mrecv>>
    /\ UNCHANGED <<rot, fix, ids, wm, ctlVars, ep, full, stale, run, rsIv, gat, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
                   slew, runId, frz, suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived,
                   dirty, hs, raftVars>>

-----------------------------------------------------------------------------
\* Raft leader fortification on the node-pair leases

\* A follower supports a leader while its node's grant to the leader's node
\* holds in the support epoch it recorded.
Supports(v, c) ==
    /\ fort[v].l \notin {0, c, v}
    /\ GrantLive(v, fort[v].l)
    /\ gr[v][fort[v].l].ep = fort[v].ep

\* A candidate wins a quorum's votes; a voter supporting another leader
\* refuses, unless the candidate campaigns on a MsgTimeoutNow (forced): the
\* target, in no term past the one the MsgTimeoutNow left in, campaigns in the
\* next. Its voters are in no later term: etcd-raft also takes a voter already
\* in that next term that has not voted there, as the old leader after it ends
\* the term, which a widened copy of this action showed keeps OneLeaseholder.
\* With lease expiry left open, such a voter instead waits out its grant, which
\* lapses.
Elect(n, Q, forced) ==
    LET m == Max({rterm[v] : v \in Q})
        t == IF forced THEN xt + 1 ELSE m + 1
        lapse(g, h) == ~Clocks /\ ~forced /\ g \in Q /\ Supports(g, n) /\ fort[g].l = h
    IN
    /\ Raft
    /\ n \in Q
    /\ Cardinality(Q) = Quorum
    /\ forced => xto = n /\ m <= xt
    /\ ~rlead[n]
    /\ t <= MaxTerm
    /\ \A v \in Q : Running(v) /\ ~rw[v] /\ (~Supports(v, n) \/ forced \/ ~Clocks)
    /\ gr' = [g \in Node |-> [h \in Node |->
               IF lapse(g, h) THEN [gr[g][h] EXCEPT !.live = FALSE] ELSE gr[g][h]]]
    /\ hl' = [h \in Node |-> [g \in Node |->
               IF lapse(g, h) THEN [hl[h][g] EXCEPT !.has = FALSE] ELSE hl[h][g]]]
    /\ rterm' = [v \in Node |-> IF v \in Q THEN t ELSE rterm[v]]
    /\ rlead' = [v \in Node |-> IF v = n THEN TRUE ELSE IF v \in Q THEN FALSE ELSE rlead[v]]
    /\ fort' = [v \in Node |-> IF v \in Q THEN NoFort ELSE fort[v]]
    /\ fby' = [fby EXCEPT ![n] = [v \in Node |-> -1]]
    /\ xfer' = [xfer EXCEPT ![n] = FALSE]
    /\ xto' = IF xto = n /\ (forced \/ t > xt) THEN 0 ELSE xto
    /\ xt' = IF xto = n /\ (forced \/ t > xt) THEN 0 ELSE xt
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, rw, clockVars>>

\* A follower fortifies the leader under its node's grant to the leader's node.
Fortify(n, v) ==
    /\ Raft
    /\ rlead[n]
    /\ v # n
    /\ Running(n) /\ Running(v)
    /\ rterm[v] <= rterm[n]
    /\ GrantLive(v, n)
    /\ ~Supports(v, n)
    /\ fort[v] # [l |-> n, ep |-> gr[v][n].ep]
    /\ fort' = [fort EXCEPT ![v] = [l |-> n, ep |-> gr[v][n].ep]]
    /\ fby' = [fby EXCEPT ![n][v] = gr[v][n].ep]
    /\ rterm' = [rterm EXCEPT ![v] = rterm[n]]
    /\ rlead' = [rlead EXCEPT ![v] = FALSE]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, clockVars, xfer, xto, xt>>

StepDown(n) ==
    /\ Raft
    /\ rlead[n]
    /\ \E v \in Node : rterm[v] > rterm[n]
    /\ rlead' = [rlead EXCEPT ![n] = FALSE]
    /\ rterm' = [rterm EXCEPT ![n] = Max({rterm[v] : v \in Node})]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, clockVars, fort, fby, xfer, xto, xt>>

\* Leader transfer: the leader sends MsgTimeoutNow and ends its own lease.
Transfer(n, t) ==
    /\ "transfer" \in plan.f
    /\ rlead[n]
    /\ t # n
    /\ xto = 0
    /\ Running(n)
    /\ xfer' = [xfer EXCEPT ![n] = TRUE]
    /\ xto' = t
    /\ xt' = rterm[n]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, clockVars, rterm, rlead, fort, fby>>

\* A leader whose transfer aborted, its MsgTimeoutNow perhaps still in flight,
\* leaves that term for the next and campaigns in a later one: it serves
\* lease reads only in a term won by a quorum past the one the target's forced
\* campaign runs in.
EndTransfer(n) ==
    /\ rlead[n]
    /\ xfer[n]
    /\ Running(n)
    /\ rterm[n] < MaxTerm
    /\ xfer' = [xfer EXCEPT ![n] = FALSE]
    /\ IF Bug("AbortKeepsTerm")
       THEN UNCHANGED <<rterm, rlead>>
       ELSE /\ rlead' = [rlead EXCEPT ![n] = FALSE]
            /\ rterm' = [rterm EXCEPT ![n] = @ + 1]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, clockVars, fort, fby, xto, xt>>

-----------------------------------------------------------------------------

\* Read repair and scrub (docs/design/chunkstore.md). A disk's copy of a
\* block rots: every read of it fails, by checksum or I/O error, so it serves
\* no read and no merge (Order) until a member's copy replaces it, or a
\* recovery write logs its version afresh (Rewritten). Recovery reads a
\* source's bad copy as its version's bytes: wider than the store, whose read
\* of it fails, so no property loses by it. The disk's replica asks another up member of its PG's interval
\* (Fetch), which serves the block its map holds, at whatever version, listing
\* the chunk or not, unless it holds a bad copy too or is in another interval. The
\* asker takes a copy whose bytes are its bad copy's, as the checksum its record
\* header gives tells, or, the header unsound, one under its own label; it maps
\* the copy only where its map still holds the block at the bad copy's version
\* (Mend). A repair writes no record of a version and changes no map, so it is
\* a stutter of the protocol (RepairStutters), and every copy it writes holds
\* its version's bytes (RightBytes). With "rot3" only disk 3 rots, with
\* "norot3" every disk but 3.
\* RepairAnyVersion takes any member's copy; RepairLate maps it over whatever
\* version the disk holds the block at once the answer comes, as a copy entry
\* whose source LBA a newer version reused would.
notRepair == <<ctlVars, ep, dnode, ddisk, dhost, fmts, full, stale, run, rsIv, dlog, rcv, miss, persIv, drp, rdrp,
               ldrp, dbt, lost, mrecv, gat, failed, ids, wm, priVars, dataVars, leaseVars, now, raw, boot, rawR, bootR,
               slew, runId, frz, suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs, raftVars>>

RotBlock(d, c, b) ==
    LET v == Content(c, MapOf(d, c))[b]
    IN /\ dnode[d] # 0
       /\ "rot3" \in plan.f => d = 3
       /\ "norot3" \in plan.f => d # 3
       /\ v # 0
       /\ ~Damaged(d, c, b, MapOf(d, c))
       /\ Fault("rot")
       /\ rot' = [rot EXCEPT ![d] = @ \cup {[c |-> c, b |-> b, v |-> v, w |-> 0]}]
       /\ UNCHANGED <<notRepair, fix>>

\* With "hdrrot", the header of the record of a disk's newest version of c,
\* logged since its PG's last decision marker, rots: an entry with block 0,
\* which no read meets, one at a time on a disk whose node may restart. Its
\* first sector changed after it landed, which no torn round leaves, so the
\* replay passes the record as lost (RestartState), with every later version
\* of c; HeaderRotUnseen ends the log there instead, dropping the version with
\* no doubt, as for a torn round.
RotHeader(d, c) ==
    LET v == Newest(dlog[d][c])
    IN /\ dnode[d] # 0
       /\ MayRestart(dnode[d])
       /\ v # 0
       /\ IvOfV(v) >= persIv[d][ChunkPG[c]]
       /\ ~\E e \in rot[d] : e.b = 0
       /\ Fault("hdrrot")
       /\ rot' = [rot EXCEPT ![d] = @ \cup {[c |-> c, b |-> 0, v |-> v, w |-> 0]}]
       /\ UNCHANGED <<notRepair, fix>>

Fetch(d, m, c, b) ==
    LET p == ChunkPG[c]
        n == dnode[d]
        v == Content(c, MapOf(d, c))[b]
        w == Content(c, MapOf(m, c))[b]
    IN /\ n # 0
       /\ Running(n)
       /\ Damaged(d, c, b, MapOf(d, c))
       /\ d \in Mem(p, IvAt(n, p))
       /\ m \in UpIn(p, IvAt(n, p)) \ {d}
       /\ dnode[m] # 0
       /\ Running(dnode[m])
       /\ IvAt(dnode[m], p) = IvAt(n, p)
       /\ w # 0
       /\ ~Damaged(m, c, b, MapOf(m, c))
       /\ w = v \/ Label(m, c, b) = Label(d, c, b) \/ Bug("RepairAnyVersion")
       /\ fix' = [fix EXCEPT ![d] = @ \cup {[c |-> c, b |-> b, v |-> v, w |-> w]}]
       /\ UNCHANGED <<notRepair, rot, faults>>

Mend(d, e) ==
    LET cur == Content(e.c, MapOf(d, e.c))[e.b]
        at == IF Bug("RepairLate") THEN cur ELSE e.v
    IN /\ e \in fix[d]
       /\ fix' = [fix EXCEPT ![d] = @ \ {e}]
       /\ rot' = IF cur # at \/ cur = 0 THEN rot
                 ELSE [rot EXCEPT ![d] = {x \in @ : (D_(262,
                                                    x.c # e.c \/ x.b # e.b \/ x.v # at
                                                    ,
                                                    TRUE                              
                                                    ) /\ (
                                                    x.c # e.c \/ x.b # e.b \/ x.v # at
                                                    ))
                                                                                      }
                                         \cup IF e.w = at THEN {} ELSE {[e EXCEPT !.v = at]}]
       /\ UNCHANGED <<notRepair, faults>>

Repair ==
    /\ "rot" \in plan.f
    /\ \E d \in Disk :
         \/ \E m \in Disk, c \in Chunk : \E b \in 1..Blocks[c] : Fetch(d, m, c, b)
         \/ \E e \in fix[d] : Mend(d, e)

\* Steps that follow from the state: with two clocks per node they happen
\* before time passes, so that time multiplies only the choices below.
Protocol ==
    \/ Reactive
    \/ \E n \in Node \ stale : \E e \in {ep[n] + 1, Len(tbl)} : Adopt(n, e)
    \/ \E n \in Node, p \in PG : Peer(n, p) \/ Activate(n, p) \/ CounterOut(n, p) \/ AskNext(n, p) \/ RestartAsk(n, p)
                                 \/ ReportRecovered(n, p)
    \/ \E d \in Disk : Persist(d) \/ FailFull(d)
    \/ \E n \in Node, p \in PG, c \in Chunk, d \in Disk : Recover(n, p, c, d) \/ FullLate(n, p, c, d)
    \/ \E n \in Node, c \in Chunk, x \in dec :
         \/ RecoverLate(n, c, x)
         \/ \E v \in {x.kept[c]} \cup {r.v : r \in vers}, s \in Disk : RecoverOver(n, c, x, v, s)
         \/ \E s \in Disk : RecoverReplay(n, c, x, s)
    \/ \E i \in 1..Len(Writes) : Send(i)
    \/ \E n \in Node : \E x \in pin[n] : Order(n, x) \/ Reanswer(n, x) \/ Stale(n, x) \/ Refuse(n, x)
    \/ \E m \in rm : Deliver(m) \/ PastRefuses(m) \/ FullRefuses(m)
    \/ \E r \in ownw : OwnLogged(r)
    \/ \E r \in pend : Answer(r)
    \/ \E n, v \in Node : ~rlead[v] /\ Fortify(n, v)
    \/ \E n \in Node : BootUp(n)
    \/ Repair

\* Choices: membership changes, faults, elections and transfers, and an old
\* leader hearing of a newer term, which a message may bring late. With two
\* clocks per node they come on heartbeat boundaries: what a lease overlap
\* turns on is the last renewal before them, which keeps its own timing.
Choices ==
    \/ Membership
    \/ LostPlanned
    \/ GiveUpPlanned
    \/ Die
    \/ \E d \in Disk : Fill(d)
    \/ "rot" \in plan.f /\ \E d \in Disk, c \in Chunk : \E b \in 1..Blocks[c] : RotBlock(d, c, b)
    \/ "hdrrot" \in plan.f /\ \E d \in Disk, c \in Chunk : RotHeader(d, c)
    \/ \E n \in Node : ApplyFence(n)
    \/ \E n \in Node : Isolate(n)
    \/ \E m \in rm : MemberFail(m) \/ GoneRefuses(m)
    \/ \E n \in Node, c \in Chunk, d \in Disk : GoneRefusesRecovery(n, c, d)
    \/ \E n \in Node, r \in ownw : OwnFail(n, r)
    \/ \E r \in pend : LoseAnswer(r)
    \/ \E n \in Node : \E x \in pin[n] : LoseReanswer(n, x)
    \/ \E d \in Disk, i \in 1..Len(Writes) : Trim(d, i)
    \/ \E g, h \in Node : OpenGrant(g, h) \/ OpenLapse(g, h)
    \/ \E n \in Node : Target(n) /\
         \/ Suspend(n) \/ Wake(n) \/ Freeze(n, "pause") \/ Freeze(n, "stop") \/ Thaw(n)
         \/ RateStep(n) \/ Restart(n) \/ Reboot(n) \/ Format(n)
    \/ \E h, g \in Node, to \in {"ok", "slow", "cut"} :
         to \in plan.f \cup (IF "heal" \in plan.f THEN {"ok"} ELSE {})
         /\ Target(h) /\ Target(g) /\ (Raft => 1 \in {h, g})
         /\ NetFault(h, g, to)
    \/ \E n \in Node, Q \in SUBSET Node, forced \in BOOLEAN : Elect(n, Q, forced)
    \/ \E n, v \in Node : Transfer(n, v)
    \/ \E n \in Node : EndTransfer(n)
    \/ \E n \in Node : StepDown(n)
    \/ \E n, v \in Node : rlead[v] /\ Fortify(n, v)

Choice ==
    /\ ~Clocks \/ now % HB = 0
    /\ Choices

LeaseSteps ==
    \/ \E h, g \in Node : Ask(h, g) \/ Grant(g, h) \/ GrantRefused(g, h) \/ SendHb(g, h)
                          \/ RecvGrant(h, g) \/ RecvHb(h, g) \/ RoundTrip(h, g) \/ Beat(h, g)
    \/ \E n \in Node : EndWait(n)

\* Real time advances to the next time something is due, once nothing waits
\* to happen now.
Tick ==
    LET t == Min({x \in Deadlines : (D_(273,
                                    x > now
                                    ,
                                    TRUE   
                                    ) /\ (
                                    x > now
                                    ))
                                           } \cup {Infinity}) IN
    /\ Clocks
    /\ ~Urgent
    /\ ~ENABLED Protocol
    /\ t <= Min({MaxTime, plan.t})
    /\ now' = t
    /\ raw' = [n \in Node |-> raw[n] + RateRaw(n) * (t - now)]
    /\ boot' = [n \in Node |-> boot[n] + RateBoot(n) * (t - now)]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, leaseVars, rawR, bootR, slew,
                   runId, frz, suspAt, rstAt, rq, gm, hbm, lastAsk, lastHb, net, arrived, dirty, hs,
                   faults, stale, raftVars>>

Next == Protocol \/ Choice \/ LeaseSteps \/ Tick

Spec == Init /\ [][Next]_vars

\* Peering is fair while PeerReady holds, rather than while Peer is enabled:
\* TLC evaluates ENABLED without caching LET values, so ENABLED Peer, taken on
\* every transition, cost far more than the whole state space. PeerReady
\* implies ENABLED <<Peer(n, p)>>_vars (PeerReadyEnabled), by every eligible
\* member, any persist set and no torn list, with no own record of the PG
\* outstanding for Activated, so this is weaker than weak fairness of Peer.
PeerReady(n, p) ==
    /\ PeerOpen(n, p)
    /\ \A i \in NeedIv(p, IvAt(n, p), LaAt(n, p), GuAt(n, p)) : Vouching(p, PeerElig(n, p)) \cap UpIn(p, i) # {}
    /\ ~\E r \in ownw : r.n = n /\ ChunkPG[r.c] = p
PeerReadyEnabled == \A n \in Node, p \in PG : PeerReady(n, p) => ENABLED <<Peer(n, p)>>_vars

\* The liveness properties 12, 15, 16, 20, 21, 22 and 26 assume, each family
\* fair on its own as each is its own loop in the code, that a node adopts a
\* newer table, a primary peers, activates, asks for the next interval and
\* recovers a listed chunk, the detector fails a full disk, a primary reads an
\* unfound chunk from a full member, a message arrives
\* and a full member refuses it, a primary's own record lands and a client
\* hears its answer, each once it stays possible. Every one is needed by some
\* ci or deep configuration; the control plane's renewals, client sends,
\* faults and lapses are left to choice.
FairSpec ==
    /\ Spec
    /\ <>[](\E n \in Node, p \in PG : PeerReady(n, p)) => []<><<\E n \in Node, p \in PG : Peer(n, p)>>_vars
    /\ WF_vars(\E n \in Node \ stale : \E e \in {ep[n] + 1, Len(tbl)} : Adopt(n, e))
    /\ WF_vars(\E n \in Node, p \in PG : Activate(n, p))
    /\ WF_vars(\E n \in Node, p \in PG : AskNext(n, p))
    /\ WF_vars(\E n \in Node, p \in PG, c \in Chunk, d \in Disk : Recover(n, p, c, d))
    /\ WF_vars(\E d \in Disk : FailFull(d))
    /\ WF_vars(\E n \in Node, p \in PG, c \in Chunk, d \in Disk : FullLate(n, p, c, d))
    /\ WF_vars(\E m \in rm : Deliver(m))
    /\ WF_vars(\E m \in rm : FullRefuses(m))
    /\ WF_vars(\E r \in ownw : OwnLogged(r))
    /\ WF_vars(\E r \in pend : Answer(r))

-----------------------------------------------------------------------------
\* Properties

\* 1. No PG serves reads from two primaries at once: while a primary serves a
\* PG's reads, no later interval of that PG has activated under another primary.
OneReader ==
    (D_(285,
    \A p \in PG, n \in Node :
       Reading(n, p) => \A x \in act : (x.p = p /\ x.k > IvAt(n, p)) => PrimNode(p, x.k) = n
    ,
    \A p \in PG, n \in Node :
       Reading(n, p) => \A x \in act : (TRUE    /\ x.k > IvAt(n, p)) => PrimNode(p, x.k) = n
    ) /\ D_(286,
    \A p \in PG, n \in Node :
       Reading(n, p) => \A x \in act : (x.p = p /\ x.k > IvAt(n, p)) => PrimNode(p, x.k) = n
    ,
    \A p \in PG, n \in Node :
       Reading(n, p) => \A x \in act : (x.p = p /\ TRUE            ) => PrimNode(p, x.k) = n
    ) /\ (
    \A p \in PG, n \in Node :
       Reading(n, p) => \A x \in act : (x.p = p /\ x.k > IvAt(n, p)) => PrimNode(p, x.k) = n
    ))
                                                                                            

\* 2. No two replicas of a shard serve lease reads at once.
OneLeaseholder ==
    (D_(287,
    \A n, m \in Node : n # m => ~(RaftReads(n) /\ RaftReads(m))
    ,
    \A n, m \in Node : n # m => ~(TRUE         /\ RaftReads(m))
    ) /\ D_(288,
    \A n, m \in Node : n # m => ~(RaftReads(n) /\ RaftReads(m))
    ,
    \A n, m \in Node : n # m => ~(RaftReads(n) /\ TRUE        )
    ) /\ (
    \A n, m \in Node : n # m => ~(RaftReads(n) /\ RaftReads(m))
    ))
                                                               

\* 3. A member that adopted a later interval of a PG logs no write tagged
\* with an earlier one, so the members peering reached stop the intervals
\* they were live in.
NoLateCompletion == "late" \notin bad

\* 4. No acknowledged version, and no version an activated interval kept, is
\* ever dropped, unless a give-up covers its interval: every later decision and
\* acknowledged version rests on it. That includes a write tagged with an interval that completes after a later
\* one activated, which peering must have kept.
NothingCommittedDropped ==
    (D_(294,
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ \A x \in ActDecs : (x.p = ChunkPG[c] /\ x.k > u.at) => u.v \in Chain(c, x.kept[c])
       /\ \A w \in AckedV(c) : w > u.v => u.v \in Chain(c, w)
    ,
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ TRUE                                                                              
       /\ \A w \in AckedV(c) : w > u.v => u.v \in Chain(c, w)
    ) /\ D_(295,
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ \A x \in ActDecs : (x.p = ChunkPG[c] /\ x.k > u.at) => u.v \in Chain(c, x.kept[c])
       /\ \A w \in AckedV(c) : w > u.v => u.v \in Chain(c, w)
    ,
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ \A x \in ActDecs : (TRUE             /\ x.k > u.at) => u.v \in Chain(c, x.kept[c])
       /\ \A w \in AckedV(c) : w > u.v => u.v \in Chain(c, w)
    ) /\ D_(296,
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ \A x \in ActDecs : (x.p = ChunkPG[c] /\ x.k > u.at) => u.v \in Chain(c, x.kept[c])
       /\ \A w \in AckedV(c) : w > u.v => u.v \in Chain(c, w)
    ,
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ \A x \in ActDecs : (x.p = ChunkPG[c] /\ TRUE      ) => u.v \in Chain(c, x.kept[c])
       /\ \A w \in AckedV(c) : w > u.v => u.v \in Chain(c, w)
    ) /\ D_(297,
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ \A x \in ActDecs : (x.p = ChunkPG[c] /\ x.k > u.at) => u.v \in Chain(c, x.kept[c])
       /\ \A w \in AckedV(c) : w > u.v => u.v \in Chain(c, w)
    ,
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ \A x \in ActDecs : (x.p = ChunkPG[c] /\ x.k > u.at) => u.v \in Chain(c, x.kept[c])
       /\ TRUE                                               
    ) /\ (
    \A c \in Chunk : \A u \in CommitAt(c) :
       /\ \A x \in ActDecs : (x.p = ChunkPG[c] /\ x.k > u.at) => u.v \in Chain(c, x.kept[c])
       /\ \A w \in AckedV(c) : w > u.v => u.v \in Chain(c, w)
    ))
                                                             

\* The loss NothingCommittedDropped excuses (LostOnEveryCopy) is one: a version
\* a peering records as lost on every copy is whole on no disk as it found them.
LostOnEveryCopyHeldNowhere ==
    [][\A x \in dec' \ dec : \A c \in Chunk : \A v \in x.dl[c] : \A d \in Disk : Reply(d, c).whole < v]_vars

\* 5. The versions peering drops are a suffix of each chunk's pending
\* versions: every member peering counts as holding a kept version holds the
\* bytes of every version it was merged on.
DropsAreSuffix == "torn" \notin bad
\* And the keep rule's premise holds: a disk that persisted a decision of a
\* chunk's PG and lists nothing of the chunk reports as its newest whole version,
\* if that is of an earlier interval, one that every activated interval up to
\* the decision kept or rested its kept version on. Peering takes it as kept.
ListlessHoldsKept ==
    (D_(298,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (TRUE         /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ) /\ D_(299,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ TRUE            /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ) /\ D_(300,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ TRUE       ) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ) /\ D_(301,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (TRUE             /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ) /\ D_(302,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ TRUE                 /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ) /\ D_(303,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ,
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ TRUE            ) => r.whole \in Chain(c, y.kept[c])
    ) /\ (
    \A d \in Disk, c \in Chunk :
       LET r == Reply(d, c)
       IN (dnode[d] # 0 /\ r.list = NoMiss /\ r.whole # 0) =>
            \A y \in ActDecs : (y.p = ChunkPG[c] /\ IvOfV(r.whole) < y.k /\ y.k <= r.decided) => r.whole \in Chain(c, y.kept[c])
    ))
                                                                                                                                

\* 6. No two writes of a chunk get one version, and each version is above the
\* version it was merged on.
OneWritePerVersion ==
    (D_(304,
    \A x, y \in vers : (x.c = y.c /\ x.v = y.v) => x.w = y.w /\ x.on = y.on
    ,
    \A x, y \in vers : (TRUE      /\ x.v = y.v) => x.w = y.w /\ x.on = y.on
    ) /\ D_(305,
    \A x, y \in vers : (x.c = y.c /\ x.v = y.v) => x.w = y.w /\ x.on = y.on
    ,
    \A x, y \in vers : (x.c = y.c /\ TRUE     ) => x.w = y.w /\ x.on = y.on
    ) /\ D_(306,
    \A x, y \in vers : (x.c = y.c /\ x.v = y.v) => x.w = y.w /\ x.on = y.on
    ,
    \A x, y \in vers : (x.c = y.c /\ x.v = y.v) => TRUE      /\ x.on = y.on
    ) /\ D_(307,
    \A x, y \in vers : (x.c = y.c /\ x.v = y.v) => x.w = y.w /\ x.on = y.on
    ,
    \A x, y \in vers : (x.c = y.c /\ x.v = y.v) => x.w = y.w /\ TRUE       
    ) /\ (
    \A x, y \in vers : (x.c = y.c /\ x.v = y.v) => x.w = y.w /\ x.on = y.on
    ))
                                                                           
VersionsGrow == \A x \in vers : x.on < x.v

\* 7. A table that leaves a PG's interval alone never fails that PG's writes:
\* a write tagged with table epoch e is accepted by a member holding any table
\* in which the PG's interval is still the one it had in e, and refused by none
\* unless a member fault failed it.
UnchangedIntervalAccepts ==
    (D_(2,
    \A m \in rm : dnode[m.to] > 0 /\ IvAt(dnode[m.to], m.p) = m.iv =>
       /\ Accepts(m.to, m)
       /\ "mfail" \in plan.f \/ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    ,
    \A m \in rm : TRUE            /\ IvAt(dnode[m.to], m.p) = m.iv =>
       /\ Accepts(m.to, m)
       /\ "mfail" \in plan.f \/ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    ) /\ D_(3,
    \A m \in rm : dnode[m.to] > 0 /\ IvAt(dnode[m.to], m.p) = m.iv =>
       /\ Accepts(m.to, m)
       /\ "mfail" \in plan.f \/ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    ,
    \A m \in rm : dnode[m.to] > 0 /\ TRUE                          =>
       /\ Accepts(m.to, m)
       /\ "mfail" \in plan.f \/ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    ) /\ D_(4,
    \A m \in rm : dnode[m.to] > 0 /\ IvAt(dnode[m.to], m.p) = m.iv =>
       /\ Accepts(m.to, m)
       /\ "mfail" \in plan.f \/ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    ,
    \A m \in rm : dnode[m.to] > 0 /\ IvAt(dnode[m.to], m.p) = m.iv =>
       /\ TRUE            
       /\ "mfail" \in plan.f \/ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    ) /\ D_(5,
    \A m \in rm : dnode[m.to] > 0 /\ IvAt(dnode[m.to], m.p) = m.iv =>
       /\ Accepts(m.to, m)
       /\ "mfail" \in plan.f \/ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    ,
    \A m \in rm : dnode[m.to] > 0 /\ IvAt(dnode[m.to], m.p) = m.iv =>
       /\ Accepts(m.to, m)
       /\ TRUE                                                            
    ) /\ (
    \A m \in rm : dnode[m.to] > 0 /\ IvAt(dnode[m.to], m.p) = m.iv =>
       /\ Accepts(m.to, m)
       /\ "mfail" \in plan.f \/ [c |-> m.c, v |-> m.v] \notin failed[m.to]
    ))
                                                                          

\* 8. A new primary merges into a chunk only once it holds every version
\* peering kept for it, and on nothing peering dropped: the version it merges on
\* is the kept one or one of its own interval, which rests on the kept one.
MergesOnKept ==
    (D_(7,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (TRUE               /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ) /\ D_(8,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ TRUE             /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ) /\ D_(9,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ TRUE      /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ) /\ D_(10,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ TRUE     )
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ) /\ D_(11,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ TRUE                                               
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ) /\ D_(12,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ,
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ TRUE                                   
    ) /\ (
    \A x \in vers : ~Writes[x.w].whole =>
       \A y \in dec : (y.p = ChunkPG[x.c] /\ y.k = IvOfV(x.v) /\ y.n = x.n /\ y.r = x.r)
                        => /\ y.kept[x.c] = 0 \/ y.kept[x.c] \in Chain(x.c, x.on)
                           /\ x.on = y.kept[x.c] \/ IvOfV(x.on) = y.k
    ))
                                                                     

\* 9. Table epochs, interval numbers and last activated intervals never go
\* backwards (the node half is the action property Monotonic), and a table's
\* last activated interval of a PG did activate.
TablesForward ==
    (D_(19,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ,
    \A e \in 1..Len(tbl), p \in PG :
       /\ TRUE                                                                                
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ) /\ D_(20,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => TRUE                             /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ) /\ D_(21,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ TRUE                            
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ) /\ D_(22,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ TRUE                                        
    ) /\ D_(23,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : TRUE    /\ x.k = tbl[e][p].la
    ) /\ D_(24,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ,
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ TRUE              
    ) /\ (
    \A e \in 1..Len(tbl), p \in PG :
       /\ e < Len(tbl) => tbl[e + 1][p].iv >= tbl[e][p].iv /\ tbl[e + 1][p].la >= tbl[e][p].la
       /\ \E x \in act : x.p = p /\ x.k = tbl[e][p].la
    ))
                                                      
Monotonic == [][\A n \in Node : ep'[n] >= ep[n]]_vars

\* 10. A pair whose raw rates differ by up to 4%, with no pause, reboot,
\* network fault or refusal since first contact, and no detection by its
\* holder on a pair a fault touched, holds a lease within rate_gap (plus
\* rounding, at zero round trips) of first contact and keeps it with no
\* step-check trip.
LeaseForms ==
    (D_(26,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ,
    Clocks /\ TRUE    =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ) /\ D_(27,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ TRUE       
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ) /\ D_(28,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ TRUE         
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ) /\ D_(29,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ TRUE        
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ) /\ D_(30,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ TRUE                            
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ) /\ D_(31,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ TRUE                            
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ) /\ D_(32,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ,
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ TRUE                         )
        => LeaseOK(h, g)
    ) /\ (
    Clocks /\ ~Urgent =>
      \A h, g \in Node :
        (/\ Needs(h, g)
         /\ hs[h][g] >= 0
         /\ ~dirty[h][g]
         /\ 1000 * rawR[g] <= 1040 * rawR[h]
         /\ 1000 * rawR[h] <= 1040 * rawR[g]
         /\ now >= hs[h][g] + RateGap + 2)
        => LeaseOK(h, g)
    ))
                        

\* 11. Once a dead daemon's reissued write and a later write to the same block
\* are acknowledged, the block never again holds the dead daemon's write.
NoResurrectedWrite ==
    (D_(43,
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (Writes[r].re # 0 /\ Writes[j].after = r /\ wst[r] = 2 /\ wst[j] = 2) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : BlkOf(c, x.v) = b}})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ,
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (TRUE             /\ Writes[j].after = r /\ wst[r] = 2 /\ wst[j] = 2) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : BlkOf(c, x.v) = b}})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ) /\ D_(44,
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (Writes[r].re # 0 /\ Writes[j].after = r /\ wst[r] = 2 /\ wst[j] = 2) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : BlkOf(c, x.v) = b}})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ,
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (Writes[r].re # 0 /\ TRUE                /\ wst[r] = 2 /\ wst[j] = 2) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : BlkOf(c, x.v) = b}})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ) /\ D_(45,
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (Writes[r].re # 0 /\ Writes[j].after = r /\ wst[r] = 2 /\ wst[j] = 2) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : BlkOf(c, x.v) = b}})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ,
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (Writes[r].re # 0 /\ Writes[j].after = r /\ TRUE       /\ wst[j] = 2) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : BlkOf(c, x.v) = b}})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ) /\ D_(46,
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (Writes[r].re # 0 /\ Writes[j].after = r /\ wst[r] = 2 /\ wst[j] = 2) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : BlkOf(c, x.v) = b}})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ,
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (Writes[r].re # 0 /\ Writes[j].after = r /\ wst[r] = 2 /\ TRUE      ) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : BlkOf(c, x.v) = b}})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ) /\ (
    \A r \in 1..Len(Writes) : \A j \in 1..Len(Writes) :
       (Writes[r].re # 0 /\ Writes[j].after = r /\ wst[r] = 2 /\ wst[j] = 2) =>
         LET c == Writes[r].c
             b == Writes[r].blk
             top == Newest({u.v : u \in {x \in CommitAt(c) : (D_(42,
                                                             BlkOf(c, x.v) = b
                                                             ,
                                                             TRUE             
                                                             ) /\ (
                                                             BlkOf(c, x.v) = b
                                                             ))
                                                                              }})
         IN top # 0 => WOf(c, top) # Writes[r].re
    ))
                                                 

\* 12. Peering settles: every PG eventually activates its current interval,
\* unless the interval has fewer than min_live live members, a live member's
\* disk or every live member of an interval peering needs is gone, or the
\* table bound left its primary without the new interval it asked for, or
\* the leader without the one that marks a full member down.
Settled(p) ==
    LET k == Cur(p)
        n == PrimNode(p, k)
    IN \/ \E x \in act : x.p = p /\ x.k = k
       \/ LiveCnt(p, k) < MinLiveOf(p, k)
       \/ n = 0
       \/ \E d \in UpIn(p, k) : dnode[d] = 0
       \/ Stopped(p)
       \/ reqIv[p] = k
       \/ UpIn(p, k) \cap full # {} /\ ~TableRoom
PeeringSettles == <>[](\A p \in PG : Settled(p))

\* 13. When the leader removes a leaving member, a member of the PG's current
\* interval is not leaving, and every such member holds every acknowledged
\* version and lists nothing. A leaving member whose disk is gone is no removal: Drop takes
\* it with the others unrecovered, there being no copy left to lose.
RemovalKeepsCopies ==
    [][\A p \in PG :
         LET x == ivs[p][Len(ivs[p])]
         IN (Len(ivs'[p]) > Len(ivs[p]) /\ \E l \in x.lv \ Range(ivs'[p][Len(ivs'[p])].mem) : dnode[l] # 0)
            => /\ Range(x.mem) \ x.lv # {}
               /\ \A c \in ChunksOf(p) : \A v \in AckedV(c) : \A d \in Range(x.mem) \ x.lv :
                    v \in dlog[d][c] /\ miss[d][c] = NoMiss]_vars

\* 18. An acknowledged write is not stranded: if a disk that is not gone, nor
\* Removed, can serve all of a chunk's committed writes, holding them and
\* listing nothing of it, a member of its PG's current interval, up or down,
\* can serve the acknowledged ones. Remove waits for the recovered report
\* and an acknowledged write needs every live member, so losing every member
\* that took a removed disk's place is a real loss of every copy. That
\* such a disk exists is not claimed: a holder that truly dies leaves none. Nor
\* is a read that succeeds: a refused version peering keeps can sit above the
\* acknowledged ones, and with its one holder dead the chunk stays unfound
\* though a member holds them all. A disk the PG left before that version, which
\* holds them all and lists nothing, is no more a source than that member: only
\* a disk that also holds the versions peering kept counts (ServesCommitted).
\* A holder down only because its log is full is not dead: it stays a source (26).
\* Nor is it claimed while, before any decision of the current interval, every
\* up member holds the newest acknowledged version in doubt or lists the chunk
\* and a disk up in a past interval since the last activation that the interval
\* left holds it: the decision reads it from there (FormerSources).
HoldsAckedOf(d, c, A) ==
    LET want == Content(c, UNION {Chain(c, v) : v \in A})
        got == Content(c, dlog[d][c] \ Uncopied(d, c))
    IN /\ dnode[d] # 0
       /\ \A b \in 1..Blocks[c] : got[b] >= want[b]
HoldsAcked(d, c) == HoldsAckedOf(d, c, AckedV(c))

CanServe(d, c) == HoldsAcked(d, c) /\ miss[d][c] = NoMiss
ServesCommitted(d, c) == miss[d][c] = NoMiss /\ HoldsAckedOf(d, c, {u.v : u \in CommitAt(c)})

\* d was removed from p, the last interval naming it listing it leaving, and
\* every member of the interval after it is gone. Property 13 has those
\* members hold every version d held at the removal, so a config checking 18
\* or 23 with removals and losses checks 13 too.
Removed(p, d) ==
    LET I == {i \in 1..Len(ivs[p]) : (D_(59,
                                     d \in Mem(p, i)
                                     ,
                                     TRUE           
                                     ) /\ (
                                     d \in Mem(p, i)
                                     ))
                                                    }
    IN /\ I # {}
       /\ d \in ivs[p][Max(I)].lv
       /\ Max(I) < Len(ivs[p])
       /\ \A e \in Mem(p, Max(I) + 1) : dnode[e] = 0

NoStranded ==
    (D_(65,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (TRUE           /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(66,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ TRUE                                                   )
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(67,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : TRUE           /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(68,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ TRUE                 )
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(69,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ TRUE   
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(70,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ TRUE                                  
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(71,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ TRUE                                                                            
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(72,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ TRUE                                                                                                 
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(73,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : TRUE                /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ) /\ D_(74,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ,
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ TRUE                                            
    ) /\ (
    \A c \in Chunk :
       LET p == ChunkPG[c]
           want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
       IN (AckedV(c) # {} /\ \E d \in Disk : ~Removed(p, d) /\ ServesCommitted(d, c))
          => \/ \E d \in Mem(p, Cur(p)) : CanServe(d, c)
             \/ /\ Formers
                /\ ~\E n \in Node : Decided(n, p, Cur(p))
                /\ \A d \in UpIn(p, Cur(p)) : dbt[d][c] >= Newest(AckedV(c)) \/ miss[d][c] # NoMiss
                /\ \E d \in UNION {UpIn(p, i) : i \in tbl[Len(tbl)][p].la..Cur(p) - 1} \ Mem(p, Cur(p)) : CanServe(d, c)
             \/ \E n \in Node : IvAt(n, p) = Cur(p) /\ \E d \in FormerSources(n, p, c) : CanServe(d, c)
    ))
                                                                                                       

\* 19. An activated primary has a source: for a chunk with an acknowledged
\* write of its interval or before, a member of its interval can serve them
\* all. A primary a later interval left behind, not yet told, has none of the
\* writes acknowledged there, and serves no read without its lease. A holder that truly dies leaves none, so it is claimed only
\* while no disk has gone. A write of a primary that lists the chunk would leave
\* none, landing on members that list it alone while its clean copies are down,
\* and so would a write its clean copies log beyond a member that lists the
\* chunk, once they are down for a peering that member decides beside members
\* in maintenance: it keeps a version they hold only under the dropped one. The
\* hold stops both: a write waits while any up member lists the chunk. Nor is a
\* source claimed for a version no client heard OK for: one whose
\* record fails on its primary's own log after it reached members that list the
\* chunk alone is kept while the primary is down, since those replies cannot
\* show it unacknowledged, and the primary, back, lists the chunk for it though
\* it holds every acknowledged write: it counts as the source. A primary that
\* lists the chunk and logs the version does not: its write is what the hold
\* stops. Nor for a version a lost record took from its last clean copy
\* (lsrc), as for one whose last clean copy's disk dies: members holding it
\* only under a dropped later write are listed, and cannot serve it. A disk
\* up in a peered past interval that the interval left, holding the kept
\* version as its newest, is a source too (FormerSources).
PrimarySource ==
    (D_(88,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ TRUE                        
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(89,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ TRUE          
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(90,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ TRUE       
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(91,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ TRUE        
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(92,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ TRUE  
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(93,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ TRUE                                          
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(94,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ TRUE                     )
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(95,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ TRUE                 
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(96,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ TRUE                  
                                                  
                                                              
                                                        
    ) /\ D_(97,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ TRUE                  
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(98,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ TRUE                              
                         /\ miss[d][c] \notin dlog[d][c]
    ) /\ D_(99,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ,
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : IvOfV(v) <= IvAt(n, p)}
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ TRUE                        
    ) /\ (
    \A p \in PG, n \in Node, c \in Chunk :
       LET A == {v \in AckedV(c) : (D_(75,
                                   IvOfV(v) <= IvAt(n, p)
                                   ,
                                   TRUE                  
                                   ) /\ (
                                   IvOfV(v) <= IvAt(n, p)
                                   ))
                                                         }
       IN (/\ \A d \in Node : dnode[d] # 0
           /\ ChunkPG[c] = p
           /\ Leads(n, p)
           /\ pr[n][p].act
           /\ A # {}
           /\ [c |-> c, v |-> Newest(AckedV(c))] \notin lsrc
           /\ Decided(n, p, IvAt(n, p)))
          => \/ \E d \in FormerSources(n, p, c) : HoldsAckedOf(d, c, A)
             \/ \E d \in Mem(p, IvAt(n, p)) :
                   /\ HoldsAckedOf(d, c, A)
                   /\ \/ miss[d][c] = NoMiss
                      \/ /\ miss[d][c] > Newest(A)
                         /\ d = PrimDisk(p, IvOfV(miss[d][c]))
                         /\ miss[d][c] \notin dlog[d][c]
    ))
                                                        

\* The versions of c a later activated decision does not rest on.
Dropped(c) ==
    {r.v : r \in {y \in vers : (D_(101,
                               y.c = c /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ x.k > IvOfV(y.v) /\ y.v \notin Chain(c, x.kept[c])
                               ,
                               TRUE    /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ x.k > IvOfV(y.v) /\ y.v \notin Chain(c, x.kept[c])
                               ) /\ D_(102,
                               y.c = c /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ x.k > IvOfV(y.v) /\ y.v \notin Chain(c, x.kept[c])
                               ,
                               y.c = c /\ TRUE              
                                                                                          
                               ) /\ D_(103,
                               y.c = c /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ x.k > IvOfV(y.v) /\ y.v \notin Chain(c, x.kept[c])
                               ,
                               y.c = c /\ \E x \in ActDecs :
                    TRUE             /\ x.k > IvOfV(y.v) /\ y.v \notin Chain(c, x.kept[c])
                               ) /\ D_(104,
                               y.c = c /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ x.k > IvOfV(y.v) /\ y.v \notin Chain(c, x.kept[c])
                               ,
                               y.c = c /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ TRUE             /\ y.v \notin Chain(c, x.kept[c])
                               ) /\ D_(105,
                               y.c = c /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ x.k > IvOfV(y.v) /\ y.v \notin Chain(c, x.kept[c])
                               ,
                               y.c = c /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ x.k > IvOfV(y.v) /\ TRUE                          
                               ) /\ (
                               y.c = c /\ \E x \in ActDecs :
                    x.p = ChunkPG[c] /\ x.k > IvOfV(y.v) /\ y.v \notin Chain(c, x.kept[c])
                               ))
                                                                                          }}

\* 14. A primary serving a PG's reads returns, from a chunk it lists nothing of,
\* every acknowledged write's bytes and no dropped version's: each block of what
\* it serves is at the newest acknowledged version that wrote it, or above, and
\* at no version a later activated decision dropped. It serves what its index
\* maps, never a version its store keeps gated. A read of a listed chunk is
\* refused.
Served(n, own, c) ==
    Held(own, c) \ {r.v : r \in {x \in pend \cup (IF Bug("ServeRefused") THEN {} ELSE refd) : (D_(106,
                                                                                              x.n = n /\ x.c = c
                                                                                              ,
                                                                                              TRUE    /\ x.c = c
                                                                                              ) /\ D_(107,
                                                                                              x.n = n /\ x.c = c
                                                                                              ,
                                                                                              x.n = n /\ TRUE   
                                                                                              ) /\ (
                                                                                              x.n = n /\ x.c = c
                                                                                              ))
                                                                                                                }}

ReadsAcked ==
    (D_(108,
    \A n \in Node, p \in PG : Reading(n, p) =>
       LET own == PrimDisk(p, IvAt(n, p))
       IN \A c \in ChunksOf(p) : miss[own][c] = NoMiss =>
            LET got == Content(c, Served(n, own, c))
                want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
                gone == Dropped(c)
            IN \A b \in 1..Blocks[c] : got[b] >= want[b] /\ got[b] \notin gone
    ,
    \A n \in Node, p \in PG : Reading(n, p) =>
       LET own == PrimDisk(p, IvAt(n, p))
       IN \A c \in ChunksOf(p) : miss[own][c] = NoMiss =>
            LET got == Content(c, Served(n, own, c))
                want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
                gone == Dropped(c)
            IN \A b \in 1..Blocks[c] : TRUE              /\ got[b] \notin gone
    ) /\ D_(109,
    \A n \in Node, p \in PG : Reading(n, p) =>
       LET own == PrimDisk(p, IvAt(n, p))
       IN \A c \in ChunksOf(p) : miss[own][c] = NoMiss =>
            LET got == Content(c, Served(n, own, c))
                want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
                gone == Dropped(c)
            IN \A b \in 1..Blocks[c] : got[b] >= want[b] /\ got[b] \notin gone
    ,
    \A n \in Node, p \in PG : Reading(n, p) =>
       LET own == PrimDisk(p, IvAt(n, p))
       IN \A c \in ChunksOf(p) : miss[own][c] = NoMiss =>
            LET got == Content(c, Served(n, own, c))
                want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
                gone == Dropped(c)
            IN \A b \in 1..Blocks[c] : got[b] >= want[b] /\ TRUE              
    ) /\ (
    \A n \in Node, p \in PG : Reading(n, p) =>
       LET own == PrimDisk(p, IvAt(n, p))
       IN \A c \in ChunksOf(p) : miss[own][c] = NoMiss =>
            LET got == Content(c, Served(n, own, c))
                want == Content(c, UNION {Chain(c, v) : v \in AckedV(c)})
                gone == Dropped(c)
            IN \A b \in 1..Blocks[c] : got[b] >= want[b] /\ got[b] \notin gone
    ))
                                                                              

\* And each block it serves is at a version that was acknowledged or kept, so
\* not at one refused and not yet settled, which ReadsAcked passes: it sits
\* above every acknowledged version and no decision dropped it yet.
ReadsMapped ==
    \A n \in Node, p \in PG : Reading(n, p) =>
       LET own == PrimDisk(p, IvAt(n, p))
       IN \A c \in ChunksOf(p) : miss[own][c] = NoMiss =>
            LET got == Content(c, Served(n, own, c))
                mapped == AllAckedV(c) \cup UNION {Chain(c, u.v) : u \in EverCommitAt(c)}
            IN \A b \in 1..Blocks[c] : got[b] = 0 \/ got[b] \in mapped

\* 15. A primary whose interval a failed version ended always asks for the next
\* in the end: nothing of its PG waits for ever.
IntervalEnds == \A p \in PG : <>[]((D_(122,
                                   \A n \in Node : Leads(n, p) /\ pr[n][p].ask => reqIv[p] = IvAt(n, p)
                                   ,
                                   \A n \in Node : TRUE        /\ pr[n][p].ask => reqIv[p] = IvAt(n, p)
                                   ) /\ D_(123,
                                   \A n \in Node : Leads(n, p) /\ pr[n][p].ask => reqIv[p] = IvAt(n, p)
                                   ,
                                   \A n \in Node : Leads(n, p) /\ TRUE         => reqIv[p] = IvAt(n, p)
                                   ) /\ (
                                   \A n \in Node : Leads(n, p) /\ pr[n][p].ask => reqIv[p] = IvAt(n, p)
                                   ))
                                                                                                       )

\* 16. Every client gets an answer: no version stays unanswered for ever.
AllAnswered == <>[](pend = {})
\* Or each pending version's PG has a full disk up in its current interval and
\* the table bound left no room to mark it down, as Settled's escape: a fold can
\* take the spare table.
AllAnsweredOrBound ==
    <>[]((D_(125,
         pend = {} \/ ((\A r \in pend : UpIn(ChunkPG[r.c], Cur(ChunkPG[r.c])) \cap full # {}) /\ ~TableRoom)
         ,
         pend = {} \/ ((TRUE                                                                ) /\ ~TableRoom)
         ) /\ D_(126,
         pend = {} \/ ((\A r \in pend : UpIn(ChunkPG[r.c], Cur(ChunkPG[r.c])) \cap full # {}) /\ ~TableRoom)
         ,
         pend = {} \/ ((\A r \in pend : UpIn(ChunkPG[r.c], Cur(ChunkPG[r.c])) \cap full # {}) /\ TRUE      )
         ) /\ (
         pend = {} \/ ((\A r \in pend : UpIn(ChunkPG[r.c], Cur(ChunkPG[r.c])) \cap full # {}) /\ ~TableRoom)
         ))
                                                                                                            )

\* 20. A store's gated versions settle: once a PG's current interval activated,
\* no up member whose node runs keeps a version of the PG gated, unless the
\* table bound left the new interval asked for unmade.
GatesSettle ==
    <>[]((D_(132,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ,
         \A p \in PG :
           (TRUE                                  ) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ) /\ D_(133,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ,
         \A p \in PG :
           (\E x \in act : TRUE    /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ) /\ D_(134,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ,
         \A p \in PG :
           (\E x \in act : x.p = p /\ TRUE        ) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ) /\ D_(135,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ TRUE              =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ) /\ D_(136,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : TRUE         /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ) /\ D_(137,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ,
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ TRUE              =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ) /\ (
         \A p \in PG :
           (\E x \in act : x.p = p /\ x.k = Cur(p)) /\ reqIv[p] # Cur(p) =>
             \A d \in UpIn(p, Cur(p)) : dnode[d] # 0 /\ Running(dnode[d]) =>
               \A g \in gat[d] : ChunkPG[g.c] # p \/ g.v \notin dlog[d][g.c]
         ))
                                                                            )

\* 21. A store's gated versions of a PG that left its disk settle: once the
\* newest table names a disk in no interval of a PG since the last activated
\* one, the running node on it, unless cut off from the control plane, keeps no
\* version of the PG gated, which would hold its log past the version for good.
LeftGatesSettle ==
    <>[]((D_(150,
         \A n \in Node, p \in PG :
           Running(n) /\ n \notin stale /\ dnode[ddisk[n]] = n /\ ~Named(Len(tbl), p, ddisk[n]) =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ,
         \A n \in Node, p \in PG :
           TRUE       /\ n \notin stale /\ dnode[ddisk[n]] = n /\ ~Named(Len(tbl), p, ddisk[n]) =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ) /\ D_(151,
         \A n \in Node, p \in PG :
           Running(n) /\ n \notin stale /\ dnode[ddisk[n]] = n /\ ~Named(Len(tbl), p, ddisk[n]) =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ,
         \A n \in Node, p \in PG :
           Running(n) /\ TRUE           /\ dnode[ddisk[n]] = n /\ ~Named(Len(tbl), p, ddisk[n]) =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ) /\ D_(152,
         \A n \in Node, p \in PG :
           Running(n) /\ n \notin stale /\ dnode[ddisk[n]] = n /\ ~Named(Len(tbl), p, ddisk[n]) =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ,
         \A n \in Node, p \in PG :
           Running(n) /\ n \notin stale /\ TRUE                /\ ~Named(Len(tbl), p, ddisk[n]) =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ) /\ D_(153,
         \A n \in Node, p \in PG :
           Running(n) /\ n \notin stale /\ dnode[ddisk[n]] = n /\ ~Named(Len(tbl), p, ddisk[n]) =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ,
         \A n \in Node, p \in PG :
           Running(n) /\ n \notin stale /\ dnode[ddisk[n]] = n /\ TRUE                          =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ) /\ (
         \A n \in Node, p \in PG :
           Running(n) /\ n \notin stale /\ dnode[ddisk[n]] = n /\ ~Named(Len(tbl), p, ddisk[n]) =>
             \A g \in gat[ddisk[n]] : ChunkPG[g.c] # p \/ g.v \notin dlog[ddisk[n]][g.c]
         ))
                                                                                        )

\* The interval that answers a version acknowledged in this step: the one
\* activating, the current one of a primary answering a resend, or the
\* version's own.
AckIv(y) ==
    LET new == {a \in act' \ act : (D_(154,
                                   a.p = ChunkPG[y.c]
                                   ,
                                   TRUE              
                                   ) /\ (
                                   a.p = ChunkPG[y.c]
                                   ))
                                                     }
        re == {n \in Node : (D_(155,
                            pin'[n] # pin[n]
                            ,
                            TRUE            
                            ) /\ (
                            pin'[n] # pin[n]
                            ))
                                            }
    IN IF new # {} THEN (CHOOSE a \in new : TRUE).k
       ELSE IF re # {} THEN IvAt(CHOOSE n \in re : TRUE, ChunkPG[y.c])
       ELSE IvOfV(y.v)

\* 17. A version is acknowledged only on at least min_live clean copies in the
\* interval that answers it: members that logged it and list nothing of its
\* chunk, so losing any one disk that lists the chunk, or any one disk at all
\* with min_live 2, leaves a member that can serve it. Those in maintenance count
\* as they do toward min_live. A member that persisted a later interval's list
\* since counts by its log alone.
AckedOnMinLive == [][\A y \in ackd' \ ackd :
    LET p == ChunkPG[y.c]
        i == AckIv(y)
        clean(d) == miss'[d][y.c] = NoMiss \/ persIv'[d][p] > i
    IN Cardinality({d \in Mem(p, i) : (D_(156,
                                      St(p, i, d) = "maint" \/ (y.v \in dlog'[d][y.c] /\ clean(d))
                                      ,
                                      St(p, i, d) = "maint" \/ (TRUE                  /\ clean(d))
                                      ) /\ D_(157,
                                      St(p, i, d) = "maint" \/ (y.v \in dlog'[d][y.c] /\ clean(d))
                                      ,
                                      St(p, i, d) = "maint" \/ (y.v \in dlog'[d][y.c] /\ TRUE    )
                                      ) /\ (
                                      St(p, i, d) = "maint" \/ (y.v \in dlog'[d][y.c] /\ clean(d))
                                      ))
                                                                                                  })
         >= MinLiveOf(p, i)]_vars

\* 22. A write held for its chunk's copies does not wait for ever: recovery
\* reaches the chunk, so in the end no active primary holds a write it would
\* order but for Degraded.
HeldForCopies(n, x) ==
    LET c == Writes[x.w].c
        p == ChunkPG[c]
    IN /\ Running(n)
       /\ Leads(n, p)
       /\ pr[n][p].act
       /\ ~pr[n][p].ask
       /\ ~Fenced(n, x)
       /\ Degraded(p, IvAt(n, p), c)

HeldWritesOrdered == <>[](\A n \in Node : \A x \in pin[n] : ~HeldForCopies(n, x))

\* 23. A give-up loses only what no disk left holds: when one commits, no disk
\* that is not gone nor Removed, the table names (Named) and is no up member of
\* the PG's current interval holds any acknowledged version of a chunk of the
\* PG, and no such disk, named or not, can serve a chunk the give-up drops,
\* holding its committed writes as 18 counts them. Removed is excepted for 18's
\* reason. A give-up changes only which of the
\* named intervals peering reaches: a disk the table no longer names, removed
\* while a member after it lives, keeps its log, which peering would not read
\* give-up or not.
GiveUpOnlyLost == [][\A p \in PG : (GU(p))' > GU(p) =>
    \A c \in ChunksOf(p), d \in Disk : ~Removed(p, d) =>
       /\ dnode[d] # 0 /\ Named(Len(tbl), p, d) /\ AckedV(c) \cap dlog[d][c] # {} => d \in UpIn(p, Cur(p))
       /\ AckedV(c) # {} /\ ServesCommitted(d, c) => c \notin GiveUpDrops(p)]_vars

\* 28. A give-up keeps what a disk holds whole: a node adopting a table that
\* gives a chunk up keeps, of its disk's copy, the newest version it holds a
\* true image of, every version that one rests on held, and nothing it did
\* not hold.
TrueImage(d, c) == Newest({u \in Held(d, c) : (D_(160,
                                              Chain(c, u) \subseteq Held(d, c)
                                              ,
                                              TRUE                            
                                              ) /\ (
                                              Chain(c, u) \subseteq Held(d, c)
                                              ))
                                                                              })
GiveUpKeepsImage == [][\A n \in Node : ep'[n] > ep[n] =>
    LET d == ddisk[n]
    IN \A c \in GiveUpsAdopted(n, ep'[n]) :
         /\ Held(d, c)' \subseteq Held(d, c)
         /\ Newest(Held(d, c)') = TrueImage(d, c)]_vars

\* 24. A client write takes effect once, however often it is sent: no two
\* committed versions of a chunk carry the same write. A reissue under a new
\* incarnation is another write.
AppliedOnce ==
    \A c \in Chunk : \A u, u2 \in CommitAt(c) : WOf(c, u.v) = WOf(c, u2.v) => u.v = u2.v

\* 25. A write is answered stale only once its client heard an earlier
\* attempt's answer, since the client takes a stale answer as final.
StaleOnlyHeard == "stale" \notin bad

\* 26. A chunk peering found a source for is recovered: once a PG's current
\* interval activated, in the end no up member lists a chunk its decision did
\* not leave unfound, nor one a member down for a full log holds clean though
\* the decision did not reach it, unless the table bound left the new interval
\* its primary asked for unmade. The source may be a member down only because
\* its log is full (FullSources), so an acknowledged chunk whose one clean copy
\* is on a full disk stays readable, however late that disk answers. Claimed
\* only for plans where no source dies or stops.
FoundRecovered ==
    <>[]((D_(186,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ,
         \A n \in Node, p \in PG :
           (/\ TRUE      
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ) /\ D_(187,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ TRUE       
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ) /\ D_(188,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ TRUE        
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ) /\ D_(189,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ TRUE                     
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ) /\ D_(190,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ,
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ TRUE                 )
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)}
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ) /\ (
         \A n \in Node, p \in PG :
           (/\ Running(n)
            /\ Leads(n, p)
            /\ pr[n][p].act
            /\ Decided(n, p, IvAt(n, p))
            /\ reqIv[p] # IvAt(n, p))
           => LET k == IvAt(n, p)
                  found == {c \in ChunksOf(p) : (D_(184,
                                                c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)
                                                ,
                                                TRUE                                                                          
                                                ) /\ (
                                                c \notin TheDec(n, p, k).unf \/ \E e \in Mem(p, k) : FullServes(n, p, k, e, c)
                                                ))
                                                                                                                              }
              IN \A c \in found : \A d \in UpIn(p, k) : miss[d][c] = NoMiss
         ))
                                                                           )

\* A chunk leaves the decision's unfound set only for a read recovery takes: a
\* member of the interval down for a full log, or a former disk the decision
\* would read it from, then holds its kept version as its newest, nothing of it
\* gated.
FullLateServes ==
    [][\A x \in dec : \A c \in x.unf :
         \/ \A y \in dec' : y.p = x.p /\ y.k = x.k /\ y.n = x.n /\ y.r = x.r => c \in y.unf
         \/ \E e \in Mem(x.p, x.k) : /\ St(x.p, x.k, e) = "down"
                                     /\ e \in full
                                     /\ dnode[e] # 0
                                     /\ Newest(Held(e, c)) = x.kept[c]
                                     /\ GatedOn(dnode[e], e, c) = {}
         \/ \E e \in x.fs[c] : /\ dnode[e] # 0
                               /\ miss[e][c] = NoMiss
                               /\ Newest(Held(e, c)) = x.kept[c]
                               /\ GatedOn(dnode[e], e, c) = {}]_vars

\* The resend table names only versions its disk logs, so Known keeps an entry
\* exactly when the disk holds its version (Held), the set conformance
\* compares with the store's table.
IdsLogged == \A d \in Disk : \A g \in ids[d] : g.v \in dlog[d][g.c]

\* 27. Read repair changes no member's map: a step that fetches or maps a
\* member's copy leaves every variable of the protocol as it was, so each
\* member holds each block at the version it did; and every copy a disk holds
\* is its version's bytes or unreadable, never another version's. Together:
\* what a read returns, (chunk, block) to (version, bytes), is the protocol's.
RepairStutters == [][fix' # fix => UNCHANGED <<notRepair, faults>>]_vars
RightBytes == \A d \in Disk : \A e \in rot[d] : e.w = 0
-----------------------------------------------------------------------------
\* Configurations: the .cfg files substitute these for the constants. PG 1 is
\* in a rep3 pool with min_live 2; PG 2 in a rep2 pool with min_live 2 that
\* allows maintenance.

PGs == {1, 2}
OnePG == {2}
OneChunk == {2}
FirstPG == {1}
MinLive2 == [p \in PGs |-> 2]
MinLive1 == [p \in PGs |-> 1]
MaintPG2 == [p \in PGs |-> p = 2]
Mem3 == [p \in PGs |-> IF p = 1 THEN <<1, 2, 3>> ELSE <<2, 3>>]
Mem3Lead3 == [p \in PGs |-> IF p = 1 THEN <<1, 2, 3>> ELSE <<3, 2>>]
Mem3Wide == [p \in PGs |-> IF p = 1 THEN <<1, 2, 3>> ELSE <<2, 3, 1>>]
Nodes3 == {1, 2, 3}
Nodes4 == {1, 2, 3, 4}
Exact == [n \in Nodes4 |-> {1000}]
NoSlew == [n \in Nodes4 |-> {0}]

\* Chunk 1 is in PG 1, chunk 2 in PG 2, each with two blocks.
Chunks2 == {1, 2}
ChunkInPG == [c \in Chunks2 |-> c]
Blocks22 == [c \in Chunks2 |-> 2]
Chunks1 == {1}
ChunkInPG1 == [c \in Chunks1 |-> 1]
Blocks1 == [c \in Chunks1 |-> 1]

\* Two writes covering part of each of chunk 1's blocks.
Partial ==
    <<[c |-> 1, blk |-> 1, whole |-> FALSE, inc |-> 0, re |-> 0, after |-> 0],
      [c |-> 1, blk |-> 2, whole |-> FALSE, inc |-> 0, re |-> 0, after |-> 0]>>
\* The same to chunk 2.
Partial2 == [i \in 1..2 |-> [Partial[i] EXCEPT !.c = 2]]
\* To chunk 2's first block: a daemon's write W (incarnation 1), its successor's
\* reissue W' once it died, and the successor's next write W2 once W' is
\* acknowledged.
Session ==
    <<[c |-> 2, blk |-> 1, whole |-> TRUE, inc |-> 1, re |-> 0, after |-> 0],
      [c |-> 2, blk |-> 1, whole |-> TRUE, inc |-> 2, re |-> 1, after |-> 0],
      [c |-> 2, blk |-> 1, whole |-> TRUE, inc |-> 2, re |-> 0, after |-> 2]>>
\* Both, for deep.
Both ==
    Partial \o
    <<[c |-> 2, blk |-> 1, whole |-> TRUE, inc |-> 1, re |-> 0, after |-> 0],
      [c |-> 2, blk |-> 1, whole |-> TRUE, inc |-> 2, re |-> 3, after |-> 0],
      [c |-> 2, blk |-> 1, whole |-> TRUE, inc |-> 2, re |-> 0, after |-> 4]>>
\* One whole-block write to chunk 1, for ci-leases and ci-full.
OneWhole == <<[c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 0, re |-> 0, after |-> 0]>>
\* Then a second to the same block once the first is acknowledged, for
\* ci-full-source.
TwoWhole == OneWhole \o <<[OneWhole[1] EXCEPT !.after = 1]>>

Mark(d, to) == [k |-> "mark", d |-> d, to |-> to]
Repl(p, old, new) == [k |-> "replace", p |-> p, old |-> old, new |-> new]
Rot(p) == [k |-> "rotate", p |-> p]
AddM(p, old, new) == [k |-> "add", p |-> p, old |-> old, new |-> new]
RemoveM(p) == [k |-> "remove", p |-> p]
StayM(p, l, out) == [k |-> "stay", p |-> p, l |-> l, out |-> out]
DropM(p) == [k |-> "drop", p |-> p]
LostM(d) == [k |-> "lost", d |-> d]
Tab(p, mem, marks, lv) == [k |-> "refill", p |-> p, mem |-> mem, marks |-> marks, lv |-> lv]
ML(p, to) == [k |-> "minlive", p |-> p, to |-> to]
Ed(p, mem, marks) == [k |-> "edit", p |-> p, mem |-> mem, marks |-> marks]
Plan(m, w, f) == [free |-> FALSE, m |-> m, w |-> w, f |-> f, t |-> 600, k |-> 1, s |-> Spare]
WithFlags(S, f) == {[x EXCEPT !.f = @ \cup f] : x \in S}

\* The membership faults on 3 nodes, each with the writes whose rules it tests.
\* A member removed and added back; PG 2 is below min_live in between.
RemovedAndBack == Plan(<<Mark(3, "down"), Mark(3, "up")>>, Partial, {})
\* PG 1's primary down and back: a member live in the last activated interval
\* that its peering never reached returns.
PrimaryBack == Plan(<<Mark(1, "down"), Mark(1, "up")>>, Partial, {})
\* A member down and back, then the primary moved to it.
DownBackMoved == Plan(<<Mark(2, "down"), Mark(2, "up"), Rot(1)>>, Partial, {})
\* A disk formatted again, replaced by its new disk.
Reformatted == Plan(<<Repl(1, 3, 4)>>, Partial, {"format"})
\* PG 2 short of min_live only by a member in maintenance; its primary stays.
MaintKeepsPrimary == Plan(<<Mark(3, "maint"), Mark(3, "up")>>, Session, {"die"})
\* PG 2's primary in maintenance: the primary moves to 3 and back.
PrimaryAway == Plan(<<Mark(2, "maint"), Mark(2, "up")>>, Session, {"die"})
\* A replica moved under a primary that stays, then the primary moved to the
\* replica's old disk, which leads from the table that adds it: live in
\* interval 1, not in the interval before.
ReplicaThenPrimary == Plan(<<AddM(2, 3, 1), RemoveM(2), Tab(2, <<3, 1, 2>>, <<"up", "up", "up">>, {2})>>, Session, {})
\* The primary moved to an empty disk, which leads from the table that adds it,
\* then the other member in maintenance.
PrimaryThenMaint == Plan(<<Tab(2, <<1, 3, 2>>, <<"up", "up", "up">>, {2}), Mark(3, "maint")>>, Session, {})
\* A replica moved, then the primary in maintenance, so the new disk leads.
ReplicaThenMaint == Plan(<<Tab(2, <<2, 1, 3>>, <<"up", "up", "up">>, {3}), Mark(2, "maint")>>, Session, {"restart"})
\* A primary restart with no membership change, and the daemon's successor.
Restarted == Plan(<<>>, Session, {"restart", "die"})
\* PG 2 below min_live while its primary stays, then the primary moved away.
BelowMinLive == Plan(<<Mark(3, "down"), Mark(3, "up"), Mark(2, "maint")>>, Session, {})
\* The same with maintenance instead of down, and partial writes: the new
\* primary merges only once recovery brought it every kept version.
MaintMerges == Plan(<<Mark(3, "maint"), Mark(3, "up"), Mark(2, "maint")>>, Partial2, {})
\* Two activations and two spare tables, so a report can be folded late.
LateReport == [Plan(<<Mark(3, "down"), Mark(3, "up")>>, <<>>, {}) EXCEPT !.s = 2]
\* PG 2's member 3 in maintenance under the partial writes, the mark expiring
\* with its node down, and the node back.
MaintExpires == Plan(<<Mark(3, "maint"), Mark(3, "down"), Mark(3, "up")>>, Partial2, {})
MaintExpiryPlans == {MaintExpires}

\* PG 2's replica down, its primary stopped below min_live, then an empty disk
\* beside it: a write in flight is kept on the primary alone, and the primary
\* moves on from it.
LoneCopy == Plan(<<Mark(3, "down"), AddM(2, 3, 1), Mark(2, "down")>>, Session, {})
LonePlans == {LoneCopy}
\* The same with the second member refilled while the first leaves, which the
\* rule forbids, and two writes, so one is acknowledged on the primary alone
\* and a member that lists its chunk.
LoneSwap == Plan(<<Mark(3, "down"), Repl(2, 3, 1), Mark(2, "down"), Repl(2, 2, 3)>>, Partial2, {})
StrandPlans == {LoneSwap}
\* neg-replace-up: PG 2's member 3 in maintenance, W acknowledged on primary 2
\* alone, then 2, up, replaced by empty disk 1.
ReplaceUpPlans == {Plan(<<Mark(3, "maint"), Repl(2, 2, 1)>>, <<Partial2[1]>>, {})}
\* ci-refills: a member refilled and removed; the other member down while it
\* leaves and back; or the leaving member back in that member's place.
RefillDone == Plan(<<Mark(3, "down"), AddM(2, 3, 1), RemoveM(2)>>, Partial2, {})
RefillBack == Plan(<<Mark(3, "down"), AddM(2, 3, 1), Mark(2, "down"), Mark(2, "up"), RemoveM(2)>>, Partial2, {})
RefillStay == Plan(<<Mark(3, "down"), AddM(2, 3, 1), Mark(2, "down"), Mark(3, "up"), StayM(2, 3, 2), RemoveM(2)>>, Partial2, {})
Refilled(x) == [x EXCEPT !.f = {"restart", "format"}]
\* ci-refills-stay, -primary, -down-restart and -two fit 5 minutes with one partial
\* write; the -second configurations of the last two have the other.
OneWrite(x) == [x EXCEPT !.w = <<Partial2[1]>>]
SecondWrite(x) == [x EXCEPT !.w = <<Partial2[2]>>]
RefillPlans == WithFlags({Refilled(RefillDone)}, {"past", "late"})
\* ci-image: Y on the primary alone, dropped while the member is down, so the
\* primary holds X as its image; the member's disk is formatted and replaced,
\* and only the removed disk 3 holds X clean.
\* ci-image-holder: member 3 restarts with acknowledged v1's block rotted,
\* while v2 reached members 1 and 2 alone, and a rotation moves the lead to
\* member 2 with the old primary up: before or after a peering of the old
\* primary keeps v1, the old primary holds the kept version's image under a
\* gated version of its own.
\* ci-held-above: ImageHolderPlans with the old primary marked down instead of
\* a rotation, so no up member holds v1 as its image: member 2 holds v2 mapped.
HeldAbovePlans == {[Plan(<<Mark(1, "down")>>, TwoWhole, {"rot", "rot3", "restart", "stop2"}) EXCEPT !.k = 2]}
ImageHolderPlans == {[Plan(<<Rot(1)>>, TwoWhole, {"rot", "rot3", "restart", "stop2"}) EXCEPT !.k = 2]}
\* ci-lost-image: v1 acknowledged, v2 on the old primary alone, a rotation moves the lead to
\* member 2, whose peering keeps v1 with the old primary its image member; the old primary
\* restarts past a lost record that takes v1 before the activation persists its image entry,
\* and member 2 then orders v3 (LostImagePlans).
ThreeWhole == TwoWhole \o <<[OneWhole[1] EXCEPT !.after = 1]>>
LostImagePlans == {[Plan(<<Rot(1)>>, ThreeWhole, {"lostrec", "restart", "aimed1"}) EXCEPT !.k = 1]}
ImagePlans == {Plan(<<AddM(2, 3, 1), RemoveM(2), Mark(1, "down"), Mark(1, "up"),
                   Tab(2, <<2, 4>>, <<"up", "up">>, {})>>, Partial2, {"format"})}
\* ci-bounce: the primary marked down and back after the move, so the other
\* member is primary for an interval, then the format; deep-bounce does it
\* after ci-image's drop.
BouncePlans == {Plan(<<AddM(2, 3, 1), RemoveM(2), Mark(2, "down"), Mark(2, "up"),
                    Tab(2, <<2, 4>>, <<"up", "up">>, {})>>, Partial2, {"format"})}
BounceFullPlans == {Plan(<<AddM(2, 3, 1), RemoveM(2), Mark(1, "down"), Mark(1, "up"),
                        Mark(2, "down"), Mark(2, "up"),
                        Tab(2, <<2, 4>>, <<"up", "up">>, {})>>, Partial2, {"format"})}
\* deep-image-restart: ci-image with a primary restart as well as the format.
ImageRestartPlans == {[Plan(<<AddM(2, 3, 1), RemoveM(2), Mark(1, "down"), Mark(1, "up"),
                          Tab(2, <<2, 4>>, <<"up", "up">>, {})>>, Partial2, {"restart", "aimed", "format"})
                       EXCEPT !.k = 2]}
\* ci-image-restart: the move alone, then the restart and the format.
ImageRestartCutPlans == {[Plan(<<AddM(2, 3, 1), RemoveM(2)>>, Partial2, {"restart", "format"})
                          EXCEPT !.k = 2]}
\* neg-replay-forgets-drops: the move, then the primary's restart, its next
\* interval in a spare table and the other member's format.
ReplayDropsPlans == {[Plan(<<AddM(2, 3, 1), RemoveM(2)>>, Partial2, {"restart", "aimed", "format"})
                      EXCEPT !.k = 2]}
RefillBackDownPlans == {Refilled(RefillBack)}
\* ci-refills-down splits deep-refills-down by fault, and the restart by write.
RefillDownFormatPlans == WithFlags({[RefillBack EXCEPT !.f = {"format"}]}, {"late"})
RefillDownRestartPlans == WithFlags({[OneWrite(RefillBack) EXCEPT !.f = {"restart"}]}, {"past", "late"})
RefillDownRestartSecond == WithFlags({[SecondWrite(RefillBack) EXCEPT !.f = {"restart"}]}, {"past", "late"})
\* deep-refills-stay restarts any node; ci-refills-stay node 2, the first primary,
\* and ci-refills-stay-node1 node 1, with the plan's faults otherwise kept. Node 3's
\* restart does not fit 5 minutes, with or without folds or with a chunk counter
\* of 1, and is left to deep-refills-stay.
RefillStayPlans == {OneWrite(Refilled(RefillStay))}
RefillStayAt(x) == {[OneWrite(Refilled(RefillStay)) EXCEPT !.f = @ \cup {x, "past", "late"}]}
RefillStay1 == RefillStayAt("aimed1")
RefillStay2 == RefillStayAt("aimed")
\* ci-refills-back: the primary refilled and back, which it comes behind the others;
\* the leaving member back in one table with taking the other's place; a member
\* refilled, then declared lost.
RefillPrimary == Plan(<<Mark(2, "down"), AddM(2, 2, 1), Mark(2, "up"), RemoveM(2)>>, Partial2, {"restart"})
RefillReturn == Plan(<<Mark(3, "down"), AddM(2, 3, 1), Mark(2, "down"),
                       Tab(2, <<1, 3, 2>>, <<"up", "up", "down">>, {2}), RemoveM(2)>>, Partial2, {})
RefillLost == Plan(<<Mark(3, "down"), AddM(2, 3, 1), LostM(3), DropM(2)>>, Partial2, {})
RefillPrimaryPlans == WithFlags({OneWrite(RefillPrimary)}, {"past", "late"})
RefillBackPlans == WithFlags({RefillReturn, RefillLost}, {"late"})
\* ci-refills-two, on 4 nodes: both members refilled, one after the other or in
\* one table; and the first declared lost, leaving by the table that refills the
\* second, which returns.
RefillSecond == Plan(<<Mark(3, "down"), AddM(2, 3, 1), Mark(2, "down"), AddM(2, 2, 4), RemoveM(2)>>, Partial2, {})
RefillTogether == Plan(<<Mark(3, "down"), Mark(2, "down"),
                         Tab(2, <<1, 3, 4, 2>>, <<"up", "down", "up", "down">>, {2, 3}), RemoveM(2)>>, Partial2, {})
RefillLostSecond == Plan(<<Mark(3, "down"), AddM(2, 3, 1), Mark(2, "down"), LostM(3),
                           Tab(2, <<1, 4, 2>>, <<"up", "up", "down">>, {2}), Mark(2, "up"), RemoveM(2)>>, Partial2, {})
RefillTwoPlans == WithFlags({OneWrite(RefillSecond)}, {"past", "late"})
RefillTwoSecond == WithFlags({SecondWrite(RefillSecond)}, {"past", "late"})
RefillSecondPlans == {RefillSecond}
RefillTogetherPlans == WithFlags({RefillTogether}, {"past", "late"})
RefillLostPlans == {RefillLostSecond}
\* neg-drop-all-leaving: both members leaving, one lost, and the other holds what
\* no member can serve.
DropAllPlans == {Plan(<<Mark(3, "down"), AddM(2, 3, 1), Mark(2, "down"), AddM(2, 2, 4), LostM(3), DropM(2)>>, Partial2, {})}
\* heavy-parks, on 4 nodes: disk 3 down and refilled onto disk 1, which fills before
\* it recovers, so disk 4 joins with disk 1 parked beside disk 3, both leaving,
\* then removed on the recovered report; or disk 2 down and lost instead.
\* ci-parks has the first write alone and the removal; ci-parks-lost too, with
\* disk 2 marked down in the table that parks disk 1, to fit 5 minutes;
\* deep-parks-lost the first write alone and the lost plan; and neg-swap-full
\* the lost plan with disk 1 swapped out.
ParkFull == Plan(<<Mark(3, "down"), AddM(2, 3, 1), AddM(2, 1, 4), RemoveM(2)>>, Partial2, {})
ParkFullLost == Plan(<<Mark(3, "down"), AddM(2, 3, 1), AddM(2, 1, 4), Mark(2, "down"), LostM(2)>>, Partial2, {})
ParkDownLost == Plan(<<Mark(3, "down"), AddM(2, 3, 1),
                       Tab(2, <<2, 1, 3, 4>>, <<"down", "up", "down", "up">>, {1, 3}), LostM(2)>>, Partial2, {})
ParkPlans == {ParkFull, ParkFullLost}
ParkOnePlans == WithFlags({OneWrite(ParkFull)}, {"past", "late"})
ParkLostOnePlans == WithFlags({OneWrite(ParkDownLost)}, {"past", "late"})
ParkFullLostOnePlans == {OneWrite(ParkFullLost)}
ParkLostPlans == {ParkFullLost}
\* neg-park-unpaired: with disk 3 leaving, a table parks disks 1 and 2 too and
\* adds none, and the removal leaves the PG no member.
ParkAllPlans == {OneWrite(Plan(<<Mark(3, "down"), AddM(2, 3, 1),
                                 Tab(2, <<2, 1, 3>>, <<"up", "up", "down">>, {1, 2, 3}), RemoveM(2)>>, Partial2, {}))}

GiveUpM(p) == [k |-> "giveup", p |-> p]
\* ci-giveup-stopped: both members down together, refilled by nodes 1 and 4 in one
\* table and declared lost. If peering reached neither first, the PG is stopped:
\* with no spare table no activation is folded, so peering needs interval 1,
\* whose members are gone. Else the chunk is unfound, held only by the lost
\* disks. A give-up ends either.
TwoLost == <<Tab(2, <<1, 4, 2, 3>>, <<"up", "up", "down", "down">>, {2, 3}), LostM(2), LostM(3), GiveUpM(2)>>
GiveUpStoppedPlans == WithFlags({Plan(TwoLost, Partial2, {})}, {"past"})
\* ci-giveup-revert: disk 3 refilled by node 1 and declared lost, with a spare
\* table for the primary's renewal. If node 2's own record of W2 failed after
\* W2 reached disk 3, and the renewal's peering listed the chunk on disk 2 for
\* the W2 only disk 3 held, the chunk is unfound and given up, and disk 2 keeps W1.
GiveUpRevertPlans == {[Plan(<<Tab(2, <<2, 1, 3>>, <<"up", "up", "down">>, {3}), LostM(3), GiveUpM(2)>>, Partial2, {"ownfail"}) EXCEPT !.s = 1]}
\* neg-give-up-found gives up the chunk W1 is acknowledged on; neg-give-up-candidate
\* gives it up while disks 2 and 3, down, still hold it; neg-skip-past-give-up
\* has W2 acknowledged on node 1 alone after the give-up, while node 4 is in
\* maintenance, and then moves the primary to node 4 with node 1 in maintenance.
GiveUpFoundPlans == {Plan(<<GiveUpM(2)>>, <<Partial2[1]>>, {})}
GiveUpCandidatePlans == {Plan(<<TwoLost[1], GiveUpM(2)>>, <<Partial2[1]>>, {})}
\* neg-give-up-not-stopped moves disk 3 to node 1, removes it, and gives up the
\* new interval before it activates, while disk 3, named by the last activated
\* interval, holds W1.
GiveUpNotStoppedPlans == {Plan(<<AddM(2, 3, 1), RemoveM(2), GiveUpM(2)>>, <<Partial2[1]>>, {})}
\* ci-giveup-two-chunks: TwoLost with W1 on chunk 2 and a write to chunk 1, both
\* chunks in PG 2, so an unfound give-up of one must keep the other.
ChunksInPG2 == [c \in Chunks2 |-> 2]
GiveUpTwoChunksPlans == WithFlags({Plan(TwoLost, <<Partial2[1], [Partial[1] EXCEPT !.c = 1]>>, {})}, {"past", "late"})
\* heavy-giveup-second: node 1 joins, so peering lists the chunk on it for W1,
\* and may take W2 before recovery; then node 4 joins as disks 2 and 3 go
\* down, and they are lost. A give-up of the stopped PG keeps what node 1
\* holds, W2 without W1's block, which the next peering finds listed and held
\* by no other member: unfound, given up again.
GiveUpSecondPlans == {Plan(<<AddM(2, 3, 1), Tab(2, <<1, 4, 2, 3>>, <<"up", "up", "down", "down">>, {2, 3}),
                             LostM(2), LostM(3), GiveUpM(2), GiveUpM(2)>>, Partial2, {})}
\* ci-giveup-removed: disk 4 joins in disk 3's place and disk 3 is removed on
\* the recovered report; then both members are lost and the stopped PG given
\* up while disk 3, removed, still holds W1.
GiveUpRemovedPlans == WithFlags({Plan(<<AddM(2, 3, 4), RemoveM(2), Mark(2, "down"), Mark(4, "down"), LostM(2), LostM(4),
                                        GiveUpM(2)>>, <<Partial2[1]>>, {})}, {"past", "late"})
SkipPastPlans == {Plan(TwoLost \o <<Mark(4, "maint"), Tab(2, <<4, 1>>, <<"up", "maint">>, {})>>, <<Partial2[2]>>, {})}

\* ci-sources, each with a primary restart: a move whose removed member lacks Y;
\* a recovering member of rep3 that lacks Y, which both go to every member listing
\* under a veto. And the second write's primary lists the chunk: X's one source is
\* marked down, the primary takes a whole block alone, and the source returns.
MoveRestarted == Plan(<<AddM(2, 3, 1), RemoveM(2)>>, Partial2, {"restart"})
ListerRestarted == Plan(<<Mark(3, "down"), Mark(3, "up")>>, Partial, {"restart"})
LoneListerWrites ==
    <<Partial[1], [Partial[2] EXCEPT !.after = 1],
      [c |-> 1, blk |-> 2, whole |-> TRUE, inc |-> 0, re |-> 0, after |-> 1]>>
ListerOrders == Plan(<<ML(1, 2), Mark(3, "down"), Mark(3, "up")>>, LoneListerWrites, {})
\* ci-sources-lister-one: the same at min_live 1, where
\* the source counts as min_live clean copies.
ListerOrder1Plans == WithFlags({Plan(<<ML(1, 1), Mark(3, "down"), Mark(3, "up")>>, LoneListerWrites, {})}, {"past", "late"})
MoveSourcePlans == {MoveRestarted}
MoveAnswer == {[MoveRestarted EXCEPT !.w = <<Partial2[2]>>]}
ListerAnswer == {[ListerRestarted EXCEPT !.w = <<Partial[2]>>]}
\* ci-answers-node2 and ci-answers-node3: ListerAnswer at one node, with late copies.
ListerAnswerAt(x) == {[ListerRestarted EXCEPT !.w = <<Partial[2]>>, !.f = {"restart", x}]}
ListerAnswer2 == WithFlags(ListerAnswerAt("aimed"), {"late"})
ListerAnswer3 == WithFlags(ListerAnswerAt("stop2"), {"late"})
ListerPlans == {ListerRestarted}
LateAskPlans == WithFlags({[ListerRestarted EXCEPT !.f = {"restart", "lateask"}]}, {"past", "late"})
ListerOrderPlans == {ListerOrders}
\* ci-held and neg-no-degraded-hold: disk 3 returns listing chunk 1, then disk 2
\* goes down, leaving disk 1 the chunk's one clean copy, so a write waits for
\* recovery to reach disk 3.
HeldPlans == WithFlags({Plan(<<Mark(3, "down"), Mark(3, "up"), Mark(2, "down")>>, Partial, {})}, {"past", "late"})
\* ci-held-live, under fairness: PG 2's member 3 in maintenance, so W1 lands on
\* disk 2 alone, then back listing the chunk, which leaves disk 2 its one clean
\* copy, so W2, sent once W1 is acknowledged, waits for recovery.
HeldLivePlans == WithFlags({Plan(<<Mark(3, "maint"), Mark(3, "up")>>, <<Partial2[1], [Partial2[2] EXCEPT !.after = 1]>>, {})}, {"past", "late"})
\* ci-held-rotated, at min_live 1: the same, then the primary moved to disk 3, so
\* W2 waits for recovery of the primary's own copy alone.
HeldLiveRotPlans == {Plan(<<Mark(3, "maint"), Mark(3, "up"), Rot(2)>>, <<Partial2[1], [Partial2[2] EXCEPT !.after = 1]>>, {})}
\* neg-write-on-unfound, at min_live 1 under fairness: ci-held-live's plan, then
\* disk 2, W1's one clean copy, marked down, so the chunk is unfound and W2 is
\* held by its primary, which lists it, unless refused.
UnfoundPlans == {Plan(<<Mark(3, "maint"), Mark(3, "up"), Mark(2, "down")>>, <<Partial2[1], [Partial2[2] EXCEPT !.after = 1]>>, {})}
\* ci-lone-clean, at min_live 1: W1 on disk 2 alone, disk 3
\* back listing the chunk, then W2, and disk 2 down as the primary moves to disk
\* 3, which peers alone; disk 2 comes back a member.
LoneCleanPlans == {Plan(<<Mark(3, "down"), Mark(3, "up"), Ed(2, <<3, 2>>, <<"up", "down">>), Mark(2, "up")>>,
                        <<Partial2[1], [Partial2[2] EXCEPT !.after = 1]>>, {})}
\* ci-lone-clean-maint, at min_live 2 on PG 2 of disks 2, 3 and 1: the same
\* with disk 1 in maintenance, which counts toward min_live, each change once
\* the interval before it activated.
LoneCleanMaintPlans == {Plan(<<Mark(1, "maint"), Mark(3, "down"), Mark(3, "up"), Ed(2, <<3, 1, 2>>, <<"up", "maint", "down">>), Mark(2, "up")>>,
                             <<Partial2[1], [Partial2[2] EXCEPT !.after = 1]>>, {"settled"})}
\* neg-no-list-above: ci-sources' lister shape with the primary rotated to the
\* other member holding Y where the restart was.
ListerPrimaryPlans == {Plan(<<Mark(3, "down"), Mark(3, "up"), Rot(1)>>, Partial, {})}

\* ci-resend: two whole-block writes to chunk 1's one block, from two clients,
\* each sent up to MaxSend times, with answers that may be lost: the primary
\* moved, or restarted. ci-resend-faults: a member's refusal ending the interval
\* under a primary that stays, with a third send, so a lost reanswer is sent
\* again. ci-resend-held: the chunk left one clean copy, as in HeldPlans.
\* ci-resend-recovered: a member down for the writes, back, recovered and made
\* primary; marked down, it may refuse a write sent before ("past").
\* ci-resend-recovered-late: the same with late copies in place of "past", apart
\* so each fits the ci budget (ci-resend-held takes both). The recovered plans
\* send X alone: with Y as well, neg-resend-recovery-ids passed 4 million
\* states in 10 minutes unbroken. ci-resend-trim: the refusal and the recovered
\* plans with trimming. neg-resend-recovery-live-only needs Y
\* to overwrite X, so its member comes back as primary in one table.
Resend == <<[c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 0, re |-> 0, after |-> 0],
            [c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 0, re |-> 0, after |-> 0]>>
ResendPlans == {Plan(<<Rot(1)>>, Resend, {"lose"}), Plan(<<>>, Resend, {"lose", "restart"})}
ResendFailPlans == WithFlags({Plan(<<>>, Resend, {"lose", "mfail"})}, {"past", "late"})
ResendHeldPlans == WithFlags({Plan(<<Mark(3, "down"), Mark(3, "up"), Mark(2, "down")>>, <<Resend[1]>>, {"lose"})}, {"past", "late"})
ResendRecoveredPlans == {Plan(<<Mark(2, "down"), Mark(2, "up"), Rot(1)>>, <<Resend[1]>>, {"lose", "past"})}
ResendRecoveredLatePlans == {Plan(<<Mark(2, "down"), Mark(2, "up"), Rot(1)>>, <<Resend[1]>>, {"lose", "late"})}
\* ci-resend-fence: X sent with member 2 down, its answer lost; member 2 back
\* and recovered, then member 1 down, so that 2 leads, X sent again, and X's
\* session fenced on node 1: a copy from node 1 once it holds the fence
\* carries no entry of X (neg-resend-fence); ci-resend-fence-trim: the same
\* with "trim", whose copy carries no watermark either.
ResendFencePlans == {Plan(<<Mark(2, "down"), Mark(2, "up"), Mark(1, "down")>>, <<Resend[1]>>, {"lose", "fence1"})}
ResendFenceTrimPlans == WithFlags(ResendFencePlans, {"trim"})
ResendOverwrittenPlans == {Plan(<<Mark(2, "down"), Tab(1, <<2, 1, 3>>, <<"up", "up", "up">>, {})>>, Resend, {})}
TrimPlans == WithFlags({Plan(<<>>, Resend, {"lose", "mfail", "trim"}),
                        Plan(<<Mark(2, "down"), Mark(2, "up"), Rot(1)>>, <<Resend[1]>>, {"lose", "trim"})}, {"late"})
\* neg-resend-recovery-whole-range: chunks 1 and 2 in PG 1, a block each, a
\* write to each, and node 1, the primary, marked down: each write's version
\* is on disk 1 and one other, so peering drops both, and disks 2 and 3 each
\* list the chunk whose dropped version they hold.
ChunksInPG1 == [c \in Chunks2 |-> 1]
Blocks21 == [c \in Chunks2 |-> 1]
WholeRangePlans == {Plan(<<Mark(1, "down")>>, <<Resend[1], [Resend[1] EXCEPT !.c = 2]>>, {})}
\* neg-resend-reorders runs ResendPlans, neg-resend-dropped and neg-resend-at-once
\* the member refusal, neg-resend-recovery-ids the member made primary, and
\* neg-resend-no-watermark and neg-resend-trim-on-answer TrimPlans.

\* ci-peering and ci-peering-primary check the plans with membership changes
\* alone, but one, split by whether a replica or the primary changes first;
\* ci-restarts-at1..3 those with a restart or a format, under which a decision
\* can stop short of activation (CanStall), and ci-restarts-moved that one,
\* DownBackMoved, at 1.5 million states the largest by far.
PeerPlansReplica ==
    {RemovedAndBack, MaintKeepsPrimary, ReplicaThenPrimary, BelowMinLive, MaintMerges, LateReport}
PeerPlansPrimary == {PrimaryBack, PrimaryAway, PrimaryThenMaint}
PeerPlans == PeerPlansReplica \cup PeerPlansPrimary
\* neg-recovery-covers-at-read, neg-reorder-after-other-primary and
\* neg-merge-before-kept each run the one plan of PeerPlans that breaks it
\* within the budget.
PrimaryBackPlans == {PrimaryBack}
PrimaryAwayPlans == {PrimaryAway}
RestartPlans == {Reformatted, ReplicaThenMaint, Restarted, DownBackMoved}
\* ci-restarts-at1..3 and ci-restarts-moved split them, each under the budget.
\* ReplicaThenMaint, whose moved replica stays a leaving member, is past the
\* budget beside the others: at step 1 ci-restarts-at1-maint checks it alone
\* with node 2 restarting and ci-restarts-at1-maint13 with node 1 or 3; at
\* step 2 ci-restarts-at2 checks it with node 1 restarting,
\* ci-restarts-at2-maint with node 2 and ci-restarts-at2-maint3 with node 3.
\* With one fault at most, a behavior restarts one node or none, so the parts
\* cover it all.
RestartPlansMoved == {DownBackMoved}
RestartPlansStill == WithFlags(RestartPlans \ RestartPlansMoved, {"late"})
RestartPlansMaint == WithFlags({ReplicaThenMaint}, {"late"})
RestartPlansAt1 == RestartPlansStill \ RestartPlansMaint
RestartPlansAt2 == RestartPlansAt1 \cup WithFlags(RestartPlansMaint, {"aimed1"})
RestartPlansAt2Maint == WithFlags(RestartPlansMaint, {"aimed"})
RestartPlansAt2Maint3 == WithFlags(RestartPlansMaint, {"stop2"})
\* neg-report-before-activate: ReplicaThenMaint with no restart. The decision
\* of the interval that adds disk 1 stalls once the maintenance table follows
\* it, so the new member never gets the kept write's list.
ReportBeforeActivatePlans == {[ReplicaThenMaint EXCEPT !.f = {}]}
\* DownBackMoved with node 2 restarted once and two whole writes to chunk 1's
\* one block, the second once the first is acknowledged: disk 2, recovered
\* under a version of its interval that disk 3 lacks, restarts and becomes
\* primary, whose peering drops that version and the copy with it.
DroppedRecoveryPlans ==
    WithFlags({[DownBackMoved EXCEPT !.f = {"restart", "aimed"},
                                     !.w = <<[c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 0, re |-> 0, after |-> 0],
                                             [c |-> 1, blk |-> 1, whole |-> TRUE, inc |-> 0, re |-> 0, after |-> 1]>>]}, {"past", "late"})
\* The liveness variant that breaks renewals runs the restart plan alone.
RestartedPlans == {Restarted}
\* ci-gates-left: PG 2's replica 3 moved to node 1 and marked down in one table,
\* then removed; node 3 restarts, so its replay gates the write it logged, and
\* no decision of PG 2 reaches it again.
LeftDownPlans == {Plan(<<Tab(2, <<2, 3, 1>>, <<"up", "down", "up">>, {3}), RemoveM(2)>>, <<Partial2[1]>>, {"restart", "stop2"})}
\* deep-gates-left: the same, then disk 3 put back into PG 2, and node 3
\* restarts twice, so a restart after the drop gates the write again where
\* peering may read it.
LeftBackPlans == {[Plan(<<Tab(2, <<2, 3, 1>>, <<"up", "down", "up">>, {3}), RemoveM(2),
                          Tab(2, <<2, 1, 3>>, <<"up", "up", "up">>, {})>>, <<Partial2[1]>>, {"restart", "stop2"})
                     EXCEPT !.k = 2]}
\* ci-gates-left-back: PG 2's primary, disk 3, leaves as node 1 joins and is
\* removed, then put back once a fold names it in no interval since the last
\* activated one; node 3 restarts, so a write it ordered past the removal that
\* interval 3 dropped, and its store dropped in memory, is replayed after the
\* decision it persisted once back.
LeftLeadBackPlans == {Plan(<<Tab(2, <<3, 2, 1>>, <<"up", "up", "up">>, {3}), RemoveM(2),
                             Tab(2, <<2, 1, 3>>, <<"up", "up", "up">>, {})>>, <<Partial2[1]>>, {"restart", "stop2", "settled", "last"})}
\* neg-settle-left-early: a replica restarted and swapped out in one table
\* (ReplaceUp), then the primary in maintenance, so the swapped-out replica
\* answers peering of the next interval. A replica leaves the current interval
\* while an earlier one names it only by such a swap: moved by Add and Remove,
\* it leaves only once the new member recovered, and TLC finds no write lost
\* to an early settle then (the same plan with AddM and RemoveM passes).
SwapThenMaintPlans == {Plan(<<Repl(2, 3, 1), Mark(2, "maint")>>, Session, {"restart"})}

\* ci-tears lists any member Entry leaves off, on a plan that peers twice over
\* a member's list, and whose later table stops some members persisting at the
\* decision.
TearPlans == {PrimaryBack}
\* PG 2's primary disk down and back twice, with its late own copies: the first
\* return's peering drops a version the second's, activated, leaves listed.
TwiceBackPlans == {Plan(<<Mark(2, "down"), Mark(2, "up"), Mark(2, "down"), Mark(2, "up")>>, Partial2, {"late"})}
\* neg-replay-clears-later-list: the same on 2 nodes at min_live 1, a write
\* while the disk is down each time, and node 2 may restart: its own copy of
\* the first write, ordered at its first return, is still gated at the
\* second, whose peering lists the second write.
ReplayLaterPlans == {Plan(<<Mark(2, "down"), Mark(2, "up"), Mark(2, "down"), Mark(2, "up")>>,
                          <<Partial2[1], [Partial2[2] EXCEPT !.after = 1]>>, {"restart", "late", "aimed"})}

\* ci-moves: PG 2's replica 3, or its primary 2, moved to node 1 by adding
\* node 1 and removing the leaving member on a recovered report; the
\* replica's move with the leaving member marked down before its replacement
\* recovers, or with a process restart; the replica's move with its primary
\* in maintenance and back, so a report from before W was written arrives
\* late; the replica's move refilled before the removal: a disk is
\* formatted again and replaces node 1's old disk; and the leaving member
\* taking the place of a member that went down: the primary, the other member
\* of a leaving primary, the new member itself, or the primary after the leaving
\* member was down and back. With no "die", each sends only the daemon's one
\* write W.
MoveReplica == Plan(<<AddM(2, 3, 1), RemoveM(2)>>, Session, {})
MovePrimary == Plan(<<AddM(2, 2, 1), RemoveM(2)>>, Session, {})
MoveLeavingDown == Plan(<<AddM(2, 3, 1), Mark(3, "down"), RemoveM(2)>>, Session, {})
MoveRestart == Plan(<<AddM(2, 3, 1), RemoveM(2)>>, Session, {"restart"})
MoveMaint == Plan(<<AddM(2, 3, 1), Mark(2, "maint"), Mark(2, "up"), RemoveM(2)>>, Session, {})
MoveRefill == Plan(<<AddM(2, 3, 1), Repl(2, 1, 4), RemoveM(2)>>, Session, {"format"})
StayForPrimary == Plan(<<AddM(2, 3, 1), Mark(2, "down"), StayM(2, 3, 2)>>, Session, {})
StayAsPrimary == Plan(<<AddM(2, 2, 1), Mark(3, "down"), StayM(2, 2, 3)>>, Session, {})
StayForNew == Plan(<<AddM(2, 3, 1), Mark(1, "down"), StayM(2, 3, 1)>>, Session, {})
StayStale == Plan(<<AddM(2, 3, 1), Mark(3, "down"), Mark(3, "up"), Mark(2, "down"), StayM(2, 3, 2)>>, Session, {})
MovePlans == {MoveReplica, MovePrimary, MoveLeavingDown, MoveRestart, MoveMaint, MoveRefill}
\* ci-moves-faults splits off the move with a restart, ci-moves-refill the one
\* with a format, and ci-moves-maint the one with maintenance, each config
\* under the budget.
MoveCleanPlans == WithFlags({MoveReplica, MovePrimary, MoveLeavingDown}, {"late"})
MoveMaintPlans == WithFlags({MoveMaint}, {"late"})
MoveFaultPlans == WithFlags({MoveRestart}, {"past", "late"})
MoveRefillPlans == WithFlags({MoveRefill}, {"past", "late"})
\* ci-stays splits the stays off, each config under the 300 s budget.
StayForPrimaryPlans == {StayForPrimary}
StayAsPrimaryPlans == WithFlags({StayAsPrimary}, {"late"})
StayNewPlans == WithFlags({StayForNew}, {"late"})
\* A leaving member down and back, then taking the place of a primary that went
\* down: W, kept at the first of those intervals on the primary alone and
\* refused, stays kept with its holder down, leaving and a member. To fit 5
\* minutes ci-stays-stale needs PG 2 alone, no spare table, and the move and the
\* leaving member's mark down in one table; heavy-stays-stale has them apart, and
\* the plan with two partial writes instead of W. With them apart, neither no
\* fold nor a chunk counter of 1 fits.
StayStalePlans == WithFlags({Plan(<<Tab(2, <<2, 3, 1>>, <<"up", "down", "up">>, {3}),
                                    Mark(3, "up"), Mark(2, "down"), StayM(2, 3, 2)>>, Session, {})}, {"past", "late"})
StayStrandPlans == {[StayStale EXCEPT !.w = Partial2]}
StayStaleDeepPlans == {StayStale} \cup StayStrandPlans
\* neg-stay-sole-holder: the partial writes on ci-stays-stale's plan, which
\* breaks within the budget where StayStrandPlans takes past it.
StayStrandOnePlans == {[x EXCEPT !.w = Partial2, !.f = {}] : x \in StayStalePlans}
\* ci-stays-gone and neg-stay-keeps-interval: a primary still marked up once its
\* disk is formatted away, two versions in flight, the member that left going
\* with the move.
StayPlans == WithFlags({Plan(<<AddM(2, 3, 1), StayM(2, 3, 2)>>, Partial2, {"format"})}, {"past", "late"})

\* ci-faults: versions that fail, disks formatted around peering and recovery,
\* and a min_live change.
\* A member refuses or fails one of two versions in flight, with the versions on
\* PG 2's two members or PG 1's three.
MemberFails == Plan(<<>>, Partial2, {"mfail"})
MemberFails3 == Plan(<<>>, Partial, {"mfail"})
\* The same with a restart after it, of the member, which forgets what it failed,
\* or of the primary.
FailRestart == [Plan(<<>>, Partial2, {"mfail", "restart"}) EXCEPT !.k = 2]
\* One of two versions fails on the primary's own log.
OwnFails == Plan(<<>>, Partial2, {"ownfail"})
\* A member refuses the first, refusing both to their clients, and the second
\* fails on the primary's own log.
RefusedOwnFails == [Plan(<<>>, Partial2, {"mfail", "ownfail"}) EXCEPT !.k = 2]
\* A member fails a version while the primary moves to another member.
FailMoved == Plan(<<Rot(2)>>, Partial2, {"mfail"})
\* A version fails on the primary's own log while the primary moves.
OwnFailMoved == Plan(<<Rot(2)>>, Partial2, {"ownfail"})
\* A member fails a version as it is marked down; a primary's own log fails one
\* as the primary is. A member, or the primary, in maintenance and back around
\* the failure.
FailDown == Plan(<<Mark(3, "down")>>, Partial, {"mfail"})
OwnFailDown == Plan(<<Mark(1, "down")>>, Partial, {"ownfail"})
FailMaint == Plan(<<Mark(3, "maint"), Mark(3, "up")>>, Partial2, {"mfail"})
OwnFailMaint == Plan(<<Mark(2, "maint"), Mark(2, "up")>>, Partial2, {"ownfail"})
\* A primary with a pending version moves away and back, skipping the table
\* between, and its peering drops the version.
RotBack == Plan(<<Rot(2), Rot(2)>>, Session, {})
\* PG 2's primary moved to an empty disk, which leads from the table that adds
\* it, while its other member's disk is formatted, so that a peering message
\* for the old disk ID reaches the node.
FormatAtPeering == Plan(<<Tab(2, <<1, 3, 2>>, <<"up", "up", "up">>, {2})>>, Session, {"format"})
\* The same, then the old primary removed and the formatted member replaced by
\* its new disk: recovery of the new primary reads from a disk ID its node no
\* longer has.
FormatAtRecovery == Plan(<<Tab(2, <<1, 3, 2>>, <<"up", "up", "up">>, {2}), RemoveM(2), Repl(2, 3, 4)>>, Session, {"format"})
\* Writes taken at min_live 1 with a member down; the member returns, min_live
\* rises to 2, and the primary moves to the returned member, which alone an
\* interval judged by the new min_live would ask.
MinLiveRaised == [Plan(<<ML(2, 1), Mark(3, "down"), Mark(3, "up"), ML(2, 2), Mark(2, "maint")>>,
                       Session, {}) EXCEPT !.s = 0]
RotBackPlans == {RotBack}
\* ci-edits: an operator's edits of PG 1. The primary moves and is marked down
\* in one table, then returns first; members reorder with no mark, the last
\* keeping the primary that moved in the first.
EditAway == Plan(<<Ed(1, <<2, 3, 1>>, <<"up", "up", "down">>),
                   Ed(1, <<1, 2, 3>>, <<"up", "up", "up">>)>>, Partial, {})
EditReorder == Plan(<<Ed(1, <<3, 2, 1>>, <<"up", "up", "up">>),
                      Ed(1, <<3, 1, 2>>, <<"up", "up", "up">>)>>, Partial, {})
EditPlans == {EditAway, EditReorder}
\* ci-edits and ci-edits-reorder check one each, under the budget.
EditAwayPlans == {EditAway}
EditReorderPlans == {EditReorder}
\* ci-asks checks the failure plans with no restart or format under fairness.
AskPlans == {MemberFails, OwnFails, FailMoved, OwnFailMoved}
\* The full-log plans: a disk's log fills at any time, around PG 1's peering
\* after member 3 returns, or after its primary moved with a version pending,
\* which the old primary keeps gated until a decision settles it. ci-full and
\* ci-full-moved fill disk 1 only, the primary or the old one; deep-full and
\* deep-full-down disk 2, a member of both PGs, the latter with member 3 only
\* marked down; the negatives and heavy-full any disk.
FillPlans == {Plan(<<Mark(3, "down"), Mark(3, "up")>>, OneWhole, {"fill"})}
FillMovedPlans == {Plan(<<Rot(1)>>, OneWhole, {"fill"})}
FillAimedPlans == WithFlags(FillPlans, {"aimed"})
FillMovedAimedPlans == WithFlags(FillMovedPlans, {"aimed"})
FillDisk2Plans == WithFlags(FillPlans, {"aimed2"})
FillDownDisk2Plans == {Plan(<<Mark(3, "down")>>, OneWhole, {"fill", "aimed2"})}
FillBothPlans == FillPlans \cup FillMovedPlans
\* ci-full-source and its negatives: disk 1, PG 1's primary, fills between two
\* writes to one block, so it refuses the second, which members 2 and 3 log,
\* and is marked down holding the first, acknowledged, as the PG's one clean
\* copy.
FillSourcePlans == {Plan(<<>>, TwoWhole, {"fill", "aimed"})}
\* FillSourcePlans with a restart of node 1 after: replay gates what disk 1
\* never settled.
FillSourceRestartPlans == {[Plan(<<>>, TwoWhole, {"fill", "restart", "aimed1"}) EXCEPT !.k = 2]}
\* Read repair: up to two copies of a block rot, around two writes to it, with
\* a restart or with member 3 down and back, so a repair can race a newer
\* write, a restart and a recovery, and a member listing the chunk is asked.
\* RotRefillPlans rots copies once recovery refilled a member under its own
\* label: a block it holds from the image is under another version than on the
\* member that took the write. Its partial writes go to block 1, block 1 again
\* and block 2, so a block has two versions and one copy's content matches
\* another's under a label that differs.
RotPlans == {[x EXCEPT !.k = 2] : x \in {Plan(<<>>, TwoWhole, {"rot", "restart"}),
                                           Plan(<<Mark(3, "down"), Mark(3, "up")>>, TwoWhole, {"rot"})}}
\* RotDownPlans rots member 2's copy of the acknowledged write and restarts it
\* while member 1, its other whole copy, is down: the version in doubt waits
\* for member 1 rather than drop. RotEveryCopyPlans rots and restarts both
\* members of PG 2 (rep 2), so the version in doubt on each copy is dropped,
\* the loss NothingCommittedDropped names.
\* RotTwicePlans is RotDownPlans with member 2 restarted twice, so its second
\* replay may come before the decision that settles the first one's doubt,
\* while member 1, the other whole copy, is down: a doubt forgotten drops the
\* acknowledged write.
RotTwicePlans == {[Plan(<<Mark(3, "down"), Mark(1, "down"), Mark(3, "up")>>, OneWhole, {"rot", "restart", "aimed"}) EXCEPT !.k = 3]}
RotDownPlans == {[Plan(<<Mark(3, "down"), Mark(1, "down"), Mark(3, "up")>>, OneWhole, {"rot", "restart", "aimed"}) EXCEPT !.k = 2]}
\* LostPlans: a restart's replay passes a lost record, around two writes, on
\* any node or, in the second plan, on member 2 while member 1, the other
\* holder of the acknowledged write, is down: peering waits for member 1
\* rather than decide by the lost member's reply, which LostCounts does.
LostPlans == {[Plan(<<>>, TwoWhole, {"lostrec", "restart"}) EXCEPT !.k = 2]}
LostDownPlans == {[Plan(<<Mark(3, "down"), Mark(1, "down"), Mark(3, "up")>>, OneWhole, {"lostrec", "restart", "aimed"}) EXCEPT !.k = 2]}
LostAllPlans == LostPlans \cup LostDownPlans
LostFillSourcePlans == WithFlags(FillSourceRestartPlans, {"lostrec"})
\* RotTwoChunksPlans writes chunk 1, then chunk 2 once the first is acknowledged,
\* both of PG 2: a restart after one rots may cut the other's undecided version.
RotTwoChunksPlans == {[Plan(<<>>, <<OneWhole[1], [OneWhole[1] EXCEPT !.c = 2, !.after = 1]>>, {"rot", "restart"}) EXCEPT !.k = 2]}
\* HeaderRotPlans: two acknowledged writes on all three members, and the header
\* of a member's newest record rots before it restarts, while the other members
\* hold the version whole. HeaderRotDownPlans: one write on all three, members 3
\* and 1 go down and 3 comes back, and member 2's header rots before it
\* restarts, so no reached member holds the version whole.
HeaderRotPlans == {[Plan(<<>>, TwoWhole, {"hdrrot", "restart"}) EXCEPT !.k = 2]}
HeaderRotDownPlans == {[Plan(<<Mark(3, "down"), Mark(1, "down"), Mark(3, "up")>>, OneWhole, {"hdrrot", "restart", "aimed"}) EXCEPT !.k = 2]}
RotEveryCopyPlans == {[Plan(<<>>, [i \in 1..2 |-> [TwoWhole[i] EXCEPT !.c = 2]], {"rot", "restart"}) EXCEPT !.k = 4]}
\* FormerSourcePlans: PG 2 moves its member 3 to disk 1, one write reaches the
\* three, the move ends, and then (aftermoves) the write rots on both members, which restart:
\* the removal's peering hears only the former member 3 hold it whole. A fifth
\* fault may restart node 3, which gates its copy. Disk 3 never rots
\* (norot3), which keeps the check within its budget: a rotted former only
\* leaves the chunk unfound (TestAFormerRottedTooLeavesTheChunkUnfound).
FormerSourcePlans == {[Plan(<<AddM(2, 3, 1), RemoveM(2)>>, <<[OneWhole[1] EXCEPT !.c = 2]>>, {"rot", "norot3", "restart", "aftermoves", "formers"}) EXCEPT !.k = 5]}
\* RotMovePlans: PG 2 moves its member 3 to disk 1 around one write; once the
\* interval is reported recovered, a copy on a member that stays rots and a node
\* restarts, dropping it,
\* and the restarted member's ask holds the removal off (Reported). With "heard"
\* the leader hears the ask some time after the restart, and may remove the
\* leaving member in between: without rot (MoveHeardPlans) every member that
\* stays holds the write; with it (RotMoveHeardPlans) one may not, as if the rot
\* came after the removal, and no write is lost.
RotMovePlans == {[Plan(<<AddM(2, 3, 1), RemoveM(2)>>, <<[OneWhole[1] EXCEPT !.c = 2]>>, {"rot", "norot3", "restart", "afterreport"}) EXCEPT !.k = 2]}
RotMoveHeardPlans == WithFlags(RotMovePlans, {"lateask", "heard"})
MoveHeardPlans == {[x EXCEPT !.f = @ \ {"rot", "norot3"}] : x \in RotMoveHeardPlans}
RotRefillPlans ==
    LET w == <<Partial2[1], [Partial2[1] EXCEPT !.after = 1], [Partial2[2] EXCEPT !.after = 2]>>
    IN {[x EXCEPT !.k = 2] : x \in WithFlags({Plan(RefillDone.m, w, {})}, {"rot"})}
\* ci-faults, ci-faults-own-maint and ci-faults-more split FaultPlans, each
\* within the budget: OwnFailMaint alone has about as many states as the rest,
\* and MinLiveRaised fits only with PG 2 alone (deep-faults-more checks it with
\* both).
FaultPlansFail == WithFlags({MemberFails, MemberFails3, FailRestart, OwnFails, RefusedOwnFails, FailMoved, OwnFailMoved,
                             FailDown, OwnFailDown, FailMaint, RotBack, FormatAtPeering, FormatAtRecovery}, {"past", "late"})
FaultPlansOwnMaint == WithFlags({OwnFailMaint}, {"past", "late"})
FaultPlansMore == {MinLiveRaised}
FaultPlans == FaultPlansFail \cup FaultPlansOwnMaint \cup FaultPlansMore
\* neg-recovery-read-old-disk checks FormatAtRecovery alone, whose old primary
\* stays a leaving member until its recovered report.
RecoveryOldDiskPlans == WithFlags({FormatAtRecovery}, {"past", "late"})
\* ci-faults-own-restart: a primary's own log fails a version, then the node
\* restarts with no memory of it.
OwnRestartPlans == WithFlags({[Plan(<<>>, Partial2, {"ownfail", "restart"}) EXCEPT !.k = 2]}, {"past", "late"})

\* ci-leases: PG 2's primary is node 2, whose CLOCK_BOOTTIME runs at its raw
\* rate or 22.6% slow; node 3, its only grantor, runs 4% slow or fast, with
\* CLOCK_BOOTTIME at that rate or 22.6% fast; node 1 is exact. A plan with
\* "fast" runs node 3 4% fast and the rest exact, one with "exact" every clock
\* exact (PlanRates).
LeaseRates == [n \in Nodes4 |-> IF n = 3 THEN {960, 1040} ELSE {1000}]
LeaseSlews == [n \in Nodes4 |-> CASE n = 2 -> {0, -226} [] n = 3 -> {0, 226} [] OTHER -> {0}]

\* Leases form and hold with no change of membership.
Steady == Plan(<<>>, OneWhole, {})
\* PG 2's primary, node 2, is put in maintenance while it still runs, cut off
\* from the control plane: its grantor, node 3, refuses to renew it, waits out
\* its grant and peers the new interval as primary.
Handover == Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2"})
\* The handover with node 3 fast, then with each fault: its raw rate rising
\* by 0.4% after it was measured, and a partition;
HandoverStep == [Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "step", "cut", "fast"}) EXCEPT !.k = 2]
\* a suspend, or a VM pause that changes the VMClock marker;
HandoverSuspend == Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "susp", "pause", "fast"})
\* a suspend under 1 s that delivers no Resumed, with exact clocks;
HandoverHide == Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "susp", "hide", "exact"})
\* that suspend, with the lease rates and slews;
HandoverHideClocks == Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "susp", "hide"})

\* a kvm-clock guest stopped in place, with no partition (docs/design/roadmap.md, open
\* question on kvm-clock stops);
HandoverStop == Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "stop", "fast"})
\* a process restart;
HandoverRestart == Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "restart", "fast"})
\* a VM pause and a partition, so that a holder's rate window may span the
\* grantor's pause;
HandoverPause == [Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "pause", "cut", "fast"}) EXCEPT !.t = 500, !.k = 2]
\* a suspend and a partition;
HandoverSuspendCut == [Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "susp", "cut", "fast"}) EXCEPT !.t = 500, !.k = 2]
\* a reboot within rate_window, the new boot 2% faster or slower, and a
\* partition that may heal;
HandoverRebootFast == [Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "reboot", "cut", "heal", "fast"}) EXCEPT !.t = 1100, !.k = 2]
\* the holder stopped in place while its grantor, after waiting out its grant
\* and peering, pauses with a marker change or restarts, so that the only
\* message spanning the stop carries a new run ID.
HandoverStopPause == [Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "stop2", "stop", "pause", "fast"}) EXCEPT !.k = 2]
HandoverStopRestart == [Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "stop2", "stop", "restart", "fast"}) EXCEPT !.k = 2]
\* The handover with exact clocks and the same reboot;
HandoverReboot == [Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "reboot", "cut", "heal", "exact"}) EXCEPT !.t = 1100, !.k = 2]
\* a partition that may heal;
HandoverCut == Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "cut", "heal", "exact"})
\* messages delayed any time.
HandoverSlow == Plan(<<Mark(2, "maint")>>, OneWhole, {"stale2", "slow", "exact"})
\* Interval 2 of PG 2 adds 1 under primary 2, 3 leaving; interval 3 puts 3 in
\* maintenance, so 2 serves reads under 1's grant; interval 4 puts 2 and 1 in
\* maintenance and 3 back up, so the primary moves to 3, which was not up in
\* interval 3.
Maintenance == Plan(<<AddM(2, 3, 1), Mark(3, "maint"),
                      Tab(2, <<2, 3, 1>>, <<"maint", "up", "maint">>, {3})>>, <<>>, {"isolate2", "exact"})
\* The Raft group, node 1 its leader in term 1 at the start and node 3 fast,
\* with leader transfer;
RaftTransfer == [Plan(<<>>, <<>>, {"raft", "transfer", "fast"}) EXCEPT !.t = 300]
\* with partitions that heal.
RaftPartition == [Plan(<<>>, <<>>, {"raft", "cut", "heal", "fast"}) EXCEPT !.t = 500, !.k = 2]

\* ci-leases checks LeasePlans. heavy-leases adds the plans that pair a
\* partition with a pause, a suspend or a reboot, at 1.6 to 7.6 million states
\* each on 3 nodes, and those that stop the holder in place while its grantor
\* pauses or restarts; the negative variants that need one run it alone. The
\* plan with delayed messages, at over 3 million states, runs alone in
\* deep-slow at 3 nodes, since with the others at 4 nodes it passed 108 million
\* states in 4 hours. ci-hide checks the hidden suspend apart with exact
\* clocks, and ci-hide-clocks with the lease rates and slews, on which the
\* holder's slower and the grantor's faster clock break OneReader with the
\* margin kept. Six other lease variants, whose error is smaller than the
\* margin in every plan that fits ci's budget, drop the margin too, and
\* neg-no-resume-margin drops it alone on ci-hide's plan.
LeasePlans == {Steady, Handover, HandoverStep, HandoverSuspend, HandoverStop,
               HandoverRestart, HandoverCut, Maintenance, RaftTransfer, RaftPartition}
\* ci-transfer checks the transfer alone with a third term, in which the old
\* leader, having left the term of a transfer that aborted, leads again while
\* the MsgTimeoutNow it sent may still arrive.
TransferPlans == {RaftTransfer}
RebootPlans == {HandoverReboot}
PausePlans == {HandoverPause}
StopPlans == {HandoverStopRestart}
HidePlans == {HandoverHide}
HideClockPlans == {HandoverHideClocks}
AllLeasePlans == LeasePlans \cup RebootPlans \cup PausePlans \cup StopPlans \cup HidePlans
                 \cup {HandoverSuspendCut, HandoverRebootFast, HandoverStopPause}
SlowPlans == {HandoverSlow}

\* heavy-peering: every peering plan, and any two changes at any time with one
\* partial write to chunk 1 and no fault: with a restart, which the plans
\* check, the free plan passed 20 million states without finishing. Node 4
\* starts outside both PGs, a spare a change can move a member to.
Free == [free |-> TRUE, m |-> <<>>, w |-> SubSeq(Partial, 1, 1), f |-> {}, t |-> 0, k |-> 1, s |-> 0, n |-> 3]
DeepPeerPlans == PeerPlans \cup RestartPlans \cup {Free}

\* Splits: both PGs in one rep2 pool, PG 1 on nodes 1 and 2, PG 2 on 2 and 3.
MemPool == [p \in PGs |-> IF p = 1 THEN <<1, 2>> ELSE <<2, 3>>]
NoMaint == [p \in PGs |-> FALSE]
SplitM == [k |-> "split"]
\* ci-split: a split with a write to each PG in flight, alone with a restart,
\* and while a member shared by both PGs is down.
SplitPlans == WithFlags({Plan(<<SplitM>>, <<Partial[1], Partial2[1]>>, {"restart"}),
                         Plan(<<Mark(2, "down"), SplitM, Mark(2, "up")>>, <<Partial[1], Partial2[1]>>, {})}, {"past"})
\* ci-split-report and neg-report-across-split, at min_live 1 on nodes 1 and
\* 2: PG 1's write lands, disk 2 goes down and back, so PG 2's interval 2 or 3
\* may activate under one primary or the other, and the pool splits. PG 2's
\* report from before the split names number 1, which is PG 1's after it.
Nodes2 == {1, 2}
MemPool2 == [p \in PGs |-> IF p = 1 THEN <<1, 2>> ELSE <<2, 1>>]
SplitReportPlans == WithFlags({Plan(<<Mark(2, "down"), Mark(2, "up"), SplitM>>, <<Partial[1]>>, {})}, {"past", "late"})

=============================================================================
