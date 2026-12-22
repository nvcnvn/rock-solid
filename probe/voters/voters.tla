-------------------------------- MODULE voters --------------------------------
\* Voter replacement (docs/design/metastore-raft.md, "Replica placement and replacement"): one Raft group's
\* log, terms and elections, its configurations as etcd-raft applies them, the replacement
\* that joins as a learner, catches up and is swapped in for a dropped voter by one joint
\* change that the leader then leaves, a leader the plan drops handing its leadership on, as
\* does a leader whose node an operator put in maintenance, before the node stops,
\* fortified leader leases, the removal notice that tells a replica which missed its
\* removal, and the plan's completion, on which a removed replica deletes its state.
\*
\* What the Control-plane group keeps is taken as given: the plan (Plan) is committed
\* before any replica sees it, and a replica ID is never handed out twice, so the
\* replacement is a replica no configuration has named before. A second plan (Plan2), when
\* given, replaces the first as soon as the first's leave commits, while the voter it dropped
\* still lives: the next swap does not wait for the earlier plan to complete.
\*
\* Messages are not modelled: an election, an append and a membership question each act
\* in one step on the state of the replicas they involve, as etcd-raft's own TLA+ spec
\* checks the message-level protocol beneath; the leader commits on an append's answer, a
\* step of its own, so a crash can come between. An election that fails changes nothing,
\* which is what pre-vote gives: a candidate that could not win raises no term. A
\* configuration takes effect on a replica when it applies the entry, as in etcd-raft;
\* entries hold the configuration they result in, which equals etcd-raft's delta while
\* the leader proposes one change at a time.
\*
\* A crash keeps the replica's term and the entries its durable rounds hold (synced): a leader sends
\* an entry before its own round holds it, as only MsgApp and PreVote leave before the round is
\* durable, and counts its own copy toward a commit only once it does, so a crash can take from it
\* an entry a follower holds; a follower answers an append only once durable, so the step that
\* takes it makes it durable. It restarts from its base, the index of its last
\* compaction, at or below what its state machine applied: its applied index and
\* configuration are the base's, and its commit index is the one its hard state was last
\* written with, or the base's if higher. etcd-raft hands out a hard state only when it
\* changed, and a Ready that only moves the commit index is no durable round, so its commit
\* index reaches the disk only with a later round: one that appends, which writes the newest
\* hard state (NewestHardState), or one that commits a configuration change
\* (DurableConfCommit). Each is a rule of its own: with DurableConfCommit the checks hold
\* without NewestHardState, but a replica that took the leave restarts back across it without
\* DurableConfCommit, and a replica that knew the joint entry committed back across both
\* changes with neither. A reset restarts a running replica in place, as when the store fails
\* its round for room: it loses what a crash loses, but its node runs on, so its grants hold and
\* it keeps its support (ResetKeepsSupport). The code's restart takes the term back to the durable
\* one; here every step that raises a term writes it, so the term stays. A term not yet durable
\* holds no vote and no durable entry, so falling back from it is a replica that never heard it,
\* and the support kept still bars any vote for another leader. The log is never compacted, since no
\* step reads an entry at or below the base except as the base's configuration and last
\* term, both kept.
\*
\* A replica halts at a committed entry its state machine cannot decode. Raft goes on
\* applying configuration changes, but the replica acts as a down one: it takes no append,
\* votes and campaigns in no election and fortifies no leader. While it leads it still takes
\* its followers' answers, commits, counts the support it had, and its node renews the
\* grants, so its followers neither campaign nor learn from its node that it is gone. It
\* hands its leadership on, and when that election fails, the target's term rises, since a
\* transfer's campaign skips pre-vote; the leader hears the later term in the target's answer
\* and steps down. It never campaigns again, and its node, renewing its followers' grants
\* still, tells a follower that asks about it that it is gone. Its base stays below the
\* entry, so after a restart it halts again on reaching it. A replica that dies is down for
\* good from then on.
\*
\* A replica with no log, at its first start or once its log is lost (its disk wiped, its file
\* gone), makes one and starts at term 0, as the code's -format does on finding none; under a
\* lost log it may have voted or taken entries, so it could vote twice in a term. A replica
\* records a peer durably before acting on that peer's first message of any kind; here only
\* elections and appends record, on both sides, as no other message leaves state that a lost log
\* forgets. With LostLogFenced a replica with no log first asks every peer not deleted, down ones
\* included, and starts only if no peer holding a log recorded it, and no peer holding a log
\* recorded any peer that answers with no log: a peer whose log was lost forgot whom it recorded,
\* so its answer stands only if it never acted. Otherwise the replica waits, and one a peer
\* holding a log recorded stays down for good under its ID. Its peers keep their records of it,
\* and a replica that never runs is never deleted, so it would hold back every later start of a
\* replica with no log, a replacement's of a new ID too; with FenceCommitted a leader that
\* recorded it commits a fence of it (Fence), and a peer that applied the fence names it to no
\* other replica's ask, while the fenced replica, finding itself fenced, refuses itself. A
\* committed removal alone does not do (OnlyFenceClears): a removed replica still leads under
\* the joint configuration, and a vote of a replica its removal added can be recorded by it
\* alone. Each answer fences the asker's lost log: the peer drops any
\* message of it still in flight. Messages are not modelled but one: a vote the lost log sent
\* before the loss may reach its candidate after, and count, until that candidate answered the
\* ask (Late). Only votes come late: a late append answer has the same shape, as its leader
\* records the lost log before it counts the answer and is fenced once it answers the ask. The
\* code takes the answers one at a time, in rounds (Ask = "rounds"); Ask = "once" takes them all
\* in the step that starts, which costs far fewer states. It is safe while fewer than a quorum of
\* the group's logs are lost: a replica acted only in a term whose leader recorded it and was
\* recorded by a quorum, of which a peer still holds its log.
\*
\* A replica learns its removal by applying it or from a notice. It never applies it to its
\* configuration, but stays a voter of the joint one, campaigning, voting, leading, taking
\* appends and fortifying, and serves no lease read; while it leads it hands its leadership
\* to a planned voter. A voter that holds the leave but applied only the joint
\* configuration can still win an election and needs the outgoing half's quorum to commit,
\* and the dropped voter can hold that half's newest entry. Each voter of the current plan
\* reports once it applied its leave, and the plan is complete once all have; only then does
\* the node of a replica that learned its removal delete it, whichever plan dropped it. The authority that
\* collects the reports is whichever leader runs the control plane, the group's own for the
\* Control-plane group, and a leader that applied only the joint configuration never
\* commits an entry of its term, so never runs it.
\*
\* Fortification is held as two sides of one grant: a follower's support (it campaigns in
\* no election and votes in none but its leader's own or a transfer target's) and the
\* leader's count of it (its lease). A grant lapse ends the leader's count first by the
\* lease-time rule, then the follower's support, taken here as one Lapse step; a crash
\* lapses every grant to and from the node at once, its restart wait counted in. Each rule
\* the design states is a BOOLEAN constant: the ci and deep configurations set every one
\* TRUE, and each negative configuration turns one off.

EXTENDS Integers, Sequences, FiniteSets, TLC
D_(i, p_, q_) == IF TLCGet(5000 + i) = 1 THEN TRUE ELSE IF p_ = q_ THEN TRUE ELSE TLCSet(5000 + i, 1) /\ PrintT(<<"DECIDES", i>>)
ASSUME \A i_ \in 1..52 : TLCSet(5000 + i_, 0)


CONSTANTS
    Replicas,       \* every replica ID the group's plans name
    BaseVoters,     \* the voters of the configuration the group starts with
    Plan,           \* the voters the Control-plane group's plan names for the group
    Plan2,          \* the voters of the plan that replaces it once its leave commits, or {}
    Stopped,        \* replicas down from the start, for good
    MaxTerm,        \* elections stop at this term
    MaxCrashes,     \* crashes of replicas, in all
    MaxResets,      \* in-place restarts of running replicas, in all
    MaxHalts,       \* replicas that halt, in all
    MaxDeaths,      \* replicas that die, in all
    MaxWipes,       \* replicas whose log is lost, in all; with none, every replica starts
                    \* with a log, as no record a start would read is ever made
    Fences          \* leaders propose fences (FALSE: none does, where a fence cannot matter:
                    \* one term, or one lost log)

CONSTANTS
    LearnerFirst,       \* a planned replica joins as a learner (FALSE: as a voter)
    CatchUpFirst,       \* a learner is promoted only once it holds what the leader had
                        \* committed a heartbeat earlier (FALSE: at once)
    OneAtATime,         \* a leader proposes a change only once it applied the previous one
    JointQuorum,        \* a joint configuration needs a quorum of each half (FALSE: the incoming)
    CampaignApplied,    \* a replica campaigns only once it applied every configuration change
                        \* it knows committed, etcd-raft's hasUnappliedConfChanges: one still
                        \* counting votes by an older configuration could win on a quorum
                        \* that misses the newer one's
    DeleteOnCommitted,  \* a replica deletes its state on the group's configuration
                        \* (FALSE: also when the plan drops it)
    NoticeIndex,        \* a removal notice counts only at or past the asker's applied index
    NoticeMember,       \* a removal notice counts only while the asker's applied
                        \* configuration holds it
    AskLeaderNode,      \* a follower that hears nothing from the leader it supports asks the
                        \* leader's node, and stops supporting it once it deleted its state
    NotLeadingGone,     \* the node of a replica that does not lead answers an ask about a term up
                        \* to its own as gone, as it can lead none of them again (FALSE: only once
                        \* the replica learned its removal, or while it leads with its disk hung)
    RemovedStopsLease,  \* a leader serves no lease read once it applied its own removal
    TransferEndsLease,  \* a leader that hands its leadership on serves no lease read from then on
                        \* (FALSE: it counts its followers' support until it hears the next term)
    HaltHandsOff,       \* a halted leader hands its leadership to a voter it replicates to
    DurableCommit,      \* a restart takes the commit index its hard state was written with
                        \* (FALSE: the base's alone)
    RemovedWaitsForPlan,\* a removed replica keeps its state until the plan is complete
                        \* (FALSE: it deletes it once it learns its removal)
    NewestHardState,    \* a replica's Ready that appends, a leader's own included, writes the
                        \* newest hard state etcd-raft handed out, commit index included
                        \* (FALSE: only when the Ready's own hard state changed)
    DurableConfCommit,  \* a Ready that commits a configuration change writes the hard state,
                        \* and is durable before the change applies or the commit leaves, so no
                        \* restart takes a replica back across a change it knew committed
                        \* (FALSE: a Ready that only moves the commit index writes nothing)
    RemovedStaysVoter,  \* a replica never applies its own removal to its configuration: it
                        \* stays a voter of the joint one, campaigning and leading, until its
                        \* node deletes it (FALSE: it applies it and campaigns no more)
    ReportsLeave,       \* a voter of the plan reports once it applied the leave (FALSE: also
                        \* once it applied the joint configuration, whose incoming half is the plan)
    PlanVersions,       \* a leader acts on its plan only while its configuration names no replica
                        \* a newer plan added (FALSE: on any plan made so far)
    ResetKeepsSupport,  \* a replica reset in place keeps the support its node granted (FALSE: it
                        \* forgets it, while the leader still counts the grant)
    AddsFirst,          \* a leader removes a learner its plan dropped only once every replica the
                        \* plan names is a member, so a leader on an older plan finds the
                        \* configuration stale before anything is removed (FALSE: at once)
    LostLogFenced,      \* a replica with no log starts only once no peer holding a log recorded
                        \* it or a peer answering with none (FALSE: at once, as a -format that
                        \* finds no log does)
    FenceCommitted,     \* a leader commits a fence of the voters with no log it recorded, and a
                        \* voter that applied it names them to no other voter's ask (FALSE: such a
                        \* voter holds every later start of one with no log back for good)
    OnlyFenceClears,    \* only a fence ends that hold (FALSE: so does a committed configuration
                        \* that removed the voter)
    DeleteRecorded,     \* a removed replica is deleted only once, for each replica it recorded or
                        \* applied a fence of, another undeleted replica holding a log did too
                        \* (FALSE: once the plan is complete)
    DeletedStayDown,    \* a deleted replica never starts again: one whose log is lost finds
                        \* itself deleted in an answer and refuses itself, so no deletion waits
                        \* on a record of a deleted replica (FALSE: it starts again as a new log)
    Restores,           \* a replica's lost log may come back while it has no log, its disk
                        \* reattached, and run on (FALSE: a lost log never comes back)
    Ask                \* how a replica whose log was lost takes its peers' answers: "rounds", one
                        \* answer at a time, deciding on the second of two full rounds in a row
                        \* with the same peers answering with no log, as the code does; "once",
                        \* all at the step it starts, which rounds refine; "newest", one at a
                        \* time, deciding on each peer's newest answer

ASSUME BaseVoters \subseteq Replicas /\ Plan \subseteq Replicas /\ Plan2 \subseteq Replicas
       /\ Stopped \subseteq Replicas /\ Ask \in {"rounds", "once", "newest"}

Max(S) == CHOOSE x \in S : \A y \in S : x >= y

\* A configuration: incoming voters, outgoing voters (empty unless joint) and learners.
Conf(i, o, l) == [in |-> i, out |-> o, lrn |-> l]
Base == Conf(BaseVoters, {}, {})
NoConf == Conf({}, {}, {})
Voters(c) == c.in \cup c.out
Members(c) == c.in \cup c.out \cup c.lrn
Majority(S, Q) == 2 * Cardinality(S \cap Q) > Cardinality(S)
\* A joint configuration's two halves each need a quorum, so a decision of the old
\* voters and one of the new always share a voter.
Quorum(c, Q) == Majority(c.in, Q) /\ (JointQuorum /\ c.out # {} => Majority(c.out, Q))

\* A log entry carries its term and, for a configuration change, the configuration it
\* results in (NoConf for the leader's empty entry); a fence (Fence) names the voters it fences.
Entry(t, c) == [t |-> t, cfg |-> c, fen |-> {}]
IsConf(e) == e.cfg.in # {}
\* The index of the last configuration entry among the first n of s naming a member of R
\* (Replicas: any), or 0; ConfAt(s, n) is the configuration they give.
RECURSIVE ConfIndexIn(_, _, _)
ConfIndexIn(s, n, R) ==
    IF n = 0 THEN 0
    ELSE IF IsConf(s[n]) /\ Members(s[n].cfg) \cap R # {} THEN n ELSE ConfIndexIn(s, n - 1, R)
ConfIndex(s) == ConfIndexIn(s, Len(s), Replicas)
ConfAt(s, n) == LET k == ConfIndexIn(s, n, Replicas) IN IF k = 0 THEN Base ELSE s[k].cfg
ConfOf(s) == ConfAt(s, Len(s))
LastTerm(s) == IF s = <<>> THEN 0 ELSE s[Len(s)].t
IsPrefix(s, t) == Len(s) <= Len(t) /\ SubSeq(t, 1, Len(s)) = s

VARIABLES
    term,       \* per replica: its current term
    leader,     \* per replica: it leads in its term
    log,        \* per replica: its log
    commit,     \* per replica: its commit index
    applied,    \* per replica: its applied index
    match,      \* per leader: the index each replica's log is known to match its own up to,
                \* cleared when it stops leading, as is hbCommit
    hbCommit,   \* per leader: its commit index a heartbeat earlier, the one before its
                \* latest advance (the code's mark can lag further, a weaker bar)
    up,         \* per replica: it runs
    gone,       \* per replica: it deleted its state and sends nothing more
    crashes,    \* crashes so far
    resets,     \* resets so far
    elected,    \* history: <<term, replica>> of every election won
    chosen,     \* history: the committed log, each entry [e, t] with the term it first committed in
    early,      \* history: replicas made voters before they held what they had to
    support,    \* per replica: {the leader of its term it supports}, or {}
    fort,       \* per leader: the replicas whose support of its term it counts
    hsCommit,   \* per replica: the commit index its hard state was last written with
    synced,     \* per replica: the length of its log its durable rounds hold, which a crash cuts it to
    haltAt,     \* per replica: the committed entry it cannot decode, or 0
    out,        \* per replica: it learned its removal; set wherever gone is
    dead,       \* the replicas that died
    reported,   \* the voters of the current plan that reported its leave applied
    heard,      \* per replica: the peers whose messages it acted on, as its log records them
    lost,       \* the replicas whose log was lost
    nolog,      \* the replicas with no log, down until they start
    ask         \* per replica whose log was lost, while it asks: the vote its lost log may have
                \* sent that a candidate has yet to count (late), the peers whose answer fenced
                \* it (fenced), and the answers (Answer)

vars == <<term, leader, log, commit, applied, match, hbCommit, up, gone, crashes, resets,
          elected, chosen, early, support, fort, hsCommit, synced, haltAt, out, dead, reported,
          heard, lost, nolog, ask>>

Min(S) == CHOOSE x \in S : \A y \in S : x <= y

\* With RemovedStaysVoter, a replica past its own removal keeps the last configuration it
\* applied that names it. A replica outside the base voters that applied nothing has none.
AppliedConf(r) ==
    LET raw == ConfAt(log[r], applied[r])
        k == ConfIndexIn(log[r], applied[r], {r})
    IN IF r \notin BaseVoters /\ applied[r] = 0 THEN NoConf
       ELSE IF RemovedStaysVoter /\ r \notin Members(raw) /\ k # 0 THEN log[r][k].cfg ELSE raw
LastConf(r) == ConfOf(log[r])
\* A replica up yet counted among the dead hangs on its disk (Hang): its node runs, but it takes
\* no step and answers nothing.
Hung(r) == up[r] /\ r \in dead
Live(r) == up[r] /\ ~gone[r] /\ ~Hung(r)
Leads(r) == Live(r) /\ leader[r] /\ (RemovedStaysVoter \/ ~out[r])
Halted(r) == haltAt[r] # 0 /\ applied[r] >= haltAt[r]

\* A crash or reset is left: until then a replica's durable state is read.
LossLeft == crashes < MaxCrashes \/ resets < MaxResets

\* The Ready of each replica in S writes its hard state with commit index c. Once no crash or reset is left nothing reads hsCommit, so it stays.
\* PassesConf(S, c) adds the replicas whose commit index c passes a configuration change.
PassesConf(S, c) ==
    S \cup {r \in Replicas : (D_(31,
                             DurableConfCommit /\ \E k \in commit[r] + 1 .. c[r] : IsConf(log'[r][k])
                             ,
                             DurableConfCommit /\ TRUE                                               
                             ) /\ (
                             DurableConfCommit /\ \E k \in commit[r] + 1 .. c[r] : IsConf(log'[r][k])
                             ))
                                                                                                     }

Persist(S, c) ==
    hsCommit' = IF LossLeft
                THEN [r \in Replicas |-> IF r \in S THEN c[r] ELSE hsCommit[r]]
                ELSE hsCommit
\* The replicas of S finish a durable round, which holds every entry of their logs l: a round is
\* durable only once every earlier one is. Once no crash is left nothing reads synced, so it stays,
\* and a leader counts its own copy of every entry it holds.
\* Only the replicas of Crashable crash or reset: a configuration that names fewer checks fewer
\* interleavings, as a replica that never crashes loses nothing to a round made durable late.
Crashable == Replicas
\* The replicas whose node an operator put in maintenance: none, unless a configuration names
\* some (Maintained <- KeptAlone).
Maintained == {}
\* Replicas whose disk hangs, in all, counted among the dead: none, unless a configuration names
\* one (Hangs <- One). HungGone: the node of a hung leader answers an ask about it as gone
\* (HungGone <- Silent: it answers as for any running leader). HungEndsLease: a hung leader
\* serves no lease read (HungEndsLease <- Keeps: it counts the support it had). All are
\* definitions, not constants, so the configurations that hang nothing leave them out.
Hangs == 0
One == 1
HungGone == TRUE
Silent == FALSE
HungEndsLease == TRUE
Keeps == FALSE
SyncTo(S, l) ==
    synced' = IF LossLeft
              THEN [r \in Replicas |-> IF r \in S \cap Crashable THEN Len(l[r]) ELSE synced[r]]
              ELSE synced
Durable(r) == IF LossLeft /\ r \in Crashable THEN synced[r] ELSE Len(log[r])

\* Each replica x of a pair <<x, y>> in P acts on a message of y, and records y first. Once no
\* log is left to lose, a start reads no record but one of a replica with no log, which only a
\* late vote of its lost log makes.
Hear(P) ==
    heard' = IF LostLogFenced
             THEN [x \in Replicas |->
                     heard[x] \cup {y \in Replicas : (D_(38,
                                                     <<x, y>> \in P /\ (Cardinality(lost) < MaxWipes \/ y \in nolog)
                                                     ,
                                                     TRUE           /\ (Cardinality(lost) < MaxWipes \/ y \in nolog)
                                                     ) /\ D_(39,
                                                     <<x, y>> \in P /\ (Cardinality(lost) < MaxWipes \/ y \in nolog)
                                                     ,
                                                     <<x, y>> \in P /\ (TRUE                                       )
                                                     ) /\ (
                                                     <<x, y>> \in P /\ (Cardinality(lost) < MaxWipes \/ y \in nolog)
                                                     ))
                                                                                                                    }]
             ELSE heard

\* A replica asking: no late vote, no answers, and no full round yet (no set of its peers is all
\* replicas).
NoLate == [on |-> FALSE, t |-> 0, lt |-> 0, n |-> 0]
\* The state a replica's lost log held, durable rounds alone, for Restore; on is FALSE for none.
NoOld == [on |-> FALSE, t |-> 0, lg |-> <<>>, c |-> 0, h |-> {}, o |-> FALSE]
NoAnswer == [got |-> FALSE, log |-> FALSE, h |-> {}]
NoRound == Replicas
Idle == [late |-> NoLate, ans |-> [p \in Replicas |-> NoAnswer], fenced |-> {}, fresh |-> {},
         nl |-> {}, me |-> FALSE, bad |-> FALSE, prev |-> NoRound, refused |-> FALSE, old |-> NoOld]
Both(A, B) == {p \in (A \X B) \cup (B \X A) : (D_(46,
                                              p[1] # p[2]
                                              ,
                                              TRUE       
                                              ) /\ (
                                              p[1] # p[2]
                                              ))
                                                         }

\* A replica holds what its leader had committed a heartbeat earlier.
CaughtUp(i, r) == IsPrefix(SubSeq(log[i], 1, hbCommit[i]), log[r])

NoMatch == [r \in Replicas |-> 0]

Init ==
    /\ term = [r \in Replicas |-> 0]
    /\ leader = [r \in Replicas |-> FALSE]
    /\ log = [r \in Replicas |-> <<>>]
    /\ commit = [r \in Replicas |-> 0]
    /\ applied = [r \in Replicas |-> 0]
    /\ match = [r \in Replicas |-> NoMatch]
    /\ hbCommit = [r \in Replicas |-> 0]
    /\ up = [r \in Replicas |-> r \notin Stopped /\ MaxWipes = 0]
    /\ gone = [r \in Replicas |-> FALSE]
    /\ crashes = 0
    /\ resets = 0
    /\ elected = {}
    /\ chosen = <<>>
    /\ early = {}
    /\ support = [r \in Replicas |-> {}]
    /\ fort = [r \in Replicas |-> {}]
    /\ hsCommit = [r \in Replicas |-> 0]
    /\ synced = [r \in Replicas |-> 0]
    /\ haltAt = [r \in Replicas |-> 0]
    /\ out = [r \in Replicas |-> FALSE]
    /\ dead = {}
    /\ reported = {}
    /\ heard = [r \in Replicas |-> {}]
    /\ lost = {}
    /\ nolog = IF MaxWipes = 0 THEN {} ELSE Replicas
    /\ ask = [r \in Replicas |-> Idle]

\* Two states Spec reaches with no crash, every replica having applied the swap's joint
\* configuration. In JointInit a voter the plan keeps leads term 1, having proposed the
\* learner and the swap and committed each on every replica. OutgoingInit follows it by one
\* step: the voter the plan drops wins term 2 on every replica, so it leads the joint
\* configuration and goes on to leave it.
JointLog ==
    <<Entry(1, NoConf), Entry(1, Conf(BaseVoters, {}, Plan \ BaseVoters)),
      Entry(1, Conf(Plan, BaseVoters, {}))>>
Kept == CHOOSE x \in BaseVoters \cap Plan : TRUE
Dropped == CHOOSE x \in BaseVoters \ Plan : TRUE

\* The plan the Control-plane group holds: Plan2, if given, once Plan's leave committed, or, when
\* Plan2 drops a replica Plan added, as the Control-plane group does for a replacement that fails
\* while it joins, once that replica's addition committed.
CurPlan ==
    LET D == (Plan \ BaseVoters) \ Plan2 IN
    IF Plan2 # {} /\ \E k \in 1 .. Len(chosen) :
          \/ chosen[k].e.cfg = Conf(Plan, {}, {})
          \/ D # {} /\ D \subseteq Members(chosen[k].e.cfg)
    THEN Plan2 ELSE Plan

\* A node hands its replica each plan as the Control-plane group makes it, but a leader may
\* still hold an older plan than one an earlier leader acted on: its node missed the newer
\* one, as it does while it has no address for one of its voters. A replica ID is handed out
\* once, by the first plan naming it, so the IDs a plan knows are the ones it and the plans
\* before it handed out, up to its last ID. With PlanVersions a leader acts on a plan only
\* while every member of its configuration is one the plan knows: one a newer plan added
\* shows the plan stale.
Known(P) == BaseVoters \cup Plan \cup (IF P = Plan2 THEN Plan2 ELSE {})
ActsOn(c) == {P \in {Plan, CurPlan} : (D_(51,
                                      PlanVersions => Members(c) \subseteq Known(P)
                                      ,
                                      TRUE                                         
                                      ) /\ (
                                      PlanVersions => Members(c) \subseteq Known(P)
                                      ))
                                                                                   }

\* The replicas of ls each led a term with every replica's vote or append, so each recorded
\* every other, and the others recorded them.
Talked(ls) == [r \in Replicas |-> IF r \in ls THEN Replicas \ {r} ELSE ls]

\* l leads term t: Kept term 1, which knows every log matches its own and last advanced its
\* commit from 2, or Dropped term 2, which appended its empty entry and knows nothing yet.
\* Each hard state was last written with the commit index entry 3 came with, 2, unless the
\* Ready that committed entry 3, a configuration change, wrote it (DurableConfCommit), or, in
\* term 2, with the vote, 3.
JointState(l, t) ==
    /\ term = [r \in Replicas |-> t]
    /\ leader = [r \in Replicas |-> r = l]
    /\ log = [r \in Replicas |->
                IF r = l /\ t = 2 THEN Append(JointLog, Entry(2, NoConf)) ELSE JointLog]
    /\ commit = [r \in Replicas |-> 3]
    /\ applied = [r \in Replicas |-> 3]
    /\ match = [r \in Replicas |->
                  IF r # l THEN NoMatch
                  ELSE IF t = 1 THEN [k \in Replicas |-> 3]
                  ELSE [k \in Replicas |-> IF k = l THEN 4 ELSE 0]]
    /\ hbCommit = [r \in Replicas |-> IF r # l THEN 0 ELSE IF t = 1 THEN 2 ELSE 3]
    /\ up = [r \in Replicas |-> r \notin Stopped]
    /\ gone = [r \in Replicas |-> FALSE]
    /\ crashes = 0
    /\ resets = 0
    /\ elected = {<<1, Kept>>, <<t, l>>}
    /\ chosen = [k \in 1 .. 3 |-> [e |-> JointLog[k], t |-> 1]]
    /\ early = {}
    /\ support = [r \in Replicas |-> {}]
    /\ fort = [r \in Replicas |-> {}]
    /\ hsCommit = [r \in Replicas |-> IF t = 1 /\ ~DurableConfCommit THEN 2 ELSE 3]
    /\ synced = [r \in Replicas |-> Len(log[r])]
    /\ haltAt = [r \in Replicas |-> 0]
    /\ out = [r \in Replicas |-> FALSE]
    /\ dead = {}
    /\ reported = {}
    /\ heard = Talked({Kept, l})
    /\ lost = {}
    /\ nolog = {}
    /\ ask = [r \in Replicas |-> Idle]

JointInit == JointState(Kept, 1)
OutgoingInit == JointState(Dropped, 2)
\* The joint configuration committed and applied on the base voters, each having heard every
\* other, none leading, and the replica the plan adds holding nothing, recorded by none, its log
\* lost and the vote it may have sent yet to arrive: Kept swapped it in on a match of 0 while its
\* commit index had advanced once, and stopped leading.
UnheardInit ==
    LET U == Plan \ BaseVoters IN
    /\ term = [r \in Replicas |-> IF r \in U THEN 0 ELSE 1]
    /\ leader = [r \in Replicas |-> FALSE]
    /\ log = [r \in Replicas |-> IF r \in U THEN <<>> ELSE JointLog]
    /\ commit = [r \in Replicas |-> IF r \in U THEN 0 ELSE 3]
    /\ applied = commit
    /\ match = [r \in Replicas |-> NoMatch]
    /\ hbCommit = [r \in Replicas |-> 0]
    /\ up = [r \in Replicas |-> r \notin Stopped \cup U]
    /\ gone = [r \in Replicas |-> FALSE]
    /\ crashes = 0
    /\ resets = 0
    /\ elected = {<<1, Kept>>}
    /\ chosen = [k \in 1 .. 3 |-> [e |-> JointLog[k], t |-> 1]]
    /\ early = {}
    /\ support = [r \in Replicas |-> {}]
    /\ fort = [r \in Replicas |-> {}]
    /\ hsCommit = commit
    /\ synced = [r \in Replicas |-> Len(log[r])]
    /\ haltAt = [r \in Replicas |-> 0]
    /\ out = [r \in Replicas |-> FALSE]
    /\ dead = {}
    /\ reported = {}
    /\ heard = [r \in Replicas |-> IF r \in U THEN {} ELSE BaseVoters \ {r}]
    /\ lost = U
    /\ nolog = U
    /\ ask = [r \in Replicas |->
                IF r \in U THEN [Idle EXCEPT !.late = [on |-> TRUE, t |-> 0, lt |-> 0, n |-> 0]] ELSE Idle]

\* LeaveInit follows OutgoingInit by three steps: the dropped voter proposes the leave, sends
\* it with its empty entry to the voters other than Kept, which lags, and commits both.
LeaveLog == JointLog \o <<Entry(2, NoConf), Entry(2, Conf(Plan, {}, {}))>>

LeaveState(ap) ==
    /\ term = [r \in Replicas |-> 2]
    /\ leader = [r \in Replicas |-> r = Dropped]
    /\ log = [r \in Replicas |-> IF r = Kept THEN JointLog ELSE LeaveLog]
    /\ commit = [r \in Replicas |-> IF r = Dropped THEN 5 ELSE 3]
    /\ applied = [r \in Replicas |-> IF r = Dropped THEN 3 ELSE ap]
    /\ match = [r \in Replicas |->
                  IF r # Dropped THEN NoMatch ELSE [k \in Replicas |-> IF k = Kept THEN 0 ELSE 5]]
    /\ hbCommit = [r \in Replicas |-> IF r = Dropped THEN 3 ELSE 0]
    /\ up = [r \in Replicas |-> r \notin Stopped]
    /\ gone = [r \in Replicas |-> FALSE]
    /\ crashes = 0
    /\ resets = 0
    /\ elected = {<<1, Kept>>, <<2, Dropped>>}
    /\ chosen = [k \in 1 .. 5 |-> [e |-> LeaveLog[k], t |-> IF k <= 3 THEN 1 ELSE 2]]
    /\ early = {}
    /\ support = [r \in Replicas |-> {}]
    /\ fort = [r \in Replicas |-> {}]
    /\ hsCommit = [r \in Replicas |-> IF r = Dropped /\ DurableConfCommit THEN 5 ELSE 3]
    /\ synced = [r \in Replicas |-> Len(log[r])]
    /\ haltAt = [r \in Replicas |-> 0]
    /\ out = [r \in Replicas |-> FALSE]
    /\ dead = {}
    /\ reported = {}
    /\ heard = Talked({Kept, Dropped})
    /\ lost = {}
    /\ nolog = {}
    /\ ask = [r \in Replicas |-> Idle]

LeaveInit == LeaveState(3)
\* The base voters run, Kept leading term 1, its empty entry committed and applied on each, and
\* the replicas the plan adds hold no log yet.
RunningInit ==
    /\ term = [r \in Replicas |-> IF r \in BaseVoters THEN 1 ELSE 0]
    /\ leader = [r \in Replicas |-> r = Kept]
    /\ log = [r \in Replicas |-> IF r \in BaseVoters THEN <<Entry(1, NoConf)>> ELSE <<>>]
    /\ commit = [r \in Replicas |-> IF r \in BaseVoters THEN 1 ELSE 0]
    /\ applied = commit
    /\ match = [r \in Replicas |->
                  IF r = Kept THEN [k \in Replicas |-> IF k \in BaseVoters THEN 1 ELSE 0] ELSE NoMatch]
    /\ hbCommit = [r \in Replicas |-> 0]
    /\ up = [r \in Replicas |-> r \in BaseVoters \ Stopped]
    /\ gone = [r \in Replicas |-> FALSE]
    /\ crashes = 0
    /\ resets = 0
    /\ elected = {<<1, Kept>>}
    /\ chosen = <<[e |-> Entry(1, NoConf), t |-> 1]>>
    /\ early = {}
    /\ support = [r \in Replicas |-> {}]
    /\ fort = [r \in Replicas |-> {}]
    /\ hsCommit = commit
    /\ synced = [r \in Replicas |-> Len(log[r])]
    /\ haltAt = [r \in Replicas |-> 0]
    /\ out = [r \in Replicas |-> FALSE]
    /\ dead = {}
    /\ reported = {}
    /\ heard = [r \in Replicas |->
                  IF r = Kept THEN BaseVoters \ {Kept} ELSE IF r \in BaseVoters THEN {Kept} ELSE {}]
    /\ lost = {}
    /\ nolog = Replicas \ BaseVoters
    /\ ask = [r \in Replicas |-> Idle]

\* LeaveUnappliedInit is LeaveInit with the voters other than the dropped one yet to apply the
\* joint configuration they know committed, so none of the plan's voters has reported, whatever
\* counts as a report.
LeaveUnappliedInit == LeaveState(2)

\* A voter of its own applied configuration wins the votes of a quorum of it, each voter's
\* log no newer than its own, in a term past every one of theirs. A replica votes whatever
\* its own configuration, as an etcd-raft learner does when a candidate counts it, so
\* the voters are drawn from the candidate's configuration. A voter that supports a leader
\* votes only for that leader itself, which asks only once it no longer leads, or, on a
\* transfer, for the target of the leader in from, which steps down. A halted replica votes
\* and campaigns in none.
UpToDate(i, j) ==
    \/ LastTerm(log[i]) > LastTerm(log[j])
    \/ LastTerm(log[i]) = LastTerm(log[j]) /\ Len(log[i]) >= Len(log[j])

\* The lost log of g, while g asks, may vote for i: the vote went before the loss and arrives
\* now, unless i answered g's ask, which fenced the lost log. Its term and log are the lost
\* log's.
Late(i, g) ==
    LET v == ask[g].late IN
    /\ g \in nolog /\ v.on /\ i \notin ask[g].fenced
    /\ \/ LastTerm(log[i]) > v.lt
       \/ LastTerm(log[i]) = v.lt /\ Len(log[i]) >= v.n

Run(i, Q, from, ends) ==
    LET G == Q \cap nolog
        V == Q \ G
        nt == 1 + Max({term[j] : j \in V} \cup {ask[g].late.t : g \in G})
        ac == AppliedConf(i)
    IN
    /\ Live(i) /\ (RemovedStaysVoter \/ ~out[i]) /\ i \in Q
    /\ \A j \in Q : support[j] \subseteq {i} \cup from /\ ~Halted(j)
    /\ CampaignApplied => ConfIndexIn(log[i], commit[i], Replicas) <= applied[i]
    /\ Q \subseteq Voters(ac)
    /\ \A j \in V : Live(j) /\ UpToDate(i, j)
    /\ \A g \in G : Late(i, g)
    /\ Quorum(ac, Q)
    /\ nt <= MaxTerm
    /\ term' = [j \in Replicas |-> IF j \in V THEN nt ELSE term[j]]
    /\ leader' = [j \in Replicas |-> IF j \in V THEN j = i ELSE leader[j] /\ j \notin ends]
    /\ log' = [log EXCEPT ![i] = Append(@, Entry(nt, NoConf))]
    /\ match' = [j \in Replicas |->
                    IF j = i THEN [k \in Replicas |-> IF k = i THEN Len(log[i]) + 1 ELSE 0]
                    ELSE IF j \in V \cup ends THEN NoMatch ELSE match[j]]
    /\ hbCommit' = [j \in Replicas |->
                    IF j = i THEN commit[i] ELSE IF j \in V \cup ends THEN 0 ELSE hbCommit[j]]
    /\ support' = [j \in Replicas |-> IF j \in V THEN {} ELSE support[j]]
    /\ fort' = [j \in Replicas |-> IF j \in V \cup ends THEN {} ELSE fort[j]]
    /\ elected' = elected \cup {<<nt, i>>}
    /\ Persist(V, commit)
    /\ SyncTo(V, log)
    /\ Hear(Both({i}, V \cup from) \cup {<<i, g>> : g \in G})
    /\ ask' = [g \in Replicas |->
                IF g \in G THEN [ask[g] EXCEPT !.late = NoLate, !.fenced = {},
                                  !.old = IF @.on THEN [@ EXCEPT !.t = nt, !.h = @ \cup {i}] ELSE @]
                ELSE ask[g]]
    /\ UNCHANGED <<commit, applied, up, gone, crashes, resets, chosen, early, haltAt, out, dead, reported, lost,
                   nolog>>

Elect(i, Q) == Run(i, Q, {}, {})

\* A leader its plan drops, out of any joint configuration, hands its leadership to a voter of
\* the plan, one it acts on (ActsOn); one past its own removal, joint or not, to a voter of any
\* plan or of the incoming half it applied, since its node may hand it no plan; a halted leader to
\* any voter it replicates to (handOff), joint or not; a leader whose node is in maintenance
\* (Maintained), halted or not, to a voter of its applied configuration's incoming half whose
\* node is not, once that voter holds its whole log, so the transfer stalls no proposal; each
\* serves no lease read from then on. The target is a voter that took an append of the leader's
\* term, which the code's bar, a voter replicating at or past the mark, implies; the dropped and
\* the removed leader hand off only once they committed an entry of their term (reconcile).
Transfer(l, i, Q) ==
    LET ac == AppliedConf(l) IN
    /\ Leads(l) /\ i # l /\ match[l][i] > 0
    /\ \/ /\ \/ ~out[l] /\ ac.out = {} /\ \E P \in ActsOn(ac) : l \notin P /\ i \in P
             \/ out[l] /\ (i \in Plan \cup CurPlan \cup ac.in)
          /\ commit[l] > 0 /\ log[l][commit[l]].t = term[l]
       \/ HaltHandsOff /\ Halted(l) /\ i \in Voters(ac)
       \/ l \in Maintained /\ i \in ac.in \ Maintained /\ match[l][i] = Len(log[l])
    /\ Run(i, Q, {l}, IF TransferEndsLease THEN {l} ELSE {})

\* A halted leader's hand-off whose election fails: the target campaigns in a term past both
\* of theirs, wins no quorum, and answers the leader's next heartbeat with that term, on which
\* the leader steps down.
HandOffFails(l, i) ==
    LET nt == 1 + Max({term[l], term[i]}) IN
    /\ HaltHandsOff /\ Leads(l) /\ Halted(l) /\ i # l /\ match[l][i] > 0
    /\ i \in Voters(AppliedConf(l)) /\ Live(i) /\ ~Halted(i)
    /\ nt <= MaxTerm
    /\ term' = [term EXCEPT ![l] = nt, ![i] = nt]
    /\ leader' = [leader EXCEPT ![l] = FALSE]
    /\ match' = [match EXCEPT ![l] = NoMatch]
    /\ hbCommit' = [hbCommit EXCEPT ![l] = 0]
    /\ support' = [support EXCEPT ![i] = {}]
    /\ fort' = [fort EXCEPT ![l] = {}]
    /\ Persist({l, i}, commit)
    /\ SyncTo({l, i}, log)
    /\ UNCHANGED <<log, commit, applied, up, gone, crashes, resets, elected, chosen, early, haltAt, out,
                   dead, reported, heard, lost, nolog, ask>>

\* A leader asks the voters of its term for support, and each gives it: a grant to the
\* leader's node that holds is taken as given, and Lapse ends one, so any subset of them
\* supporting the leader is reached. A halted replica drops the ask and its answer.
Fortify(i) ==
    LET F == {j \in Voters(AppliedConf(i)) \ {i} : (D_(28,
                                                   Live(j) /\ ~Halted(j) /\ term[j] = term[i]
                                                   ,
                                                   TRUE    /\ ~Halted(j) /\ term[j] = term[i]
                                                   ) /\ D_(29,
                                                   Live(j) /\ ~Halted(j) /\ term[j] = term[i]
                                                   ,
                                                   Live(j) /\ TRUE       /\ term[j] = term[i]
                                                   ) /\ D_(30,
                                                   Live(j) /\ ~Halted(j) /\ term[j] = term[i]
                                                   ,
                                                   Live(j) /\ ~Halted(j) /\ TRUE             
                                                   ) /\ (
                                                   Live(j) /\ ~Halted(j) /\ term[j] = term[i]
                                                   ))
                                                                                             } IN
    /\ Leads(i) /\ ~Halted(i)
    /\ \E j \in F : support[j] # {i} \/ j \notin fort[i]
    /\ support' = [j \in Replicas |-> IF j \in F THEN {i} ELSE support[j]]
    /\ fort' = [fort EXCEPT ![i] = @ \cup F]
    /\ UNCHANGED <<term, leader, log, commit, applied, match, hbCommit, up, gone, crashes, resets,
                   elected, chosen, early, hsCommit, synced, haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* j's node's grant to i's node lapses.
Lapse(j, i) ==
    /\ support[j] = {i} \/ j \in fort[i]
    /\ support' = [support EXCEPT ![j] = @ \ {i}]
    /\ fort' = [fort EXCEPT ![i] = @ \ {j}]
    /\ UNCHANGED <<term, leader, log, commit, applied, match, hbCommit, up, gone, crashes, resets,
                   elected, chosen, early, hsCommit, synced, haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* The highest index a leader may commit given what each replica is known to hold: an entry
\* of its term that a quorum of its applied configuration holds.
Committable(i, m) ==
    LET ac == AppliedConf(i)
        ok(n) == log[i][n].t = term[i] /\ Quorum(ac, {j \in Replicas : (D_(40,
                                                                       m[j] >= n
                                                                       ,
                                                                       TRUE     
                                                                       ) /\ (
                                                                       m[j] >= n
                                                                       ))
                                                                                })
    IN Max({commit[i]} \cup {n \in commit[i] + 1 .. Len(log[i]) : (D_(45,
                                                                  ok(n)
                                                                  ,
                                                                  TRUE 
                                                                  ) /\ (
                                                                  ok(n)
                                                                  ))
                                                                       })

\* A leader that commits up to n keeps its commit before the advance as hbCommit; CommitTo
\* records the newly committed entries.
HbCommit(i, n) == IF n > commit[i] THEN commit[i] ELSE hbCommit[i]

CommitTo(i, n) ==
    /\ chosen' = IF n <= Len(chosen) THEN chosen
                 ELSE chosen \o [k \in 1 .. n - Len(chosen) |->
                                    [e |-> log[i][Len(chosen) + k], t |-> term[i]]]

\* The leader sends its log and commit index to a member of its applied configuration,
\* learners included, and learns what it holds; an append sent before the leader's latest
\* advance and taken after it carries the commit index before it, hbCommit, and only entries
\* the leader held then, of which those up to its commit index are certain. The replica keeps a
\* longer log that agrees with the entries, and takes them otherwise; a halted replica drops
\* it. The leader's match index never falls, as etcd-raft's takes no lower answer. The replica
\* writes its hard state when its term changes, or when it appends, the newest one, or without
\* NewestHardState only if its commit index moves in the same Ready.
Replicate(i, j) ==
    /\ Leads(i) /\ Live(j) /\ j # i /\ ~Halted(j)
    /\ j \in Members(AppliedConf(i))
    /\ term[j] <= term[i]
    /\ \/ ~IsPrefix(log[i], log[j]) \/ term[j] < term[i]
       \/ commit[j] < commit[i] \/ match[i][j] < Len(log[i])
    /\ term' = [term EXCEPT ![j] = term[i]]
    /\ leader' = [leader EXCEPT ![j] = FALSE]
    /\ \E a \in {[ents |-> log[i], c |-> commit[i]], [ents |-> SubSeq(log[i], 1, commit[i]), c |-> hbCommit[i]]} :
          /\ log' = [log EXCEPT ![j] = IF IsPrefix(a.ents, @) THEN @ ELSE a.ents]
          /\ match' = [match EXCEPT ![i][j] = Max({@, Len(a.ents)}), ![j] = NoMatch]
          /\ commit' = [commit EXCEPT ![j] = IF a.c > @ THEN a.c ELSE @]
          /\ Persist(PassesConf(IF term[j] < term[i] \/ (log'[j] # log[j] /\ (NewestHardState \/ commit'[j] # commit[j]))
                                THEN {j} ELSE {}, commit'), commit')
          /\ SyncTo({j}, log')
    /\ hbCommit' = [hbCommit EXCEPT ![j] = 0]
    /\ support' = [support EXCEPT ![j] = IF term[j] < term[i] THEN {} ELSE @]
    /\ fort' = [fort EXCEPT ![j] = {}]
    /\ Hear(Both({i}, {j}))
    /\ UNCHANGED <<applied, up, gone, crashes, resets, elected, chosen, early, haltAt, out, dead, reported, lost,
                   nolog, ask>>

\* The leader commits on an answer, and again when it applies a configuration that a
\* quorum of already holds (etcd-raft's maybeCommit on a configuration switch).
Commit(i) ==
    LET n == Committable(i, [match[i] EXCEPT ![i] = Durable(i)]) IN
    /\ Leads(i) /\ n > commit[i]
    /\ commit' = [commit EXCEPT ![i] = n]
    /\ hbCommit' = [hbCommit EXCEPT ![i] = HbCommit(i, n)]
    /\ CommitTo(i, n)
    /\ log' = log
    /\ Persist(PassesConf({}, commit'), commit')
    /\ SyncTo(PassesConf({}, commit'), log)
    /\ UNCHANGED <<term, leader, applied, match, up, gone, crashes, resets, elected, early, support, fort,
                   haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* A replica applies every entry it knows committed. One that applies its own removal learns
\* from its log that the removal committed, and with RemovedStaysVoter keeps the joint
\* configuration (AppliedConf). Without it, the replica leaves that configuration, and a
\* leader that does keeps its flag and its count of support, which RemovedStopsLease alone
\* keeps from a lease read: etcd-raft leaves a joint configuration on its own, so a leader
\* elected from the outgoing half applies its own removal, in the Ready that sends the
\* commit, every follower may miss that commit, and none hears from the leader again. A
\* halted replica applies them too.
\*
\* A voter of the plan that applies the configuration leaving the joint one reports it, at
\* once here, the earliest a deletion can follow; with DurableConfCommit its hard state
\* already holds the leave's commit, so no restart rewinds what it reported.
Left(c) == c.in = CurPlan /\ (ReportsLeave => c.out = {})

ApplyEntries(r) ==
    LET c == ConfAt(log[r], commit[r])
        removal == r \in Members(AppliedConf(r)) /\ r \notin Members(c)
    IN
    /\ Live(r) /\ applied[r] < commit[r] /\ commit[r] <= Durable(r)
    /\ applied' = [applied EXCEPT ![r] = commit[r]]
    /\ out' = [out EXCEPT ![r] = @ \/ removal]
    /\ gone' = [gone EXCEPT ![r] = removal /\ ~RemovedWaitsForPlan]
    /\ reported' = IF RemovedWaitsForPlan /\ r \in CurPlan /\ Left(c) THEN reported \cup {r} ELSE reported
    /\ UNCHANGED <<term, leader, log, commit, match, hbCommit, up, crashes, resets, elected, chosen, early,
                   support, fort, hsCommit, synced, dead, heard, lost, nolog, ask>>

Apply(r) == ApplyEntries(r) /\ UNCHANGED haltAt

\* One of the entries r applies is one its state machine cannot decode.
Halt(r) ==
    /\ haltAt[r] = 0 /\ Cardinality({x \in Replicas : (D_(52,
                                                      haltAt[x] # 0
                                                      ,
                                                      TRUE         
                                                      ) /\ (
                                                      haltAt[x] # 0
                                                      ))
                                                                   }) < MaxHalts
    /\ ApplyEntries(r)
    /\ \E h \in applied[r] + 1 .. commit[r] : haltAt' = [haltAt EXCEPT ![r] = h]

\* etcd-raft refuses a change while an earlier one is unapplied, and a new leader counts
\* every entry before its empty one, those of earlier terms, as such (raft.go,
\* pendingConfIndex in becomeLeader).
EtcdMayChange(i) ==
    /\ Leads(i)
    /\ \A k \in 1 .. Len(log[i]) : log[i][k].t < term[i] => applied[i] >= k
    /\ OneAtATime => ConfIndex(log[i]) <= applied[i]

\* The code proposes a change only once it applied an entry of its term, too, and never once it
\* learned its removal: such a leader only hands its leadership on (reconcile).
CanChange(i) == EtcdMayChange(i) /\ ~out[i] /\ applied[i] > 0 /\ log[i][applied[i]].t = term[i]

Propose(i, c, promoted) ==
    /\ log' = [log EXCEPT ![i] = Append(@, Entry(term[i], c))]
    /\ match' = [match EXCEPT ![i][i] = Len(log[i]) + 1]
    /\ early' = early \cup {p \in promoted : (D_(1,
                                             ~CaughtUp(i, p)
                                             ,
                                             TRUE           
                                             ) /\ (
                                             ~CaughtUp(i, p)
                                             ))
                                                            }
    /\ UNCHANGED <<term, leader, commit, applied, hbCommit, up, gone, crashes, resets, elected, chosen,
                   support, fort, hsCommit, synced, haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* A planned replica joins as a learner: as a voter it would join every quorum while it
\* holds nothing, so with a voter down every commit would wait for it to catch up.
AddLearner(i, p) ==
    LET c == LastConf(i) IN
    /\ CanChange(i) /\ c.out = {} /\ \E P \in ActsOn(c) : p \in P \ Members(c)
    /\ IF LearnerFirst THEN Propose(i, Conf(c.in, {}, c.lrn \cup {p}), {})
       ELSE Propose(i, Conf(c.in \cup {p}, {}, c.lrn), {p})

\* One change removes a voter the plan drops and promotes a caught-up planned learner,
\* through a joint configuration. A leader never swaps itself out: one the plan drops hands
\* its leadership on (Transfer).
Swap(i, l, d) ==
    LET c == LastConf(i) IN
    /\ CanChange(i) /\ c.out = {}
    /\ \E P \in ActsOn(c) : l \in c.lrn \cap P /\ d \in c.in \ P
    /\ d # i
    /\ CatchUpFirst => match[i][l] >= hbCommit[i]
    /\ Propose(i, Conf((c.in \ {d}) \cup {l}, c.in, c.lrn \ {l}), {l})

\* A leader removes a learner its plan dropped, once every replica the plan names is a member, and
\* a voter its plan dropped, but itself, once every replica the plan names is a voter and no learner
\* is left: one change, without a joint configuration.
Remove(i, x) ==
    LET c == LastConf(i) IN
    /\ CanChange(i) /\ c.out = {}
    /\ \E P \in ActsOn(c) :
          \/ x \in c.lrn \ P /\ (AddsFirst => P \subseteq Members(c))
          \/ x \in c.in \ P /\ x # i /\ P \subseteq c.in /\ c.lrn = {}
    /\ Propose(i, Conf(c.in \ {x}, {}, c.lrn \ {x}), {})

\* etcd-raft leaves a joint configuration on its own once the leader applied it (appliedTo),
\* with no entry of the leader's term yet committed, and even a leader elected while joint from
\* the outgoing half, which then removes itself. A leader past its own removal, still joint,
\* proposes the leave again; that entry changes nothing, so it is left out here.
Leave(i) ==
    LET c == LastConf(i) IN
    /\ EtcdMayChange(i) /\ c.out # {}
    /\ Propose(i, Conf(c.in, {}, c.lrn), {})

\* A leader fences, once, each replica with no log that a peer holding a log recorded, as a
\* voter's reports tell its Control once the replica asked it: an entry naming them, which the
\* Control proposes, so only once the leader applied an entry of its term and while it has not
\* learned its removal. Each lost log acted before the fence was proposed, and its replica never
\* starts again: that peer names it to its own ask, and once a peer holding a log applied the
\* fence it refuses itself (Start); the fence commits on a quorum that excludes every replica
\* still asking, whose terms pass each in which the lost log helped an election or a commit win.
Fence(i) ==
    LET f == {p \in nolog : (D_(2,
                            \E q \in Replicas \ nolog : ~gone[q] /\ p \in heard[q]
                            ,
                            \E q \in Replicas \ nolog : TRUE     /\ p \in heard[q]
                            ) /\ D_(3,
                            \E q \in Replicas \ nolog : ~gone[q] /\ p \in heard[q]
                            ,
                            \E q \in Replicas \ nolog : ~gone[q] /\ TRUE          
                            ) /\ (
                            \E q \in Replicas \ nolog : ~gone[q] /\ p \in heard[q]
                            ))
                                                                                  }
             \ UNION {log[i][k].fen : k \in 1 .. Len(log[i])}
    IN
    /\ LostLogFenced /\ FenceCommitted /\ Fences /\ Leads(i) /\ ~out[i] /\ f # {}
    /\ applied[i] > 0 /\ log[i][applied[i]].t = term[i]
    /\ log' = [log EXCEPT ![i] = Append(@, [Entry(term[i], NoConf) EXCEPT !.fen = f])]
    /\ match' = [match EXCEPT ![i][i] = Len(log[i]) + 1]
    /\ UNCHANGED <<term, leader, commit, applied, hbCommit, up, gone, crashes, resets, elected, chosen, early,
                   support, fort, hsCommit, synced, haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* A replica asks a peer whether it is still a member, or sends it a Raft message, and a
\* peer whose applied configuration lacks it answers with its applied index. An answer at
\* or past the asker's applied index, while the asker's own applied configuration holds
\* it, shows the removal committed after the asker's last applied entry; a peer behind
\* the asker may not have applied its addition yet, and one with no configuration answers 0,
\* behind the bootstrap entry every configured replica applied, which these logs leave out.
\* With RemovedStaysVoter a leader that learns its removal so goes on leading, as one that
\* applies it does, and hands off.
Notice(r, p) ==
    /\ Live(r) /\ Live(p) /\ r # p /\ ~out[r]
    /\ r \notin Members(AppliedConf(p))
    /\ NoticeIndex => AppliedConf(p) # NoConf /\ applied[p] >= applied[r]
    /\ NoticeMember => r \in Members(AppliedConf(r))
    /\ out' = [out EXCEPT ![r] = TRUE]
    /\ gone' = [gone EXCEPT ![r] = ~RemovedWaitsForPlan]
    /\ leader' = [leader EXCEPT ![r] = @ /\ RemovedStaysVoter]
    /\ fort' = [fort EXCEPT ![r] = IF RemovedStaysVoter THEN @ ELSE {}]
    /\ UNCHANGED <<term, log, commit, applied, match, hbCommit, up, crashes, resets, elected, chosen, early, support,
                   hsCommit, synced, haltAt, dead, reported, heard, lost, nolog, ask>>

\* A follower that heard nothing from the leader it supports for an election timeout asks
\* the leader's node, as a replica asks its peers whether it is still a member. Once the
\* leader's replica learned its removal, which it does only once the removal committed, the
\* node answers that the replica left the group, as it does for a replica that no longer leads,
\* halted, hung or neither, while its term is at or past the follower's, and the follower stops
\* supporting it, as it does for a leader whose disk hung (Hang).
AskLeader(r, l) ==
    /\ AskLeaderNode /\ Live(r) /\ support[r] = {l}
    /\ \/ up[l] /\ (out[l] \/ (NotLeadingGone /\ ~leader[l] /\ term[r] <= term[l]))
       \/ HungGone /\ Hung(l) /\ leader[l]
    /\ support' = [support EXCEPT ![r] = {}]
    /\ UNCHANGED <<term, leader, log, commit, applied, match, hbCommit, up, gone, crashes, resets,
                   elected, chosen, early, fort, hsCommit, synced, haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* The voters whose hold on later starts p's applied entries ended: those a fence names and, with
\* OnlyFenceClears off, those its applied configuration lacks.
Cleared(p) ==
    IF ~FenceCommitted THEN {}
    ELSE UNION {log[p][k].fen : k \in 1 .. applied[p]}
         \cup (IF OnlyFenceClears THEN {} ELSE Replicas \ Members(ConfAt(log[p], applied[p])))

\* Once every voter of the current plan reported, the leader that runs the control plane
\* tells the node of a replica that learned its removal to delete it, whichever plan dropped
\* it: no voter of the plan can lead a configuration before the plan's any more.
PlanDone == CurPlan \subseteq reported

\* A deleted replica's answer names nobody, so it is deleted only once its records and fences
\* outlive it in another's: otherwise a replica only it recorded starts again after losing its log
\* and votes again in a term its lost log voted in. As in Hear, a record matters only while a log
\* can still be lost or the replica it names holds none; with DeletedStayDown not one of a deleted
\* replica, which never starts again, so successive replacements, whose new voters never heard
\* the deleted ones, do not wait on each other for good. The holders are running, as the node
\* asks each afresh whether it holds a log naming x: a holder's report can predate the loss of its
\* log, while a loss after its answer commutes with the deletion. A removed holder does not count:
\* its own deletion, between its answer and r's, would not commute.
RecordedElsewhere(r) ==
    \A x \in heard[r] \cup Cleared(r) :
        (DeletedStayDown => ~gone[x]) /\ (Cardinality(lost) < MaxWipes \/ x \in nolog) =>
            \E q \in Replicas \ (nolog \cup {r}) : Live(q) /\ ~out[q] /\ x \in heard[q] \cup Cleared(q)

Delete(r) ==
    /\ RemovedWaitsForPlan /\ Live(r) /\ out[r] /\ PlanDone
    /\ DeleteRecorded => RecordedElsewhere(r)
    /\ gone' = [gone EXCEPT ![r] = TRUE]
    /\ leader' = [leader EXCEPT ![r] = FALSE]
    /\ fort' = [fort EXCEPT ![r] = {}]
    /\ UNCHANGED <<term, log, commit, applied, match, hbCommit, up, crashes, resets, elected, chosen, early, support,
                   hsCommit, synced, haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* The shard map runs ahead of the group: the plan dropping a replica does not show that
\* the group removed it. Enabled only with DeleteOnCommitted off.
DeleteOnPlan(r) ==
    /\ ~DeleteOnCommitted /\ Live(r) /\ r \notin CurPlan
    /\ gone' = [gone EXCEPT ![r] = TRUE]
    /\ out' = [out EXCEPT ![r] = TRUE]
    /\ leader' = [leader EXCEPT ![r] = FALSE]
    /\ fort' = [fort EXCEPT ![r] = {}]
    /\ UNCHANGED <<term, log, commit, applied, match, hbCommit, up, crashes, resets, elected, chosen, early, support,
                   hsCommit, synced, haltAt, dead, reported, heard, lost, nolog, ask>>

\* The node stops: its grants lapse at once, its replica's leadership with them.
Down(r) ==
    /\ up' = [up EXCEPT ![r] = FALSE]
    /\ leader' = [leader EXCEPT ![r] = FALSE]
    /\ match' = [match EXCEPT ![r] = NoMatch]
    /\ hbCommit' = [hbCommit EXCEPT ![r] = 0]
    /\ support' = [j \in Replicas |-> IF j = r THEN {} ELSE support[j] \ {r}]
    /\ fort' = [j \in Replicas |-> IF j = r THEN {} ELSE fort[j] \ {r}]
    /\ UNCHANGED <<term, applied, gone, elected, chosen, early, hsCommit, synced, haltAt, out,
                   reported, heard, lost, nolog, ask>>

\* A crash loses the entries no durable round holds.
Crash(r) ==
    /\ up[r] /\ crashes < MaxCrashes /\ r \in Crashable
    /\ Down(r)
    /\ log' = [log EXCEPT ![r] = SubSeq(@, 1, synced[r])]
    /\ commit' = [commit EXCEPT ![r] = Min({@, synced[r]})]
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<dead, resets>>

Die(r) ==
    /\ up[r] /\ Cardinality(dead) < MaxDeaths
    /\ Down(r)
    /\ dead' = dead \cup {r}
    /\ UNCHANGED <<log, commit, crashes, resets>>

\* A replica's disk hangs while its node runs: no round of it is durable again, so it takes no
\* step, sends no heartbeat and casts no vote, and its node renews its grants. A leader may step
\* down as it hangs, on a vote of a later term or the loss of its quorum's support, whose round
\* never lands: its followers keep supporting it, as their grants to its node hold. A leader that
\* hangs still leading its term counts its followers' support; once its round is overdue it ends
\* its lease for the term (HungEndsLease), here at once, as none of its steps can come between.
\* It stays hung: a disk that comes back finds a leader whose lease ended for the term, which it
\* leaves and campaigns, as after an aborted transfer, whose safety the epoch model's ci-transfer
\* checks.
Hang(r) ==
    /\ Live(r) /\ Cardinality(dead) < Hangs
    /\ dead' = dead \cup {r}
    /\ \/ UNCHANGED <<leader, fort>>
       \/ /\ leader[r]
          /\ leader' = [leader EXCEPT ![r] = FALSE]
          /\ fort' = [fort EXCEPT ![r] = {}]
    /\ UNCHANGED <<term, log, commit, applied, match, hbCommit, up, gone, crashes, resets,
                   elected, chosen, early, support, hsCommit, synced, haltAt, out, reported, heard,
                   lost, nolog, ask>>

\* r's log is lost: its node stops, with no log to start from.
Wipe(r) ==
    /\ Cardinality(lost) < MaxWipes /\ r \notin Stopped \cup dead \cup nolog /\ haltAt[r] = 0
    /\ DeletedStayDown => ~gone[r]
    /\ lost' = lost \cup {r}
    /\ nolog' = nolog \cup {r}
    /\ up' = [up EXCEPT ![r] = FALSE]
    /\ term' = [term EXCEPT ![r] = 0]
    /\ leader' = [leader EXCEPT ![r] = FALSE]
    /\ log' = [log EXCEPT ![r] = <<>>]
    /\ commit' = [commit EXCEPT ![r] = 0]
    /\ applied' = [applied EXCEPT ![r] = 0]
    /\ match' = [match EXCEPT ![r] = NoMatch]
    /\ hbCommit' = [hbCommit EXCEPT ![r] = 0]
    /\ support' = [j \in Replicas |-> IF j = r THEN {} ELSE support[j] \ {r}]
    /\ fort' = [j \in Replicas |-> IF j = r THEN {} ELSE fort[j] \ {r}]
    /\ hsCommit' = [hsCommit EXCEPT ![r] = 0]
    /\ synced' = [synced EXCEPT ![r] = 0]
    /\ gone' = [gone EXCEPT ![r] = FALSE]
    /\ out' = [out EXCEPT ![r] = FALSE]
    /\ heard' = [heard EXCEPT ![r] = {}]
    /\ ask' = [ask EXCEPT ![r] = [Idle EXCEPT
                  !.late = [on |-> TRUE, t |-> term[r], lt |-> LastTerm(log[r]), n |-> Len(log[r])],
                  !.old = IF ~Restores THEN NoOld
                          ELSE [on |-> TRUE, t |-> term[r], lg |-> SubSeq(log[r], 1, Durable(r)),
                                c |-> Min({hsCommit[r], Durable(r)}), h |-> heard[r], o |-> out[r]]]]
    /\ UNCHANGED <<crashes, resets, elected, chosen, early, haltAt, dead, reported>>

\* r's lost log comes back, its disk reattached while r has no log, refused or still asking: r
\* runs on it from its durable rounds, as a restart does, a late vote it sent counted in (Run).
\* The code stops it once a peer that applied its fence or deletion answers its frames, or at its
\* own next report once it applied them itself; the model leaves that stop out, so the window
\* configurations check Raft's safety with the old log never stopped.
Restore(r) ==
    LET o == ask[r].old IN
    /\ r \in nolog /\ o.on
    /\ nolog' = nolog \ {r}
    /\ up' = [up EXCEPT ![r] = TRUE]
    /\ term' = [term EXCEPT ![r] = o.t]
    /\ log' = [log EXCEPT ![r] = o.lg]
    /\ commit' = [commit EXCEPT ![r] = o.c]
    /\ hsCommit' = [hsCommit EXCEPT ![r] = o.c]
    /\ synced' = [synced EXCEPT ![r] = Len(o.lg)]
    /\ heard' = [heard EXCEPT ![r] = o.h]
    /\ out' = [out EXCEPT ![r] = o.o]
    /\ ask' = [ask EXCEPT ![r] = Idle]
    /\ UNCHANGED <<leader, applied, match, hbCommit, gone, crashes, resets, elected, chosen, early,
                   support, fort, haltAt, dead, reported, lost>>

\* The peers p names to r's ask: those it recorded, if it holds a log and is not deleted, but
\* the ones it cleared other than r.
Names(p, r) == IF gone[p] \/ p \in nolog THEN {} ELSE heard[p] \ (Cleared(p) \ {r})

\* A peer names x to r's ask.
Recorded(x, r) == \E p \in Replicas : x \in Names(p, r)

\* p's answer to r's ask: whether it holds a log, and whom it names. A deleted peer's names
\* nobody.
Peers(r) == Replicas \ {r}
Ans(p, r) == [got |-> TRUE, log |-> gone[p] \/ p \notin nolog, h |-> Names(p, r)]

\* Every peer answered, and none holding a log names r or a peer that answered with none.
Clear(r, a) == \A p \in Peers(r) : a[p].got /\ (a[p].log => \A q \in a[p].h : q # r /\ a[q].log)

\* p answers r, whose log was lost, and fences r's lost log. With "rounds", r takes one answer
\* of each peer per round. Once a round is full, an answer holding a log that names r refuses it
\* for good (refused); otherwise it starts if the round before had the same peers answering with
\* no log and no logged answer of this one names one of them (bad), and asks a new round if not:
\* a logged answer of the second round came after every no-log answer of the first, so it holds
\* every record of their lost logs it made. With "newest", r keeps each peer's newest answer
\* (ans).
Answer(r, p) ==
    LET k == ask[r]
        x == Ans(p, r)
        f == k.fresh \cup {p}
        nl == IF x.log THEN k.nl ELSE k.nl \cup {p}
        me == k.me \/ (x.log /\ r \in x.h)
        bad == k.bad \/ (k.prev # NoRound /\ x.log /\ x.h \cap k.prev # {})
        full == f = Peers(r)
        roll == full /\ ~(nl = k.prev /\ ~bad)
        fenced == IF k.late.on THEN k.fenced \cup {p} ELSE {}
    IN
    /\ LostLogFenced /\ Ask # "once" /\ r \in (lost \cap nolog) \ Stopped /\ p # r
    /\ IF Ask = "rounds" THEN p \notin k.fresh /\ ~k.refused ELSE k.ans[p] # x
    /\ ask' = [ask EXCEPT ![r] =
                  IF Ask = "newest" THEN [k EXCEPT !.fenced = fenced, !.ans[p] = x]
                  ELSE IF full /\ me THEN [k EXCEPT !.fenced = fenced, !.fresh = {}, !.nl = {},
                                                     !.me = FALSE, !.bad = FALSE, !.refused = TRUE]
                  ELSE [k EXCEPT !.fenced = fenced, !.fresh = IF roll THEN {} ELSE f,
                                 !.nl = IF roll THEN {} ELSE nl, !.me = me /\ ~roll,
                                 !.bad = bad /\ ~roll, !.prev = IF roll THEN nl ELSE @]]
    /\ UNCHANGED <<term, leader, log, commit, applied, match, hbCommit, up, gone, crashes, resets,
                   elected, chosen, early, support, fort, hsCommit, synced, haltAt, out, dead, reported,
                   heard, lost, nolog>>

\* r makes a log and starts; with LostLogFenced only once no peer holding a log recorded r or a
\* peer that answers with none: a replica whose log was lost on its answers, unless Ask is
\* "once", one that never had a log, which nobody recorded, on every peer's state at once. Nor
\* does r start while a peer holding a log applied a fence of it: an answer names the fenced, and
\* an asker that finds itself among them refuses itself.
Start(r) ==
    /\ r \in nolog \ Stopped
    /\ LostLogFenced =>
          IF r \in lost /\ Ask = "rounds" THEN ask[r].fresh = Peers(r)
          ELSE IF r \in lost /\ Ask = "newest" THEN Clear(r, ask[r].ans)
          ELSE ~Recorded(r, r) /\ \A p \in nolog : ~gone[p] => ~Recorded(p, r)
    /\ LostLogFenced => \A p \in Replicas \ nolog : ~gone[p] => r \notin Cleared(p)
    /\ nolog' = nolog \ {r}
    /\ up' = [up EXCEPT ![r] = TRUE]
    /\ ask' = [ask EXCEPT ![r] = Idle]
    /\ UNCHANGED <<term, leader, log, commit, applied, match, hbCommit, gone, crashes, resets, elected,
                   chosen, early, support, fort, hsCommit, synced, haltAt, out, dead, reported, heard, lost>>

\* A leader's round that appends is durable: it holds every entry the leader appended, with the
\* newest hard state etcd-raft handed out, or without NewestHardState only one that changed, which
\* the step that changed it wrote. A follower's comes in the step that takes the append, as it
\* answers only once durable.
Sync(r) ==
    /\ LossLeft /\ r \in Crashable /\ up[r] /\ ~Hung(r) /\ synced[r] < Len(log[r])
    /\ synced' = [synced EXCEPT ![r] = Len(log[r])]
    /\ Persist(IF NewestHardState THEN {r} ELSE {}, commit)
    /\ UNCHANGED <<term, leader, log, commit, applied, match, hbCommit, up, gone, crashes, resets, elected,
                   chosen, early, support, fort, haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* The replica restarts from a base at or below what its state machine applied, which a
\* halted one never applied past the entry before its halt. It still knows its removal. With
\* NewestHardState its hard state's commit index is any from the one this spec's steps last
\* wrote up to the one it knew: a round that appends a command, which the log here leaves out,
\* writes the newest hard state too.
Restart(r) ==
    LET top == IF haltAt[r] = 0 THEN applied[r] ELSE Min({applied[r], haltAt[r] - 1})
        hs == hsCommit[r] .. IF NewestHardState THEN Max({hsCommit[r], commit[r]}) ELSE hsCommit[r]
    IN
    /\ ~up[r] /\ r \notin Stopped \cup dead \cup nolog
    /\ up' = [up EXCEPT ![r] = TRUE]
    /\ \E b \in 0 .. top, h \in hs :
          /\ applied' = [applied EXCEPT ![r] = b]
          /\ commit' = [commit EXCEPT ![r] = IF DurableCommit THEN Max({b, h}) ELSE b]
    /\ UNCHANGED <<term, leader, log, match, hbCommit, gone, crashes, resets, elected, chosen, early,
                   support, fort, hsCommit, synced, haltAt, out, dead, reported, heard, lost, nolog, ask>>

\* r restarts in place: it loses what a crash does and starts again as Restart does, while its node
\* runs on, so it steps down but the grants to and from its node hold.
Reset(r) ==
    LET top == IF haltAt[r] = 0 THEN applied[r] ELSE Min({applied[r], haltAt[r] - 1})
        c == Min({commit[r], synced[r]})
        hs == hsCommit[r] .. IF NewestHardState THEN Max({hsCommit[r], c}) ELSE hsCommit[r]
    IN
    /\ Live(r) /\ resets < MaxResets /\ r \in Crashable
    /\ resets' = resets + 1
    /\ leader' = [leader EXCEPT ![r] = FALSE]
    /\ match' = [match EXCEPT ![r] = NoMatch]
    /\ hbCommit' = [hbCommit EXCEPT ![r] = 0]
    /\ fort' = [fort EXCEPT ![r] = {}]
    /\ support' = IF ResetKeepsSupport THEN support ELSE [support EXCEPT ![r] = {}]
    /\ log' = [log EXCEPT ![r] = SubSeq(@, 1, synced[r])]
    /\ \E b \in 0 .. top, h \in hs :
          /\ applied' = [applied EXCEPT ![r] = b]
          /\ commit' = [commit EXCEPT ![r] = IF DurableCommit THEN Max({b, h}) ELSE b]
    /\ UNCHANGED <<term, up, gone, crashes, elected, chosen, early, hsCommit, synced, haltAt, out, dead,
                   reported, heard, lost, nolog, ask>>

LiveSteps ==
    \/ \E i, j \in Replicas : Replicate(i, j)
    \/ \E i \in Replicas : Fortify(i)
    \/ \E i \in Replicas : Commit(i) \/ Leave(i) \/ Fence(i)
    \/ \E r \in Replicas : Apply(r) \/ Restart(r) \/ Start(r) \/ Sync(r)
    \/ \E r, l \in Replicas : AskLeader(r, l)
    \/ \E i, p \in Replicas : AddLearner(i, p)
    \/ \E i, l, d \in Replicas : Swap(i, l, d)
    \/ \E i, x \in Replicas : Remove(i, x)
    \/ \E r \in Replicas : Delete(r)

Next ==
    \/ LiveSteps
    \/ \E r \in Replicas : DeleteOnPlan(r) \/ Crash(r) \/ Reset(r) \/ Halt(r) \/ Die(r) \/ Hang(r) \/ Wipe(r) \/ Restore(r)
    \/ \E r, p \in Replicas : Notice(r, p) \/ Answer(r, p)
    \/ \E i \in Replicas, Q \in SUBSET Replicas : Elect(i, Q)
    \/ \E l, i \in Replicas, Q \in SUBSET Replicas : Transfer(l, i, Q)
    \/ \E l, i \in Replicas : HandOffFails(l, i)
    \/ \E i, j \in Replicas : Lapse(i, j)

Spec == Init /\ [][Next]_vars

\* Liveness: no grant lapses but by a crash, since a running node renews its grants, and
\* nobody campaigns while a replica leads, since its followers hear from it well within
\* an election timeout, and a candidate wins every vote it can. Only a leader crashes,
\* and it restarts, only a leader halts, any replica may die, and only a follower the plan
\* drops loses its log, once the first voters all run, as the voter a replacement is for, and
\* any replica's disk may hang. No
\* replica learns its removal but by applying it. Every step but crashes, halts, deaths, hangs,
\* losses, failed hand-offs, fortification and deletions is weakly fair, and elections stop at
\* MaxTerm.
Leaderless == \A r \in Replicas : ~Leads(r)
Votes(i, from) ==
    {j \in Voters(AppliedConf(i)) :
        (D_(4,
        Live(j) /\ ~Halted(j) /\ support[j] \subseteq {i} \cup from /\ UpToDate(i, j)
        ,
        TRUE    /\ ~Halted(j) /\ support[j] \subseteq {i} \cup from /\ UpToDate(i, j)
        ) /\ D_(5,
        Live(j) /\ ~Halted(j) /\ support[j] \subseteq {i} \cup from /\ UpToDate(i, j)
        ,
        Live(j) /\ TRUE       /\ support[j] \subseteq {i} \cup from /\ UpToDate(i, j)
        ) /\ D_(6,
        Live(j) /\ ~Halted(j) /\ support[j] \subseteq {i} \cup from /\ UpToDate(i, j)
        ,
        Live(j) /\ ~Halted(j) /\ TRUE                               /\ UpToDate(i, j)
        ) /\ D_(7,
        Live(j) /\ ~Halted(j) /\ support[j] \subseteq {i} \cup from /\ UpToDate(i, j)
        ,
        Live(j) /\ ~Halted(j) /\ support[j] \subseteq {i} \cup from /\ TRUE          
        ) /\ (
        Live(j) /\ ~Halted(j) /\ support[j] \subseteq {i} \cup from /\ UpToDate(i, j)
        ))
                                                                                     }
LiveElect == Leaderless /\ \E i \in Replicas : Elect(i, Votes(i, {}))
LiveTransfer(l) == \E i \in Replicas : Transfer(l, i, Votes(i, {l}))
FairCrash(r) == Leads(r) /\ Crash(r)
FairWipe(r) == r \notin Plan /\ ~Leads(r) /\ BaseVoters \cap nolog = {} /\ Wipe(r)
FairHalt(r) == Leads(r) /\ Halt(r)

FairNext ==
    \/ LiveSteps \/ LiveElect
    \/ \E r \in Replicas : LiveTransfer(r) \/ FairCrash(r) \/ FairHalt(r) \/ Die(r) \/ Hang(r) \/ FairWipe(r)
    \/ \E l, i \in Replicas : HandOffFails(l, i)
Fairness ==
    /\ WF_vars(LiveElect)
    /\ \A l \in Replicas : WF_vars(LiveTransfer(l))
    /\ \A i, j \in Replicas : WF_vars(Replicate(i, j))
    /\ \A i \in Replicas : WF_vars(Commit(i)) /\ WF_vars(Leave(i)) /\ WF_vars(Fence(i))
    /\ \A r \in Replicas : WF_vars(Apply(r)) /\ WF_vars(Restart(r)) /\ WF_vars(Start(r)) /\ WF_vars(Sync(r))
    /\ \A r \in Replicas : WF_vars(\E l \in Replicas : AskLeader(r, l))
    /\ \A i, p \in Replicas : WF_vars(AddLearner(i, p))
    /\ \A i \in Replicas : WF_vars(\E l, d \in Replicas : Swap(i, l, d))
    /\ \A i \in Replicas : WF_vars(\E x \in Replicas : Remove(i, x))

FairSpec == Init /\ [][FairNext]_vars /\ Fairness

\* Deletions too are weakly fair, and a removed replica that missed its removal learns it from a
\* peer, as a node keeps asking its peers whether its replica is still a member.
FairDeleteSpec ==
    /\ Init
    /\ [][FairNext \/ \E r, p \in Replicas : Notice(r, p)]_vars
    /\ Fairness
    /\ \A r \in Replicas : WF_vars(Delete(r)) /\ WF_vars(\E p \in Replicas : Notice(r, p))

\* No replica holds the leave (a state constraint): the joint configuration stays.
NoLeave == \A r \in Replicas : \A k \in 1 .. Len(log[r]) : log[r][k].cfg # Conf(Plan, {}, {})

\* Only the voter the plan drops and those it adds lose their log: with one of each, fewer than a
\* quorum of either half's voters, the bound LostLogFenced is safe under.
LostReplaced == lost \subseteq (BaseVoters \ Plan) \cup (Plan \ BaseVoters)

\* Only the voters the plan adds lose their log and, until a replica is deleted, hold none only
\* before the first election, and only the dropped voter leads the last term (a state constraint).
DeletedThenLost ==
    /\ lost \subseteq Plan \ BaseVoters
    /\ (\A r \in Replicas : ~gone[r]) =>
           /\ nolog = {} \/ elected = {<<1, Kept>>}
           /\ \A e \in elected : e[1] = MaxTerm => e[2] = Dropped

\* No log is lost (a state constraint), while MaxWipes > 0 makes every record count, as the code's do.
NoneLost == lost = {}

\* No leader asks for support (a state constraint): support only narrows whom a voter
\* votes for, so every election and commit stays reachable, and lease reads go unchecked.
Unfortified == \A r \in Replicas : fort[r] = {}

\* No leader learns that a follower holds an entry (a state constraint): appends carry heartbeats
\* only, so nothing commits, and every election stays reachable; a lost log's votes are checked,
\* its entries not.
NoEntriesTaken == \A i, j \in Replicas : i # j => match[i][j] = 0

\* The last term's election goes only to a replica the first plan keeps and the second drops
\* (a state constraint): elected only grows, so of two plans' runs it keeps those where that
\* replica leads the second plan's joint configuration.
LastWonByPlanOnly == \A e \in elected : e[1] = MaxTerm => e[2] \in Plan \ Plan2

\* The followers of JointInit that both configurations keep, as Crashable: a restart from a base can
\* rewind one past both changes.
KeptFollowers == (BaseVoters \cap Plan) \ {Kept}
\* Kept alone, as Crashable.
KeptAlone == {Kept}

\* No more than four entries commit (a state constraint), as many as the swap from the empty
\* log needs: ci-swap stops there, and heavy-swap goes on.
FourChosen == Len(chosen) <= 4

\* From LeaveInit, only the dropped voter and the voter that took the leave with it go down
\* (a state constraint): the faults on the voters that hold the leave and the outgoing half's
\* newest entries; a death of a or d is ci-leave-die-live's.
LeaveHoldersDown == \A r \in Replicas : ~up[r] => r \in {Dropped} \cup ((BaseVoters \cap Plan) \ {Kept})

\* No replica holds a joint configuration (a state constraint): learners come and go, voters stay.
NoSwap == \A r \in Replicas : \A k \in 1 .. Len(log[r]) : log[r][k].cfg.out = {}

\* The voters the plan keeps are interchangeable (safety configurations only).
Symmetry == Permutations(BaseVoters \cap Plan)

TypeOK ==
    (D_(8,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ TRUE                               
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(9,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ TRUE                            
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(10,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ TRUE                         /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(11,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ TRUE                          /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(12,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ TRUE                        
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(13,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ TRUE                                      /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(14,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ TRUE                                  
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(15,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ TRUE                                                                   
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(16,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : TRUE                    /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(17,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ TRUE                    
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(18,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ TRUE                                        
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(19,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ TRUE                          /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(20,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ TRUE                    /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(21,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ TRUE                      
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(22,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ TRUE                                 
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(23,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ TRUE                                    /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(24,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ TRUE                    /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(25,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ TRUE                    
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ) /\ D_(26,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ,
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ TRUE                                                                                 
                                                                                                 
                                                                                                  
                                                                                                
                                                                                                                     
                                                                                                       
                                                                            
    ) /\ (
    /\ term \in [Replicas -> 0 .. MaxTerm]
    /\ leader \in [Replicas -> BOOLEAN]
    /\ commit \in [Replicas -> Nat] /\ applied \in [Replicas -> Nat] /\ synced \in [Replicas -> Nat]
    /\ support \in [Replicas -> SUBSET Replicas] /\ fort \in [Replicas -> SUBSET Replicas]
    /\ \A r \in Replicas : applied[r] <= commit[r] /\ commit[r] <= Len(log[r])
    /\ \A r \in Replicas : haltAt[r] <= Len(log[r])
    /\ out \in [Replicas -> BOOLEAN] /\ dead \subseteq Replicas /\ reported \subseteq CurPlan
    /\ \A r \in Replicas : gone[r] => out[r]
    /\ heard \in [Replicas -> SUBSET Replicas] /\ lost \subseteq Replicas /\ nolog \subseteq Replicas
    /\ ask \in [Replicas -> [late: [on: BOOLEAN, t: 0 .. MaxTerm, lt: 0 .. MaxTerm, n: Nat],
                             ans: [Replicas -> [got: BOOLEAN, log: BOOLEAN, h: SUBSET Replicas]],
                             fenced: SUBSET Replicas, fresh: SUBSET Replicas, nl: SUBSET Replicas,
                             me: BOOLEAN, bad: BOOLEAN, prev: SUBSET Replicas, refused: BOOLEAN,
                             old: [on: BOOLEAN, t: 0 .. MaxTerm, lg: Seq([t: 0 .. MaxTerm, cfg: [in: SUBSET Replicas,
                                   out: SUBSET Replicas, lrn: SUBSET Replicas], fen: SUBSET Replicas]),
                                   c: Nat, h: SUBSET Replicas, o: BOOLEAN]]]
    ))
                                                                            

\* Two logs that hold an entry of one term at one index hold the same entries up to it.
LogMatching ==
    \A r, s \in Replicas :
        LET K == {k \in 1 .. Min({Len(log[r]), Len(log[s])}) : (D_(27,
                                                               log[r][k].t = log[s][k].t
                                                               ,
                                                               TRUE                     
                                                               ) /\ (
                                                               log[r][k].t = log[s][k].t
                                                               ))
                                                                                        }
        IN K # {} => SubSeq(log[r], 1, Max(K)) = SubSeq(log[s], 1, Max(K))

\* At most one leader per term.
AtMostOneLeader == \A a, b \in elected : a[1] = b[1] => a[2] = b[2]

\* Committed entries are never lost: a leader of a later term holds every one.
CommittedNeverLost ==
    (D_(32,
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        Leads(r) /\ chosen[k].t < term[r] => k <= Len(log[r]) /\ log[r][k] = chosen[k].e
    ,
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        TRUE     /\ chosen[k].t < term[r] => k <= Len(log[r]) /\ log[r][k] = chosen[k].e
    ) /\ D_(33,
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        Leads(r) /\ chosen[k].t < term[r] => k <= Len(log[r]) /\ log[r][k] = chosen[k].e
    ,
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        Leads(r) /\ TRUE                  => k <= Len(log[r]) /\ log[r][k] = chosen[k].e
    ) /\ D_(34,
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        Leads(r) /\ chosen[k].t < term[r] => k <= Len(log[r]) /\ log[r][k] = chosen[k].e
    ,
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        Leads(r) /\ chosen[k].t < term[r] => TRUE             /\ log[r][k] = chosen[k].e
    ) /\ D_(35,
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        Leads(r) /\ chosen[k].t < term[r] => k <= Len(log[r]) /\ log[r][k] = chosen[k].e
    ,
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        Leads(r) /\ chosen[k].t < term[r] => k <= Len(log[r]) /\ TRUE                   
    ) /\ (
    \A r \in Replicas, k \in 1 .. Len(chosen) :
        Leads(r) /\ chosen[k].t < term[r] => k <= Len(log[r]) /\ log[r][k] = chosen[k].e
    ))
                                                                                        

\* Every replica's committed entries are the group's.
CommittedAgree ==
    (D_(36,
    \A r \in Replicas : \A k \in 1 .. commit[r] : k <= Len(chosen) /\ log[r][k] = chosen[k].e
    ,
    \A r \in Replicas : \A k \in 1 .. commit[r] : TRUE             /\ log[r][k] = chosen[k].e
    ) /\ D_(37,
    \A r \in Replicas : \A k \in 1 .. commit[r] : k <= Len(chosen) /\ log[r][k] = chosen[k].e
    ,
    \A r \in Replicas : \A k \in 1 .. commit[r] : k <= Len(chosen) /\ TRUE                   
    ) /\ (
    \A r \in Replicas : \A k \in 1 .. commit[r] : k <= Len(chosen) /\ log[r][k] = chosen[k].e
    ))
                                                                                             

\* No replica becomes a voter before it holds what the leader had committed a heartbeat earlier,
\* but one whose log was lost after its leader learned what it held, while it has not started
\* again: the leader learns of the loss from nothing but the replica, which neither votes nor
\* answers until then.
VotersCaughtUp == early \subseteq lost \cap nolog

\* A voter's report that it applied the leave holds across a restart: its commit index
\* never falls back below the leave. One whose log was lost starts on an empty log, whose
\* configuration is the base; that it leads none before the plan's is AtMostOneLeader's and
\* CommittedNeverLost's to check, as a leader of it would lack the committed leave. That leaves
\* nothing unchecked only while no configuration combines crashes or deaths with wipes: one that
\* does needs a report that ends with the log that made it.
ReportsHold == \A r \in reported \ lost : Left(ConfAt(log[r], commit[r]))

\* A replica deletes its state only once a committed configuration lacks it.
ChosenConf == ConfOf([k \in 1 .. Len(chosen) |-> chosen[k].e])
DeletesOnlyRemoved == \A r \in Replicas : gone[r] => r \notin Members(ChosenConf)

\* A replica the group removed never joins it again: it may have learned its removal, and
\* then proposes, votes and hands off nothing.
ChosenConfAt(n) == ConfAt([k \in 1 .. Len(chosen) |-> chosen[k].e], n)
NoneReAdded ==
    (D_(41,
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        i < j /\ j < k /\ r \in Members(ChosenConfAt(i)) /\ r \notin Members(ChosenConfAt(j))
            => r \notin Members(ChosenConfAt(k))
    ,
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        TRUE  /\ j < k /\ r \in Members(ChosenConfAt(i)) /\ r \notin Members(ChosenConfAt(j))
            => r \notin Members(ChosenConfAt(k))
    ) /\ D_(42,
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        i < j /\ j < k /\ r \in Members(ChosenConfAt(i)) /\ r \notin Members(ChosenConfAt(j))
            => r \notin Members(ChosenConfAt(k))
    ,
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        i < j /\ TRUE  /\ r \in Members(ChosenConfAt(i)) /\ r \notin Members(ChosenConfAt(j))
            => r \notin Members(ChosenConfAt(k))
    ) /\ D_(43,
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        i < j /\ j < k /\ r \in Members(ChosenConfAt(i)) /\ r \notin Members(ChosenConfAt(j))
            => r \notin Members(ChosenConfAt(k))
    ,
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        i < j /\ j < k /\ TRUE                           /\ r \notin Members(ChosenConfAt(j))
            => r \notin Members(ChosenConfAt(k))
    ) /\ D_(44,
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        i < j /\ j < k /\ r \in Members(ChosenConfAt(i)) /\ r \notin Members(ChosenConfAt(j))
            => r \notin Members(ChosenConfAt(k))
    ,
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        i < j /\ j < k /\ r \in Members(ChosenConfAt(i)) /\ TRUE                             
            => r \notin Members(ChosenConfAt(k))
    ) /\ (
    \A r \in Replicas, i, j, k \in 0 .. Len(chosen) :
        i < j /\ j < k /\ r \in Members(ChosenConfAt(i)) /\ r \notin Members(ChosenConfAt(j))
            => r \notin Members(ChosenConfAt(k))
    ))
                                                

\* A replica learns its removal only once a committed configuration lacks it.
LearnsOnlyRemoved == \A r \in Replicas : out[r] => r \notin Members(ChosenConf)

\* A leader serves a lease read while it runs, its disk not hung, has not learned its removal, has
\* committed an entry of its term, and counts the support of a quorum of each half of its
\* applied configuration, itself included.
LeaseRead(i) ==
    /\ up[i] /\ leader[i]
    /\ HungEndsLease => ~Hung(i)
    /\ RemovedStopsLease => ~out[i]
    /\ commit[i] > 0 /\ log[i][commit[i]].t = term[i]
    /\ Quorum(AppliedConf(i), fort[i] \cup {i})

\* No two replicas serve lease reads at overlapping times.
OneLeaseReader == (D_(47,
                  \A i, j \in Replicas : LeaseRead(i) /\ LeaseRead(j) => i = j
                  ,
                  \A i, j \in Replicas : TRUE         /\ LeaseRead(j) => i = j
                  ) /\ D_(48,
                  \A i, j \in Replicas : LeaseRead(i) /\ LeaseRead(j) => i = j
                  ,
                  \A i, j \in Replicas : LeaseRead(i) /\ TRUE         => i = j
                  ) /\ (
                  \A i, j \in Replicas : LeaseRead(i) /\ LeaseRead(j) => i = j
                  ))
                                                                              

\* A lease read sees every committed entry.
LeaseReadsCurrent == \A i \in Replicas : LeaseRead(i) => Len(chosen) <= commit[i]

\* Every replica not down for good from the start makes its log and starts, the first alike and
\* the last, long after its peers elected a leader.
AllStart == <>(nolog \subseteq Stopped)

\* Each voter the plan adds starts, though a voter it replaces lost its log after running.
NewStarts == <>((Plan \ BaseVoters) \cap nolog = {})

\* A replica that a peer holding a log applied a fence of holds no log: the fence keeps a new log
\* refused. An old log that comes back (Restores) runs until the code's stop, which the model
\* leaves out, so this holds only where no lost log comes back.
FencedStayDown ==
    (D_(49,
    \A r \in Replicas : (\E p \in Replicas \ nolog : ~gone[p] /\ r \in Cleared(p)) => r \in nolog
    ,
    \A r \in Replicas : (\E p \in Replicas \ nolog : TRUE     /\ r \in Cleared(p)) => r \in nolog
    ) /\ D_(50,
    \A r \in Replicas : (\E p \in Replicas \ nolog : ~gone[p] /\ r \in Cleared(p)) => r \in nolog
    ,
    \A r \in Replicas : (\E p \in Replicas \ nolog : ~gone[p] /\ TRUE            ) => r \in nolog
    ) /\ (
    \A r \in Replicas : (\E p \in Replicas \ nolog : ~gone[p] /\ r \in Cleared(p)) => r \in nolog
    ))
                                                                                                 

\* Every replica that learned its removal is deleted.
RemovedDeleted == \A r \in Replicas : out[r] ~> gone[r]

\* With a voter down for good, the swap commits on the survivors.
SwapCommits == <>(ChosenConf = Conf(CurPlan, {}, {}))

\* A replica whose node is in maintenance ends up leading no term, while its peers run.
MovedOff == <>[](\A r \in Maintained : ~Leads(r))

\* After the swap, the group has a leader in the new configuration that has not halted, even
\* when the leader that commits the leave is the dropped voter or halts.
HasNewLeader == \E r \in CurPlan : Leads(r) /\ ~Halted(r) /\ AppliedConf(r) = Conf(CurPlan, {}, {})
NewLeader == <>[]HasNewLeader
=============================================================================
