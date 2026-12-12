package raftshard

import (
	"fmt"
	"slices"
	"testing"

	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// hang has replica 0 lead and propose, its round then never durable while its node runs and every
// node renews its grants; it reports when after the hang replica 1 or 2 led having applied the
// entry, or -1 within bound, and whether replica 0 served a lease read once its round was overdue.
func hang(t *testing.T, seed uint64, p plants) (int, bool) {
	n := newNet(t, 3, seed)
	n.r[0].s.plant = p
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	n.propose(0, []byte("stuck"))
	read := false
	for ms := 0; ms < 10_000; ms += 10 {
		n.renewAll()
		n.advance(TickInterval)
		n.settleKeeping(nil, 0)
		read = read || ms >= HungTicks*10 && n.leaseRead(0)
		if l := n.leaderOf(1, 2); l >= 0 && n.committed(l, "stuck") {
			return ms, read
		}
	}
	return -1, read
}

// A leader whose disk hangs, its node and loop running, keeps its node's loop-pair leases, so its
// followers' grants never lapse, yet commits nothing more. Once its round is overdue it ends its
// lease and its replica answers its followers' asks as gone, so they elect another leader, which
// commits the entry the hung round held: within HungTicks, an ask period (an election tick count),
// raft_lapse_campaign, and an election timeout more when the first pre-vote meets a voter that has
// not asked yet, 4.3 s at most.
func TestALeaderWhoseDiskHangsIsReplaced(t *testing.T) {
	for seed := range uint64(20) {
		ms, read := hang(t, seed, plants{})
		if read {
			t.Fatalf("seed %d: the hung leader served a lease read once its round was overdue", seed)
		}
		if ms < 0 || ms > 4_500 {
			t.Fatalf("seed %d: no other voter led and committed within 4.5 s of the hang (after %d ms)", seed, ms)
		}
	}
}

// A hung leader that keeps its lease (the voter model's neg-hung-keeps-lease) still counts the
// support its followers dropped on hearing it gone, and reads while the leader they elect does
// while every message to it but an ask is lost.
func TestAHungLeaderThatKeepsItsLeaseReadsBesideTheNext(t *testing.T) {
	for _, p := range []plants{{}, {hungKeepsLease: true}} {
		n := newNet(t, 3, 1)
		n.r[0].s.plant = p
		n.renewAll()
		n.elect(0)
		n.renewAll()
		n.heartbeat()
		n.propose(0, []byte("stuck"))
		both := false
		for ms := 0; ms < 5_000 && !both; ms += 10 {
			n.renewAll()
			n.advance(TickInterval)
			n.settleKeeping(func(e envelope) bool { _, _, ask := Asked(&e.msg); return e.to != 0 || ask }, 0)
			both = n.leaseRead(0) && slices.ContainsFunc([]int{1, 2}, n.leaseRead)
		}
		if both != p.hungKeepsLease {
			t.Fatalf("planted %v: the hung leader and the next served lease reads at once: %v", p.hungKeepsLease, both)
		}
	}
}

func TestAHungLeaderThatAnswersNoAskLeavesNoLeader(t *testing.T) {
	if ms, _ := hang(t, 1, plants{hungSilent: true}); ms >= 0 {
		t.Fatalf("a new leader committed %d ms after the hang with the hung leader silent", ms)
	}
}

// A hung round that becomes durable leaves its leader in a term whose lease it ended: it leaves
// that term and campaigns, as after an aborted transfer, rather than lead on with followers it
// told it was gone.
func TestALeaderWhoseHungRoundEndsLeavesTheTerm(t *testing.T) {
	n := newNet(t, 3, 1)
	n.renewAll()
	n.elect(0)
	term := n.term(0)
	n.propose(0, []byte("stuck"))
	for range HungTicks {
		n.advance(TickInterval)
		n.inbox = n.inbox[:0]
	}
	n.durable(0)
	if st := n.r[0].s.rn.BasicStatus(); st.RaftState == raft.StateLeader && st.Term == term {
		t.Fatal("still leads the term whose lease it ended")
	}
}

// A hung leader asks no follower to fortify it, even one whose node's lease it gains only after
// the hang: the follower would support it again, as it would after hearing it was gone.
func TestAHungLeaderAsksNoFortification(t *testing.T) {
	n := newNet(t, 3, 1)
	n.leases(0, 2)
	n.leases(1, 0, 2)
	n.leases(2, 0, 1)
	n.elect(0)
	n.propose(0, []byte("stuck"))
	for range HungTicks {
		n.advance(TickInterval)
		n.inbox = n.inbox[:0]
	}
	n.leases(0, 1)
	for range 2 * HeartbeatTick {
		n.advance(TickInterval, 0)
		for _, f := range n.r[0].forts {
			if f.kind == kindFortify {
				t.Fatalf("the hung leader asked replica %d to fortify it", f.to)
			}
		}
	}
}

// slowRun runs three replicas for dur, replica i's every round taking slow[i], a proposal to the
// leader every 100 ms; it reports the share of 10 ms steps in which some replica served lease
// reads, the leader changes, the last term and the proposals applied by the replica that applied most.
func slowRun(t *testing.T, seed uint64, slow [3]core.Tick, dur core.Tick) (float64, int, uint64, int) {
	n := newNet(t, 3, seed)
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	var start [3]core.Tick
	steps, leased, changes, last := 0, 0, 0, 0
	for el := core.Tick(0); el < dur; el += TickInterval {
		n.renewAll()
		n.advance(TickInterval)
		for k := 0; ; k++ {
			if k == 1000 {
				t.Fatal("did not settle")
			}
			n.deliver(nil)
			flushed := false
			for i, r := range n.r {
				if r.flush != 0 && start[i] == 0 {
					start[i] = n.now
				}
				if r.flush != 0 && n.now-start[i] >= slow[i] {
					start[i] = 0
					n.durable(i)
					flushed = true
				}
			}
			if !flushed && len(n.inbox) == 0 {
				break
			}
		}
		for i, r := range n.r {
			if r.flush != 0 && start[i] == 0 {
				start[i] = n.now
			}
		}
		l := n.leaderOf(0, 1, 2)
		if el%(100*TickInterval/10) == 0 && l >= 0 {
			n.call(l, func(ctx *core.Context, out *Output) { _ = n.r[l].s.Propose(ctx, []byte(fmt.Sprint(el)), out) })
		}
		if l >= 0 && l != last {
			changes++
			last = l
		}
		steps++
		readers := 0
		for i := range n.r {
			if n.leaseRead(i) {
				readers++
			}
		}
		if readers > 1 {
			t.Fatalf("%d lease readers at once", readers)
		}
		if readers == 1 {
			leased++
		}
	}
	applied := 0
	var term uint64
	for i := range n.r {
		applied = max(applied, len(n.r[i].applied))
		term = max(term, n.term(i))
	}
	return float64(leased) / float64(steps), changes, term, applied
}

// Rounds just over HungTicks on every disk, as under load, keep a lease most of the time and
// apply most of what rounds just under do: a leader that hangs doubles its threshold, so once it
// wins again its rounds no longer read as hung, and no replica counts election ticks while its own
// round is in flight, so elections finish. A slow leader alone hands its leadership on once.
func TestSlowDisksJustOverHungTicksKeepALease(t *testing.T) {
	ms := core.Tick(1000)
	for _, c := range []struct {
		name    string
		slow    [3]core.Tick
		lease   float64
		applied int
	}{
		{"all 0.9 s", [3]core.Tick{900 * ms, 900 * ms, 900 * ms}, 0.95, 250},
		{"all 1.1 s", [3]core.Tick{1100 * ms, 1100 * ms, 1100 * ms}, 0.7, 200},
		{"all 1.5 s", [3]core.Tick{1500 * ms, 1500 * ms, 1500 * ms}, 0.4, 100},
		{"leader 1.1 s", [3]core.Tick{1100 * ms, 0, 0}, 0.9, 250},
	} {
		for seed := range uint64(3) {
			share, changes, term, applied := slowRun(t, seed, c.slow, 30_000*ms)
			if share < c.lease || applied < c.applied {
				t.Errorf("%s seed %d: lease %.0f%% of 30 s, %d leader changes, term %d, %d entries applied", c.name, seed, share*100, changes, term, applied)
			}
		}
	}
}

// isGone reports whether e is a node's gone answer.
func (n *testNet) isGone(e envelope) bool {
	if e.msg.Buf != core.NoBuf {
		return false
	}
	var f fortify
	kind, err := decodeKind(n.r[e.to].pool, &e.msg, &raftpb.Message{}, &f)
	return err == nil && kind == kindGone
}

// A hung leader that answered its followers' asks gone, and whose round then landed, leads again
// in a later term with their fortification; a gone that reaches them only then, delivered out of
// order, names the hung term, so it ends no support of the new one: were it taken, the leader would
// still count that support while a challenger won, two replicas serving lease reads at once.
func TestAStaleGoneEndsNoSupportOfALaterTerm(t *testing.T) {
	n := newNet(t, 3, 1)
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	n.call(0, func(ctx *core.Context, out *Output) { _ = n.r[0].s.Propose(ctx, []byte("stuck"), out) })
	var held []envelope
	hold := func(e envelope) bool {
		if e.from == 0 && n.isGone(e) {
			held = append(held, e)
			return false
		}
		return true
	}
	for ms := 0; len(held) < 2; ms += 10 {
		if ms > 5_000 {
			t.Fatalf("the hung leader answered %d asks gone in 5 s", len(held))
		}
		n.renewAll()
		n.advance(TickInterval)
		n.settleKeeping(hold, 0)
	}
	hungTerm := n.term(0)
	n.durable(0)
	for ms := 0; !(n.leaderOf(0, 1, 2) == 0 && n.term(0) > hungTerm && n.leaseRead(0)); ms += 10 {
		if ms > 5_000 {
			t.Fatalf("the old leader did not lead again with a lease: leader %d term %d", n.leaderOf(0, 1, 2), n.term(0))
		}
		n.renewAll()
		n.advance(TickInterval)
		n.settle()
	}
	t.Logf("replica 0 leads term %d (hung in %d) with a lease; delivering its %d held gone answers", n.term(0), hungTerm, len(held))
	n.inbox = append(n.inbox, held...)
	n.deliver(nil)
	toOld := func(e envelope) bool { return e.to != 0 }
	for ms := 0; ms < 10_000; ms += 10 {
		n.renewAll()
		n.advance(TickInterval)
		n.settleKeeping(toOld)
		if l := n.leaderOf(1, 2); l >= 0 && n.leaseRead(l) && n.leaseRead(0) {
			t.Fatalf("replicas 0 (term %d) and %d (term %d) both serve lease reads, %d ms after the stale gone", n.term(0), l, n.term(l), ms)
		}
	}
}

// A loop starved so that its timer runs every 150 ms, while the leader's disk is healthy (its
// round lands at the first pass after it was taken), never takes its disk for hung.
func TestAStarvedLoopIsNotHung(t *testing.T) {
	n := newNet(t, 3, 1)
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	for range 200 {
		n.call(0, func(ctx *core.Context, out *Output) { _ = n.r[0].s.Propose(ctx, []byte("x"), out) })
		n.renewAll()
		n.advance(150 * 1000)
		if n.r[0].s.hung() || n.r[0].s.ended == n.term(0) {
			t.Fatalf("a starved leader with a healthy disk took it for hung (waited %d)", n.r[0].s.waited)
		}
		n.settle()
	}
	if st := n.r[0].s.rn.BasicStatus(); st.RaftState != raft.StateLeader {
		t.Fatal("the starved leader lost its leadership")
	}
}
