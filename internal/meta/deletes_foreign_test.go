package meta

import "testing"

// A replica of a group above every ID a committed map held was never dropped by this control
// plane: a node reporting one holds a group of a control plane that lost its state or of another
// cluster, and no delete names it.
func TestAReplicaOfAGroupNoMapHeldIsNotDeleted(t *testing.T) {
	c := deleting(1, 2, 4)
	c.topGroup = 5
	reps := []ReplicaReport{{Group: 50, ID: 3, ConfIndex: 7, Voters: []uint64{1, 2, 3}}}
	if err := c.Heartbeat(1, &NodeReport{Node: 3, Replicas: reps}, &ControlOutput{}); err != nil {
		t.Fatal(err)
	}
	if d := deletes(c, true); len(d) != 0 {
		t.Fatalf("the leader deletes %v, a replica of a group no map it committed held", d)
	}
}
