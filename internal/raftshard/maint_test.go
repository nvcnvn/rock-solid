package raftshard

import (
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A leader whose node is in maintenance hands its leadership to a voter on a node that is not, and
// serves no lease read from when its MsgTimeoutNow leaves; with the transferKeepsLease plant it
// serves beside that voter until it hears the later term, which the voters model's
// neg-transfer-keeps-lease finds.
func TestALeaderInMaintenanceHandsOffToAVoterNotInIt(t *testing.T) {
	for _, plant := range []bool{false, true} {
		n := newNet(t, 3, 1)
		n.r[0].s.plant.transferKeepsLease = plant
		for i := range 3 {
			n.leases(i, (i+1)%3, (i+2)%3)
		}
		n.elect(0)
		term := n.term(0)
		for i := range 3 {
			n.r[i].s.SetMaintenance([]uint32{0, 1})
		}
		n.call(0, func(ctx *core.Context, out *Output) { n.r[0].s.ready(ctx, out) })
		both := false
		for range 20 {
			n.settleKeeping(func(e envelope) bool { return e.to != 0 })
			both = both || n.leaseRead(0) && n.leaseRead(2)
			n.advance(TickInterval)
		}
		if st := n.r[2].s.rn.BasicStatus(); st.RaftState != raft.StateLeader || st.Term != term+1 {
			t.Fatalf("plant %v: replica 2, the only voter off a node in maintenance, is %v in term %d, not leader of term %d", plant, st.RaftState, st.Term, term+1)
		}
		if both != plant {
			t.Errorf("plant %v: the old leader and the one it handed to both serve lease reads: %v", plant, both)
		}
		n.settle()
		if st := n.r[0].s.rn.BasicStatus(); st.RaftState == raft.StateLeader {
			t.Errorf("plant %v: replica 0 leads term %d once it heard the next", plant, st.Term)
		}
	}
}
