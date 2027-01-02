---------------------------- MODULE trace_keepbuf ----------------------------
\* Trace validation of the kept buffers: TLC checks that the runs internal/fsclient's TestConformScriptedKept writes into module
\* trace_data are behaviors of keepbuf.tla. A "start" line begins a run, which ends any before it. A "see" line is what the world
\* shows of the file after one more step: the kept buffer, entry and state, the store, the lock, the open, the drain, the answers.
\* A step that changes nothing of that has no line, and TLC places it. No protocol rule lives here: see "From spec to code" in
\* docs/design/protocol-models.md.
\*
\* What a line leaves out, or names its own way (Fits): an entry of a generation the state does not name, which no successor takes; bytes no entry names,
\* so that an append's may be copied before the state lists it; and a listed append that was answered.
\*
\* A run whose line no state could take ends with the last "line" printed; TraceIncomplete is an invariant whose violation is the
\* pass.

EXTENDS keepbuf, TLC, trace_data

VARIABLES line,
    gens,       \* the generation of the spec that each of the run's is, in the order its states named them
    appends,    \* the run's writes that are O_APPEND
    took        \* the spec action of the last step, for the run's coverage

Named == IF Usable THEN ent.R ELSE {}
Shown(r) == IF r \in Named THEN dat[r] ELSE Junk
See == [k |-> "see", dat |-> <<Shown(0), Shown(1)>>, R |-> Named, end |-> IF Usable THEN ent.end ELSE 0, s |-> st.s, g |-> 0,
        listed |-> IF pend.a /\ st.ap = pend.id THEN {pend.id} ELSE {}, lost |-> FALSE,
        store |-> <<store[0].id, store[1].id>>, size |-> size, acked |-> {w.id : w \in acked}, lock |-> lk = "me",
        open |-> opened, drain |-> drain, up |-> up, fenced |-> fenced > 0]

\* The step leaves what line l shows. A state may tell of a loss nobody was answered for, but tells of none without a reason.
Fits(l) ==
    LET x == Trace[l] IN
    /\ See' = [x EXCEPT !.g = 0, !.lost = FALSE]
    /\ told' # {} => x.lost
    /\ x.lost => hist'.why
    /\ IF x.g \in DOMAIN gens \/ x.g = 0 THEN st'.g = (IF x.g = 0 THEN 0 ELSE gens[x.g]) /\ UNCHANGED gens
       ELSE st'.g \notin {gens[i] : i \in DOMAIN gens} \cup {0} /\ gens' = Append(gens, st'.g)

\* Init, as a step.
Restart ==
    /\ store' = [r \in Regions |-> [id |-> 0, c |-> 0]] /\ size' \in Sizes /\ ct' = 0 /\ tc' = 0
    /\ cut' = FALSE /\ linked' = TRUE /\ freed' = FALSE
    /\ lk' = (IF Locked THEN "me" ELSE "no") /\ opened' = TRUE /\ drain' = FALSE
    /\ fenced' = 0 /\ sinc' = 1 /\ net' = {} /\ ack' = "no" /\ fack' = {} /\ thru' = NoThru
    /\ dat' = [r \in Regions |-> Junk] /\ ent' = NoEnt /\ st' = [s |-> 1, g |-> 1, ap |-> 0]
    /\ up' = TRUE /\ old' = FALSE /\ inc' = 1 /\ settled' = TRUE
    /\ v' = [NoV EXCEPT !.ks = size'] /\ q' = <<>> /\ wait' = "no" /\ lazy' = FALSE
    /\ pend' = NoPend /\ begun' = FALSE /\ acked' = {} /\ told' = {}
    /\ gmax' = 1
    /\ hist' = [older |-> FALSE, back |-> FALSE, junk |-> FALSE, freed |-> FALSE, regrown |-> FALSE,
               why |-> FALSE, twice |-> FALSE, shrunk |-> FALSE]
    /\ budget' = [n |-> 0, w |-> MaxWrites, o |-> MaxOther, k |-> MaxCrashes, f |-> MaxFences,
                 t |-> MaxTruncs, u |-> MaxUnlinks, r |-> MaxRefusals, d |-> MaxOld,
                 a |-> MaxAppends, g |-> MaxGiveUps, q |-> MaxAsks, m |-> MaxChmods, e |-> MaxExtends]

\* A flush's answer that leaves the end of the writes in the entry, where the spec's clears it:
\* - A successor's, before it has read the file's size, though the store has the end already. Touch clears it. A commit that landed with
\*   its answer lost leaves the same state (CoveredClears), which keepbuf.tla's runs cover.
\* - A refused one. The code keeps the claim on the size, for a commit that shows zeros, as keepbuf.tla's header says; the loss is told.
KeepsEnd(F) == <<[o |-> "ent", e |-> [NoEnt EXCEPT !.on = TRUE, !.g = st.g, !.R = Landed(F).R, !.end = v.end, !.c = v.c]], [o |-> "reuse", R |-> Flown(F)]>>
AckFlushEnd ==
    /\ up /\ q = <<>>
    /\ \E f \in fack :
       /\ \/ f.a = "ok" /\ inc > 1 /\ v.end <= v.ks /\ q' = KeepsEnd(f.R) /\ UNCHANGED hist
          \/ f.a = "refused" /\ q' = <<Losing(Landed(f.R))>> \o KeepsEnd(f.R) /\ hist' = [hist EXCEPT !.why = TRUE]
       /\ fack' = fack \ {f} /\ v' = Landed(f.R) /\ wait' = Waits(Landed(f.R))
    /\ UNCHANGED <<file, owner, fenced, sinc, net, ack, thru, kept, up, old, inc, settled, lazy, app, gmax, budget>>

Acts ==
    \/ Step /\ took' = "Step"
    \/ TakeBuffered /\ took' = "TakeBuffered"
    \/ TakeThrough /\ took' = "TakeThrough"
    \/ Flush /\ took' = "Flush"
    \/ Commit /\ took' = "Commit"
    \/ Touch /\ took' = "Touch"
    \/ AckFlush /\ took' = "AckFlush"
    \/ AckFlushEnd /\ took' = "AckFlushEnd"
    \/ ClearLate /\ took' = "ClearLate"
    \/ FlushRefused /\ took' = "FlushRefused"
    \/ CommitRefused /\ took' = "CommitRefused"
    \/ ThroughRefused /\ took' = "ThroughRefused"
    \/ AckThrough /\ took' = "AckThrough"
    \/ AppendAgain /\ took' = "AppendAgain"
    \/ AckCommit /\ took' = "AckCommit"
    \/ Unlock /\ took' = "Unlock"
    \/ Close /\ took' = "Close"
    \/ DrainAnswer /\ took' = "DrainAnswer"
    \/ Reopen /\ took' = "Reopen"
    \/ \E r \in Regions : OtherWrite(r) /\ took' = "OtherWrite"
    \/ \E r \in Regions : AppWrite(r, budget.n + 1 \in appends) /\ took' = "AppWrite"
    \/ \E m \in net : \/ LandData(m) /\ took' = "LandData"
                      \/ LandSize(m) /\ took' = "LandSize"
                      \/ Refuse(m) /\ took' = "Refuse"
                      \/ Gone(m) /\ took' = "Gone"
    \/ Truncate /\ took' = "Truncate"
    \/ Punch /\ took' = "Punch"
    \/ AskAgain /\ took' = "AskAgain"
    \/ Chmod /\ took' = "Chmod"
    \/ OtherExtend /\ took' = "OtherExtend"
    \/ Unlink /\ took' = "Unlink"
    \/ Purge /\ took' = "Purge"
    \/ Crash /\ took' = "Crash"
    \/ Settle /\ took' = "Settle"
    \/ Fence /\ took' = "Fence"
    \/ Leave /\ took' = "Leave"
    \/ \E o, g \in BOOLEAN : Adopt(o, g) /\ took' = "Adopt"

TraceInit == Init /\ line = 1 /\ gens = <<>> /\ appends = {} /\ took = "" /\ TLCSet(1, 0)
TraceNext ==
    /\ line <= Len(Trace)
    /\ \/ /\ Trace[line].k = "start" /\ Restart
          /\ appends' = Trace[line].appends /\ took' = "stutter"
          /\ line' = line + 2 /\ gens' = <<1>>
       \/ /\ line > 1 /\ Acts /\ UNCHANGED appends
          /\ \/ Fits(line - 1) /\ UNCHANGED line
             \/ Fits(line) /\ line' = line + 1
TraceSpec == TraceInit /\ [][TraceNext]_<<vars, line, gens, appends, took>>

\* A state's name leaves out what allows or forbids no line.
TraceView == <<file, owner, fenced, sinc, net, acks, thru, kept, daemon, app, gmax, hist.why, budget, gens, line>>

Progress == IF line > TLCGet(1) THEN TLCSet(1, line) /\ PrintT(<<"line", line>>) ELSE TRUE
TraceIncomplete == line <= Len(Trace)
=============================================================================
