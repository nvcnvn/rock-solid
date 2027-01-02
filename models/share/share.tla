-------------------------------- MODULE share --------------------------------
\* What one chunk of a volume keeps for its snapshots and copies (docs/design/snapshots.md): frozen versions on
\* the disks of its placement group, a disk that returns and is recovered, a write that reached some disks
\* only, an operator's give-up of a chunk whose newest disks are gone, and the freeing of each version once no
\* snapshot and no copy needs it, in whatever order they are deleted. Beside it the same chunk of two writable
\* copies, each of which reads through to what it was made from until its first write. The second may be made
\* from a snapshot of the first. When writes fall before or after a snapshot is snapshot.tla's.
\*
\* A version of the source's chunk is the number of the write that made it, 0 the absent chunk, so a larger
\* number is later data. A frozen version is <<e, v>>: v as the first write stamped e found it. It serves the
\* snapshots up to e and past the frozen version below it. A copy's chunk has two blocks, as its first
\* write covers one and owes the other the bytes below.
\*
\* Taken as one step, and why that is safe:
\* - A write every up disk took, and what peering does to one that only some took: the epoch model's to check.
\* - Take: the cut, after which the primary holds the new list (snapshot.tla's Release and SessionsFirst).
\* - The records of snapshots and copies change in one Raft group, so a delete and a copy have an order.
\* - What a copy's own disks keep of its chunk: as the source's do, by the same rules.

EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
    Disks, MaxTakes, MaxWrites, MaxDowns, MaxGiveUps, MaxRestarts,
    MaxCopies       \* 0 to spend the states on faults, 2 for a snapshot of a copy and a copy of that

CONSTANTS
    FreezeRides,    \* a freeze is part of its write's record, so neither is lost alone
    FrozenRecovered,\* recovery copies the frozen versions too
    CopyFiltered,   \* a disk takes from recovery, and freezes, only what its own list needs
    NewerKept,      \* but it keeps what was frozen for an epoch newer than its list
    ReleaseLogged,  \* a release is a log entry, so a replay does not undo it
    EveryDisk,      \* an epoch leaves the list only once every disk reported, down ones too
    Pinned,         \* a copy keeps the epoch it was made from, whatever becomes of its snapshot
    PrimaryReads,   \* only the primary answers a read at an epoch: a member may not have heard what the list dropped
    Listed,         \* a read at an epoch is answered only while the disk's list holds the epoch
    UsableOnceKnown,\* a copy is used only once its primary's table says whose copy it is
    DropWhole,      \* a write that peering drops takes its freeze and its epoch with it
    Settled,        \* a snapshot is taken only once no version of the chunk is undecided
    AbsentReadsOn,  \* a copy's chunk that was absent at the copy's snapshot reads through there too, not as zeros
    LineagePinned,  \* a deleted copy keeps its pin while a snapshot of it is needed
    PunchOrdered,   \* a punch of a chunk the copy has not written leaves a mark there
    BaseRechecked   \* a base read before another write of the chunk is not laid over it

VARIABLES
    dv, de,         \* per disk: the live version, and the epoch of the newest write's stamp
    fz,             \* per disk: its frozen versions
    gone,           \* per disk: what it released and a replay may bring back
    up, fresh,      \* the disks up, and those that hold the newest version
    prim,           \* the disk that leads, 0 for none
    pend,           \* a write some disks took and peering has not decided, <<>> for none
    img,            \* per disk: an image recovery has read and not yet logged, as <<dv, de, fz>>, or <<>>
    lists,          \* the lists so far: [need, top, drop], the epochs in use, the newest ever, those being freed
    held,           \* per disk: the list it holds
    done,           \* the disks that reported a pass under the newest list
    snaps,          \* the snapshots users see
    was,            \* per epoch taken: the version the source held
    cut,            \* per epoch taken: the newest write ordered before it, dropped ones included; 0 where nothing is given up,
                    \* which spares states
    hurt,           \* the epochs taken before a give-up
    cs,             \* per copy: [st, of, e, known, c, base, want], of the copy whose snapshot it was made from, or 0
                    \* for the source's at epoch e; c its chunk; base what its primary has read below for a
                    \* write, or <<>>; want what its two blocks must read
    own,            \* the snapshot of copy 1: [st, fz, was], fz the chunk as its first change after found it
    w, downs, giveups, restarts

src == <<dv, de, fz, gone, up, fresh, prim, pend, img>>
ctl == <<lists, held, done, snaps, was, cut, hurt>>
cpy == <<cs, own>>
cnt == <<w, downs, giveups, restarts>>
vars == <<src, ctl, cpy, cnt>>

Max(S) == CHOOSE x \in S \cup {0} : \A y \in S : x >= y
Min(S) == CHOOSE x \in S : \A y \in S : x <= y
Newest == lists[Len(lists)]
Copies == 1..MaxCopies
Absent == [mark |-> FALSE, b1 |-> 0, b2 |-> 0]
NoCopy == [st |-> "none", of |-> 0, e |-> 0, known |-> FALSE, c |-> Absent, base |-> <<>>, want |-> <<0, 0>>]

\* Whether the snapshot of copy 1 is needed, and the source's epochs, by the copies and that snapshot.
OwnNeeded(c, o) == o.st = "live" \/ (Pinned /\ \E i \in DOMAIN c : c[i].st = "live" /\ c[i].of = 1)
KeepsPin(c, o, i) == c[i].st = "live" \/ (LineagePinned /\ i = 1 /\ c[i].st = "deleted" /\ OwnNeeded(c, o))
Pins(c, o) == IF Pinned THEN {c[i].e : i \in {j \in DOMAIN c : c[j].of = 0 /\ KeepsPin(c, o, j)}} ELSE {}

Init ==
    /\ dv = [d \in Disks |-> 0] /\ de = [d \in Disks |-> 0]
    /\ fz = [d \in Disks |-> {}] /\ gone = [d \in Disks |-> {}]
    /\ up = Disks /\ fresh = Disks /\ prim = Min(Disks) /\ pend = <<>>
    /\ img = [d \in Disks |-> <<>>]
    /\ lists = <<[need |-> {}, top |-> 0, drop |-> {}]>>
    /\ held = [d \in Disks |-> 1] /\ done = {}
    /\ snaps = {} /\ was = <<>> /\ cut = <<>> /\ hurt = {}
    /\ cs = [i \in Copies |-> NoCopy] /\ own = [st |-> "none", fz |-> <<>>, was |-> <<0, 0>>]
    /\ w = 0 /\ downs = 0 /\ giveups = 0 /\ restarts = 0

\* Whether frozen version f of F serves an epoch of list l, or one newer than l knows.
Serves(f, F, l) ==
    LET below == Max({g[1] : g \in {h \in F : h[1] < f[1]}})
    IN \/ \E s \in l.need : below < s /\ s <= f[1]
       \/ NewerKept /\ f[1] > l.top
Kept(F, l) == {f \in F : Serves(f, F, l)}
Filter(F, d) == IF CopyFiltered THEN Kept(F, lists[held[d]]) ELSE F

\* Disk d's answer to a read at epoch e: a version, or nothing.
Refused == 99
ReadAt(d, e) ==
    LET later == {f \in fz[d] : f[1] >= e}
    IN IF Listed /\ e \notin lists[held[d]].need THEN Refused
       ELSE IF later # {} THEN (CHOOSE f \in later : \A g \in later : f[1] <= g[1])[2]
       ELSE IF de[d] >= e THEN Refused
       ELSE dv[d]

\* The source's primary orders a write, or a punch, which freezes alike.
Write ==
    /\ prim # 0 /\ pend = <<>> /\ w < MaxWrites
    /\ w' = w + 1
    /\ LET e == Max(lists[held[prim]].need)
           to == up \cap fresh
       IN \E lose \in (IF FreezeRides THEN {{}} ELSE SUBSET to) :
           /\ dv' = [d \in Disks |-> IF d \in to THEN w + 1 ELSE dv[d]]
           /\ de' = [d \in Disks |-> IF d \in to \ lose /\ e > de[d] THEN e ELSE de[d]]
           /\ fz' = [d \in Disks |-> IF d \in to \ lose /\ e > de[d] THEN Filter(fz[d] \cup {<<e, dv[d]>>}, d) ELSE fz[d]]
           /\ fresh' = to
    /\ img' = [d \in Disks |-> <<>>]
    /\ UNCHANGED <<gone, up, prim, pend, ctl, cpy, downs, giveups, restarts>>

\* A write reaches some disks and fails at the others, so the group peers again. It keeps the write or drops it.
WriteSome ==
    /\ prim # 0 /\ pend = <<>> /\ w < MaxWrites
    /\ w' = w + 1
    /\ LET e == Max(lists[held[prim]].need)
       IN \E on \in (SUBSET (up \cap fresh)) \ {{}} :
           /\ dv' = [d \in Disks |-> IF d \in on THEN w + 1 ELSE dv[d]]
           /\ de' = [d \in Disks |-> IF d \in on /\ e > de[d] THEN e ELSE de[d]]
           /\ fz' = [d \in Disks |-> IF d \in on /\ e > de[d] THEN Filter(fz[d] \cup {<<e, dv[d]>>}, d) ELSE fz[d]]
           /\ pend' = [v |-> w + 1, e |-> e, on |-> on, dv |-> dv[prim], de |-> de[prim]]
    /\ img' = [d \in Disks |-> <<>>]
    /\ UNCHANGED <<gone, up, fresh, prim, ctl, cpy, downs, giveups, restarts>>

Keep ==
    /\ pend # <<>> /\ prim # 0 /\ pend.on \cap up \cap fresh # {}
    /\ LET to == (up \cap fresh) \ pend.on
       IN /\ dv' = [d \in Disks |-> IF d \in to THEN pend.v ELSE dv[d]]
          /\ de' = [d \in Disks |-> IF d \in to /\ pend.e > de[d] THEN pend.e ELSE de[d]]
          /\ fz' = [d \in Disks |-> IF d \in to /\ pend.e > de[d] THEN Filter(fz[d] \cup {<<pend.e, dv[d]>>}, d) ELSE fz[d]]
    /\ fresh' = up \cap fresh
    /\ pend' = <<>>
    /\ UNCHANGED <<gone, up, prim, img, ctl, cpy, cnt>>

\* A disk that took the write and is down is rolled back as it returns, here by a recovery.
Drop ==
    /\ pend # <<>> /\ prim # 0
    /\ LET back == pend.on \cap up \cap fresh
       IN /\ dv' = [d \in Disks |-> IF d \in back THEN pend.dv ELSE dv[d]]
          /\ de' = [d \in Disks |-> IF d \in back /\ DropWhole THEN pend.de ELSE de[d]]
          /\ fz' = [d \in Disks |-> IF d \in back /\ pend.e > pend.de THEN fz[d] \ {<<pend.e, pend.dv>>} ELSE fz[d]]
    /\ fresh' = fresh \ (pend.on \ up)
    /\ pend' = <<>>
    /\ UNCHANGED <<gone, up, prim, img, ctl, cpy, cnt>>

Lead(p) ==
    /\ prim' = p
    /\ held' = IF p = 0 THEN held ELSE [held EXCEPT ![p] = Len(lists)]

Down(d) ==
    /\ d \in up /\ downs < MaxDowns
    /\ up' = up \ {d} /\ downs' = downs + 1
    /\ img' = [img EXCEPT ![d] = <<>>]
    /\ IF prim # d THEN UNCHANGED <<prim, held>>
       ELSE LET can == (up \ {d}) \cap fresh IN Lead(IF can = {} THEN 0 ELSE Min(can))
    /\ UNCHANGED <<dv, de, fz, gone, fresh, pend, lists, done, snaps, was, cut, hurt, cpy, w, giveups, restarts>>

Up(d) ==
    /\ d \notin up
    /\ up' = up \cup {d}
    /\ IF prim = 0 /\ d \in fresh THEN Lead(d) ELSE UNCHANGED <<prim, held>>
    /\ UNCHANGED <<dv, de, fz, gone, fresh, pend, img, lists, done, snaps, was, cut, hurt, cpy, cnt>>

\* The operator gives up what only disks that are gone hold: an up disk's older version is the chunk's.
LoseNewest(d) ==
    /\ prim = 0 /\ d \in up \ fresh /\ giveups < MaxGiveUps
    /\ giveups' = giveups + 1
    /\ fresh' = {d} /\ pend' = <<>>
    /\ hurt' = DOMAIN was
    /\ Lead(d)
    /\ img' = [x \in Disks |-> <<>>]
    /\ UNCHANGED <<dv, de, fz, gone, up, lists, done, snaps, was, cut, cpy, w, downs, restarts>>

\* Recovery reads the chunk at the primary, and logs it on d later.
Fetch(d) ==
    /\ prim # 0 /\ pend = <<>> /\ d \in up \ fresh /\ img[d] = <<>>
    /\ img' = [img EXCEPT ![d] = <<dv[prim], de[prim], IF FrozenRecovered THEN fz[prim] ELSE {}>>]
    /\ UNCHANGED <<dv, de, fz, gone, up, fresh, prim, pend, ctl, cpy, cnt>>

\* The image takes the place of all that d held of the chunk.
Recover(d) ==
    /\ img[d] # <<>> /\ d \in up
    /\ dv' = [dv EXCEPT ![d] = img[d][1]] /\ de' = [de EXCEPT ![d] = img[d][2]]
    /\ fz' = [fz EXCEPT ![d] = Filter(img[d][3], d)]
    /\ gone' = [gone EXCEPT ![d] = {}]
    /\ fresh' = fresh \cup {d}
    /\ img' = [img EXCEPT ![d] = <<>>]
    /\ UNCHANGED <<up, prim, pend, ctl, cpy, cnt>>

Restart(d) ==
    /\ ~ReleaseLogged /\ d \in up /\ gone[d] # {} /\ restarts < MaxRestarts
    /\ fz' = [fz EXCEPT ![d] = @ \cup gone[d]]
    /\ gone' = [gone EXCEPT ![d] = {}]
    /\ restarts' = restarts + 1
    /\ UNCHANGED <<dv, de, up, fresh, prim, pend, img, ctl, cpy, w, downs, giveups>>

\* A snapshot is taken. The list names it, and the primary holds that list before it orders again.
Take ==
    /\ prim # 0 /\ (Settled => pend = <<>>) /\ Newest.top < MaxTakes
    /\ LET e == Newest.top + 1
       IN /\ was' = Append(was, dv[prim]) /\ cut' = Append(cut, IF MaxGiveUps = 0 THEN 0 ELSE w)
          /\ snaps' = snaps \cup {e}
          /\ lists' = Append(lists, [need |-> Newest.need \cup {e}, top |-> e, drop |-> Newest.drop])
    /\ held' = [held EXCEPT ![prim] = Len(lists) + 1]
    /\ done' = {}
    /\ UNCHANGED <<src, hurt, cpy, cnt>>

Hear(d) ==
    /\ d \in up /\ held[d] < Len(lists)
    /\ held' = [held EXCEPT ![d] = Len(lists)]
    /\ UNCHANGED <<src, lists, done, snaps, was, cut, hurt, cpy, cnt>>

\* The list follows the records: an epoch that no snapshot and no copy needs is to be freed.
Relist(S, c, o) ==
    LET need == S \cup Pins(c, o)
        out == Newest.need \ need
    IN IF out = {} THEN UNCHANGED <<lists, done>>
       ELSE /\ lists' = Append(lists, [need |-> need, top |-> Newest.top, drop |-> Newest.drop \cup out])
            /\ done' = {}

Delete(e) ==
    /\ e \in snaps
    /\ snaps' = snaps \ {e}
    /\ Relist(snaps \ {e}, cs, own)
    /\ UNCHANGED <<src, held, was, cut, hurt, cpy, cnt>>

\* A disk's pass under the newest list releases each frozen version that serves none of it, and reports.
Pass(d) ==
    /\ d \in up /\ held[d] = Len(lists) /\ Newest.drop # {} /\ d \notin done
    /\ fz' = [fz EXCEPT ![d] = Kept(@, Newest)]
    /\ gone' = IF ReleaseLogged THEN gone ELSE [gone EXCEPT ![d] = @ \cup (fz[d] \ Kept(fz[d], Newest))]
    /\ done' = done \cup {d}
    /\ UNCHANGED <<dv, de, up, fresh, prim, pend, img, lists, held, snaps, was, cut, hurt, cpy, cnt>>

Freed ==
    /\ Newest.drop # {}
    /\ (IF EveryDisk THEN Disks ELSE up) \subseteq done
    /\ lists' = Append(lists, [Newest EXCEPT !.drop = {}])
    /\ done' = {}
    /\ UNCHANGED <<src, held, snaps, was, cut, hurt, cpy, cnt>>

\* A copy of the source's snapshot e, or of copy 1's own, which it pins in the Txn that makes it.
MakeCopy(i, e) ==
    /\ cs[i].st = "none" /\ e \in snaps /\ (i = 2 => cs[1].st # "none")
    /\ cs' = [cs EXCEPT ![i] = [NoCopy EXCEPT !.st = "live", !.e = e, !.want = <<was[e], was[e]>>]]
    /\ UNCHANGED <<src, ctl, own, cnt>>

CopyOfCopy ==
    /\ MaxCopies = 2 /\ cs[2].st = "none" /\ own.st = "live"
    /\ cs' = [cs EXCEPT ![2] = [NoCopy EXCEPT !.st = "live", !.of = 1, !.want = own.was]]
    /\ UNCHANGED <<src, ctl, own, cnt>>

Know(i) ==
    /\ cs[i].st = "live" /\ ~cs[i].known
    /\ cs' = [cs EXCEPT ![i].known = TRUE]
    /\ UNCHANGED <<src, ctl, own, cnt>>

Usable(i) == cs[i].st = "live" /\ (UsableOnceKnown => cs[i].known)
Through(i) == cs[i].known /\ ~cs[i].c.mark

\* What the source's primary answers a read of copy i's parent there: two blocks, or nothing.
AtSource(i) ==
    IF prim = 0 \/ ReadAt(prim, cs[i].e) = Refused THEN <<>> ELSE <<ReadAt(prim, cs[i].e), ReadAt(prim, cs[i].e)>>

\* The snapshot of copy 1: the chunk as it froze, or the live one that nothing changed since.
AtOwn ==
    LET c == IF own.fz # <<>> THEN own.fz[1] ELSE cs[1].c
    IN IF ~OwnNeeded(cs, own) THEN <<>>
       ELSE IF c.mark THEN <<c.b1, c.b2>>
       ELSE IF own.fz # <<>> /\ ~AbsentReadsOn THEN <<0, 0>>
       ELSE AtSource(1)
Below(i) == IF cs[i].of = 1 THEN AtOwn ELSE AtSource(i)

\* A change of copy i's chunk, which first freezes it for the copy's snapshot.
Freeze(i) == own' = IF i = 1 /\ OwnNeeded(cs, own) /\ own.fz = <<>> THEN [own EXCEPT !.fz = <<cs[1].c>>] ELSE own

\* The copy's primary reads the parent's chunk for a write of a chunk the copy does not hold.
ReadBase(i) ==
    /\ Usable(i) /\ Through(i) /\ cs[i].base = <<>> /\ w < MaxWrites
    /\ Below(i) # <<>>
    /\ cs' = [cs EXCEPT ![i].base = Below(i)]
    /\ UNCHANGED <<src, ctl, own, cnt>>

\* A write of the first block: on a chunk the copy holds, or over the base.
WriteCopy(i) ==
    LET base == cs[i].base
    IN /\ Usable(i) /\ w < MaxWrites
       /\ Through(i) => base # <<>>
       /\ w' = w + 1
       /\ Freeze(i)
       /\ cs' = [cs EXCEPT ![i].c = [mark |-> TRUE, b1 |-> w + 1,
                                     b2 |-> IF base # <<>> /\ (Through(i) \/ ~BaseRechecked) THEN base[2] ELSE @.b2],
                           ![i].base = <<>>, ![i].want = <<w + 1, @[2]>>]
       /\ UNCHANGED <<src, ctl, downs, giveups, restarts>>

\* A purge or a whole-chunk punch in the copy.
PunchCopy(i) ==
    /\ Usable(i) /\ w < MaxWrites /\ cs[i].want # <<0, 0>>
    /\ w' = w + 1
    /\ Freeze(i)
    /\ cs' = [cs EXCEPT ![i].c = IF PunchOrdered \/ @.mark THEN [Absent EXCEPT !.mark = TRUE] ELSE @,
                        ![i].want = <<0, 0>>]
    /\ UNCHANGED <<src, ctl, downs, giveups, restarts>>

\* A snapshot of copy 1. The list that names it names the copy's parent too.
TakeOwn ==
    /\ MaxCopies = 2 /\ own.st = "none" /\ Usable(1)
    /\ own' = [st |-> "live", fz |-> <<>>, was |-> cs[1].want]
    /\ UNCHANGED <<src, ctl, cs, cnt>>

DeleteOwn ==
    /\ own.st = "live"
    /\ own' = [own EXCEPT !.st = "deleted"]
    /\ Relist(snaps, cs, own')
    /\ UNCHANGED <<src, held, snaps, was, cut, hurt, cs, cnt>>

\* The sweep of a deleted copy punches the chunks it finds.
DeleteCopy(i) ==
    /\ cs[i].st = "live"
    /\ cs' = [cs EXCEPT ![i].st = "deleted", ![i].base = <<>>, ![i].c = IF @.mark THEN [Absent EXCEPT !.mark = TRUE] ELSE @]
    /\ IF cs[i].c.mark THEN Freeze(i) ELSE own' = own
    /\ Relist(snaps, cs', own')
    /\ UNCHANGED <<src, held, snaps, was, cut, hurt, cnt>>

Next ==
    \/ Write \/ WriteSome \/ Keep \/ Drop \/ Take \/ Freed \/ CopyOfCopy \/ TakeOwn \/ DeleteOwn
    \/ \E d \in Disks : Down(d) \/ Up(d) \/ LoseNewest(d) \/ Fetch(d) \/ Recover(d) \/ Restart(d) \/ Hear(d) \/ Pass(d)
    \/ \E e \in snaps : Delete(e) \/ \E i \in Copies : MakeCopy(i, e)
    \/ \E i \in Copies : Know(i) \/ ReadBase(i) \/ WriteCopy(i) \/ PunchCopy(i) \/ DeleteCopy(i)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ fresh \subseteq Disks /\ up \subseteq Disks /\ prim \in Disks \cup {0} /\ (prim # 0 => prim \in up \cap fresh)
    /\ \A d \in Disks : held[d] \in DOMAIN lists
    /\ Newest.need = snaps \cup Pins(cs, own) /\ snaps \subseteq DOMAIN was

Readers == IF PrimaryReads THEN {prim} \ {0} ELSE up \cap fresh

\* A read at an epoch, of any snapshot there ever was, gives what the source held then, or nothing. After a
\* give-up it may give older bytes, or those of a write that was dropped before the snapshot, as the live file
\* then does, and never those of a write after it.
ReadsTheCut ==
    \A d \in Readers, e \in DOMAIN was :
        LET r == ReadAt(d, e)
        IN r = Refused \/ (IF e \in hurt THEN r <= cut[e] ELSE r = was[e])

\* The source's epochs that a snapshot or a copy still reads, whatever the rules above keep.
OwnInUse == own.st = "live" \/ \E i \in Copies : cs[i].st = "live" /\ cs[i].of = 1
InUse == snaps \cup {cs[i].e : i \in {j \in Copies : cs[j].of = 0 /\ (cs[j].st = "live" \/ (j = 1 /\ OwnInUse))}}

\* A snapshot or a copy in use reads on, whichever disk leads, and after a give-up too.
StaysReadable ==
    \A d \in Readers : \A e \in InUse : e <= lists[held[d]].top => ReadAt(d, e) # Refused

\* A copy reads its own writes, its punches, and elsewhere what it was made from.
CopyReads ==
    \A i \in Copies : Usable(i) /\ cs[i].e \notin hurt /\ (cs[i].of = 1 => cs[1].e \notin hurt) =>
        IF cs[i].c.mark THEN <<cs[i].c.b1, cs[i].c.b2>> = cs[i].want
        ELSE IF ~cs[i].known THEN cs[i].want = <<0, 0>>
        ELSE Below(i) # <<>> => cs[i].want = Below(i)

\* A snapshot of a copy reads what the copy held, its parent's bytes included.
CopysSnapshotReads == OwnInUse /\ cs[1].e \notin hurt /\ AtOwn # <<>> => AtOwn = own.was

\* Once the list names no epoch to free, no disk holds a frozen version that serves nobody.
NothingLeft ==
    Newest.drop = {} => \A d \in Disks : \A f \in fz[d] : Serves(f, fz[d], Newest)

\* Reached, so the properties above do not hold for want of states: a copy of a copy reads its source's bytes
\* through both, the first copy and every snapshot deleted; an epoch is freed beside one still frozen, after a disk was down.
NoLineage ==
    ~(MaxCopies = 2 /\ snaps = {} /\ own.st = "deleted" /\ cs[1].st = "deleted" /\ cs[1].c.mark
      /\ cs[2].of = 1 /\ cs[2].known /\ cs[2].st = "live" /\ ~cs[2].c.mark /\ AtOwn # <<>> /\ AtOwn[1] # 0)
NoFreedBesideKept ==
    ~(downs > 0 /\ Newest.drop = {} /\ Newest.need # {} /\ Newest.top > Cardinality(Newest.need) /\ \E d \in Disks : fz[d] # {})
=============================================================================
