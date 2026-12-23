package raftshard

import (
	"slices"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// reconcile has a leader that applied an entry of its term, with no configuration change in flight
// and none joint, propose the next change toward its plan, unless the plan is stale, until its node
// hands it a newer one. A leader never removes itself: one the
// plan drops hands its leadership to a planned voter once one is ready, and until a planned voter
// exists it adds and swaps in the planned replicas for the other dropped voters. A leader that
// learned its removal proposes nothing and, once an entry of its term committed, hands its
// leadership to a caught-up planned voter, joint or not: it holds the leave unapplied, so it stays
// joint. A learner counts as caught up once it
// holds every entry committed by mark, the commit index of at most a heartbeat ago: one held to
// the current commit index never catches up under steady writes over a slower link. It is promoted
// only once it accepted an append up to the mark since the mark was taken, which the leader probes
// each caught-up learner for: a match the leader learned before the learner's node stopped, or lost
// its log, would make a voter that is down, and a heartbeat's answer says nothing of the log.
func (s *Shard) reconcile(ctx *core.Context) {
	now := ctx.Now
	if len(s.plan) == 0 && s.leave == 0 || s.settled() {
		return
	}
	st := s.rn.BasicStatus()
	if now >= s.markAt {
		s.mark, s.markAt, s.answered = st.Commit, now+HeartbeatTick*TickInterval, s.answered[:0]
		if st.RaftState == raft.StateLeader {
			s.rn.WithProgress(func(id uint64, _ raft.ProgressType, pr tracker.Progress) {
				// etcd-raft sends a caught-up follower in StateReplicate no append while the group
				// is idle; in StateProbe its next heartbeat answer draws one.
				if pr.IsLearner && pr.State == tracker.StateReplicate && pr.Match >= st.Commit {
					s.rn.ReportUnreachable(id)
				}
			})
		}
	}
	if st.RaftState != raft.StateLeader || s.committed != st.Term {
		return
	}
	if s.removed {
		s.transfer(st, lease.Now(ctx))
		return
	}
	if s.confTerm == st.Term || len(s.conf.VotersOutgoing) != 0 || s.stale() && !s.plant.stalePlan {
		return
	}
	if !s.planned(s.cfg.ID) && slices.ContainsFunc(s.conf.Voters, s.planned) {
		s.transfer(st, lease.Now(ctx))
		return
	}
	caughtUp := s.mark
	if s.plant.current {
		caughtUp = st.Commit
	}
	if cc, ok := s.change(caughtUp); ok && s.rn.ProposeConfChange(cc) == nil {
		s.confTerm = st.Term
		if s.plant.oneAtATime && cc.Changes[0].Type == raftpb.ConfChangeAddLearnerNode {
			s.proposeAhead(cc.Changes[0].NodeID)
		}
	}
}

// proposeAhead is the oneAtATime plant: the swap of learner for a dropped voter, and the leave,
// proposed behind the learner's addition before it applies.
func (s *Shard) proposeAhead(learner uint64) {
	d := slices.IndexFunc(s.conf.Voters, func(id uint64) bool { return id != s.cfg.ID && !s.planned(id) })
	if d < 0 {
		return
	}
	_ = s.rn.ProposeConfChange(raftpb.ConfChangeV2{Changes: []raftpb.ConfChangeSingle{{Type: raftpb.ConfChangeRemoveNode, NodeID: s.conf.Voters[d]}, {Type: raftpb.ConfChangeAddNode, NodeID: learner}}})
	_ = s.rn.ProposeConfChange(raftpb.ConfChangeV2{})
}

// settled reports whether the applied configuration is the plan: its voters, no learner, not joint.
// Most groups are, so a Ready costs them a few comparisons.
func (s *Shard) settled() bool {
	if len(s.conf.Learners)+len(s.conf.VotersOutgoing) != 0 || len(s.conf.Voters) != len(s.plan) {
		return false
	}
	return !slices.ContainsFunc(s.conf.Voters, func(id uint64) bool { return !s.planned(id) })
}

// stale reports whether the configuration holds a replica the plan does not know: one above every
// ID the plan names, which only a newer plan hands out, since each plan that changes the voters
// names a replica above every ID before it. An earlier leader acted on that newer plan, and acting
// on this one could add back a replica it removed, which may have learned its removal.
func (s *Shard) stale() bool {
	var top uint64
	for _, p := range s.plan {
		top = max(top, p.ID)
	}
	for _, ids := range [...][]uint64{s.conf.Voters, s.conf.VotersOutgoing, s.conf.Learners, s.conf.LearnersNext} {
		for _, id := range ids {
			if id > top {
				return true
			}
		}
	}
	return false
}

func (s *Shard) planned(id uint64) bool {
	return slices.ContainsFunc(s.plan, func(p Peer) bool { return p.ID == id })
}

// change is the next configuration change toward the plan: add a planned replica the configuration
// lacks as a learner; remove a learner the plan dropped, once every planned replica is a member, so
// the configuration shows a leader on an older plan stale before anything is removed; swap a learner holding every entry up
// to commit, and that accepted an append up to the mark since it was taken, for a voter the plan dropped, or promote it if none; remove a voter the plan
// dropped once every planned replica votes.
func (s *Shard) change(commit uint64) (raftpb.ConfChangeV2, bool) {
	planned := s.planned
	one := func(t raftpb.ConfChangeType, id uint64) raftpb.ConfChangeV2 {
		return raftpb.ConfChangeV2{Changes: []raftpb.ConfChangeSingle{{Type: t, NodeID: id}}}
	}
	dropped := slices.IndexFunc(s.conf.Learners, func(id uint64) bool { return !planned(id) })
	if dropped >= 0 && s.plant.removeFirst {
		return one(raftpb.ConfChangeRemoveNode, s.conf.Learners[dropped]), true
	}
	for _, p := range s.plan {
		if !member(&s.conf, p.ID) {
			t := raftpb.ConfChangeAddLearnerNode
			if s.plant.voterFirst {
				t = raftpb.ConfChangeAddNode
			}
			cc := one(t, p.ID)
			cc.Context = encodeNode(p.Node)
			return cc, true
		}
	}
	if dropped >= 0 {
		return one(raftpb.ConfChangeRemoveNode, s.conf.Learners[dropped]), true
	}
	dropped = slices.IndexFunc(s.conf.Voters, func(id uint64) bool { return id != s.cfg.ID && !planned(id) })
	var ready uint64
	s.rn.WithProgress(func(id uint64, _ raft.ProgressType, pr tracker.Progress) {
		if ready == 0 && pr.IsLearner && (pr.Match >= commit && slices.Contains(s.answered, id) || s.plant.eager) {
			ready = id
		}
	})
	switch {
	case ready != 0 && dropped >= 0:
		cc := one(raftpb.ConfChangeRemoveNode, s.conf.Voters[dropped])
		cc.Changes = append(cc.Changes, raftpb.ConfChangeSingle{Type: raftpb.ConfChangeAddNode, NodeID: ready})
		return cc, true
	case ready != 0 && (!s.plant.growsNever || !planned(s.cfg.ID)):
		return one(raftpb.ConfChangeAddNode, ready), true
	case dropped >= 0 && len(s.conf.Learners) == 0:
		return one(raftpb.ConfChangeRemoveNode, s.conf.Voters[dropped]), true
	}
	return raftpb.ConfChangeV2{}, false
}

// lostLog reports a message that shows a replica lost the log it ran under, for the caller to drop.
// A heartbeat of this replica's term or later whose commit index, the leader's match for it, passes
// its log halts it for good under its ID, as a replica that may have voted under the lost log
// (LostLogFenced in models/voters); etcd-raft would panic. At a leader it is a rejection whose hint
// is below the sender's match, which etcd-raft would answer with the same append at once, round
// after round.
func (s *Shard) lostLog(m *raftpb.Message) bool {
	lost := false
	switch {
	case m.Type == raftpb.MsgHeartbeat:
		last, _ := s.cfg.Storage.LastIndex()
		if lost = m.Term >= s.rn.BasicStatus().Term && m.Commit > last; lost {
			s.Halt()
		}
	case m.Type == raftpb.MsgAppResp && m.Reject:
		s.rn.WithProgress(func(id uint64, _ raft.ProgressType, pr tracker.Progress) {
			lost = lost || id == m.From && m.RejectHint < pr.Match
		})
	}
	return lost
}
