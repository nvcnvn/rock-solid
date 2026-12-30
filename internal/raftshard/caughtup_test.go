package raftshard

import (
	"slices"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A leader is caught up while every other voter fortifies its term and holds the log to the
// index asked: not while one lacks an entry there, nor while one stops fortifying it.
func TestCaughtUpNeedsEveryVotersAppendsAndFortification(t *testing.T) {
	n := newNet(t, 3, 1)
	renew := func() {
		n.leases(0, 1, 2)
		n.leases(1, 0, 2)
		n.leases(2, 0, 1)
	}
	caught := func() bool {
		ctx := n.ctx(0)
		return n.r[0].s.CaughtUp(&ctx, n.r[0].s.Status().Commit)
	}
	renew()
	n.elect(0)
	for range 3 {
		renew()
		n.heartbeat()
	}
	if !caught() {
		t.Fatal("the leader is not caught up")
	}
	n.propose(0, []byte("x"))
	for range 4 {
		n.settleKeeping(func(e envelope) bool {
			k, ok := n.typeOf(e)
			return !ok || e.to != 2 || k != raftpb.MsgApp
		})
		renew()
		n.advance(HeartbeatTick * TickInterval)
	}
	if caught() {
		t.Fatal("caught up with a voter that lacks a committed entry")
	}
	for range 5 {
		n.settle()
		renew()
		n.heartbeat()
	}
	if !caught() {
		t.Fatal("not caught up once the voter took the entry")
	}
	n.now += 60_000_000
	n.leases(0, 1)
	if caught() {
		t.Fatal("caught up with a voter whose lease ran out")
	}
}

// A learner, which reports no check, holds no marker back, however far behind.
func TestCaughtUpWaitsForNoLearner(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rD)
	for range 3 {
		n.leases(rA, rB, rC)
		n.heartbeat(rD)
	}
	if c := n.conf(rA); len(c.Learners) != 1 {
		t.Fatalf("D is no learner: %+v", c)
	}
	ctx := n.ctx(rA)
	if !n.r[rA].s.CaughtUp(&ctx, n.r[rA].s.Status().Commit) {
		t.Fatal("not caught up beside a learner that is down")
	}
}

// A learner's node counts for nothing until the learner is a voter, which then is one not seen before.
func TestALearnersNodeIsNoVotersRestart(t *testing.T) {
	n := newReplaceNet(t, plants{})
	s := n.r[rA].s
	s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rD)
	n.leases(rA, rB, rC)
	if c := n.conf(rA); len(c.Learners) != 1 {
		t.Fatalf("D is no learner: %+v", c)
	}
	s.VoterRestarted()
	n.leases(rA, rB, rC, rD)
	if s.cfg.Holder.Run(core.NodeID{Node: rD}) == 0 || s.VoterRestarted() {
		t.Fatal("a learner's first grant is a voter's restart")
	}
	for range 50 {
		n.leases(rA, rB, rC, rD)
		n.leases(rD, rA, rB, rC)
		n.leases(rB, rA, rC, rD)
		n.heartbeat()
	}
	if c := n.conf(rA); !slices.Contains(c.Voters, 4) {
		t.Fatalf("D is no voter: %+v", c)
	}
	if !s.VoterRestarted() || s.VoterRestarted() {
		t.Fatal("a new voter is seen once")
	}
}
