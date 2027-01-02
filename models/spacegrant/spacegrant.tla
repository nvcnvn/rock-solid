----------------------------- MODULE spacegrant -----------------------------
\* The space a mount may fill with writes its programs were already told are done
\* (docs/design/file-frontend.md, Space grants). A mount asks for it in a heartbeat, the control plane's
\* leader answers with a grant, and the leader never gives away room that another mount may still use. It
\* does not know which answers arrived: each may be late, lost, doubled or overtaken, and so may each
\* heartbeat, of which a mount sends one a second whether or not the last was answered.
\*
\* So a heartbeat names the last answer its mount heard, and the leader counts the most that the mount
\* can hold: every grant it sent from that answer on, and what the heartbeat says is held and buffered.
\*
\* A beat or an answer stays on its way for ever, so that it can arrive at any later time or never, and
\* again. How the leader divides the room is left open: any grant that fits beside the other mounts'
\* counts. Left out: a mount's death and its session's fence; what was flushed and the disks' fills do
\* not show yet; and two leaders at once, which the leader lease rules out (models/voters).
EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Mounts,
    Room,           \* the blocks that grants may total, and the most one mount may be given
    Beats,          \* the most heartbeats a mount sends
    Leaders,        \* the most leader leases, one after another
    Kept            \* a mount takes an answer to none but its last Kept heartbeats for a grant, and the
                    \* leader remembers as many grants

CONSTANTS
    ByAnswer,       \* a grant is forgotten once its mount heard a later answer (FALSE: once the mount
                    \* holds as much as the last grant sent)
    OwnAnswer,      \* only an answer of this leader's says which of its grants are forgotten
    NewestOnly      \* a heartbeat overtaken by a later one does not change what its mount is said to hold

VARIABLES
    sentN,          \* per mount, its last heartbeat
    heard,          \* per mount, the heartbeat whose answer it heard last, of any leader
    took,           \* per mount, the newest heartbeat whose answer's grant it took
    from,           \* per mount, the leader of that answer
    held,           \* per mount, its grant
    buf,            \* per mount, the blocks it holds of writes acknowledged and not flushed
    beats,          \* the heartbeats sent
    answers,        \* the answers sent
    leader,         \* the leader's lease
    grants,         \* per mount, the grants this leader remembers, by heartbeat
    last,           \* per mount, the grant it sent last
    newest,         \* per mount, the newest heartbeat it heard
    said,           \* per mount, the larger of the grant held and the blocks buffered, by that one
    unheard         \* per mount, whether it may still take an earlier leader's answer

mountVars == <<sentN, heard, took, from, held, buf>>
leaderVars == <<leader, grants, last, newest, said, unheard>>
vars == <<mountVars, beats, answers, leaderVars>>

Amounts == 0 .. Room
Reqs == 1 .. Beats
Max(a, b) == IF a > b THEN a ELSE b
MaxOf(S) == CHOOSE x \in S \cup {0} : \A y \in S \cup {0} : y <= x

Sum(f) ==
    LET RECURSIVE S(_)
        S(ms) == IF ms = {} THEN 0 ELSE LET m == CHOOSE m \in ms : TRUE IN f[m] + S(ms \ {m})
    IN S(Mounts)

Grant == [req : Reqs, grant : Amounts]

TypeOK ==
    /\ sentN \in [Mounts -> 0 .. Beats]
    /\ heard \in [Mounts -> 0 .. Beats]
    /\ took \in [Mounts -> 0 .. Beats]
    /\ from \in [Mounts -> 0 .. Leaders]
    /\ held \in [Mounts -> Amounts]
    /\ buf \in [Mounts -> Amounts]
    /\ beats \subseteq [m : Mounts, req : Reqs, heard : 0 .. Beats, held : Amounts, buf : Amounts, from : 0 .. Leaders]
    /\ answers \subseteq [m : Mounts, req : Reqs, grant : Amounts, from : 1 .. Leaders]
    /\ leader \in 1 .. Leaders
    /\ \A m \in Mounts : grants[m] \subseteq Grant
    /\ last \in [Mounts -> Amounts]
    /\ newest \in [Mounts -> 0 .. Beats]
    /\ said \in [Mounts -> Amounts]
    /\ unheard \in [Mounts -> BOOLEAN]

Init ==
    /\ sentN = [m \in Mounts |-> 0]
    /\ heard = [m \in Mounts |-> 0]
    /\ took = [m \in Mounts |-> 0]
    /\ from = [m \in Mounts |-> 0]
    /\ held = [m \in Mounts |-> 0]
    /\ buf = [m \in Mounts |-> 0]
    /\ beats = {}
    /\ answers = {}
    /\ leader = 1
    /\ grants = [m \in Mounts |-> {}]
    /\ last = [m \in Mounts |-> 0]
    /\ newest = [m \in Mounts |-> 0]
    /\ said = [m \in Mounts |-> 0]
    /\ unheard = [m \in Mounts |-> FALSE]

\* The most m can hold, as the leader counts it.
CountOf(m, gs, sd, un) == Max(IF un THEN Room ELSE 0, Max(sd, MaxOf({g.grant : g \in gs})))
Counted(m) == CountOf(m, grants[m], said[m], unheard[m])

Beat(m) ==
    /\ sentN[m] < Beats
    /\ sentN' = [sentN EXCEPT ![m] = @ + 1]
    /\ beats' = beats \cup {[m |-> m, req |-> sentN[m] + 1, heard |-> heard[m], held |-> held[m], buf |-> buf[m], from |-> from[m]]}
    /\ UNCHANGED <<heard, took, from, held, buf, answers, leaderVars>>

\* The grants still remembered once b came.
Remembered(b) ==
    LET m == b.m
        ours == \E g \in grants[m] : g.req = b.heard
    IN IF ~ByAnswer THEN IF b.held = last[m] /\ b.from = leader THEN {} ELSE grants[m]
       ELSE IF ours \/ ~OwnAnswer THEN {g \in grants[m] : g.req >= b.heard} ELSE grants[m]

\* The newest Kept heartbeats of gs.
Trim(gs) == {g \in gs : Cardinality({h.req : h \in {x \in gs : x.req > g.req}}) < Kept}

\* The leader hears b, for the first time or again, and answers it with grant g.
Answer(b, g) ==
    LET m == b.m
        latest == b.req >= newest[m] \/ ~NewestOnly
        sd == IF latest THEN Max(b.held, b.buf) ELSE said[m]
        un == unheard[m] /\ b.from # leader
        others == Sum([x \in Mounts |-> IF x = m THEN 0 ELSE Counted(x)])
    IN /\ g = 0 \/ others + g <= Room
       /\ newest' = [newest EXCEPT ![m] = Max(@, b.req)]
       /\ said' = [said EXCEPT ![m] = sd]
       /\ unheard' = [unheard EXCEPT ![m] = un]
       /\ grants' = [grants EXCEPT ![m] = Trim(Remembered(b) \cup {[req |-> b.req, grant |-> g]})]
       /\ last' = [last EXCEPT ![m] = g]
       /\ answers' = answers \cup {[m |-> m, req |-> b.req, grant |-> g, from |-> leader]}
       /\ UNCHANGED <<mountVars, beats, leader>>

\* A mount hears answer a. Its session counts each; its grants take none older than the last they took, by
\* heartbeat or by leader.
Hear(a) ==
    LET m == a.m
        takes == a.req > took[m] /\ a.from >= from[m]
    IN /\ heard' = [heard EXCEPT ![m] = a.req]
       /\ took' = [took EXCEPT ![m] = IF takes THEN a.req ELSE @]
       /\ from' = [from EXCEPT ![m] = IF takes THEN a.from ELSE @]
       /\ held' = [held EXCEPT ![m] = IF ~takes THEN @ ELSE IF a.req > sentN[m] - Kept THEN a.grant ELSE 0]
       /\ UNCHANGED <<sentN, buf, beats, answers, leaderVars>>

\* A program's write is acknowledged from the mount's memory, within its grant.
Write(m) ==
    /\ buf[m] < held[m]
    /\ buf' = [buf EXCEPT ![m] = @ + 1]
    /\ UNCHANGED <<sentN, heard, took, from, held, beats, answers, leaderVars>>

Flush(m) ==
    /\ buf[m] > 0
    /\ buf' = [buf EXCEPT ![m] = @ - 1]
    /\ UNCHANGED <<sentN, heard, took, from, held, beats, answers, leaderVars>>

\* Another leader, which knows no grant of the one before it.
Elect ==
    /\ leader < Leaders
    /\ leader' = leader + 1
    /\ grants' = [m \in Mounts |-> {}]
    /\ last' = [m \in Mounts |-> 0]
    /\ newest' = [m \in Mounts |-> 0]
    /\ said' = [m \in Mounts |-> 0]
    /\ unheard' = [m \in Mounts |-> TRUE]
    /\ UNCHANGED <<mountVars, beats, answers>>

Next ==
    \/ Elect
    \/ \E m \in Mounts : Beat(m) \/ Write(m) \/ Flush(m)
    \/ \E b \in beats : \E g \in Amounts : Answer(b, g)
    \/ \E a \in answers : Hear(a)

Spec == Init /\ [][Next]_vars

Symmetry == Permutations(Mounts)

\* The leader counts each mount at no less than what it may have of acknowledged writes, now or by its grant.
Covered == \A m \in Mounts : Max(held[m], buf[m]) <= Counted(m)

\* Every acknowledged write finds room, whatever the mounts write under the grants they hold.
Fits == Sum([m \in Mounts |-> Max(held[m], buf[m])]) <= Room
=============================================================================
