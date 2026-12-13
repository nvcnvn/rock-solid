package raftshard

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// slowStep moves the group of live replicas on by one tick, replica i's every round taking
// slow[i] from when it starts (started[i]), and settles it, delivering only messages keep takes.
func (n *testNet) slowStep(slow, started *[3]core.Tick, keep func(e envelope) bool, live ...int) {
	n.advance(TickInterval, live...)
	for k := 0; ; k++ {
		if k == 1000 {
			n.t.Fatal("did not settle")
		}
		n.deliver(keep)
		flushed := false
		for _, i := range live {
			r := n.r[i]
			if r.flush != 0 && started[i] == 0 {
				started[i] = n.now
			}
			if r.flush != 0 && n.now-started[i] >= slow[i] {
				started[i] = 0
				n.durable(i)
				flushed = true
			}
		}
		if !flushed && len(n.inbox) == 0 {
			break
		}
	}
	for _, i := range live {
		if r := n.r[i]; r.flush != 0 && started[i] == 0 {
			started[i] = n.now
		}
	}
}

// deadLeaderFailover has replica 0 lead three replicas whose rounds take slow, a proposal to the
// leader every 100 ms, then has its node die; it returns how long until another serves lease
// reads, and whether one does within 30 s.
func deadLeaderFailover(t *testing.T, seed uint64, slow [3]core.Tick) (core.Tick, bool) {
	n := newNet(t, 3, seed)
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	var started [3]core.Tick
	all := []int{0, 1, 2}
	for el := core.Tick(0); el < 3_000_000; el += TickInterval {
		n.renewAll()
		n.slowStep(&slow, &started, nil, all...)
		if el%100_000 == 0 {
			n.call(0, func(ctx *core.Context, out *Output) { _ = n.r[0].s.Propose(ctx, []byte(fmt.Sprint(el)), out) })
		}
	}
	if n.leaderOf(all...) != 0 {
		t.Fatalf("seed %d: replica 0 lost its leadership before its node died", seed)
	}
	alive := func(e envelope) bool { return e.from != 0 && e.to != 0 }
	for el := core.Tick(0); el < 30_000_000; el += TickInterval {
		n.renew(1, 2)
		n.renew(2, 1)
		n.slowStep(&slow, &started, alive, 1, 2)
		n.inbox = slices.DeleteFunc(n.inbox, func(e envelope) bool { return !alive(e) })
		l := n.leaderOf(1, 2)
		if el%100_000 == 0 && l >= 0 {
			n.call(l, func(ctx *core.Context, out *Output) { _ = n.r[l].s.Propose(ctx, []byte(fmt.Sprint(el)), out) })
		}
		if n.leaseRead(1) || n.leaseRead(2) {
			return el, true
		}
	}
	return 0, false
}

// A leader's node dies under load while its followers' disks take 1.5 s or 2.5 s a round. A
// granting voter's vote waits for the round it has in flight and then its own, longer than a
// candidate's 1 to 2 s election timeout, and the candidate that times out drops that vote and
// raises its term, which the voter must write again: another replica still leads within 20 s.
func TestAFollowerWhoseDiskIsSlowStillElectsALeader(t *testing.T) {
	ms := core.Tick(1000)
	for _, c := range []struct {
		name string
		slow [3]core.Tick
	}{
		{"both followers 1.5 s", [3]core.Tick{0, 1500 * ms, 1500 * ms}},
		{"one follower 2.5 s", [3]core.Tick{0, 0, 2500 * ms}},
	} {
		for seed := range uint64(5) {
			if took, ok := deadLeaderFailover(t, seed, c.slow); !ok || took > 20_000*ms {
				t.Errorf("%s seed %d: no replica leads with a lease %d ms after the leader's node died", c.name, seed, took/ms)
			}
		}
	}
}

// backoffHang has replica 0 lead and then hang, its followers having lost lost campaigns before
// they knew it, and reports how many ms after the hang another leader commits, -1 for none in 10 s.
func backoffHang(t *testing.T, seed uint64, lost int) int {
	n := newNet(t, 3, seed)
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	for _, i := range []int{1, 2} {
		n.r[i].s.lost, n.r[i].s.campaign = lost, 1
	}
	n.propose(0, []byte("stuck"))
	for ms := 0; ms < 10_000; ms += 10 {
		n.renewAll()
		n.advance(TickInterval)
		n.settleKeeping(nil, 0)
		if l := n.leaderOf(1, 2); l >= 0 && n.committed(l, "stuck") {
			return ms
		}
	}
	return -1
}

// Replicas that lost campaigns before they last knew a leader replace a hung leader as fast as
// fresh ones: the backoff ends once a leader is known.
func TestABackoffEndsOnceALeaderIsKnown(t *testing.T) {
	for seed := range uint64(20) {
		ms := backoffHang(t, seed, 3)
		if ms < 0 || ms > 4_500 {
			t.Errorf("seed %d: replaced %d ms after the hang, want within 4.5 s", seed, ms)
		}
	}
}

// Voters whose rounds take 5 s, past the 4 s hang cap, raise their hang threshold to the cap and
// no further: a hung leader among them still steps down within 4 s of its round.
func TestAHangThresholdRaisedAsAFollowerStaysCapped(t *testing.T) {
	n := newNet(t, 3, 0)
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.heartbeat()
	var started [3]core.Tick
	s := [3]core.Tick{0, 5_000_000, 5_000_000}
	alive := func(e envelope) bool { return e.from != 0 && e.to != 0 }
	for el := core.Tick(0); el < 60_000_000; el += TickInterval {
		n.renew(1, 2)
		n.renew(2, 1)
		n.slowStep(&s, &started, alive, 1, 2)
		n.inbox = n.inbox[:0]
		proposeEvery100ms(n, el, 1, 2)
	}
	for _, i := range []int{1, 2} {
		if after := n.r[i].s.hungAfter(); after > HungTicks<<maxHungShift {
			t.Errorf("replica %d takes its disk for hung only after %d ticks", i, after)
		}
	}
}

// proposeEvery100ms has the one of who that leads propose an entry once every 100 ms of el.
func proposeEvery100ms(n *testNet, el core.Tick, who ...int) {
	if l := n.leaderOf(who...); el%100_000 == 0 && l >= 0 {
		n.call(l, func(ctx *core.Context, out *Output) { _ = n.r[l].s.Propose(ctx, []byte("x"), out) })
	}
}

// The backoff's longest election timeout is the shortest that outlasts a vote's two rounds at the
// hang cap: with a shorter one a voter that slow never grants in time, a longer one only slows failover.
func TestABackoffCapOutlastsTwoRoundsAtTheHangCap(t *testing.T) {
	if two := 2 * HungTicks << maxHungShift; ElectionTick<<maxLostShift < two || ElectionTick<<(maxLostShift-1) >= two {
		t.Errorf("election timeout backs off to %d ticks, want the least power of two times %d reaching %d", ElectionTick<<maxLostShift, ElectionTick, two)
	}
}

// A leader's round in flight reports how long it has waited against its hang threshold, which a
// round past it doubles once it lands: what facts show of a leader near its hang.
func TestALeaderReportsItsRoundWaitAgainstItsHangThreshold(t *testing.T) {
	n := newNet(t, 3, 0)
	n.renewAll()
	n.elect(0)
	n.renewAll()
	n.propose(0, []byte("slow"))
	for range HungTicks / 2 {
		n.renewAll()
		n.advance(TickInterval, 0)
	}
	if waited, after := n.r[0].s.RoundWait(); waited != HungTicks/2*TickInterval || after != HungTicks*TickInterval {
		t.Fatalf("round wait %d of %d us, want %d of %d", waited, after, HungTicks/2*TickInterval, HungTicks*TickInterval)
	}
	for range HungTicks {
		n.renewAll()
		n.advance(TickInterval, 0)
	}
	n.durable(0)
	if waited, after := n.r[0].s.RoundWait(); waited != 0 || after != 2*HungTicks*TickInterval {
		t.Fatalf("after a round past the threshold: round wait %d of %d us, want 0 of %d", waited, after, 2*HungTicks*TickInterval)
	}
}
