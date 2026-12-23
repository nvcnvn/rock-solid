---------------------------- MODULE epoch_eq ----------------------------
\* review: the operators of 8d91c2418 that e96e9196d changed, renamed Old, beside the new ones. Every step either
\* version takes, from every state either reaches, is a step of both, and every view is equal.
EXTENDS epoch

OldPrimDisk(p, i) ==
    LET m == ivs[p][i].mem
        J == {j \in 1..Len(m) : St(p, i, m[j]) = "up"}
    IN IF J = {} THEN 0 ELSE m[Min(J)]

OldPrimNode(p, i) == IF OldPrimDisk(p, i) = 0 THEN 0 ELSE dnode[OldPrimDisk(p, i)]

OldLeads(n, p) ==
    /\ pr[n][p].iv # 0
    /\ pr[n][p].iv = IvAt(n, p)
    /\ OldPrimNode(p, IvAt(n, p)) = n

OldOpenGrant(g, h) ==
    /\ ~Clocks
    /\ Needs(h, g)
    /\ CanGrant(g, h)
    /\ ~(GrantLive(g, h) /\ hl[h][g].has /\ ~gr[g][h].fg)
    /\ gr' = [gr EXCEPT ![g][h] = [@ EXCEPT !.ep = NewEp(g, h), !.live = TRUE, !.fg = FALSE]]
    /\ hl' = [hl EXCEPT ![h][g] = [@ EXCEPT !.has = TRUE, !.ep = NewEp(g, h)]]
    /\ UNCHANGED <<ctlVars, nodeVars, priVars, dataVars, rw, clockVars, raftVars>>

OldProtocol ==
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
    \/ \E m \in rm : Deliver(m) \/ PastRefuses(m) \/ FullRefuses(m) \/ UnheardRefuses(m)
    \/ \E r \in ownw : OwnLogged(r)
    \/ \E r \in pend : Answer(r)
    \/ \E n, v \in Node : ~rlead[v] /\ Fortify(n, v)
    \/ \E n \in Node : BootUp(n)
    \/ Repair

OldChoices ==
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
    \/ \E g, h \in Node : OldOpenGrant(g, h) \/ OpenLapse(g, h)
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

SpecBoth == Init /\ [][OldProtocol \/ Protocol \/ ((~Clocks \/ now % HB = 0) /\ (OldChoices \/ Choices)) \/ LeaseSteps \/ Tick]_vars
SameSteps == [][(OldProtocol <=> Protocol) /\ (OldChoices <=> Choices)]_vars
SameViews == \A p \in PG : \A i \in 1..Len(ivs[p]) : OldPrimDisk(p, i) = PrimDisk(p, i) /\ OldPrimNode(p, i) = PrimNode(p, i)
SameEnabled == (ENABLED OldProtocol <=> ENABLED Protocol)
=============================================================================
