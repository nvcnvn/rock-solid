package raftshard

import (
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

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

// A leader of a joint configuration whose node is in maintenance hands its leadership to a voter
// of the incoming half, never to one only the outgoing half holds, which the leave removes.
func TestALeaderInMaintenanceHandsOffToAnIncomingVoter(t *testing.T) {
	n := jointNet(t, plants{})
	n.leases(rA, rC, rD)
	n.campaign(rA)
	n.settleKeeping(func(e envelope) bool {
		m, raft := n.message(e)
		return !raft || e.to != rA || m.Type != raftpb.MsgAppResp || m.Index < leaveAt
	})
	if c := n.conf(rA); len(c.VotersOutgoing) == 0 || n.leaderOf(rA) != rA {
		t.Fatalf("A is not leading the joint configuration: %+v", c)
	}
	for i := range 4 {
		n.r[i].s.SetMaintenance([]uint32{rA, rB})
	}
	n.call(rA, func(ctx *core.Context, out *Output) { n.r[rA].s.ready(ctx, out) })
	if got := n.r[rA].s.handedTo; got != n.r[rD].s.cfg.ID {
		t.Fatalf("A handed its leadership to %d, not D", got)
	}
}

// A leader in maintenance hands its leadership only to a voter whose node it holds a lease from,
// so a down node's replica never takes a transfer that would stall proposals an election timeout.
func TestALeaderInMaintenanceHandsOffOnlyToAVoterItHoldsALeaseFrom(t *testing.T) {
	n := newNet(t, 3, 1)
	n.leases(0, 2)
	n.elect(0)
	for i := range 3 {
		n.r[i].s.SetMaintenance([]uint32{0})
	}
	n.call(0, func(ctx *core.Context, out *Output) { n.r[0].s.ready(ctx, out) })
	if got := n.r[0].s.handedTo; got != n.r[2].s.cfg.ID {
		t.Fatalf("replica 0 handed its leadership to %d, not replica 2, the one it holds a lease from", got)
	}
}
