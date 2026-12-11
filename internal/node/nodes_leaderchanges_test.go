package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// On a running cluster, the control-plane leader's node stopping shows in explain group as one
// leader change at the new term above the old leader's, aged by the replicas that saw each.
func TestAControlPlaneFailoverIsOneLeaderChange(t *testing.T) {
	r := newNodesRun(t, 1, loopPlants{})
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.rep3()
	if err := r.settle(); err != nil {
		t.Fatal(err)
	}
	explain := func() *ops.GroupStatus {
		var in ops.Input
		for id := uint32(firstVoter); id < firstStore+uint32(len(devicesOn)); id++ {
			in.Reads = append(in.Reads, r.read(id))
		}
		d, err := ops.Assess(&in).ExplainDoc("group", "control-plane")
		if err != nil || d.Group == nil {
			t.Fatalf("explain group control-plane: %v", err)
		}
		return d.Group
	}
	before := explain()
	if len(before.LeaderChanges) != 1 || before.LeaderChanges[0].Leader != before.Leader {
		t.Fatalf("before the failover the group gives leader %d and changes %+v", before.Leader, before.LeaderChanges)
	}
	old := r.leader()
	r.crash(uint32(old)+firstVoter, 3600*Interval, r.s.Time()+3600*Interval)
	if !r.until(60*Interval, func() bool { l := r.leader(); return l >= 0 && l != old }) {
		t.Fatal("no new control-plane leader")
	}
	r.until(5*Interval, func() bool { return false })
	after := explain()
	ch := after.LeaderChanges
	if len(ch) != 2 || ch[0].Leader != after.Leader || ch[0].Leader == before.Leader || ch[1] != (ops.LeaderChange{Term: before.LeaderChanges[0].Term, Leader: before.Leader, AgeUs: ch[1].AgeUs}) || ch[1].AgeUs <= ch[0].AgeUs || ch[0].Term <= ch[1].Term {
		t.Fatalf("after the failover from replica %d to %d the group gives changes %+v", before.Leader, after.Leader, ch)
	}
	t.Logf("changes %+v", ch)
}
