package raftshard

import (
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lease"
)

// A leader steps down on a vote of the next term, its round in flight, and answers its
// followers' asks as gone up to that term, which its storage does not hold yet. The round fails
// for room and the replica starts again in place at its durable term, campaigns for the term it
// named and wins it. A late gone naming that term must end no support the new leadership counts,
// as "an answer delivered late ends no later term" promises for every other gone.
func TestALateGoneNamingATermNotYetDurableEndsNoSupportOfThatTermLedAfterARestartInPlace(t *testing.T) {
	n := newNet(t, 3, 1)
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	term := n.term(0)
	r := n.r[0]
	durable := r.st.HardState().Term
	n.recv(0, 2, n.challenge(raftpb.MsgVote, 2, 0, ""))
	if st := r.s.rn.BasicStatus(); st.RaftState != raft.StateFollower || st.Term != term+1 || r.flush == 0 || durable != term {
		t.Fatalf("0 is %v at term %d, round %d, durable term %d", st.RaftState, st.Term, r.flush, durable)
	}
	for _, from := range []int{1, 2} {
		ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: uint32(from)}}
		encodeFortify(testGroup, &fortify{kind: kindAsk, from: uint64(from) + 1, to: 1}, &ev.Msg)
		n.event(0, ev)
	}
	var held []envelope
	for _, e := range n.inbox {
		if e.from == 0 && n.isGone(e) {
			held = append(held, e)
		}
	}
	n.inbox = n.inbox[:0]
	if len(held) != 2 {
		t.Fatalf("0 answered %d asks gone", len(held))
	}
	old := r.s
	cfg := testConfig(len(n.r), 0, r.st, n.seed)
	cfg.Holder, cfg.Grantor = r.holder, r.grantor
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.s, r.flush = s, 0
	n.call(0, func(ctx *core.Context, out *Output) {
		s.Start(ctx, out)
		s.Restarted(old)
	})
	if n.term(0) != term {
		t.Fatalf("0 started again at term %d, want %d", n.term(0), term)
	}
	n.elect(0)
	for ms := 0; !(n.leaderOf(0, 1, 2) == 0 && n.leaseRead(0)); ms += 10 {
		if ms > 5_000 {
			t.Fatalf("0 did not lead again with a lease: leader %d term %d", n.leaderOf(0, 1, 2), n.term(0))
		}
		n.renewAll()
		n.advance(TickInterval)
		n.settle()
	}
	if n.term(0) != term+1 {
		t.Fatalf("0 leads term %d, not the term %d its gone named", n.term(0), term+1)
	}
	t.Logf("0 leads term %d with a lease; delivering its %d gone answers naming term %d", n.term(0), len(held), term+1)
	n.inbox = append(n.inbox, held...)
	n.deliver(nil)
	toOld := func(e envelope) bool { return e.to != 0 }
	for ms := 0; ms < 10_000; ms += 10 {
		n.renewAll()
		n.advance(TickInterval)
		n.settleKeeping(toOld)
		if l := n.leaderOf(1, 2); l >= 0 && n.leaseRead(l) && n.leaseRead(0) {
			t.Fatalf("replicas 0 (term %d) and %d (term %d) both serve lease reads, %d ms after the late gone", n.term(0), l, n.term(l), ms)
		}
	}
}

// C, removed while it leads the joint configuration, cannot hand its leadership on, and A, B and D,
// which applied the leave, support its term. C's node deletes the replica and is reimaged: C boots
// at term 0 a voter of the first configuration and learns its removal again from a peer. Its gone
// answers must end the support of a term it led before the wipe, or A, B and D refuse every vote
// while C's node renews their leases, and the group has no leader.
func TestAReplicaRemovedAndReimagedFreesTheFollowersOfTheTermItLedBefore(t *testing.T) {
	n := outgoingNet(t, plants{}, lostTimeoutNow)
	n.r[rC].st = confStorage(raftpb.ConfState{Voters: []uint64{1, 2, 3}})
	n.start(rC, lease.Time{})
	for ms := 0; n.leaderOf(rA, rB, rD) < 0; ms += 10 {
		if ms > 20_000 {
			t.Fatalf("no replica of the plan leads 20 s after C's reimage: C removed %v at term %d, A supports term %d", n.r[rC].s.removed, n.term(rC), n.r[rA].s.support.term)
		}
		n.renewAll()
		n.advance(TickInterval)
		n.settle()
	}
	if n.leaderOf(rC) >= 0 {
		t.Fatal("C, removed and reimaged, leads")
	}
}
