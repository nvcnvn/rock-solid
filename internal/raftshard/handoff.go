package raftshard

import (
	"slices"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// target is a planned voter to hand leadership to, or 0: one this leader holds a loop-pair lease
// from, so its node runs, being sent appends and caught up as a learner must be. etcd-raft drops
// proposals while a transfer waits for its target to reach the leader's last index, so a down or
// lagging target would stall them; a caught-up one makes that wait about a round trip. A leader
// that learned its removal takes no proposals, so it needs no lease: it takes any replicating voter
// of the plan or of its applied configuration's incoming half, since its node may hand it no plan,
// even one whose lease is not valid yet, as in its node's restart wait. Without one, re-proposing
// its leave would cost it an entry and a round per round trip in a log that compacts no further.
func (s *Shard) target(t lease.Time) uint64 {
	return s.next(func(id uint64) bool {
		return s.removed && (s.planned(id) || slices.Contains(s.conf.Voters, id)) ||
			!s.removed && s.planned(id) && s.cfg.Holder.Valid(s.cfg.Peers[s.peer(id)].Node, t)
	})
}

// transfer has a leader with no transfer pending hand its leadership to its target after
// handedTo: one that cannot win, as a voter halted or cut off one way, fails its transfer after
// an election timeout, and the next try goes to another.
func (s *Shard) transfer(st raft.BasicStatus, t lease.Time) {
	if st.LeadTransferee != 0 {
		return
	}
	if id := s.target(t); id != 0 {
		s.handedTo = id
		s.rn.TransferLeader(id)
	}
}

// endTransfer has a leader that ended its lease in its term, as it sent MsgTimeoutNow in it and has
// no transfer pending since etcd-raft aborted it, or its round hung and is now durable, leave that
// term for the next and campaign at once. The MsgTimeoutNow may still arrive, and its target, still
// in the term it left in, would win the next one on votes that pass fortification: this replica
// serves lease reads only in a term past that one, won by a quorum that the target's campaign must
// then reach and cannot. A halted or removed leader serves none and hands its leadership on instead.
func (s *Shard) endTransfer() {
	st := s.rn.BasicStatus()
	if st.RaftState != raft.StateLeader || s.ended != st.Term || st.LeadTransferee != 0 || s.halted || s.removed {
		return
	}
	if s.plant.abortKeepsTerm {
		s.ended = 0
		return
	}
	// etcd-raft has no step-down: a message of a later term from no leader is how a leader learns
	// it no longer leads, and MsgForgetLeader does nothing else in a follower.
	_ = s.rn.Step(raftpb.Message{Type: raftpb.MsgForgetLeader, Term: st.Term + 1})
	_ = s.rn.Campaign()
}

// next is the first replicating voter that ok takes after handedTo in ID order, wrapping round, or 0.
func (s *Shard) next(ok func(id uint64) bool) uint64 {
	var first, next uint64
	s.rn.WithProgress(func(id uint64, _ raft.ProgressType, pr tracker.Progress) {
		if !s.replicating(id, &pr) || !ok(id) {
			return
		}
		if first == 0 {
			first = id
		}
		if next == 0 && id > s.handedTo {
			next = id
		}
	})
	if next == 0 {
		next = first
	}
	return next
}

// replicating reports whether peer id is a voter this leader sends appends to, holding every entry committed by mark.
func (s *Shard) replicating(id uint64, pr *tracker.Progress) bool {
	return id != s.cfg.ID && s.peer(id) >= 0 && !pr.IsLearner && pr.State == tracker.StateReplicate && pr.Match >= s.mark
}

// handOff has a halted leader with no transfer pending hand its leadership to the next replicating
// voter in ID order, at most once an election timeout: when every replica halts, each would
// otherwise hand it on as soon as it wins, a term and a durable hard state per round trip.
func (s *Shard) handOff(ctx *core.Context) {
	if !s.halted || s.gone() || ctx.Now < s.handAt || s.plant.haltedKeepsLeading {
		return
	}
	if st := s.rn.BasicStatus(); st.RaftState != raft.StateLeader || st.LeadTransferee != 0 {
		return
	}
	s.handAt = ctx.Now + ElectionTick*TickInterval
	if next := s.next(func(uint64) bool { return true }); next != 0 {
		s.handedTo = next
		s.rn.TransferLeader(next)
	}
}

// SetMaintenance takes the nodes an operator put in maintenance: a leader on one hands its
// leadership to a voter on another.
func (s *Shard) SetMaintenance(nodes []uint32) { s.maint = append(s.maint[:0], nodes...) }

// VoterRestarted reports whether a voter's node grants this replica's node leases under another run than at the last call,
// as after its process restarted, or for the first time.
func (s *Shard) VoterRestarted() bool {
	found := false
	for i := range s.cfg.Peers {
		p := &s.cfg.Peers[i]
		if !slices.Contains(s.conf.Voters, p.ID) {
			continue
		}
		if run := s.cfg.Holder.Run(p.Node); run != p.run {
			p.run, found = run, true
		}
	}
	return found
}

// LastIndex is the index of the last entry of this replica's log, the round in flight's included.
func (s *Shard) LastIndex() uint64 {
	if n := len(s.rd.Entries); n > 0 {
		return s.rd.Entries[n-1].Index
	}
	last, _ := s.cfg.Storage.LastIndex()
	return last
}

// CaughtUp reports whether every other voter fortifies this leader's term and holds its log to
// index, so an entry proposed now reaches each as an entry, not inside a snapshot, unless one falls behind again.
func (s *Shard) CaughtUp(ctx *core.Context, index uint64) bool {
	term, t := s.Term(), lease.Now(ctx)
	all := true
	s.rn.WithProgress(func(id uint64, _ raft.ProgressType, pr tracker.Progress) {
		if id != s.cfg.ID && !pr.IsLearner {
			all = all && pr.Match >= index && s.fortifies(s.peer(id), term, t)
		}
	})
	return all
}

// moveOff has a leader whose node is in maintenance, with no transfer pending, hand its leadership
// to the next replicating voter of its configuration's incoming half on a node that is not, and
// whose lease it holds, so the node leads nothing once it stops; etcd-raft sends the MsgTimeoutNow
// once the target holds its whole log, as the voters model's Transfer has it, halted or removed
// alike: handOff and transfer, run first, leave it a transfer pending whenever they start one.
func (s *Shard) moveOff(ctx *core.Context) {
	if s.gone() || !s.maintained(s.cfg.ID) {
		return
	}
	if st := s.rn.BasicStatus(); st.RaftState != raft.StateLeader || st.LeadTransferee != 0 {
		return
	}
	t := lease.Now(ctx)
	if id := s.next(func(id uint64) bool {
		return slices.Contains(s.conf.Voters, id) && !s.maintained(id) && s.cfg.Holder.Valid(s.cfg.Peers[s.peer(id)].Node, t)
	}); id != 0 {
		s.handedTo = id
		s.rn.TransferLeader(id)
	}
}

// maintained reports whether replica id's node is in maintenance.
func (s *Shard) maintained(id uint64) bool {
	i := s.peer(id)
	return i >= 0 && slices.Contains(s.maint, s.cfg.Peers[i].Node.Node)
}
