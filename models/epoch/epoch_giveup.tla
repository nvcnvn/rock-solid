---------------------------- MODULE epoch_giveup ----------------------------
\* epoch, with the plans of a give-up beside a lost record, which leaves a disk that can prove none of what it holds (#399).
EXTENDS epoch

\* PG 1 on disks 1 and 2, with a min_live of 1. Disk 1 misses interval 2, whose one member, disk 2, is lost for good; it
\* comes back beside disk 3, which is new, may restart past the record of a write, and the stopped PG is given up. A chunk
\* left unfound then is given up in turn.
AwayThenLost ==
    <<Mark(1, "down"), Tab(1, <<1, 3, 2>>, <<"up", "up", "down">>, {2}), LostM(2), GiveUpM(1), GiveUpM(1)>>
GiveUpLostPlans == {[Plan(AwayThenLost, TwoWhole, {"lostrec", "restart", "aimed1"}) EXCEPT !.k = 1]}
\* The same with two writes to two blocks of the chunk: the second may outlive the first in a disk's log.
TwoBlocks == <<[OneWhole[1] EXCEPT !.whole = FALSE], [OneWhole[1] EXCEPT !.whole = FALSE, !.blk = 2, !.after = 1]>>
Blocks2 == [c \in Chunks1 |-> 2]
GiveUpLostBlocksPlans == {[Plan(AwayThenLost, TwoBlocks, {"lostrec", "restart", "aimed1"}) EXCEPT !.k = 1]}
\* The order that keeps the search within its budget: the first write is acknowledged on both disks before disk 1 is
\* down, interval 2 activates before the next table, disk 1 restarts only between the loss of disk 2 and the give-up (a later
\* restart that no table notices leaves it the same; GiveUpWindowPlans has one that is noticed), and a node adopts only the newest table.
AwayOrder ==
    /\ step' = step \/ step # 1 \/ wst[1] = 2
    /\ step' = step \/ step # 2 \/ \E n \in Node : pr[n][1].act /\ pr[n][1].iv = 2
    /\ run' = run \/ step = 4
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecAway == Init /\ [][Next /\ AwayOrder]_vars

\* AwayThenLost with no lost record, and disk 1 marked down after the give-up, before or after the interval after it peers: it
\* comes back, or is lost too and the PG given up again. Disk 3, which is new, must not go on without it.
Window == SubSeq(AwayThenLost, 1, 4) \o <<Mark(1, "down")>>
GiveUpWindowPlans == {[Plan(Window \o <<Mark(1, "up")>>, OneWhole, {}) EXCEPT !.k = 1],
                      [Plan(Window \o <<LostM(1), GiveUpM(1)>>, OneWhole, {}) EXCEPT !.k = 1]}
\* Disk 1 stays marked down, and restarts once. AwayOrder holds up to the give-up alone: from there on disk 1 restarts at
\* any point, before the down mark or after it, and a node adopts any table in turn. Peering asks a disk marked down too.
GiveUpRestartPlans == {[Plan(Window, OneWhole, {"restart", "aimed1"}) EXCEPT !.k = 1, !.s = 1]}
SpecAwayThenFree == Init /\ [][Next /\ (step > 4 \/ (AwayOrder /\ run' = run))]_vars
\* Disk 1 restarts while it is marked down, and only then comes back up.
GiveUpBackPlans == {[Plan(Window \o <<Mark(1, "up")>>, OneWhole, {"restart", "aimed1"}) EXCEPT !.k = 1, !.s = 1]}
DownRestart ==
    /\ step' = step \/ step # 1 \/ wst[1] = 2
    /\ step' = step \/ step # 2 \/ \E n \in Node : pr[n][1].act /\ pr[n][1].iv = 2
    /\ step' = step \/ step # 6 \/ run[1] = 2
    /\ run' = run \/ step = 6
    /\ reqIv' = reqIv \/ run[1] = 2
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecDownRestart == Init /\ [][Next /\ DownRestart]_vars
\* The give-up beside an answer the client never hears, so that it sends the write again: AwayOrder with the write
\* acknowledged whether or not the client heard. The disk left goes down and comes back, or, with a lost record,
\* restarts between the loss of disk 2 and the give-up.
LoseOrder ==
    /\ step' = step \/ step # 1 \/ ackd # {}
    /\ step' = step \/ step # 2 \/ \E n \in Node : pr[n][1].act /\ pr[n][1].iv = 2
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
GiveUpLosePlans == {[Plan(Window \o <<Mark(1, "up")>>, OneWhole, {"lose"}) EXCEPT !.k = 1]}
SpecLose == Init /\ [][Next /\ LoseOrder]_vars
GiveUpLoseLostPlans == {[Plan(AwayThenLost, OneWhole, {"lostrec", "restart", "aimed1", "lose"}) EXCEPT !.k = 1]}
SpecLoseLost == Init /\ [][Next /\ LoseOrder /\ (run' = run \/ step = 4)]_vars
\* PG 1 on disk 1 alone. It moves to disk 2, which recovers and is lost, and disk 3, which is new, is given the stopped PG:
\* disk 1, which the PG left, still holds the write, and the table names it until an interval without it has recovered.
OnDisk1 == [p \in PGs |-> <<1>>]
GiveUpLeftPlans == {[Plan(<<AddM(1, 1, 2), RemoveM(1), Tab(1, <<3, 2>>, <<"up", "down">>, {2}), LostM(2), GiveUpM(1)>>,
                          OneWhole, {"formers"}) EXCEPT !.k = 1, !.s = 1]}
\* Only the stopped PG is given up: Unfound still counts a chunk recovery has since read from a disk the PG left.
LeftOrder ==
    /\ step' = step \/ step # 1 \/ wst[1] = 2
    /\ step' = step \/ step # 5 \/ Stopped(1)
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecLeft == Init /\ [][Next /\ LeftOrder]_vars

\* PG 2 on disks 2 and 3, a write acknowledged on each of its two chunks. Chunk 2's rots on disk 2, which restarts, and
\* disk 3 restarts past a lost record: chunk 2 is unfound, chunk 1 whole on both. Chunk 2 is given up, and both disks
\* restart past a lost record before the next peering: nothing says what the activated interval kept of chunk 1.
WholeOf(c) == [OneWhole[1] EXCEPT !.c = c]
GiveUpFoundLostPlans == {[Plan(<<GiveUpM(2)>>, <<WholeOf(1), WholeOf(2)>>, {"rot", "norot3", "lostrec", "restart"}) EXCEPT !.k = 5, !.s = 1]}
OnePerDisk == [c \in Chunks2 |-> 1]
FoundOrder ==
    /\ \A d \in Disk : \A e \in rot'[d] \ rot[d] : d = 2 /\ e.c = 2 /\ wst[1] = 2 /\ wst[2] = 2
    /\ run'[1] = run[1]
    /\ run'[2] = run[2] \/ (run[2] = 1 /\ rot[2] # {}) \/ (step = 2 /\ run[2] = 2)
    /\ run'[3] = run[3] \/ (run[3] = 1 /\ run[2] = 2) \/ (step = 2 /\ run[3] = 2 /\ run[2] = 3)
    /\ step' = step \/ run[3] = 2
    /\ run' = run \/ ~\E x \in dec : x.k = Len(tbl) /\ x.k > 1
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecFound == Init /\ [][Next /\ FoundOrder]_vars

\* PG 1 on disks 1 and 2, with a min_live of 1. Disk 1 restarts past the record of a write, and the next decision lists the chunk from disk 2, which is
\* lost before it refills disk 1, or after. The chunk left unfound is given up, and given up again. Two writes to two blocks, as above.
HolePlans == {[Plan(<<Mark(2, "down"), LostM(2), GiveUpM(1), GiveUpM(1)>>, TwoBlocks, {"lostrec", "restart", "aimed1"}) EXCEPT !.k = 1, !.s = 2]}
\* Both writes are acknowledged before disk 1 restarts, and that comes before the mark; a node adopts only the newest table.
HoleOrder ==
    /\ run' = run \/ (step = 1 /\ \A i \in DOMAIN wst : wst[i] = 2)
    /\ step' = step \/ step # 1 \/ (run[1] = 2 /\ 1 \notin lost[1])
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecHole == Init /\ [][Next /\ HoleOrder]_vars

\* PG 1 on disks 1 and 2, with a min_live of 1, and each may restart past a lost record: once both did, no disk can say
\* what the PG keeps, though both are up and hold it. A give-up takes their copies, and another the chunk that leaves unfound.
MutePlans == {[Plan(<<GiveUpM(1), GiveUpM(1)>>, OneWhole, {"lostrec", "lostother", "restart"}) EXCEPT !.k = 3, !.s = 2]}
\* On one disk (OnDisk1), the one that restarts, which does so again before the interval after the give-up activates.
MuteAgainPlans == {[x EXCEPT !.f = @ \cup {"aimed1"}] : x \in MutePlans}
\* Two writes to two blocks of the chunk: a disk that lost the first holds the second alone, under the version the other
\* disk holds both at.
MuteBlocksPlans == {[x EXCEPT !.w = TwoBlocks] : x \in MutePlans}
\* Each disk tells which chunk its lost record held nothing of, where its log shows it.
MuteProofPlans == WithFlags(MuteBlocksPlans, {"proof"})
\* The order that keeps the search small: both writes are acknowledged before a restart, only the disks of PG 1 restart, and a
\* node adopts only the newest table.
MuteOrder ==
    /\ run' = run \/ \A i \in DOMAIN wst : wst[i] = 2
    /\ run'[3] = run[3]
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecMute == Init /\ [][Next /\ MuteOrder]_vars

\* Disk 1 or 2 is marked down after the second give-up, before or after the interval after it activates, and comes back.
MuteDownPlans == {[Plan(<<GiveUpM(1), GiveUpM(1), Mark(d, "down"), Mark(d, "up")>>, TwoBlocks, {"lostrec", "lostother", "restart"}) EXCEPT !.k = 2, !.s = 1] : d \in {1, 2}}
\* In MuteOrder, with the disks restarted before the first give-up, disk 1 first, and every table but a mark adopted by both before the next.
MuteDownOrder ==
    /\ MuteOrder
    /\ run' = run \/ (step = 1 /\ (run'[2] = run[2] \/ run[1] = 2))
    /\ step' = step \/ step # 1 \/ (run[1] = 2 /\ run[2] = 2)
    /\ step' = step \/ step # 3 \/ \E n \in 1..2 : ep[n] = Len(tbl)
SpecMuteDown == Init /\ [][Next /\ MuteDownOrder]_vars

\* PG 1 on three disks, each restarted past a lost record, in turn. After the second give-up disk 1 goes down, so another
\* disk's copy is chosen; that disk goes down too, perhaps before disk 3 is refilled, and disk 1 comes back with its own.
\* To keep the search small disk 1 loses one of the two writes, as its bytes must be its own, and disk 3, the one to be
\* refilled, the record of another chunk.
MuteThreePlan(m, f) == [Plan(<<GiveUpM(1), GiveUpM(1)>> \o m, TwoBlocks, {"lostrec", "lostother", "restart"} \cup f) EXCEPT !.k = 3, !.s = 1]
MuteAwayPlans == {MuteThreePlan(<<Mark(1, "down"), Mark(2, "down"), Mark(1, "up")>>, {})}
Active == \E x \in act : x.p = 1 /\ x.k = Cur(1)
\* A disk restarts once the writes are acknowledged and before the first give-up, past a lost record and after the disks
\* below it; and a node adopts only the newest table.
RestartedLost(d) == run'[d] = run[d] \/ (1 \in lost'[d] /\ \A e \in 1..d - 1 : run[e] = 2)
MuteThreeOrder ==
    /\ run' = run \/ (step = 1 /\ (\A i \in DOMAIN wst : wst[i] = 2) /\ \A d \in 1..3 : RestartedLost(d))
    /\ run'[1] = run[1] \/ dlog'[1] # dlog[1]
    /\ run'[3] = run[3] \/ dlog'[3] = dlog[3]
    /\ step' = step \/ step # 1 \/ \A d \in 1..3 : run[d] = 2
    /\ step' = step \/ step # 4 \/ Active
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecMuteAway == Init /\ [][Next /\ MuteThreeOrder]_vars
\* The same with disk 1 down as its log is full, from the second give-up on: recovery may read it.
MuteFullPlans == {[MuteThreePlan(<<Mark(1, "down"), Mark(2, "down")>>, {"fill"}) EXCEPT !.k = 4]}
MuteFullOrder ==
    /\ MuteThreeOrder
    /\ full' = full \/ (step = 3 /\ full' = {1})
    /\ step' = step \/ step # 3 \/ full = {1}
SpecMuteFull == Init /\ [][Next /\ MuteFullOrder]_vars

\* On disks 1 and 2: disk 2 restarts again, past the record of its missing list alone, before it is refilled.
\* Its first restart comes before it persists a decision after disk 1's: between that decision and its activation it would
\* leave a chunk with no source before any give-up, which is not what this plan is for.
MuteListPlans == {[Plan(<<GiveUpM(1), GiveUpM(1)>>, TwoBlocks, {"lostrec", "lostother", "lostlist", "restart"}) EXCEPT !.k = 3, !.s = 2]}
MuteListOrder ==
    /\ \/ run' = run
       \/ step = 1 /\ (\A i \in DOMAIN wst : wst[i] = 2) /\ run'[3] = run[3] /\ run'[1] < 3 /\ run'[2] < 3
          /\ RestartedLost(1) /\ RestartedLost(2) /\ (run'[2] = 2 => persIv[2][1] = 1)
       \/ step = 3 /\ run'[2] = 3 /\ miss[2][1] # NoMiss /\ persIv[2][1] = Cur(1) /\ miss'[2][1] = NoMiss
    /\ step' = step \/ step # 1 \/ \A d \in 1..2 : run[d] = 2
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecMuteList == Init /\ [][Next /\ MuteListOrder]_vars

\* On disks 1 and 2: a third write is acknowledged on both after the second give-up. Disk 2 is away for an interval that
\* takes no write.
ThreeBlocks == TwoBlocks \o <<[OneWhole[1] EXCEPT !.whole = FALSE, !.after = 2]>>
MuteWrittenPlans == {[Plan(<<GiveUpM(1), GiveUpM(1), Mark(2, "down"), Mark(2, "up")>>, ThreeBlocks,
                           {"lostrec", "lostother", "restart"}) EXCEPT !.k = 2, !.s = 1]}
MuteWrittenOrder ==
    /\ run' = run \/ (step = 1 /\ wst[2] = 2 /\ run'[3] = run[3] /\ \A d \in 1..2 : RestartedLost(d))
    /\ sends'[3] = sends[3] \/ (step = 3 /\ Active)
    /\ step' = step \/ step # 1 \/ \A d \in 1..2 : run[d] = 2
    /\ step' = step \/ step # 3 \/ wst[3] = 2
    /\ step' = step \/ step # 4 \/ Active
    /\ \A n \in Node : ep'[n] = ep[n] \/ ep'[n] = Len(tbl)
SpecMuteWritten == Init /\ [][Next /\ MuteWrittenOrder]_vars
=============================================================================
