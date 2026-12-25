package raftshard

import (
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// stepDownThenHang: replica 0 leads, fortified by 1 and 2; node 2 stops granting node 0 a lease,
// so 2 stops supporting 0 and campaigns, 0 grants its pre-vote and steps down on its vote; if hang,
// 0's disk then never lands a round again, and if halt, 0 halts then and its vote is lost; p is 0's plants. It reports ms until 1 or 2 serves a
// lease read, or -1 within 30 s.
func stepDownThenHang(t *testing.T, seed uint64, hang, halt bool, p plants) int {
	n := newNet(t, 3, seed)
	n.r[0].s.plant = p
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	hung := false
	for el := core.Tick(0); el < 30_000_000; el += TickInterval {
		for h := range 3 {
			for g := range 3 {
				if h != g && !(h == 0 && g == 2) {
					n.renew(h, g)
				}
			}
		}
		n.advance(TickInterval)
		for k := 0; ; k++ {
			if k == 1000 {
				t.Fatal("did not settle")
			}
			n.deliver(func(e envelope) bool {
				typ, isRaft := n.typeOf(e)
				return !halt || e.from != 0 || !isRaft || typ != raftpb.MsgVoteResp
			})
			if !n.leads(0) {
				hung = hang
				if halt {
					n.r[0].s.Halt()
				}
			}
			flushed := false
			for i, r := range n.r {
				if r.flush != 0 && !(i == 0 && hung) {
					n.durable(i)
					flushed = true
				}
			}
			if !flushed && len(n.inbox) == 0 {
				break
			}
		}
		if n.leaseRead(1) || n.leaseRead(2) {
			return int(el / 1000)
		}
	}
	t.Logf("seed %d hang %v: 0 %v term %d, 1 %v term %d supports term %d, 2 %v term %d", seed, hang,
		n.r[0].s.rn.BasicStatus().RaftState, n.term(0), n.r[1].s.rn.BasicStatus().RaftState, n.term(1), n.r[1].s.support.term,
		n.r[2].s.rn.BasicStatus().RaftState, n.term(2))
	return -1
}

// A leader steps down on the vote of a follower that no longer supports it, and its disk hangs
// before it answers; its other follower still supports it, until it asks the ex-leader's node and
// hears that the replica, leading no more, leads no term up to its own, so another replica leads.
// With notLeadingSilent (the voter model's neg-hung-follower-silent) none does.
func TestAFollowerStillSupportingALeaderThatSteppedDownAndHungLetsAnotherLead(t *testing.T) {
	for seed := range uint64(5) {
		ok := stepDownThenHang(t, seed, false, false, plants{})
		hung := stepDownThenHang(t, seed, true, false, plants{})
		silent := stepDownThenHang(t, seed, true, false, plants{notLeadingSilent: true})
		t.Logf("seed %d: disk fine %d ms, disk hangs after step-down %d ms", seed, ok, hung)
		if hung < 0 {
			t.Errorf("seed %d: no replica leads within 30 s once the stepped-down leader's disk hangs", seed)
		}
		if silent >= 0 {
			t.Errorf("seed %d: a replica led %d ms after the hang with the stepped-down leader silent", seed, silent)
		}
	}
}

// A leader halts as it steps down on the vote of a follower that no longer supports it, and so never campaigns again;
// its answer to the vote is lost.
// Its other follower still supports it, until the ex-leader's node answers its ask as gone. With notLeadingSilent
// (the voter model's neg-halted-silent) none leads again.
func TestAHaltedLeaderThatStepsDownAndKeepsSilentLeavesNoLeader(t *testing.T) {
	for seed := range uint64(5) {
		if ms := stepDownThenHang(t, seed, false, true, plants{}); ms < 0 {
			t.Errorf("seed %d: no replica leads within 30 s once the halted leader stepped down", seed)
		}
		if ms := stepDownThenHang(t, seed, false, true, plants{notLeadingSilent: true}); ms >= 0 {
			t.Errorf("seed %d: a replica led %d ms after with the halted ex-leader silent", seed, ms)
		}
	}
}

// A candidate may still win its term, so its gone answer names only the terms before it: a late
// answer naming its own would end support it then counts.
func TestACandidateAnswersGoneOnlyForTheTermsBefore(t *testing.T) {
	n := newNet(t, 3, 1)
	n.renewAll()
	n.elect(0)
	term := n.term(0)
	n.recv(2, 0, raftpb.Message{Type: raftpb.MsgTimeoutNow, From: 1, To: 3, Term: term})
	if st := n.r[2].s.rn.BasicStatus(); st.RaftState != raft.StateCandidate || st.Term != term+1 {
		t.Fatalf("the target is %v at term %d", st.RaftState, st.Term)
	}
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 1}}
	encodeFortify(testGroup, &fortify{kind: kindAsk, from: 2, to: 3}, &ev.Msg)
	n.event(2, ev)
	if len(n.r[2].forts) != 1 || n.r[2].forts[0] != (fortify{kind: kindGone, from: 3, to: 2, term: term}) {
		t.Fatalf("the candidate at term %d answered %+v", term+1, n.r[2].forts)
	}
}
