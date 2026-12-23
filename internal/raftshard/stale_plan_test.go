package raftshard

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// stalePlanReAdds has A swap D in for C under the plan that replaces C, then B lead holding the plan
// from before, as its node may after a control-plane failover, and reports whether the group adds
// C back.
func stalePlanReAdds(t *testing.T, p plants) bool {
	n := newReplaceNetOn(t, p, rB)
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.snapshot(rA)
	for range 5 {
		n.heartbeat(rC)
	}
	n.propose(rA, []byte("b"))
	n.settleWithout(rC)
	if c := n.conf(rB); !slices.Equal(sorted(c.Voters), []uint64{1, 2, 4}) || len(c.VotersOutgoing)+len(c.Learners) != 0 {
		t.Fatalf("B ends the swap in %+v", c)
	}
	n.r[rB].s.SetPlan([]Peer{{ID: 1, Node: core.NodeID{Node: 0}}, {ID: 2, Node: core.NodeID{Node: 1}}, {ID: 3, Node: core.NodeID{Node: 2}}})
	n.elect(rB)
	for range 5 {
		n.propose(rB, []byte("c"))
		n.heartbeat(rC)
	}
	return member(&n.r[rB].s.conf, 3)
}

// A leader whose plan is older than the configuration, which names a replica only a newer plan
// added, acts on none of it (voters model, PlanVersions).
func TestALeaderOnAStalePlanAddsBackNoRemovedReplica(t *testing.T) {
	if stalePlanReAdds(t, plants{}) {
		t.Fatal("B, on the plan from before C was replaced, added C back")
	}
}

// The stalePlan plant acts on any plan, so the stale leader adds back C, which already learned its removal.
func TestALeaderActingOnAStalePlanAddsBackARemovedReplica(t *testing.T) {
	if !stalePlanReAdds(t, plants{stalePlan: true}) {
		t.Fatal("B, planted to act on its stale plan, did not add C back")
	}
}

// droppedLearnerReturns has A add D as a learner under the plan that replaces C, then remove it under
// the next plan, which names E in its place, and B lead holding the plan that names D, before it
// hears of a change A makes after the removal, and reports whether the group adds D back.
func droppedLearnerReturns(t *testing.T, p plants) bool {
	const rE = 4
	n := newReplaceNetOf(t, 5, p, rA)
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD, rE)
	if c := n.conf(rB); !slices.Equal(c.Learners, []uint64{4}) {
		t.Fatalf("B holds %+v once A's plan names D, want D a learner", c)
	}
	n.r[rA].s.SetPlan([]Peer{{ID: 1, Node: core.NodeID{Node: 0}}, {ID: 2, Node: core.NodeID{Node: 1}}, {ID: 5, Node: core.NodeID{Node: rE}}})
	n.propose(rA, []byte("b"))
	removal := uint64(0)
	n.settleKeeping(func(e envelope) bool {
		if removal == 0 && !member(&n.r[rA].s.conf, 4) {
			removal = n.r[rA].s.applied
		}
		if e.from >= rC || e.to >= rC {
			return false
		}
		m, raft := n.message(e)
		return !raft || e.from != rA || removal == 0 || len(m.Entries) == 0 || m.Entries[len(m.Entries)-1].Index <= removal
	}, rC, rD, rE)
	if c := n.conf(rB); member(&c, 4) {
		t.Fatalf("B holds %+v once A's plan names E in D's place, want D removed", c)
	}
	n.r[rB].s.SetPlan(replacing)
	n.elect(rB)
	for range 5 {
		n.propose(rB, []byte("c"))
		n.heartbeat(rD, rE)
	}
	if n.leaderOf(rB) < 0 {
		t.Fatal("B does not lead")
	}
	return member(&n.r[rB].s.conf, 4)
}

// A leader adds the replicas its plan names before it removes a learner the plan dropped, so a leader
// still on the plan before finds that plan stale and never adds the learner back (voters model, AddsFirst).
func TestALeaderOnTheOlderPlanAddsBackNoDroppedLearner(t *testing.T) {
	if droppedLearnerReturns(t, plants{}) {
		t.Fatal("B, on the plan before, added back the learner D that A removed")
	}
}

// With the removeFirst plant A removes D while nothing shows the newer plan, so B, still on the older
// one, adds D back.
func TestRemovingADroppedLearnerFirstLetsAnOlderPlanAddItBack(t *testing.T) {
	if !droppedLearnerReturns(t, plants{removeFirst: true}) {
		t.Fatal("B did not add D back though A removed it before it added E")
	}
}
