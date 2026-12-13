package raftshard

import (
	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// stopped reports whether the election timer stands still: a follower ticks no election while it supports a leader or its node waits out its restart, and a halted replica ticks only while it leads.
func (s *Shard) stopped(ctx *core.Context) bool {
	st := s.rn.BasicStatus()
	if s.halted {
		return st.RaftState != raft.StateLeader
	}
	if st.RaftState != raft.StateFollower {
		return false
	}
	t := lease.Now(ctx)
	return s.cfg.Grantor.Waiting(t) || !s.plant.disloyal && s.supports(&st, t)
}

func (s *Shard) tick(ctx *core.Context, out *Output) {
	n := (ctx.Now - s.base) / TickInterval
	s.base += n * TickInterval
	if n > 0 && s.stopped(ctx) {
		n = 0
	}
	// A replica that does not lead counts no tick while its own round is in flight: a candidate's
	// votes each wait on its round and then the voter's, so with rounds near a second its election
	// would time out before they came back, and a group whose every disk is that slow, once without
	// a leader, would never elect one.
	st := s.rn.BasicStatus()
	if st.Lead != 0 {
		s.lost, s.campaign = 0, 0
	} else if st.RaftState == raft.StateCandidate && st.Term > s.campaign {
		if s.campaign != 0 {
			s.lost++
		}
		s.campaign = st.Term
	}
	if s.round == 0 || st.RaftState == raft.StateLeader {
		shift := 0
		if st.RaftState != raft.StateLeader {
			shift = min(s.lost, maxLostShift)
		}
		s.slack += min(n, maxTicks)
		for range s.slack >> shift {
			s.rn.Tick()
		}
		s.slack &= 1<<shift - 1
	}
	if s.round != 0 {
		s.waited += min(n, maxTicks)
		if s.hung() && !s.plant.hungKeepsLease {
			s.ended = s.Term()
		}
	}
	s.reportSnapshots(ctx.Now)
	if s.base+TickInterval != s.armed {
		s.arm(out)
	}
}

// hung reports whether this replica leads with its round in flight past its hang threshold, its disk hung while its node renews its followers' grants: it ended its
// lease for the term, asks no follower to fortify it, and answers an ask about it as gone, so its
// followers elect another leader.
func (s *Shard) hung() bool {
	return s.round != 0 && s.waited >= s.hungAfter() && s.rn.BasicStatus().RaftState == raft.StateLeader
}

func (s *Shard) hungAfter() core.Tick { return HungTicks << s.hangs }

// RoundWait reports how long the round in flight has waited, in loop time credited, 0 for none, and how long a leader's may wait before it takes its disk for hung.
func (s *Shard) RoundWait() (waited, hungAfter core.Tick) {
	return s.waited * TickInterval, s.hungAfter() * TickInterval
}

func (s *Shard) arm(out *Output) {
	s.armed = s.base + TickInterval
	out.Actions = append(out.Actions, core.Action{Kind: core.ActSetTimer, Timer: s.cfg.Timer, At: s.armed})
}
