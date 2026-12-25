package raftshard

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A follower fortifies its leader's new term while the round that raises its own term is in
// flight; the round fails and the follower starts again in place at the lower term its storage
// holds. Kept by Restarted, its support still refuses a challenger's vote while the leader reads
// on its lease: its node's grant backs that lease whatever term the follower is back at.
// One whose support a restart in place forgets grants it (the voter model's neg-reset-forgets-support).
func TestAFollowerRestartedBelowTheTermItFortifiedRefusesVotes(t *testing.T) {
	for _, forgets := range []bool{false, true} {
		restartedBelow(t, forgets)
	}
}

func restartedBelow(t *testing.T, forgets bool) {
	n := newNet(t, 3, 1)
	n.leases(0, 1, 2)
	durable := n.r[1].st.HardState().Term
	n.call(0, func(ctx *core.Context, out *Output) {
		if err := n.r[0].s.rn.Campaign(); err != nil {
			t.Fatal(err)
		}
		n.r[0].s.ready(ctx, out)
	})
	for range 50 {
		n.deliver(nil)
		for _, i := range []int{0, 2} {
			if n.r[i].flush != 0 {
				n.durable(i)
			}
		}
		n.advance(TickInterval)
	}
	r := n.r[1]
	if term := n.term(0); r.s.support.term != term || term <= durable || r.flush == 0 || r.st.HardState().Term != durable {
		t.Fatalf("follower supports term %d of a leader in %d, with round %d in flight over durable term %d", r.s.support.term, term, r.flush, r.st.HardState().Term)
	}
	n.deliver(func(envelope) bool { return false })
	old := r.s
	cfg := testConfig(len(n.r), 1, r.st, n.seed)
	cfg.Holder, cfg.Grantor = r.holder, r.grantor
	s, err := newShard(cfg, plants{restartForgetsSupport: forgets})
	if err != nil {
		t.Fatal(err)
	}
	r.s, r.flush = s, 0
	n.call(1, func(ctx *core.Context, out *Output) {
		s.Start(ctx, out)
		s.Restarted(old)
	})
	if n.term(1) != durable || !n.leaseRead(0) {
		t.Fatalf("restarted at term %d (durable %d); the leader reads on its lease %v", n.term(1), durable, n.leaseRead(0))
	}
	m := n.challenge(raftpb.MsgVote, 2, 1, "")
	m.Term = n.term(0) + 1
	sent := n.recv(1, 2, m)
	if forgets {
		if r.flush != 0 {
			sent = append(sent, n.durable(1)...)
		}
		if count(sent, raftpb.MsgVoteResp) != 1 || !n.leaseRead(0) {
			t.Fatalf("its support forgotten, a vote for term %d: sent %v; the leader reads on its lease %v: want the vote granted beside it", m.Term, types(sent), n.leaseRead(0))
		}
		return
	}
	if len(sent) != 0 || r.flush != 0 || n.term(1) != durable {
		t.Fatalf("a vote for term %d: sent %v, round %d, term %d", m.Term, types(sent), r.flush, n.term(1))
	}
}
