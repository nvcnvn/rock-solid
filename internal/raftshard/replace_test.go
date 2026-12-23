package raftshard

import (
	"math"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
	"go.etcd.io/raft/v3/tracker"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Replicas of a replacement net: voters A, B and C, and D, a fresh replica with no state on a fourth node.
const (
	rA, rB, rC, rD = 0, 1, 2, 3
)

// newReplaceNet is a group of three voters, IDs 1 to 3, and an empty replica with ID 4, every one knowing every node; A leads.
func newReplaceNet(t *testing.T, p plants) *testNet { return newReplaceNetOn(t, p, rA) }

// newReplaceNetOn is newReplaceNet with p planted on replica i.
func newReplaceNetOn(t *testing.T, p plants, i int) *testNet { return newReplaceNetOf(t, 4, p, i) }

// newReplaceNetOf is newReplaceNetOn with nodes replicas, those past C empty.
func newReplaceNetOf(t *testing.T, nodes int, p plants, i int) *testNet {
	n := newConfNet(t, nodes, 1, func(i int) *Storage {
		if i >= rD {
			return NewStorage()
		}
		return bootStorage(3)
	})
	if p != (plants{}) {
		r := n.r[i]
		cfg := testConfig(nodes, i, r.st, n.seed)
		cfg.Holder, cfg.Grantor = r.holder, r.grantor
		s, err := newShard(cfg, p)
		if err != nil {
			t.Fatal(err)
		}
		r.s = s
		n.call(i, func(ctx *core.Context, out *Output) { s.Start(ctx, out) })
	}
	n.elect(rA)
	return n
}

// replacing is the shard map's plan once D replaces C.
var replacing = []Peer{{ID: 1, Node: core.NodeID{Node: 0}}, {ID: 2, Node: core.NodeID{Node: 1}}, {ID: 4, Node: core.NodeID{Node: 3}}}

// settleWithout delivers and flushes until nothing is left to do, losing every message to or from the replicas in cut.
func (n *testNet) settleWithout(cut ...int) {
	n.settleKeeping(func(e envelope) bool { return !slices.Contains(cut, e.from) && !slices.Contains(cut, e.to) }, cut...)
}

// settleKeeping delivers and flushes until nothing is left to do, losing every message keep refuses and flushing no replica in cut.
func (n *testNet) settleKeeping(keep func(e envelope) bool, cut ...int) {
	for range 1000 {
		n.deliver(keep)
		flushed := false
		for i, r := range n.r {
			if r.flush != 0 && !slices.Contains(cut, i) {
				n.durable(i)
				flushed = true
			}
		}
		if !flushed && len(n.inbox) == 0 {
			return
		}
	}
	n.t.Fatal("the group did not settle")
}

// snapshot has replica i compact its log to its applied index, as the flush of the memtable that applied it lets it, so a replica behind it needs a snapshot.
func (n *testNet) snapshot(i int) {
	r := n.r[i]
	if r.s.applied > r.st.Base().Index {
		if err := r.st.Compact(r.s.Applied()); err != nil {
			n.t.Fatal(err)
		}
	}
}

// heartbeat moves the clock a heartbeat on every replica not in cut, then settles without them.
func (n *testNet) heartbeat(cut ...int) {
	var who []int
	for i := range n.r {
		if !slices.Contains(cut, i) {
			who = append(who, i)
		}
	}
	n.advance(HeartbeatTick*TickInterval, who...)
	n.settleWithout(cut...)
}

func (n *testNet) conf(i int) raftpb.ConfState { return n.r[i].s.conf }

// committed reports whether replica i applied an entry holding data.
func (n *testNet) committed(i int, data string) bool {
	return slices.ContainsFunc(n.r[i].applied, func(e raftpb.Entry) bool { return string(e.Data) == data })
}

func TestAPlanThatKeepsTheVotersChangesNothing(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.r[rA].s.SetPlan([]Peer{{ID: 1}, {ID: 2}, {ID: 3}})
	n.propose(rA, []byte("x"))
	n.settleWithout(rC, rD)
	if !n.committed(rB, "x") {
		t.Fatal("A and B did not commit with C down")
	}
	if c := n.conf(rA); !slices.Equal(c.Voters, []uint64{1, 2, 3}) || len(c.Learners) != 0 {
		t.Fatalf("configuration %+v under a plan of the voters it has", c)
	}
}

func TestAReplacementJoinsAsALearnerThenSwapsInOneJointChange(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	if c := n.conf(rA); !slices.Equal(c.Learners, []uint64{4}) || !slices.Equal(c.Voters, []uint64{1, 2, 3}) {
		t.Fatalf("configuration %+v once the plan names D, want D a learner", c)
	}
	for k := range 5 {
		v := string(rune('b' + k))
		n.propose(rA, []byte(v))
		n.heartbeat(rC, rD)
		if !n.committed(rA, v) || !n.committed(rB, v) {
			t.Fatalf("%q did not commit on A and B while D, a learner, hears nothing", v)
		}
	}
	if c := n.conf(rA); !slices.Equal(c.Learners, []uint64{4}) {
		t.Fatalf("D promoted before it caught up: %+v", c)
	}
	// D's first append is refused, its log empty, so A sends a snapshot taken after D joined.
	n.snapshot(rA)
	for range 5 {
		n.heartbeat(rC)
	}
	n.propose(rA, []byte("z"))
	n.settleWithout(rC)
	for _, i := range []int{rA, rB, rD} {
		if c := n.conf(i); !slices.Equal(sorted(c.Voters), []uint64{1, 2, 4}) || len(c.VotersOutgoing) != 0 || len(c.Learners) != 0 {
			t.Fatalf("replica %d ends in %+v, want voters 1, 2, 4 out of the joint configuration", i, c)
		}
	}
	if n.r[rD].snaps != 1 || !n.committed(rD, "z") {
		t.Fatalf("D restored %d snapshots and applied z: %v", n.r[rD].snaps, n.committed(rD, "z"))
	}
	joint := 0
	for _, e := range n.r[rB].applied {
		var cc raftpb.ConfChangeV2
		if e.Type == raftpb.EntryConfChangeV2 && cc.Unmarshal(e.Data) == nil && len(cc.Changes) == 2 {
			joint++
			if cc.Changes[0] != (raftpb.ConfChangeSingle{Type: raftpb.ConfChangeRemoveNode, NodeID: 3}) || cc.Changes[1] != (raftpb.ConfChangeSingle{Type: raftpb.ConfChangeAddNode, NodeID: 4}) {
				t.Fatalf("the swap is %+v", cc.Changes)
			}
		}
	}
	if joint != 1 {
		t.Fatalf("%d two-change swaps applied, want one", joint)
	}
}

func sorted(ids []uint64) []uint64 {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return ids
}

// A learner promoted at once, planted, joins the voters while it holds nothing, which the
// simulator's invariant catches; here the trace shows the swap the correct shard withholds.
func TestAnEagerLeaderPromotesALearnerThatHoldsNothing(t *testing.T) {
	n := newReplaceNet(t, plants{eager: true})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.propose(rA, []byte("b"))
	n.settleWithout(rC, rD)
	if c := n.conf(rA); !slices.Contains(c.Voters, 4) {
		t.Fatalf("the planted leader did not promote D: %+v", c)
	}
	if last, _ := n.r[rD].st.LastIndex(); last != 0 {
		t.Fatalf("D holds up to %d", last)
	}
}

// A replacement added as a voter, planted, puts D into every quorum: with C down nothing commits until D catches up.
func TestAReplacementAddedAsAVoterStallsProposals(t *testing.T) {
	n := newReplaceNet(t, plants{voterFirst: true})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.propose(rA, []byte("b"))
	n.heartbeat(rC, rD)
	if n.committed(rA, "b") {
		t.Fatal("b committed with D a voter that holds nothing")
	}
}

func TestALearnerIsNotPromotedToMakeAQuorum(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.snapshot(rA)
	n.propose(rA, []byte("b"))
	for range 5 {
		n.heartbeat(rB, rC)
	}
	if n.r[rD].snaps != 1 {
		t.Fatal("D did not catch up while B was down")
	}
	if n.committed(rA, "b") {
		t.Fatal("b committed on A and D, a learner, with B and C down")
	}
	if c := n.conf(rA); slices.Contains(c.Voters, 4) {
		t.Fatalf("D promoted to make a quorum: %+v", c)
	}
	for range 3 {
		n.heartbeat(rC)
	}
	if c := n.conf(rA); !n.committed(rA, "b") || !slices.Equal(sorted(c.Voters), []uint64{1, 2, 4}) || len(c.VotersOutgoing) != 0 {
		t.Fatalf("once B returned: b committed %v, configuration %+v", n.committed(rA, "b"), c)
	}
}

// C, cut off through the whole swap, returns and learns its removal from a peer's notice: it
// records it in a round, and never leads, while A leads on.
func TestARemovedReplicaThatReturnsRecordsItsRemovalAndNeverLeads(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.snapshot(rA)
	for range 3 {
		n.heartbeat(rC)
	}
	if c := n.conf(rA); !slices.Equal(sorted(c.Voters), []uint64{1, 2, 4}) {
		t.Fatalf("the swap did not finish: %+v", c)
	}
	n.restart(rC)
	for k := 0; !n.r[rC].removed; k++ {
		if k == 30 {
			t.Fatal("C never learned it was removed")
		}
		sent := n.advance(HeartbeatTick*TickInterval, rC)[rC]
		if count(sent, raftpb.MsgPreVote)+count(sent, raftpb.MsgVote) != 0 {
			t.Fatalf("C campaigned on its return: %v", types(sent))
		}
		n.settleWithout()
	}
	for range 100 {
		n.heartbeat()
		if n.leaderOf(rA) < 0 || n.leaderOf(rC) >= 0 {
			t.Fatalf("A leads %v and C %v after C's return", n.leaderOf(rA) >= 0, n.leaderOf(rC) >= 0)
		}
	}
	if !n.r[rC].st.Removed() {
		t.Fatal("C wrote no round recording its removal")
	}
	for i, r := range n.r {
		if i != rC && r.s.Stats().Misrouted != 0 {
			t.Fatalf("replica %d dropped C's queries as misrouted: %+v", i, r.s.Stats())
		}
	}
}

// A peer whose applied configuration lacks this replica tells it nothing unless it applied at least as far: a lagging peer may not yet hold the change that added it.
func TestARemovalNoticeFromALaggingPeerIsIgnored(t *testing.T) {
	n := newNet(t, 3, 1)
	n.elect(0)
	n.propose(0, []byte("x"))
	n.settle()
	applied := n.r[1].s.applied
	for _, c := range []struct {
		at   uint64
		want bool
	}{{applied - 1, false}, {applied, true}} {
		ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 0}}
		encodeFortify(testGroup, &fortify{kind: kindRemoved, from: 1, to: 2, term: c.at}, &ev.Msg)
		n.event(1, ev)
		if n.r[1].out.Removed != c.want {
			t.Fatalf("a notice at applied index %d of %d: removed %v", c.at, applied, n.r[1].out.Removed)
		}
	}
}

// A leader the plan drops hands its leadership to a planned voter, which then carries out the replacement.
func TestALeaderThePlanDropsTransfersLeadership(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.leases(rA, rB, rC)
	plan := []Peer{{ID: 2, Node: core.NodeID{Node: 1}}, {ID: 3, Node: core.NodeID{Node: 2}}, {ID: 4, Node: core.NodeID{Node: 3}}}
	for _, r := range n.r {
		r.s.SetPlan(plan)
	}
	n.propose(rA, []byte("a"))
	n.settleWithout(rD)
	if st := n.r[rA].s.rn.BasicStatus(); st.RaftState == raft.StateLeader {
		t.Fatal("A still leads under a plan without it")
	}
	n.snapshot(rB)
	n.snapshot(rC)
	for range 5 {
		n.heartbeat(rA)
	}
	for _, i := range []int{rB, rC, rD} {
		if c := n.conf(i); !slices.Equal(sorted(c.Voters), []uint64{2, 3, 4}) || len(c.VotersOutgoing) != 0 {
			t.Fatalf("replica %d ends in %+v", i, c)
		}
	}
}

// A leader cut off while the others elect a new leader and swap it out still leads its old term,
// so it asks no membership question; a peer answers its messages with the removal notice.
func TestAPartitionedLeaderLearnsItWasRemoved(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.propose(rA, []byte("a"))
	n.settleWithout(rD)
	n.call(rB, func(ctx *core.Context, out *Output) {
		if err := n.r[rB].s.rn.Campaign(); err != nil {
			t.Fatal(err)
		}
		n.r[rB].s.ready(ctx, out)
	})
	n.settleWithout(rA, rD)
	n.r[rB].s.SetPlan([]Peer{{ID: 2, Node: core.NodeID{Node: 1}}, {ID: 3, Node: core.NodeID{Node: 2}}, {ID: 4, Node: core.NodeID{Node: 3}}})
	n.propose(rB, []byte("b"))
	n.heartbeat(rA, rD)
	for range 10 {
		n.snapshot(rB)
		n.heartbeat(rA)
	}
	if c := n.conf(rB); !slices.Equal(sorted(c.Voters), []uint64{2, 3, 4}) {
		t.Fatalf("the swap did not finish: %+v", c)
	}
	if st := n.r[rA].s.rn.BasicStatus(); st.RaftState != raft.StateLeader {
		t.Fatalf("A is %v, want still leading its old term", st.RaftState)
	}
	for k := 0; !n.r[rA].removed; k++ {
		if k == 30 {
			t.Fatal("A never learned it was removed")
		}
		n.heartbeat()
	}
}

// A leader the plan drops transfers only to a planned voter whose node runs and that holds its
// log: etcd-raft drops proposals while a transfer waits, so a transfer to a down voter stalls them.
func TestALeaderTransfersOnlyToAPlannedVoterThatIsUp(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.leases(rA, rC)
	n.r[rA].s.SetPlan([]Peer{{ID: 2, Node: core.NodeID{Node: 1}}, {ID: 3, Node: core.NodeID{Node: 2}}, {ID: 4, Node: core.NodeID{Node: 3}}})
	n.propose(rA, []byte("a"))
	for range 3 {
		if to := n.r[rA].s.rn.Status().LeadTransferee; to == 2 {
			t.Fatal("A transfers to B, which is down")
		}
		n.heartbeat(rB, rD)
	}
	if st := n.r[rC].s.rn.BasicStatus(); st.RaftState != raft.StateLeader {
		t.Fatalf("C is %v, want leader after A's transfer", st.RaftState)
	}
}

// With no planned voter yet, a leader the plan drops swaps the planned replicas in for the other voters first.
func TestALeaderThePlanDropsWithEveryVoterSwapsTheOthersFirst(t *testing.T) {
	n := newConfNet(t, 6, 1, func(i int) *Storage {
		if i >= 3 {
			return NewStorage()
		}
		return bootStorage(3)
	})
	n.elect(rA)
	n.leases(rA, 3, 4, 5)
	for _, r := range n.r {
		r.s.SetPlan([]Peer{{ID: 4, Node: core.NodeID{Node: 3}}, {ID: 5, Node: core.NodeID{Node: 4}}, {ID: 6, Node: core.NodeID{Node: 5}}})
	}
	// The new replicas hear nothing until all three joined, so the first snapshot they get holds them.
	for range 5 {
		n.heartbeat(3, 4, 5)
	}
	for range 20 {
		for i := range 6 {
			if n.r[i].s.rn.BasicStatus().RaftState == raft.StateLeader {
				n.snapshot(i)
			}
		}
		n.heartbeat()
	}
	for i := 3; i < 6; i++ {
		if c := n.conf(i); !slices.Equal(sorted(c.Voters), []uint64{4, 5, 6}) || len(c.VotersOutgoing) != 0 {
			t.Fatalf("replica %d ends in %+v", i, c)
		}
	}
}

// swapUnderLoad runs the replacement with a proposal every 10 ms and D's link one step slower than
// the others, for 3 s, and reports whether D was swapped in.
func swapUnderLoad(t *testing.T, p plants) bool {
	n := newReplaceNet(t, p)
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.snapshot(rA)
	var late []envelope
	for step := range 300 {
		n.now += TickInterval
		for _, i := range []int{rA, rB, rD} {
			n.event(i, core.Event{Kind: core.EvTimer, Timer: 1})
		}
		if n.r[rA].s.rn.BasicStatus().RaftState == raft.StateLeader {
			n.call(rA, func(ctx *core.Context, out *Output) { _ = n.r[rA].s.Propose(ctx, []byte{byte(step)}, out) })
		}
		now := late
		late = nil
		for _, e := range n.inbox {
			switch {
			case e.from == rC || e.to == rC:
				if e.msg.Buf != core.NoBuf {
				}
			case e.from == rD || e.to == rD:
				late = append(late, e)
			default:
				now = append(now, e)
			}
		}
		n.inbox = n.inbox[:0]
		for _, e := range now {
			n.event(e.to, core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: uint32(e.from)}, Msg: e.msg})
		}
		for i, r := range n.r {
			if r.flush != 0 && i != rC {
				n.durable(i)
			}
		}
	}
	return slices.Contains(n.conf(rA).Voters, 4)
}

// Under steady writes a learner behind a slower link trails the current commit index for good: held
// to the commit index of a heartbeat ago it is swapped in, held to the current one it never is.
func TestALearnerBehindASlowerLinkIsPromotedUnderSteadyWrites(t *testing.T) {
	if !swapUnderLoad(t, plants{}) {
		t.Fatal("D never swapped in under steady writes")
	}
	if swapUnderLoad(t, plants{current: true}) {
		t.Fatal("a learner held to the current commit index was swapped in, so this test would miss that rule")
	}
}

// A replica its own applied configuration does not hold yet, as a new one before its addition
// reaches it, ignores a removal notice at any index: a notice proves a removal only to a member.
func TestARemovalNoticeNeedsTheReplicaInItsOwnConfiguration(t *testing.T) {
	n := newReplaceNet(t, plants{})
	d := n.r[rD]
	ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 0}}
	encodeFortify(testGroup, &fortify{kind: kindRemoved, from: 1, to: 4, term: 1 << 40}, &ev.Msg)
	n.event(rD, ev)
	if d.removed {
		t.Fatal("a replica outside its own applied configuration took a removal notice")
	}
}

// A leader the plan drops does not transfer to a planned voter whose node runs but that lags its log.
func TestALeaderTransfersOnlyToAPlannedVoterThatHoldsItsLog(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.leases(rA, rC)
	for k := range 5 {
		n.propose(rA, []byte{byte(k)})
		n.heartbeat(rC, rD)
	}
	n.r[rA].s.SetPlan([]Peer{{ID: 2, Node: core.NodeID{Node: 1}}, {ID: 3, Node: core.NodeID{Node: 2}}, {ID: 4, Node: core.NodeID{Node: 3}}})
	n.propose(rA, []byte("x"))
	if to := n.r[rA].s.rn.Status().LeadTransferee; to == 3 {
		t.Fatal("A transfers to C, which lags its log")
	}
}

func TestALeaderRemovesALearnerThePlanDropped(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	if c := n.conf(rA); !slices.Equal(c.Learners, []uint64{4}) {
		t.Fatalf("configuration %+v once the plan names D, want D a learner", c)
	}
	n.r[rA].s.SetPlan([]Peer{{ID: 1, Node: core.NodeID{Node: 0}}, {ID: 2, Node: core.NodeID{Node: 1}}, {ID: 5, Node: core.NodeID{Node: 2}}})
	from := len(n.r[rA].applied)
	n.propose(rA, []byte("b"))
	n.settleWithout(rC, rD)
	if c := n.conf(rA); !slices.Equal(c.Learners, []uint64{5}) || !slices.Equal(c.Voters, []uint64{1, 2, 3}) {
		t.Fatalf("configuration %+v once a newer plan names E for D, want E the only learner", c)
	}
	// Until the newer plan's replica is a member, a leader still on the older plan would not see it
	// stale and would add D back.
	for _, e := range n.r[rA].applied[from:] {
		var cc raftpb.ConfChangeV2
		if e.Type == raftpb.EntryConfChangeV2 && cc.Unmarshal(e.Data) == nil {
			if cc.Changes[0] != (raftpb.ConfChangeSingle{Type: raftpb.ConfChangeAddLearnerNode, NodeID: 5}) {
				t.Fatalf("the first change under the newer plan is %+v, want E added", cc.Changes)
			}
			break
		}
	}
}

// A peer answers with its applied index, not its commit index: one that committed D's addition
// but has not applied it lacks D in its configuration, and its commit index may reach D's applied
// index, so answering with it would have D delete the state of a replica the group holds.
func TestARemovalNoticeCarriesTheAnswerersAppliedIndex(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rB, rD)
	n.snapshot(rA)
	for range 5 {
		n.heartbeat(rB)
	}
	b, d := n.r[rB], n.r[rD]
	if !member(&d.s.conf, 4) {
		t.Fatalf("D did not apply its addition: %+v", d.s.conf)
	}
	for k := 0; b.flush == 0; k++ {
		if k == 30 {
			t.Fatal("B never took a round of the entries it missed")
		}
		n.advance(HeartbeatTick*TickInterval, rA, rB, rC, rD)
		n.deliver(nil)
		for i, r := range n.r {
			if r.flush != 0 && i != rB {
				n.durable(i)
			}
		}
	}
	if st := b.s.rn.BasicStatus(); st.Commit < d.s.applied || b.s.applied >= d.s.applied || member(&b.s.conf, 4) {
		t.Fatalf("B commits up to %d and applied %d, D applied %d: want B's commit index alone at D's", st.Commit, b.s.applied, d.s.applied)
	}
	ask := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 3}}
	encodeFortify(testGroup, &fortify{kind: kindMember, from: 4, to: 2}, &ask.Msg)
	for _, c := range []struct {
		what string
		send func()
	}{
		{"membership question", func() { n.event(rB, ask) }},
		{"Raft message", func() {
			n.recv(rB, rD, raftpb.Message{Type: raftpb.MsgHeartbeatResp, From: 4, To: 2, Term: n.term(rA)})
		}},
	} {
		n.inbox = n.inbox[:0]
		c.send()
		n.deliver(func(e envelope) bool { return e.from == rB && e.to == rD })
		if d.removed {
			t.Fatalf("D took B's answer to its %s as a removal", c.what)
		}
	}
}

// A replica whose Peers lack a member of its applied configuration, as one restored from a
// snapshot that a later change was folded into, learns that member's node from its messages.
func TestAReplicaLearnsTheNodeOfAMemberThatSendsToIt(t *testing.T) {
	n := newNet(t, 3, 1)
	n.elect(0)
	r := n.r[2]
	cfg := testConfig(3, 2, r.st, n.seed)
	cfg.Peers = cfg.Peers[2:]
	cfg.Holder, cfg.Grantor = r.holder, r.grantor
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.s, r.flush = s, 0
	n.call(2, func(ctx *core.Context, out *Output) { s.Start(ctx, out) })
	n.advance(HeartbeatTick*TickInterval, 0)
	n.settle()
	if i := s.peer(1); i < 0 || s.cfg.Peers[i].Node != (core.NodeID{Node: 0}) || s.Stats().Unsent != 0 {
		t.Fatalf("peers %+v, stats %+v: want the leader learned at node 0 and the reply sent", s.cfg.Peers, s.Stats())
	}
}

// A snapshot is built at the leader's applied index when a learner needs one, so it holds the
// learner; one kept from the last compaction, before the learner joined, does not, the learner
// refuses it and never catches up.
func TestALearnerCatchesUpFromASnapshotBuiltAtTheAppliedIndex(t *testing.T) {
	for _, stale := range []bool{false, true} {
		n := newReplaceNet(t, plants{staleSnapshot: stale})
		n.r[rA].s.SetPlan(replacing)
		n.propose(rA, []byte("a"))
		for range 5 {
			n.heartbeat(rC)
		}
		n.propose(rA, []byte("b"))
		n.heartbeat(rC)
		if caughtUp := n.r[rD].snaps == 1 && n.committed(rD, "b"); caughtUp == stale {
			t.Fatalf("snapshots kept from the last compaction %v: D restored %d snapshots and applied b: %v", stale, n.r[rD].snaps, n.committed(rD, "b"))
		}
	}
}

// A replica that restores a snapshot holds the snapshot's configuration from its index on, and
// reports that index as its configuration's: a planned voter that caught up from a snapshot taken
// past the leave has applied the leave.
func TestARestoredSnapshotMovesTheConfigurationIndex(t *testing.T) {
	n := newNet(t, 3, 1)
	n.elect(0)
	n.propose(0, []byte("a"))
	n.settleWithout(2)
	n.snapshot(0)
	n.propose(0, []byte("b"))
	n.heartbeat()
	r := n.r[2]
	if base := r.st.Base().Index; r.snaps != 1 || base == 0 || r.s.ConfIndex() != base {
		t.Fatalf("C restored %d snapshots to base %d and reports its configuration at %d", r.snaps, base, r.s.ConfIndex())
	}
}

// A halted leader sends no snapshot, whose data would be its state machine's halted state: C,
// behind its compaction, restores none from it.
func TestAHaltedLeaderSendsNoSnapshot(t *testing.T) {
	n := newNet(t, 3, 1)
	n.elect(0)
	n.propose(0, []byte("a"))
	n.settleWithout(2)
	n.snapshot(0)
	n.r[0].s.Halt()
	n.heartbeat()
	if r := n.r[2]; r.snaps != 0 {
		t.Fatalf("C restored %d snapshots from the halted leader", r.snaps)
	}
}

// A snapshot asked for while A applies D's addition is temporarily unavailable, since A's applied
// index and configuration do not yet hold the change. C, cut off and behind A's compaction, is
// probed as A applies it, as etcd-raft probes every replica once a configuration changes, and
// gets a snapshot that holds D at A's next append.
func TestASnapshotWaitsOutAConfigurationChangeAsItApplies(t *testing.T) {
	n := newReplaceNet(t, plants{})
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.snapshot(rA)
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("b"))
	toB := func(e envelope) bool { return e.to == rB }
	n.deliver(toB)
	n.durable(rA)
	n.deliver(toB)
	n.propose(rA, []byte("c"))
	n.durable(rB)
	n.durable(rB)
	n.deliver(func(e envelope) bool { return e.from == rB && e.to == rA })
	n.event(rA, core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{Node: rC}})
	n.durable(rA)
	n.durable(rA)
	if c := n.conf(rA); !slices.Equal(c.Learners, []uint64{4}) {
		t.Fatalf("configuration %+v once A applied the change, want D a learner", c)
	}
	add, _ := n.r[rA].s.Applied()
	n.propose(rA, []byte("d"))
	if pr := n.r[rA].s.rn.Status().Progress[3]; pr.State != tracker.StateSnapshot || pr.PendingSnapshot < add {
		t.Fatalf("C is in %v with snapshot %d pending, want one at or past D's addition at %d", pr.State, pr.PendingSnapshot, add)
	}
}

// A snapshot to a follower behind the compaction, lost on its way, is reported finished a
// heartbeat after it left, not sooner, and the follower gets another, at most one a heartbeat.
func TestALostSnapshotIsReportedFinishedAHeartbeatAfterItLeft(t *testing.T) {
	n := newNet(t, 3, 1)
	n.elect(0)
	n.propose(0, []byte("a"))
	n.settleWithout(2)
	n.snapshot(0)
	snaps, sentAt := 0, -1
	lose := func(e envelope) bool {
		var m raftpb.Message
		var f fortify
		if kind, err := decodeKind(n.r[e.to].pool, &e.msg, &m, &f); err == nil && kind == kindRaft && m.Type == raftpb.MsgSnap {
			snaps++
			return false
		}
		return true
	}
	const heartbeats = 10
	for tick := range heartbeats * HeartbeatTick {
		n.advance(TickInterval)
		for range 20 {
			was := snaps
			n.deliver(lose)
			if snaps != was {
				sentAt = tick
			}
			for i, r := range n.r {
				if r.flush != 0 {
					n.durable(i)
				}
			}
		}
		if st := n.r[0].s.rn.Status().Progress[3].State; sentAt >= 0 && st != tracker.StateSnapshot && tick-sentAt < HeartbeatTick {
			t.Fatalf("the snapshot sent at tick %d was reported finished at tick %d, before a heartbeat", sentAt, tick)
		}
	}
	if snaps < 2 || snaps > heartbeats {
		t.Fatalf("%d snapshots in %d heartbeats, want a second once the first is reported, and at most one a heartbeat", snaps, heartbeats)
	}
}

// renewAll has every node renew its lease from every other, twice rate_gap apart the first time.
func (n *testNet) renewAll() {
	first := n.leaseID == 0
	for h := range n.r {
		var gs []int
		for g := range n.r {
			if g != h {
				gs = append(gs, g)
			}
		}
		if first {
			n.leases(h, gs...)
			continue
		}
		for _, g := range gs {
			n.renew(h, g)
		}
	}
}

// leaderOf is the one of who that leads, or -1.
func (n *testNet) leaderOf(who ...int) int {
	for _, i := range who {
		if n.r[i].s.rn.BasicStatus().RaftState == raft.StateLeader {
			return i
		}
	}
	return -1
}

// Only a replica that applied its removal or does not lead, or one its node no longer holds, is
// answered gone: the ask names the replica, so another replica of the group on the same node, a new
// one included, does not answer for it; and a follower drops its support only on an answer about
// its leader.
func TestANodeAnswersGoneOnlyForTheReplicaItNoLongerHolds(t *testing.T) {
	n := outgoingNet(t, plants{}, lostTimeoutNow)
	ask := func(kind byte, to uint64) core.Event {
		ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 1}}
		encodeFortify(testGroup, &fortify{kind: kind, from: 2, to: to}, &ev.Msg)
		return ev
	}
	n.event(rC, ask(kindAsk, 3))
	if len(n.r[rC].forts) != 1 || n.r[rC].forts[0] != (fortify{kind: kindGone, from: 3, to: 2, term: ^uint64(0)}) {
		t.Fatalf("C, removed, answered %+v to an ask about it", n.r[rC].forts)
	}
	if n.event(rC, ask(kindAsk, 4)); len(n.r[rC].forts) != 0 {
		t.Fatalf("C, removed, answered %+v to an ask about 4, which lives", n.r[rC].forts)
	}
	misrouted := n.r[rD].s.Stats().Misrouted
	if n.event(rD, ask(kindAsk, 4)); len(n.r[rD].forts) != 1 || n.r[rD].forts[0] != (fortify{kind: kindGone, from: 4, to: 2, term: n.term(rD)}) {
		t.Fatalf("D, a follower, answered %+v to an ask about it", n.r[rD].forts)
	}
	if n.event(rD, ask(kindAsk, 3)); len(n.r[rD].forts) != 0 {
		t.Fatalf("D answered %+v to an ask about 3", n.r[rD].forts)
	}
	if n.r[rD].s.Stats().Misrouted != misrouted+1 {
		t.Fatalf("D did not count an ask about another replica misrouted: %+v", n.r[rD].s.Stats())
	}
	var a core.Action
	ev := ask(kindAsk, 3)
	if !Gone(&ev.Msg, ev.Peer, &a) || a.Peer != ev.Peer {
		t.Fatal("a node holding no replica 3 did not answer that it is gone")
	}
	var f fortify
	if _, kind, err := decode(nil, &a.Msg, nil, &f); err != nil || kind != kindGone || f.from != 3 || f.to != 2 || f.term != math.MaxUint64 {
		t.Fatalf("the node answered %d %+v: %v", kind, f, err)
	}
	if ev := ask(kindMember, 3); Gone(&ev.Msg, ev.Peer, &a) {
		t.Fatal("a node answered gone to a message that is not an ask")
	}
	for _, c := range []struct {
		from uint64
		node uint32
		drop bool
	}{{4, rC, false}, {3, rD, false}, {3, rC, true}} {
		ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: c.node}}
		encodeFortify(testGroup, &fortify{kind: kindGone, from: c.from, to: 2, term: math.MaxUint64}, &ev.Msg)
		n.event(rB, ev)
		if dropped := n.r[rB].s.support.term == 0; dropped != c.drop {
			t.Fatalf("an answer from node %d that %d is gone: B dropped its support %v", c.node, c.from, dropped)
		}
	}
}

// The voter model's neg-conf-commit-not-durable, the trace TLC found: B learns that the joint
// configuration swapping D in for C committed from an append that carries no entry, then holds the
// leave, and crashes before it learns the leave committed. A Ready that only moves the commit index
// writes nothing, so had B's durable commit index stayed below the joint entry, B would restart in
// the first configuration and win a term on its vote and C's while D, handed A's leadership, wins
// the same term on its vote and A's.
func TestARestartDoesNotTakeAReplicaBackAcrossACommittedConfigurationChange(t *testing.T) {
	n, joint := swapNet(t)
	leave := joint + 1
	n.settleKeeping(func(e envelope) bool {
		if e.from == rC || e.to == rC {
			return false
		}
		m, raft := n.message(e)
		return !raft || e.to != rB || m.Commit < leave
	})
	if c := n.conf(rB); len(c.VotersOutgoing) == 0 {
		t.Fatalf("B is in %+v, want the joint configuration", c)
	}
	if last, _ := n.r[rB].st.LastIndex(); last != leave || !slices.Equal(sorted(n.conf(rA).Voters), []uint64{1, 2, 4}) || len(n.conf(rA).VotersOutgoing) != 0 {
		t.Fatalf("B holds up to %d, want the leave %d; A is in %+v", last, leave, n.conf(rA))
	}
	n.crash(rB)
	n.call(rB, func(ctx *core.Context, out *Output) { n.r[rB].s.ready(ctx, out) })
	restarted := n.conf(rB)
	n.inbox = n.inbox[:0]
	n.call(rA, func(ctx *core.Context, out *Output) {
		n.r[rA].s.rn.TransferLeader(4)
		n.r[rA].s.ready(ctx, out)
	})
	n.settleWithout(rB, rC)
	if n.leaderOf(rD) < 0 {
		t.Fatal("D did not win the election A handed it")
	}
	n.call(rB, func(ctx *core.Context, out *Output) {
		if err := n.r[rB].s.rn.Campaign(); err != nil {
			t.Fatal(err)
		}
		n.r[rB].s.ready(ctx, out)
	})
	n.settleWithout(rA, rD)
	if n.leaderOf(rB) >= 0 && n.term(rB) == n.term(rD) {
		t.Fatalf("B, restarted in %+v, and D both lead term %d", restarted, n.term(rB))
	}
	if len(restarted.VotersOutgoing) == 0 {
		t.Fatalf("B restarted in %+v, before the joint configuration it knew committed", restarted)
	}
}

// message decodes a queued message, and reports whether it is a Raft one.
func (n *testNet) message(e envelope) (raftpb.Message, bool) {
	var m raftpb.Message
	kind, err := decodeKind(n.r[e.to].pool, &e.msg, &m, &fortify{})
	if err != nil {
		n.t.Fatal(err)
	}
	return m, kind == kindRaft
}

// swapNet is a group of voters A, B and C and D a learner, A leading, where A proposed swapping D
// in for C in one joint change at index joint.
func swapNet(t *testing.T) (*testNet, uint64) {
	n := newConfNet(t, 4, 1, func(int) *Storage {
		return confStorage(raftpb.ConfState{Voters: []uint64{1, 2, 3}, Learners: []uint64{4}})
	})
	n.elect(rA)
	swap := raftpb.ConfChangeV2{Changes: []raftpb.ConfChangeSingle{{Type: raftpb.ConfChangeRemoveNode, NodeID: 3}, {Type: raftpb.ConfChangeAddNode, NodeID: 4}}}
	n.call(rA, func(ctx *core.Context, out *Output) {
		if err := n.r[rA].s.rn.ProposeConfChange(swap); err != nil {
			t.Fatal(err)
		}
		n.r[rA].s.ready(ctx, out)
	})
	ents := n.r[rA].s.rd.Entries
	return n, ents[len(ents)-1].Index
}

// confRound has B, holding the joint entry, hear its commit from an append that carries no entry,
// and then a transfer's MsgTimeoutNow, which etcd-raft would drop with the change unapplied.
func confRound(t *testing.T) (*testNet, uint64, uint64) {
	n, joint := swapNet(t)
	n.settleKeeping(func(e envelope) bool {
		if e.from == rC || e.to == rC {
			return false
		}
		m, raft := n.message(e)
		return !raft || e.to != rB || m.Commit < joint
	})
	b := n.r[rB]
	term := n.term(rA)
	sent := n.recv(rB, rA, raftpb.Message{Type: raftpb.MsgApp, From: 1, To: 2, Term: term, Index: joint, LogTerm: term, Commit: joint})
	if b.flush == 0 || len(sent) != 0 || len(n.conf(rB).VotersOutgoing) != 0 {
		t.Fatalf("the commit of the joint entry took round %d, sent %v and left B in %+v before its flush", b.flush, types(sent), n.conf(rB))
	}
	n.recv(rB, rA, raftpb.Message{Type: raftpb.MsgTimeoutNow, From: 1, To: 2, Term: term})
	return n, joint, term
}

// A Ready that commits a configuration change while its commit index is not durable is a round
// that sends nothing before its flush: B applies the change and acknowledges once that commit
// index is durable, and campaigns on the MsgTimeoutNow that came meanwhile.
func TestACommittedConfigurationChangeIsDurableBeforeItApplies(t *testing.T) {
	n, joint, term := confRound(t)
	b := n.r[rB]
	sent := n.durable(rB)
	if count(sent, raftpb.MsgAppResp) != 1 || b.st.HardState().Commit != joint || len(n.conf(rB).VotersOutgoing) == 0 {
		t.Fatalf("once durable B sent %v, holds commit %d of %d and is in %+v", types(sent), b.st.HardState().Commit, joint, n.conf(rB))
	}
	if st := b.s.rn.BasicStatus(); st.RaftState != raft.StateCandidate || st.Term != term+1 {
		t.Fatalf("B is %v in term %d once the round is durable, want a candidate of term %d", st.RaftState, st.Term, term+1)
	}
}

// A replica that halts while a transfer's MsgTimeoutNow waits for its round campaigns on it no more.
func TestAReplicaThatHaltsDropsTheTransferItDeferred(t *testing.T) {
	n, _, term := confRound(t)
	b := n.r[rB]
	b.s.Halt()
	n.durable(rB)
	if st := b.s.rn.BasicStatus(); st.RaftState != raft.StateFollower || st.Term != term {
		t.Fatalf("halted B is %v in term %d once the round is durable, want a follower of term %d", st.RaftState, st.Term, term)
	}
}

// A leader whose Ready commits a configuration change while its commit index is not durable
// sends that commit to no follower before its flush.
func TestALeaderSendsTheCommitOfAConfigurationChangeOnlyOnceDurable(t *testing.T) {
	n, joint := swapNet(t)
	n.settleKeeping(func(e envelope) bool {
		if e.from == rC || e.to == rC {
			return false
		}
		m, raft := n.message(e)
		return !raft || e.to != rA || m.Type != raftpb.MsgAppResp || m.Index < joint
	})
	a := n.r[rA]
	sent := n.recv(rA, rB, raftpb.Message{Type: raftpb.MsgAppResp, From: 2, To: 1, Term: n.term(rA), Index: joint})
	if a.flush == 0 || len(sent) != 0 || len(n.conf(rA).VotersOutgoing) != 0 {
		t.Fatalf("the commit of the joint entry took round %d, sent %v and left A in %+v before its flush", a.flush, types(sent), n.conf(rA))
	}
	sent = n.durable(rA)
	if count(sent, raftpb.MsgApp) == 0 || a.st.HardState().Commit < joint || len(n.conf(rA).VotersOutgoing) == 0 {
		t.Fatalf("once durable A sent %v, holds commit %d of %d and is in %+v", types(sent), a.st.HardState().Commit, joint, n.conf(rA))
	}
}

// stalePlanReAdds has A swap D in for C under the plan that replaces C, then B lead holding the plan
// from before, as its node may after a control-plane failover, and reports whether the group adds
// C back.
func stalePlanReAdds(t *testing.T, p plants) bool {
	n := newReplaceNetOn(t, p, rB)
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD)
	n.snapshot(rA)
	for range 5 {
		n.heartbeat(rC)
	}
	n.propose(rA, []byte("b"))
	n.settleWithout(rC)
	if c := n.conf(rB); !slices.Equal(sorted(c.Voters), []uint64{1, 2, 4}) || len(c.VotersOutgoing)+len(c.Learners) != 0 {
		t.Fatalf("B ends the swap in %+v", c)
	}
	n.r[rB].s.SetPlan([]Peer{{ID: 1, Node: core.NodeID{Node: 0}}, {ID: 2, Node: core.NodeID{Node: 1}}, {ID: 3, Node: core.NodeID{Node: 2}}})
	n.elect(rB)
	for range 5 {
		n.propose(rB, []byte("c"))
		n.heartbeat(rC)
	}
	return member(&n.r[rB].s.conf, 3)
}

// A leader whose plan is older than the configuration, which names a replica only a newer plan
// added, acts on none of it (voters model, PlanVersions).
func TestALeaderOnAStalePlanAddsBackNoRemovedReplica(t *testing.T) {
	if stalePlanReAdds(t, plants{}) {
		t.Fatal("B, on the plan from before C was replaced, added C back")
	}
}

// The stalePlan plant acts on any plan, so the stale leader adds back C, which already learned its removal.
func TestALeaderActingOnAStalePlanAddsBackARemovedReplica(t *testing.T) {
	if !stalePlanReAdds(t, plants{stalePlan: true}) {
		t.Fatal("B, planted to act on its stale plan, did not add C back")
	}
}

// droppedLearnerReturns has A add D as a learner under the plan that replaces C, then remove it under
// the next plan, which names E in its place, and B lead holding the plan that names D, before it
// hears of a change A makes after the removal, and reports whether the group adds D back.
func droppedLearnerReturns(t *testing.T, p plants) bool {
	const rE = 4
	n := newReplaceNetOf(t, 5, p, rA)
	n.r[rA].s.SetPlan(replacing)
	n.propose(rA, []byte("a"))
	n.settleWithout(rC, rD, rE)
	if c := n.conf(rB); !slices.Equal(c.Learners, []uint64{4}) {
		t.Fatalf("B holds %+v once A's plan names D, want D a learner", c)
	}
	n.r[rA].s.SetPlan([]Peer{{ID: 1, Node: core.NodeID{Node: 0}}, {ID: 2, Node: core.NodeID{Node: 1}}, {ID: 5, Node: core.NodeID{Node: rE}}})
	n.propose(rA, []byte("b"))
	removal := uint64(0)
	n.settleKeeping(func(e envelope) bool {
		if removal == 0 && !member(&n.r[rA].s.conf, 4) {
			removal = n.r[rA].s.applied
		}
		if e.from >= rC || e.to >= rC {
			return false
		}
		m, raft := n.message(e)
		return !raft || e.from != rA || removal == 0 || len(m.Entries) == 0 || m.Entries[len(m.Entries)-1].Index <= removal
	}, rC, rD, rE)
	if c := n.conf(rB); member(&c, 4) {
		t.Fatalf("B holds %+v once A's plan names E in D's place, want D removed", c)
	}
	n.r[rB].s.SetPlan(replacing)
	n.elect(rB)
	for range 5 {
		n.propose(rB, []byte("c"))
		n.heartbeat(rD, rE)
	}
	if n.leaderOf(rB) < 0 {
		t.Fatal("B does not lead")
	}
	return member(&n.r[rB].s.conf, 4)
}

// A leader adds the replicas its plan names before it removes a learner the plan dropped, so a leader
// still on the plan before finds that plan stale and never adds the learner back (voters model, AddsFirst).
func TestALeaderOnTheOlderPlanAddsBackNoDroppedLearner(t *testing.T) {
	if droppedLearnerReturns(t, plants{}) {
		t.Fatal("B, on the plan before, added back the learner D that A removed")
	}
}

// With the removeFirst plant A removes D while nothing shows the newer plan, so B, still on the older
// one, adds D back.
func TestRemovingADroppedLearnerFirstLetsAnOlderPlanAddItBack(t *testing.T) {
	if !droppedLearnerReturns(t, plants{removeFirst: true}) {
		t.Fatal("B did not add D back though A removed it before it added E")
	}
}
