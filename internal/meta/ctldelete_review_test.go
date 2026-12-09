package meta

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"
)

// TestADeletedVoterCutOffForAMinuteIsStillCommittedDeleted: of A, B and C, the plan swaps D in for
// follower C. C's deletion is durable but its notices are lost, then C is cut off from every peer
// for 70 s, as a flapping link of the node being replaced does. If it exits meanwhile (status 3),
// its service manager does not start it again. The network heals: the group must still commit C
// deleted, or every voter that asks afterwards waits on C for good; E, a new voter with no log,
// then asks and must start.
func TestADeletedVoterCutOffForAMinuteIsStillCommittedDeleted(t *testing.T) {
	r := newHostGroupWith(t, 5, ctlLogConfig(), func(r *hostRun) {
		r.boot = raftpb.ConfState{Voters: []uint64{1, 2, 3}}
		r.fresh[3], r.fresh[4], r.leasing, r.failing = true, true, true, true
		r.down[4] = true
	})
	l := r.controlled()
	dropped := (l + 1) % 3
	var plan []uint64
	for i := range 3 {
		if i != dropped {
			plan = append(plan, uint64(i)+1)
		}
	}
	plan = append(plan, 4)
	r.pass = func(w *hostWork) bool {
		in := w.a.Msg.Inline()
		return w.from != dropped || len(in) <= kindAt || in[kindAt] != KindDeleted
	}
	if err := r.hs[l].Control().SetShardMap(ctlPlan(plan...)); err != nil {
		t.Fatal(err)
	}
	for range 600 {
		if r.run(StepInterval); r.hs[dropped].del.durable {
			break
		}
	}
	if !r.hs[dropped].del.durable || r.deleted(dropped) {
		t.Fatalf("C's deletion durable %v, stopped %v", r.hs[dropped].del.durable, r.deleted(dropped))
	}
	r.pass = func(w *hostWork) bool { return w.from != dropped && w.at != dropped }
	r.run(70 * reportInterval)
	if r.deleted(dropped) {
		r.down[dropped] = true
	}
	r.pass = nil
	node := voterNode(uint64(dropped) + 1).Node
	if !r.committedDeleted(node, plan) {
		t.Errorf("C, cut off for 70 s after its deletion was durable, is never committed deleted (stopped: %v)", r.deleted(dropped))
	}
	r.lose(4, 71)
	r.down[4] = false
	r.ask0(4)
	r.run(10 * AskInterval)
	if r.hs[4] == nil {
		t.Fatalf("E, a new voter, never started: waiting on %v (C is node %d)", r.asks[4].Waiting(nil), node)
	}
}
