------------------------------- MODULE replay --------------------------------
\* Replay records and their mark: what lets a mount send a metadata request again, and lets no copy
\* of it do anything later. A mount numbers its requests as the kernel does, upward. The shard
\* stores a request's final result as a record in the slot the request changes, under the session it
\* was first sent under, and a copy that finds the record gets that result. Each request names the
\* mount's oldest one in hand, below which every answer was heard, and the slot's records below it
\* go. A copy may still be on its way then: in the old connection of a killed daemon, or held unread
\* by a node that led the group before and leads it again. So where its records went the shard keeps
\* the mark they went below, and refuses a request under it (docs/design/file-frontend-ops.md,
\* Daemon restart and upgrade).
\*
\* The shard refuses the Txns of an earlier start of a mount and of a fenced session too
\* (models/sessions/sessions_txn.tla). This spec leaves that rule out, so the mark holds without it:
\* a daemon that never restarted has such copies as well.
\*
\* Taken as one step, though the code takes several, and why that is safe:
\* - Apply stands for the leader's proposal, the log and every replica's apply, as they apply alike.
\*   A leader change then only matters to what a leader would keep outside the state.
\* - The answer is heard as the request applies, or never. One heard later is one lost, and a copy
\*   the daemon sends meanwhile.
\* - A copy is never used up, so it arrives in any order and any number of times.
EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    N,              \* requests, numbered 1 .. N
    Slots,
    MaxCrashes,     \* daemons that die with requests in hand
    MaxMoves,       \* sessions the mount leaves
    MaxLeads        \* leader changes

CONSTANTS
    KeepsMark,      \* the shard keeps how far it dropped a mount's records, and refuses what is below
    MarkInState,    \* in the replicated state, not in the leader's memory
    MarkOutlives,   \* the marks of a session stay when its records are removed
    ResendWindow    \* a successor names no oldest until the kernel has no resent request left

VARIABLES
    slot,           \* per request, the slot it changes
    life,           \* per request, "new", "sent" (the kernel sent it), "taken" (the daemon has it) or "done"
    first,          \* per request, the session it was first sent under, 0 before
    sess,           \* the mount's session
    resending,      \* the daemon has read no request yet that the kernel did not resend
    net,            \* the copies sent, mine if by the daemon that runs
    rec,            \* per session and slot, the records: request -> result
    mark,           \* per session and slot
    applied,        \* per request, how often its ops ran
    passed,         \* the requests below an oldest their slot applied: their records are gone
    told,           \* per request, what the kernel was answered
    refused,        \* a daemon that waited for a request was refused it
    ran,            \* a request ran after its record was dropped
    budget

vars == <<slot, life, first, sess, resending, net, rec, mark, applied, passed, told, refused, ran, budget>>

Reqs == 1 .. N
Sessions == 1 .. MaxMoves + 1
None == "none"
\* A final result: its ops ran, or a check failed that the caller hears as an errno.
Final == {"ok", "errno"}

SlotSymmetry == Permutations(Slots)

Init ==
    /\ slot \in [Reqs -> Slots]
    /\ life = [r \in Reqs |-> "new"] /\ first = [r \in Reqs |-> 0]
    /\ sess = 1 /\ resending = FALSE /\ net = {}
    /\ rec = [s \in Sessions, l \in Slots |-> [r \in Reqs |-> None]]
    /\ mark = [s \in Sessions, l \in Slots |-> 0]
    /\ applied = [r \in Reqs |-> 0] /\ passed = {} /\ told = [r \in Reqs |-> None]
    /\ refused = FALSE /\ ran = FALSE
    /\ budget = [c |-> MaxCrashes, m |-> MaxMoves, l |-> MaxLeads]

Taken == {r \in Reqs : life[r] = "taken"}
Oldest == IF resending /\ ResendWindow THEN 0
          ELSE CHOOSE r \in Taken : \A q \in Taken : r <= q

shard == <<rec, mark, applied, passed, refused, ran>>

\* The kernel sends its next request.
Call(r) ==
    /\ life[r] = "new" /\ \A q \in Reqs : q < r => life[q] # "new"
    /\ life' = [life EXCEPT ![r] = "sent"]
    /\ UNCHANGED <<slot, first, sess, resending, net, shard, told, budget>>

\* The daemon reads a request: those the kernel resent in any order, and only then the others,
\* which come in the order of their numbers.
Take(r) ==
    /\ life[r] = "sent"
    /\ \/ first[r] # 0 /\ UNCHANGED <<first, resending>>
       \/ /\ first[r] = 0
          /\ \A q \in Reqs : life[q] = "sent" => first[q] = 0 /\ r <= q
          /\ first' = [first EXCEPT ![r] = sess] /\ resending' = FALSE
    /\ life' = [life EXCEPT ![r] = "taken"]
    /\ UNCHANGED <<slot, sess, net, shard, told, budget>>

\* The daemon sends a request it has, once or again.
Send(r) ==
    /\ life[r] = "taken"
    /\ net' = net \cup {[r |-> r, s |-> first[r], old |-> Oldest, mine |-> TRUE]}
    /\ UNCHANGED <<slot, life, first, sess, resending, shard, told, budget>>

\* The daemon that sent m, if it runs and still waits, hears v.
Hears(m, v) ==
    /\ m.mine /\ life[m.r] = "taken"
    /\ life' = [life EXCEPT ![m.r] = "done"] /\ told' = [told EXCEPT ![m.r] = v]

Unheard == UNCHANGED <<life, told>>

MarkOf(m) == mark[m.s, slot[m.r]]

\* The slot's records below m's oldest go, and the mark says so.
Drops(m, kept) ==
    LET l == slot[m.r] IN
    /\ rec' = [rec EXCEPT ![m.s, l] = [q \in Reqs |-> IF q < m.old THEN None ELSE kept[q]]]
    /\ mark' = [mark EXCEPT ![m.s, l] = IF KeepsMark /\ m.old > @ THEN m.old ELSE @]
    /\ passed' = passed \cup {q \in Reqs : q < m.old /\ slot[q] = l /\ first[q] = m.s}

\* A copy arrives. A check that failed and is not final, as another writer won, stores no record and
\* leaves the request to its daemon, which reads again and sends it again, or answers an errno.
Apply(m) ==
    LET l == slot[m.r]
        kept == rec[m.s, l] IN
    /\ m \in net
    /\ UNCHANGED <<slot, first, sess, resending, net, budget>>
    /\ \/ /\ m.r < MarkOf(m)
          /\ refused' = (refused \/ (m.mine /\ life[m.r] = "taken"))
          /\ Unheard /\ UNCHANGED <<rec, mark, applied, passed, ran>>
       \/ /\ m.r >= MarkOf(m) /\ kept[m.r] # None
          /\ Unheard \/ Hears(m, kept[m.r])
          /\ UNCHANGED shard
       \/ /\ m.r >= MarkOf(m) /\ kept[m.r] = None
          /\ UNCHANGED refused
          /\ \/ \E v \in Final :
                    /\ applied' = [applied EXCEPT ![m.r] = IF v = "ok" THEN @ + 1 ELSE @]
                    /\ ran' = (ran \/ (v = "ok" /\ m.r \in passed))
                    /\ Drops(m, [kept EXCEPT ![m.r] = v])
                    /\ Unheard \/ Hears(m, v)
             \/ /\ Drops(m, kept) /\ UNCHANGED <<applied, ran>>
                /\ Unheard \/ Hears(m, "lost")

\* The daemon dies. The kernel sends its successor every request in hand again.
Crash ==
    /\ budget.c > 0 /\ budget' = [budget EXCEPT !.c = @ - 1]
    /\ net' = {[m EXCEPT !.mine = FALSE] : m \in net}
    /\ resending' = (Taken # {} \/ \E r \in Reqs : life[r] = "sent" /\ first[r] # 0)
    /\ life' = [r \in Reqs |-> IF life[r] = "taken" THEN "sent" ELSE life[r]]
    /\ UNCHANGED <<slot, first, sess, shard, told>>

\* The mount's session is fenced and it goes on under a new one. Requests sent before keep the old
\* one in their keys.
Move ==
    /\ budget.m > 0 /\ budget' = [budget EXCEPT !.m = @ - 1]
    /\ sess' = sess + 1
    /\ UNCHANGED <<slot, life, first, resending, net, shard, told>>

\* The records of a session the mount left, none of whose requests is in hand, are removed.
Remove(s) ==
    /\ s < sess /\ \A r \in Reqs : first[r] = s => life[r] = "done"
    /\ \E l \in Slots, r \in Reqs : rec[s, l][r] # None
    /\ rec' = [k \in DOMAIN rec |-> IF k[1] = s THEN [r \in Reqs |-> None] ELSE rec[k]]
    /\ mark' = [k \in DOMAIN mark |-> IF k[1] = s THEN IF MarkOutlives THEN N + 1 ELSE 0 ELSE mark[k]]
    /\ passed' = passed \cup {r \in Reqs : first[r] = s}
    /\ UNCHANGED <<slot, life, first, sess, resending, net, applied, told, refused, ran, budget>>

LeadChange ==
    /\ budget.l > 0 /\ budget' = [budget EXCEPT !.l = @ - 1]
    /\ mark' = IF MarkInState THEN mark ELSE [k \in DOMAIN mark |-> 0]
    /\ UNCHANGED <<slot, life, first, sess, resending, net, rec, applied, passed, told, refused, ran>>

Next ==
    \/ \E r \in Reqs : Call(r) \/ Take(r) \/ Send(r)
    \/ \E m \in net : Apply(m)
    \/ \E s \in Sessions : Remove(s)
    \/ Crash \/ Move \/ LeadChange

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ slot \in [Reqs -> Slots]
    /\ life \in [Reqs -> {"new", "sent", "taken", "done"}]
    /\ first \in [Reqs -> 0 .. MaxMoves + 1]
    /\ \A m \in net : m.old <= m.r
    /\ mark \in [Sessions \X Slots -> 0 .. N + 1]
    /\ told \in [Reqs -> Final \cup {None, "lost"}]

\* A request runs at most once, ever.
AtMostOnce == \A r \in Reqs : applied[r] <= 1

\* A copy that comes after its record was dropped changes nothing, though its first copy ran no op.
LateChangesNothing == ~ran

\* What the kernel was told is what happened. A call whose last copy lost a race may be answered an
\* errno and a copy of it still run, until its slot's mark passes it: a call that failed so may yet
\* take effect, as one cut off by a fence may.
ToldTheTruth == \A r \in Reqs : (told[r] = "ok" => applied[r] = 1) /\ (told[r] = "errno" => applied[r] = 0)

\* The shard refuses only copies that nobody waits for.
NoWaiterRefused == ~refused

=============================================================================
