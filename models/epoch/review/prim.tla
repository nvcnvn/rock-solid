------------------------------ MODULE prim ------------------------------
\* review: PrimDisk and PrimNode of 8d91c2418 and e96e9196d over every member list of up to 4 of 4 disks, repeats and
\* none included, every mark of every disk (one that left keeps its mark) and hosted or not.
EXTENDS Integers, Sequences, FiniteSets, TLC
VARIABLES mem, st, dnode
Min(S) == CHOOSE x \in S : \A y \in S : x <= y
D == 1..4
Old == LET J == {j \in 1..Len(mem) : st[mem[j]] = "up"} IN IF J = {} THEN 0 ELSE mem[Min(J)]
OldN == IF Old = 0 THEN 0 ELSE dnode[Old]
NoneUp == \A j \in 1..Len(mem) : st[mem[j]] # "up"
FirstUp == LET m == mem IN m[CHOOSE j \in 1..Len(m) : st[m[j]] = "up" /\ \A h \in 1..j - 1 : st[m[h]] # "up"]
New == IF NoneUp THEN 0 ELSE FirstUp
NewN == IF NoneUp THEN 0 ELSE dnode[FirstUp]
Init == mem \in UNION {[1..n -> D] : n \in 0..4} /\ st \in [D -> {"up", "down", "maint"}] /\ dnode \in {<<1, 2, 3, 4>>, <<0, 2, 0, 1>>, <<0, 0, 0, 0>>}
Next == UNCHANGED <<mem, st, dnode>>
Same == Old = New /\ OldN = NewN
=========================================================================
