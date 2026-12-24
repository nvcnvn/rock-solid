-------------------------------- MODULE asks ---------------------------------
\* The wait of an inode's owner on the nodes it asked something of: to drain a file before a
\* truncate's purge (docs/design/freeing-space.md, Truncate), or, with Tier 2, to carry out a recall
\* (docs/design/cache-coherence.md). Both end only once each node answered or was fenced, both ask
\* again every ReclaimGap, and both evict a node silent for recall_timeout. This spec is about whom
\* that evicts: a node may be long over its answer because its flush waits for disks, in a placement
\* group with fewer than min_live members up, and that node is as healthy as the owner.
\*
\* So a node answers each ask that finds its flush in flight with a word, "still flushing". The word
\* is no answer: the wait goes on. It is no silence either: the owner's count for that node starts
\* again. The wait then lasts as long as the disks are out, and only a node that says nothing for
\* recall_timeout is evicted: a dead one, whose lease ends by itself too, and a wedged one, which
\* renews its session and will never answer. A wedged daemon may still take messages, and its
\* applications may go on writing the file past the request it lost, so a word is said only while a
\* disk has yet to answer something the node's own answer waits for: neither another write of the file
\* in flight counts, nor a wait for anything else, a lock or a wake-up among them.
\*
\* A node may also wait for the control plane, which then lets it serve nothing, asks included: its
\* lease lapsed while the control plane had no leader, or its daemon restarted and not every storage
\* node refuses the dead one's writes yet. It says nothing of that, as the control plane knows, and
\* carries out the evictions: it drops an ask to evict a node it bars, or barred until less than Full
\* ticks ago (session_lease), and the owner asks again Silence ticks later. That must not let a daemon
\* stay that crashes and restarts for ever, and holds the file up for everyone, whether the storage
\* nodes hold each incarnation before the next, or never, as they acknowledge only the newest. So the
\* control plane counts the restarts, and past MaxTries of them in a row it takes the ask. They are in
\* a row until one comes Silence ticks after the last bar stopped excusing the node: an owner that
\* still waited asked in that time. The code counts a lapse as no restart, as no node can bring one
\* about.
\* The grace period of a new owner evicts through the same control plane.
\*
\* The owner may also keep itself from hearing a node. A node's words and answers share a connection
\* with its chunk writes to the owner's loop, and a loop with no buffer for a write holds the
\* connection back: it reads nothing more of it until writes that wait for a stopped disk are done, or
\* closes it, and the node sends its write first again. The node reads every ask and answers it. So
\* the owner counts no tick in which it holds the node's connection. Such ticks are left out rather
\* than starting the count again, so a wedged node whose applications' writes are held now and then
\* is still evicted. No configuration has both bars and holds: a count that began before a bar and is
\* stretched by a hold can end more than Full ticks after the bar, and with a message lost too it
\* evicts a node that runs, as it does when the held ticks are counted.
\*
\* What a node does with the file, and what an answer carries, are models/recall's and
\* models/purge's; there an eviction may come at any time, so they hold whomever this evicts. One
\* ask is modelled, in one owner's term: a word names its term as an answer does (recall's
\* AckNamesTerm), and a new owner asks everyone anew.
\*
\* Time is a count of ReclaimGaps. The rules are BOOLEAN constants: ci.cfg sets every one TRUE, each
\* negative configuration turns one off.
\*
\* Taken as one step, though the code takes several, and why that is safe:
\* - Tick counts a wait on one clock. The owner counts on the slower of two and only under its
\*   lease, which only makes an eviction later.
\* - Land: the last of a file's writes lands and the node answers. A node whose answer is lost
\*   answers the next ask.

EXTENDS Integers, FiniteSets, TLC

CONSTANTS
    Nodes,          \* the nodes asked
    Silence,        \* recall_timeout: ticks without a word before the owner evicts
    Lease,          \* ticks a session outlives its last renewal
    MaxStall,       \* ticks a healthy node may leave an ask unread
    MaxLost,        \* words and answers lost
    MaxOuts,        \* times the disks go out
    MaxFaults,      \* nodes that die, wedge or loop
    Full,           \* ticks a node may serve after a bar before the control plane evicts it
    MaxBar,         \* the most ticks the control plane bars a node
    MaxBars,        \* restarts and lapses of nodes that do not loop
    MaxTries,       \* restarts in a row whose bars count
    MaxHolds,       \* times the owner holds a node's connection back
    Lag             \* the most ticks the storage nodes take to hold a looping daemon's incarnation

CONSTANTS
    SaysFlushing,   \* a node says a word to an ask that finds its flush in flight
    WordNoAnswer,   \* the owner does not count a word as an answer
    WordCountsOwn,  \* a word restarts the count of its node alone
    WordForWaited,  \* a word is said for a flush the node's answer waits for, not for any write
    BarredStay,     \* the control plane drops an ask to evict a node it barred until lately
    FewTries,       \* but not past MaxTries restarts in a row
    HeldUncounted   \* the owner counts no tick in which it holds the node's connection back

\* A node that runs may be silent this long: it leaves its first ask unread for MaxStall ticks, and
\* that one starts its flush and gets no word; each later ask comes a tick after the last was read
\* and is left as long, and the words to MaxLost of them are lost, or with a connection held back
\* that closes.
\* After a bar it starts its answer over, a tick after the bar's end at most.
Stalls == MaxStall + (MaxStall + 1) * (MaxLost + MaxHolds + 1)
ASSUME SilenceOutlastsStalls == Silence > Stalls
ASSUME TriesAllowRestarts == MaxBars <= MaxTries
ASSUME FullOutlastsStalls == MaxBars > 0 => Full > Stalls + 1

VARIABLES
    wait,       \* the nodes the owner waits on
    quiet,      \* per node, the owner's count of ticks since it last heard of it or evicted it
    mute,       \* per node, the ticks since the owner last heard of it, a bar, the Full after it and a hold left out
    asked,      \* per node, an ask it has not read
    stall,      \* per node, for how many ticks
    st,         \* per node, "idle", "flush" or "done"
    life,       \* per node, "up", "wedged", "loops" (its daemon restarts for ever) or "dead"
    app,        \* per wedged node, an application's write of the file is in flight
    msgs,       \* words and answers in flight
    held,       \* per node, the owner holds its connection back
    out,        \* the disks take no write
    lease,      \* per node, ticks since its session was last renewed
    evicted, fenced,
    bar,        \* per node, 0 or one more than the ticks the control plane has barred it for
    age,        \* per looping node the control plane bars, the ticks since it last restarted
    served,     \* per node, the ticks since its last bar, up to Rested
    tries,      \* per node, its restarts in a row, up to one more than MaxTries
    budget      \* losses, outages, faults, bars and holds left

ctl == <<bar, age, served, tries>>
vars == <<wait, quiet, mute, asked, stall, st, life, app, msgs, held, out, lease, evicted, fenced, ctl, budget>>

Zero == [n \in Nodes |-> 0]
Rested == Full + Silence

Init ==
    /\ wait = Nodes /\ quiet = Zero /\ mute = Zero
    /\ asked = [n \in Nodes |-> TRUE] /\ stall = Zero
    /\ st = [n \in Nodes |-> "idle"] /\ life = [n \in Nodes |-> "up"]
    /\ app = [n \in Nodes |-> FALSE]
    /\ msgs = {} /\ held = [n \in Nodes |-> FALSE] /\ out = FALSE /\ lease = Zero
    /\ evicted = [n \in Nodes |-> FALSE] /\ fenced = [n \in Nodes |-> FALSE]
    /\ bar = Zero /\ age = Zero /\ served = [n \in Nodes |-> Rested] /\ tries = Zero
    /\ budget = [l |-> MaxLost, o |-> MaxOuts, f |-> MaxFaults, b |-> MaxBars, h |-> MaxHolds]

Say(n, what) == msgs' = msgs \cup {[n |-> n, what |-> what]}

\* A node reads an ask: the first starts its flush, or finds nothing to flush and is answered; a
\* later one finds the flush in flight and gets a word, or done and gets the answer again.
Read(n) ==
    /\ asked[n] /\ life[n] = "up" /\ bar[n] = 0
    /\ asked' = [asked EXCEPT ![n] = FALSE] /\ stall' = [stall EXCEPT ![n] = 0]
    /\ \/ st[n] = "idle" /\ st' = [st EXCEPT ![n] = "flush"] /\ UNCHANGED msgs
       \/ st[n] = "idle" /\ st' = [st EXCEPT ![n] = "done"] /\ Say(n, "answer")
       \/ st[n] = "flush" /\ UNCHANGED st /\ IF SaysFlushing THEN Say(n, "word") ELSE UNCHANGED msgs
       \/ st[n] = "done" /\ UNCHANGED st /\ Say(n, "answer")
    /\ UNCHANGED <<held, wait, quiet, mute, life, app, out, lease, evicted, fenced, ctl, budget>>

\* A node the control plane bars takes an ask and says nothing.
ReadBarred(n) ==
    /\ asked[n] /\ life[n] # "dead" /\ bar[n] > 0
    /\ asked' = [asked EXCEPT ![n] = FALSE] /\ stall' = [stall EXCEPT ![n] = 0]
    /\ UNCHANGED <<held, wait, quiet, mute, st, life, app, msgs, out, lease, evicted, fenced, ctl, budget>>

\* A wedged node reads an ask: its answer waits for a request that is lost, not for a disk.
ReadWedged(n) ==
    /\ asked[n] /\ life[n] = "wedged" /\ bar[n] = 0
    /\ asked' = [asked EXCEPT ![n] = FALSE]
    /\ IF app[n] /\ ~WordForWaited THEN Say(n, "word") ELSE UNCHANGED msgs
    /\ UNCHANGED <<held, wait, quiet, mute, stall, st, life, app, out, lease, evicted, fenced, ctl, budget>>

\* An application of a wedged node writes the file, past the lost request, or its write lands.
AppWrite(n) ==
    /\ life[n] = "wedged" /\ ~fenced[n] /\ (app[n] => ~out)
    /\ app' = [app EXCEPT ![n] = ~@]
    /\ UNCHANGED <<held, wait, quiet, mute, asked, stall, st, life, msgs, out, lease, evicted, fenced, ctl, budget>>

Land(n) ==
    /\ st[n] = "flush" /\ life[n] = "up" /\ bar[n] = 0 /\ ~out /\ ~fenced[n]
    /\ st' = [st EXCEPT ![n] = "done"] /\ Say(n, "answer")
    /\ UNCHANGED <<held, wait, quiet, mute, asked, stall, life, app, out, lease, evicted, fenced, ctl, budget>>

Heard(m) ==
    /\ m \in msgs /\ ~held[m.n] /\ msgs' = msgs \ {m}
    /\ mute' = [mute EXCEPT ![m.n] = 0]
    /\ quiet' = IF m.what = "word" /\ ~WordCountsOwn THEN Zero ELSE [quiet EXCEPT ![m.n] = 0]
    /\ wait' = IF m.what = "answer" \/ ~WordNoAnswer THEN wait \ {m.n} ELSE wait
    /\ UNCHANGED <<held, asked, stall, st, life, app, out, lease, evicted, fenced, ctl, budget>>

Lose(m) ==
    /\ m \in msgs /\ msgs' = msgs \ {m} /\ budget.l > 0
    /\ budget' = [budget EXCEPT !.l = @ - 1]
    /\ UNCHANGED <<held, wait, quiet, mute, asked, stall, st, life, app, out, lease, evicted, fenced, ctl>>

\* The owner's loop has no buffer for a write of n, and reads no more of its connection.
Hold(n) ==
    /\ ~held[n] /\ life[n] # "dead" /\ budget.h > 0
    /\ held' = [held EXCEPT ![n] = TRUE] /\ budget' = [budget EXCEPT !.h = @ - 1]
    /\ UNCHANGED <<wait, quiet, mute, asked, stall, st, life, app, msgs, out, lease, evicted, fenced, ctl>>

\* A buffer comes free, or the connection closes and loses what the node had sent on it.
Unhold(n) ==
    /\ held[n] /\ held' = [held EXCEPT ![n] = FALSE]
    /\ \/ UNCHANGED msgs
       \/ msgs' = {m \in msgs : m.n # n}
    /\ UNCHANGED <<wait, quiet, mute, asked, stall, st, life, app, out, lease, evicted, fenced, ctl, budget>>

Out ==
    /\ IF out THEN UNCHANGED budget ELSE budget.o > 0 /\ budget' = [budget EXCEPT !.o = @ - 1]
    /\ out' = ~out
    /\ UNCHANGED <<held, wait, quiet, mute, asked, stall, st, life, app, msgs, lease, evicted, fenced, ctl>>

\* Whether the node's restarts are few enough in a row for a bar to keep it from being evicted.
Excused(n) == FewTries => tries[n] <= MaxTries

Restart(n) ==
    /\ ~fenced[n] /\ ~evicted[n] /\ life[n] # "dead"
    /\ IF life[n] = "loops" THEN UNCHANGED budget ELSE budget.b > 0 /\ budget' = [budget EXCEPT !.b = @ - 1]
    /\ tries' = [tries EXCEPT ![n] = IF @ > MaxTries THEN @ ELSE @ + 1]
    /\ \/ UNCHANGED st
       \/ st[n] = "flush" /\ st' = [st EXCEPT ![n] = "idle"]
    /\ mute' = IF Excused(n)' THEN [mute EXCEPT ![n] = 0] ELSE mute
    /\ UNCHANGED <<held, wait, quiet, asked, stall, life, app, msgs, out, lease, evicted, fenced, served>>

\* The control plane bars a node: its lease lapsed with no leader, or its daemon restarted, which
\* forgets what the dead one had begun. A looping daemon restarts whenever it likes.
Bar(n) ==
    /\ bar[n] = 0 /\ Restart(n)
    /\ bar' = [bar EXCEPT ![n] = 1]
    /\ UNCHANGED age

\* A daemon restarts while the control plane still bars it, which goes on.
Again(n) ==
    /\ bar[n] > 0 /\ (life[n] = "loops" => age[n] > 0) /\ Restart(n)
    /\ age' = [age EXCEPT ![n] = 0]
    /\ UNCHANGED bar

\* The bar ends: the lease runs again, or every storage node holds the newest incarnation.
Unbar(n) ==
    /\ bar[n] > 0
    /\ bar' = [bar EXCEPT ![n] = 0] /\ age' = [age EXCEPT ![n] = 0]
    /\ served' = [served EXCEPT ![n] = 0]
    /\ UNCHANGED <<held, wait, quiet, mute, asked, stall, st, life, app, msgs, out, lease, evicted, fenced, tries, budget>>

\* A node dies, or loses the request its answer waits for and goes on renewing its session, or its
\* daemon starts to crash and restart for ever.
Fail(n) ==
    /\ life[n] = "up" /\ st[n] # "done" /\ budget.f > 0
    /\ budget' = [budget EXCEPT !.f = @ - 1]
    /\ \E l \in {"wedged", "dead"} \cup (IF MaxBars > 0 THEN {"loops"} ELSE {}) : life' = [life EXCEPT ![n] = l]
    /\ UNCHANGED <<held, wait, quiet, mute, asked, stall, st, app, msgs, out, lease, evicted, fenced, ctl>>

Evictable(n) == ~Excused(n) \/ (served[n] >= Full /\ bar[n] = 0)

\* The owner asks the control plane to evict a node silent for recall_timeout, which stops its
\* renewals, or drops the ask.
Evict(n) ==
    /\ n \in wait /\ quiet[n] >= Silence /\ ~evicted[n]
    /\ evicted' = [evicted EXCEPT ![n] = ~BarredStay \/ Evictable(n)]
    /\ quiet' = [quiet EXCEPT ![n] = 0]
    /\ UNCHANGED <<held, wait, mute, asked, stall, st, life, app, msgs, out, lease, fenced, ctl, budget>>

Fence(n) ==
    /\ lease[n] >= Lease /\ ~fenced[n]
    /\ fenced' = [fenced EXCEPT ![n] = TRUE] /\ wait' = wait \ {n}
    /\ UNCHANGED <<held, quiet, mute, asked, stall, st, life, app, msgs, out, lease, evicted, ctl, budget>>

\* A tick: the owner counts and asks again. Messages arrive or are lost, but for those on a connection
\* held back, healthy nodes read their asks, and evictions and fences happen, in less time than would
\* let another pass.
Tick ==
    /\ wait # {} /\ \A m \in msgs : held[m.n]
    /\ \A n \in Nodes : /\ life[n] = "up" /\ asked[n] => stall[n] < MaxStall
                        /\ ~ENABLED Evict(n) /\ ~ENABLED Fence(n)
                        /\ IF life[n] = "loops" THEN bar[n] > 0 => age[n] < Lag ELSE bar[n] <= MaxBar
    /\ quiet' = [n \in Nodes |-> IF n \in wait /\ ~evicted[n] /\ ~(held[n] /\ HeldUncounted) THEN quiet[n] + 1 ELSE quiet[n]]
    /\ mute' = [n \in Nodes |-> IF n \in wait /\ Evictable(n) THEN IF held[n] \/ mute[n] > Silence THEN mute[n] ELSE mute[n] + 1 ELSE 0]
    /\ asked' = [n \in Nodes |-> n \in wait]
    /\ stall' = [n \in Nodes |-> IF asked[n] /\ life[n] = "up" /\ n \in wait THEN stall[n] + 1 ELSE 0]
    /\ lease' = [n \in Nodes |-> IF ~fenced[n] /\ (evicted[n] \/ life[n] = "dead") THEN lease[n] + 1 ELSE lease[n]]
    /\ bar' = [n \in Nodes |-> IF bar[n] = 0 \/ life[n] = "loops" THEN bar[n] ELSE bar[n] + 1]
    /\ age' = [n \in Nodes |-> IF life[n] = "loops" /\ bar[n] > 0 THEN age[n] + 1 ELSE 0]
    /\ served' = [n \in Nodes |-> IF served[n] < Rested THEN served[n] + 1 ELSE Rested]
    /\ tries' = [n \in Nodes |-> IF bar[n] = 0 /\ served'[n] = Rested THEN 0 ELSE tries[n]]
    /\ UNCHANGED <<held, wait, st, life, app, msgs, out, evicted, fenced, budget>>

Next ==
    \/ \E n \in Nodes : Read(n) \/ ReadBarred(n) \/ Bar(n) \/ Again(n) \/ Unbar(n) \/ ReadWedged(n) \/ AppWrite(n) \/ Land(n) \/ Fail(n) \/ Evict(n) \/ Fence(n) \/ Hold(n) \/ Unhold(n)
    \/ \E m \in msgs : Heard(m) \/ Lose(m)
    \/ Out \/ Tick

Spec == Init /\ [][Next]_vars

\* The storage nodes may take Lag ticks, and a looping daemon may restart before that every time.
Held(n) == life[n] = "loops" => age[n] >= Lag

FairSpec ==
    /\ Spec /\ WF_vars(Tick) /\ WF_vars(\E m \in msgs : Heard(m))
    /\ \A n \in Nodes : /\ WF_vars(Read(n)) /\ WF_vars(ReadBarred(n)) /\ WF_vars(Held(n) /\ Unbar(n)) /\ WF_vars(ReadWedged(n)) /\ SF_vars(Land(n))
                        /\ WF_vars(Evict(n)) /\ WF_vars(Fence(n)) /\ WF_vars(Unhold(n))

-----------------------------------------------------------------------------
\* Properties.

TypeOK ==
    /\ wait \subseteq Nodes /\ out \in BOOLEAN
    /\ quiet \in [Nodes -> 0 .. Silence] /\ mute \in [Nodes -> 0 .. Silence + 1]
    /\ app \in [Nodes -> BOOLEAN] /\ held \in [Nodes -> BOOLEAN]
    /\ stall \in [Nodes -> 0 .. MaxStall] /\ lease \in [Nodes -> 0 .. Lease]
    /\ st \in [Nodes -> {"idle", "flush", "done"}] /\ life \in [Nodes -> {"up", "wedged", "loops", "dead"}]
    /\ bar \in [Nodes -> 0 .. MaxBar + 1] /\ age \in [Nodes -> 0 .. Lag]
    /\ served \in [Nodes -> 0 .. Rested] /\ tries \in [Nodes -> 0 .. MaxTries + 1]
    /\ msgs \subseteq [n : Nodes, what : {"word", "answer"}]

\* The wait ends for a node only once its writes landed or its session, and so its writes, is dead.
AnsweredOrFenced == \A n \in Nodes \ wait : st[n] = "done" \/ fenced[n]

\* A node that runs is never evicted, however long its disks are out, the control plane bars it or the
\* owner holds its connection back.
NoHealthyEviction == \A n \in Nodes : evicted[n] => life[n] # "up"

\* A node the owner has not heard of for recall_timeout, with nothing in all that time that bars it or
\* did until lately, and holds left out, is evicted, whatever the others say.
SilentEvicted == \A n \in wait : mute[n] > Silence => evicted[n]

\* Once the disks stay back, every wait ends.
AskEnds == <>[]~out => <>(wait = {})

=============================================================================
