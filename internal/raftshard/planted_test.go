package raftshard

import (
	"math"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// tryCampaign has replica i campaign, without settling the group.
func (n *testNet) tryCampaign(i int) {
	n.call(i, func(ctx *core.Context, out *Output) {
		if err := n.r[i].s.rn.Campaign(); err != nil {
			n.t.Fatal(err)
		}
		n.r[i].s.ready(ctx, out)
	})
}

func (n *testNet) leads(i int) bool {
	return n.r[i].s.rn.BasicStatus().RaftState == raft.StateLeader
}

// The voter model's neg-no-epoch-bump: a leader cut off past its followers' grants, whose node then has leases from
// theirs again, holds them under a later support epoch than its fortifications name, so it reads nothing beside the
// leader they elected meanwhile. One that counts a fortification under whatever epoch its lease now runs does.
func TestALeaderWhoseLeasesLapsedAndCameBackReadsNothingBesideTheNext(t *testing.T) {
	for _, plant := range []bool{false, true} {
		n := newNet(t, 3, 1)
		n.r[0].s.plant.noEpochBump = plant
		n.leases(0, 1, 2)
		n.elect(0)
		if !n.leaseRead(0) {
			t.Fatal("no lease read once fortified")
		}
		n.lapse(1, nil)
		n.lapse(2, nil)
		cut := func(e envelope) bool { return e.from != 0 && e.to != 0 }
		n.leases(1, 2)
		n.tryCampaign(1)
		n.settleKeeping(cut, 0)
		for end := n.now + lease.DefaultConfig.Lease/2; n.now < end && !n.leaseRead(1); {
			n.renew(1, 2)
			n.advance(HeartbeatTick*TickInterval, 1, 2)
			n.settleKeeping(cut, 0)
		}
		if !n.leaseRead(1) || !n.leads(0) {
			t.Fatalf("the next leader reads on its lease %v, the cut-off one still leads %v: want both", n.leaseRead(1), n.leads(0))
		}
		// Not leases, which steps the clock back, to where the lapsed grants still ran.
		for range 2 {
			n.renew(0, 1)
			n.renew(0, 2)
			n.renew(1, 2)
			n.now += lease.DefaultConfig.RateGap
		}
		if !n.leaseRead(1) || n.leaseRead(0) != plant {
			t.Errorf("plant %v: lease reads of the cut-off leader %v, of the next %v", plant, n.leaseRead(0), n.leaseRead(1))
		}
	}
}

// A new leader that has not committed an entry of its term may not know that the last leader committed what it did, so
// it reads nothing before. One that does reads without a write that was acknowledged.
func TestANewLeaderReadsNothingBeforeItsTermsEntryCommits(t *testing.T) {
	for _, plant := range []bool{false, true} {
		n := newNet(t, 3, 1)
		n.r[1].s.plant.uncommitted = plant
		n.leases(0, 1, 2)
		n.elect(0)
		n.propose(0, []byte("acknowledged"))
		// The followers hold the entry and answer, but hear of no commit.
		n.settleKeeping(func(e envelope) bool {
			m, isRaft := n.message(e)
			return !isRaft || e.from != 0 || m.Commit <= m.Index && len(m.Entries) > 0
		})
		if !n.committed(0, "acknowledged") || n.committed(1, "acknowledged") {
			t.Fatalf("applied by the old leader %v, by the next %v: want the first alone", n.committed(0, "acknowledged"), n.committed(1, "acknowledged"))
		}
		n.lapse(1, nil)
		n.lapse(2, nil)
		n.leases(1, 2)
		n.tryCampaign(1)
		// The next leader is fortified, but no answer to its appends arrives.
		held := func(e envelope) bool {
			typ, isRaft := n.typeOf(e)
			return e.from != 0 && e.to != 0 && !(isRaft && typ == raftpb.MsgAppResp)
		}
		read := false
		for end := n.now + lease.DefaultConfig.Lease/2; n.now < end && !read; {
			n.settleKeeping(held, 0)
			read = n.leaseRead(1)
			n.renew(1, 2)
			n.advance(HeartbeatTick*TickInterval, 1, 2)
		}
		if !n.leads(1) || n.committed(1, "acknowledged") {
			t.Fatalf("the next leader leads %v and applied the write %v: want it leading without it", n.leads(1), n.committed(1, "acknowledged"))
		}
		if read != plant {
			t.Errorf("plant %v: the next leader reads without the acknowledged write: %v", plant, read)
		}
		n.settleKeeping(func(e envelope) bool { return e.from != 0 && e.to != 0 }, 0)
		n.heartbeat(0)
		if !n.leaseRead(1) || !n.committed(1, "acknowledged") {
			t.Errorf("plant %v: once its entry commits the next leader reads %v, with the write %v", plant, n.leaseRead(1), n.committed(1, "acknowledged"))
		}
	}
}

// Two replicas campaign in one term, neither hearing the other. The third votes for one of them; one that votes for
// both elects two leaders.
func TestTwoCandidatesOfOneTermAreNotBothElected(t *testing.T) {
	for _, plant := range []bool{false, true} {
		n := newNet(t, 3, 1)
		n.r[2].s.plant.voteEveryone = plant
		n.tryCampaign(0)
		n.tryCampaign(1)
		n.settleKeeping(func(e envelope) bool { return e.from == 2 || e.to == 2 })
		both := n.leads(0) && n.leads(1) && n.term(0) == n.term(1)
		if !n.leads(0) && !n.leads(1) {
			t.Fatalf("plant %v: neither candidate leads, in terms %d and %d", plant, n.term(0), n.term(1))
		}
		if both != plant {
			t.Errorf("plant %v: both candidates lead term %d: %v", plant, n.term(0), both)
		}
	}
}

// The seeded run's check of lease reads fails a leader that would serve one without an entry a leader applied: here one
// said to be applied that never was, so any leader's first lease read fails it.
func TestALeaseReadWithoutAnAppliedEntryFailsTheRun(t *testing.T) {
	c := newSimCluster(0, plants{})
	c.maxApplied = math.MaxUint64
	if !c.breaks(t, 0, invLeaseReadsCurrent) {
		t.Fatalf("the run broke no %q", invLeaseReadsCurrent)
	}
}
