package raftshard

import (
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"
)

// caughtUpLearner has the replacement net n's D, a learner, catch up from a snapshot while A holds
// no plan, so A, though it holds D's match, has swapped nothing.
func caughtUpLearner(n *testNet) *testNet {
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.r[rA].s.SetPlan(nil)
	n.snapshot(rA)
	for range 5 {
		n.heartbeat(rC)
	}
	if last, _ := n.r[rD].st.LastIndex(); last != n.r[rA].s.applied {
		n.t.Fatalf("D holds up to %d of A's %d", last, n.r[rA].s.applied)
	}
	return n
}

func (n *testNet) learnerSwappedIn(want bool) {
	c := n.conf(rA)
	if got := slices.Equal(sorted(c.Voters), []uint64{1, 2, 4}) && len(c.VotersOutgoing) == 0 && len(c.Learners) == 0; got != want {
		n.t.Fatalf("D swapped in %v, want %v: %+v", got, want, c)
	}
	if !want && !slices.Equal(c.Learners, []uint64{4}) {
		n.t.Fatalf("D left the learners: %+v", c)
	}
}

// D's node stops after D caught up; A, handed the plan again, holds the match D reported before,
// and swaps D in only once D accepts an append from it again, which A probes for in an idle group.
func TestSwapPromotesOnlyALearnerThatAnsweredSinceTheMark(t *testing.T) {
	n := caughtUpLearner(newReplaceNet(t, plants{}))
	n.r[rA].s.SetPlan(replacing)
	for range 5 {
		n.heartbeat(rC, rD)
	}
	n.learnerSwappedIn(false)
	for range 3 {
		n.heartbeat(rC)
	}
	n.learnerSwappedIn(true)
}

// D's log is wiped after D caught up: it answers A's heartbeats and rejects A's appends, as an
// empty log does, while A still holds D's old match. A swaps D in only once D accepts an append.
func TestSwapPromotesNoLearnerThatRejectsTheLeadersAppends(t *testing.T) {
	n := caughtUpLearner(newReplaceNet(t, plants{}))
	n.r[rA].s.SetPlan(replacing)
	term, match := n.term(rA), n.r[rA].s.applied
	for range 5 {
		n.heartbeat(rC, rD)
		n.recv(rA, rD, raftpb.Message{Type: raftpb.MsgHeartbeatResp, From: 4, To: 1, Term: term})
		n.recv(rA, rD, raftpb.Message{Type: raftpb.MsgAppResp, From: 4, To: 1, Term: term, Index: match, Reject: true})
		n.settleWithout(rC, rD)
	}
	n.learnerSwappedIn(false)
	for range 3 {
		n.heartbeat(rC)
	}
	n.learnerSwappedIn(true)
}

// While D's node is stopped, A gets two accepts that a delayed network could hand it after the
// mark: one short of the mark, and one at it from an earlier term. Neither swaps D in.
func TestSwapCountsNoStaleAccept(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.elect(rB)
	n.elect(rA)
	caughtUpLearner(n)
	n.r[rA].s.SetPlan(replacing)
	term, match := n.term(rA), n.r[rA].s.applied
	if term < 2 {
		t.Fatalf("A leads term %d, with no earlier term to send from", term)
	}
	for range 5 {
		n.heartbeat(rC, rD)
		n.recv(rA, rD, raftpb.Message{Type: raftpb.MsgAppResp, From: 4, To: 1, Term: term, Index: match - 1})
		n.recv(rA, rD, raftpb.Message{Type: raftpb.MsgAppResp, From: 4, To: 1, Term: term - 1, Index: match})
		n.settleWithout(rC, rD)
	}
	n.learnerSwappedIn(false)
}
