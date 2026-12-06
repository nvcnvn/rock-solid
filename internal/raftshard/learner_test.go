package raftshard

import (
	"slices"
	"testing"
)

// D catches up while A holds no plan, then its node stops; A, handed the plan again, holds a match
// D reported before it stopped, and swaps it in only once D answers.
func TestSwapPromotesOnlyALearnerThatAnsweredSinceTheMark(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.r[rA].s.SetPlan(nil)
	n.snapshot(rA)
	for range 5 {
		n.heartbeat(rC)
	}
	if last, _ := n.r[rD].st.LastIndex(); last != n.r[rA].s.applied {
		t.Fatalf("D holds up to %d of A's %d", last, n.r[rA].s.applied)
	}
	n.r[rA].s.SetPlan(replacing)
	for range 5 {
		n.heartbeat(rC, rD)
	}
	if c := n.conf(rA); !slices.Equal(c.Learners, []uint64{4}) || len(c.VotersOutgoing) != 0 {
		t.Fatalf("D promoted while its node is stopped: %+v", c)
	}
	for range 3 {
		n.heartbeat(rC)
	}
	if c := n.conf(rA); !slices.Equal(sorted(c.Voters), []uint64{1, 2, 4}) || len(c.VotersOutgoing) != 0 || len(c.Learners) != 0 {
		t.Fatalf("D not swapped in once it answered: %+v", c)
	}
}
