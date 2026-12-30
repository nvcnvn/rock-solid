package meta

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// hour is a consistency_interval no test of a comparison after a restart reaches.
const hour = core.Tick(3_600_000_000)

// ticksLeased is n heartbeats, every lease renewed before each.
func (c *group) ticksLeased(n int) {
	for range n {
		c.renewLeases()
		c.heartbeat()
	}
}

func (c *group) check(i int) raftshard.Check { return c.n[i].s.Raft().Check() }

// comparedPast reports whether every replica hashed the state alike at one marker past index at.
func (c *group) comparedPast(at uint64) bool {
	a := c.check(0)
	for i := range c.n {
		if k := c.check(i); k.Index != a.Index || k.Hash != a.Hash {
			return false
		}
	}
	return a.Index > at
}

func (c *group) mustCompare(at uint64) {
	c.t.Helper()
	if !c.comparedPast(at) {
		c.t.Fatalf("checks %+v, %+v, %+v, none past %d", c.check(0), c.check(1), c.check(2), at)
	}
}

// restartable is a group of three whose voters compared since each started, its leader and a follower.
func restartable(t *testing.T) (c *group, l, f int) {
	c = newCheckedGroup(t, 3, false, hour)
	c.renewLeases()
	l = c.elect()
	c.txn(l, ops(Put(b("a"), b("1"))), 1)
	c.ticksLeased(5)
	c.mustCompare(0)
	return c, l, (l + 1) % 3
}

// held is the index of the last entry replica i's storage holds.
func (c *group) held(i int) uint64 {
	last, _ := c.n[i].st.LastIndex()
	return last
}

// A voter that restarted, as on another release, has the group compare its replicas at once, once:
// it hashed nothing yet, and the next marker of consistency_interval is up to an hour away. No mark
// tells anyone: the restart alone does.
func TestAGroupComparesOnceAVoterRestarts(t *testing.T) {
	c, l, f := restartable(t)
	at := c.check(l).Index
	c.ticksLeased(20)
	if now := c.check(l).Index; now != at {
		t.Fatalf("the group compared again at %d, after %d, with nothing restarted", now, at)
	}
	for _, i := range []int{f, f, l} {
		at = c.held(l)
		c.restart(i)
		c.ticksLeased(60)
		c.mustCompare(at)
		if c.n[i].s.Replayed() {
			t.Fatalf("replica %d reports the marker at %d as one its log held at its start, %d", i, c.check(i).Index, at)
		}
		at = c.check(f).Index
		c.ticksLeased(20)
		if now := c.check(f).Index; now != at {
			t.Fatalf("the group compared again at %d, after %d", now, at)
		}
	}
}

// The marker waits for a voter still away, which would otherwise be handed it inside a snapshot and hash nothing.
func TestTheComparisonAfterARestartWaitsForEveryVoter(t *testing.T) {
	c, l, f := restartable(t)
	away := (l + 2) % 3
	c.cut[away] = true
	c.ticksLeased(20)
	at := c.held(l)
	was := c.check(l).Index
	c.restart(f)
	c.ticksLeased(20)
	if k := c.check(l); k.Index != was {
		t.Fatalf("the leader marked at %d with a voter away", k.Index)
	}
	c.cut[away] = false
	c.ticksLeased(60)
	c.mustCompare(at)
}

// The leader stops before it marked: the voter that leads next saw the restart as a follower, and marks.
func TestTheNextLeaderComparesForTheLastOne(t *testing.T) {
	c, l, f := restartable(t)
	n := (l + 2) % 3
	c.restart(f)
	c.txn(l, ops(Put(b("a"), b("2"))), 2)
	for range 5 {
		c.tickHolding(f)
	}
	at := c.n[n].s.State().Applied()
	if k := c.check(l); k.Index >= at {
		t.Fatalf("the leader marked at %d with a voter behind", k.Index)
	}
	run := c.n[l].s.cmp.asked
	c.cut[l] = true
	c.settle()
	for c.leader() < 0 {
		c.ticksLeased(1)
	}
	if got := c.leader(); got != n {
		t.Fatalf("replica %d leads, want %d", got, n)
	}
	c.cut[l] = false
	c.ticksLeased(60)
	if c.leader() != n || run != c.n[l].s.cmp.asked {
		t.Fatalf("replica %d leads, want %d", c.leader(), n)
	}
	c.mustCompare(at)
}

// A leader proposes one marker and waits for it, and a follower that applied it owes none: the next
// leader, with nothing restarted since, compares no more.
func TestOneMarkerIsOwedForARestart(t *testing.T) {
	c, l, f := restartable(t)
	c.restart(f)
	was := c.held(l)
	for range 40 {
		c.tickHolding(f, 3-l-f)
	}
	if last := c.held(l); last != was+1 || c.n[l].s.State().Applied() > was {
		t.Fatalf("the leader's log grew from %d to %d, want one marker", was, last)
	}
	c.ticksLeased(20)
	c.mustCompare(was)
	at := c.check(l).Index
	c.cut[l] = true
	for c.leader() < 0 {
		c.ticksLeased(1)
	}
	n := c.leader()
	c.cut[l] = false
	c.ticksLeased(60)
	if now := c.check(n).Index; c.leader() != n || now != at {
		t.Fatalf("replica %d leads after %d and compared again at %d, after %d", c.leader(), n, now, at)
	}
}

// A marker under way as a voter restarts is in the log it stopped with, so its process may apply it
// again and nothing new: the leader, which applies that marker once it saw the restart, owes another.
func TestAMarkerHeldAtTheRestartPaysNothing(t *testing.T) {
	c, l, f := restartable(t)
	c.call(l, func(ctx *core.Context, out *Output) {
		if err := c.n[l].s.raft.Propose(ctx, markerEntry, &out.Raft); err != nil {
			t.Fatal(err)
		}
	})
	c.durable(l)
	c.deliver(func(e envelope) bool { return e.to == f })
	c.durable(f)
	held := c.held(f)
	if held != c.held(l) || c.check(l).Index == held {
		t.Fatalf("the follower holds %d, the leader %d, compared at %d: want the marker held and not applied", held, c.held(l), c.check(l).Index)
	}
	c.restart(f)
	c.inbox = c.inbox[:0]
	c.renewLeases()
	c.call(l, func(ctx *core.Context, out *Output) {
		c.n[l].s.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: 1}, out)
	})
	if k := c.check(l); k.Index == held {
		t.Fatal("the marker committed before the leader saw the restart")
	}
	c.ticksLeased(60)
	c.mustCompare(held)
	if c.n[f].s.Replayed() {
		t.Fatalf("the restarted replica reports the marker at %d as one its log held at its start, %d", c.check(f).Index, held)
	}
}

// A restarted replica applies the last marker of its log again, and says of that check that its log held it.
func TestACheckAtAMarkerTheLogHeldSaysSo(t *testing.T) {
	c, l, f := restartable(t)
	was := c.check(l)
	c.restart(f)
	if c.check(f).Index != 0 || c.n[f].s.Replayed() {
		t.Fatalf("a replica just started reports the check %+v", c.check(f))
	}
	for range 3 {
		c.heartbeat()
	}
	if k := c.check(f); k.Index != was.Index || k.Hash != was.Hash || !c.n[f].s.Replayed() || c.n[l].s.Replayed() {
		t.Fatalf("the restarted replica reports %+v, replayed %v, want %+v replayed; the leader's replayed: %v", k, c.n[f].s.Replayed(), was, c.n[l].s.Replayed())
	}
}

// A replica that restarts with entries no other took has them replaced: a later leader's marker at the
// same index is new to it, and once it leads again, its shorter log leaves no marker owed past its end.
func TestAReplacedLogEndHoldsNoMarker(t *testing.T) {
	c, l, _ := restartable(t)
	c.cut[l] = true
	for i := range uint64(8) {
		c.txn(l, ops(Put(b("a"), b("9"))), 20+i)
		if c.n[l].flush != 0 {
			c.durable(l)
		}
	}
	end := c.held(l)
	c.inbox = c.inbox[:0]
	for c.leader() < 0 {
		c.ticksLeased(1)
	}
	at := c.held(c.leader())
	c.restart(l)
	c.cut[l] = false
	c.ticksLeased(60)
	c.mustCompare(at)
	if k := c.check(l); k.Index > end || c.n[l].s.Replayed() {
		t.Fatalf("the check at %d, the log at the start ended at %d: replayed %v, want a new marker at or before that end", k.Index, end, c.n[l].s.Replayed())
	}
	for i := range c.n {
		c.cut[i] = i == c.leader()
	}
	for c.leader() != l {
		for i := range c.n {
			c.cut[i] = false
		}
		if n := c.leader(); n >= 0 && n != l {
			c.call(n, func(ctx *core.Context, out *Output) {
				c.n[n].s.raft.SetMaintenance([]uint32{uint32(n), uint32(3 - n - l)})
			})
		}
		c.ticksLeased(1)
	}
	at = c.check(l).Index
	c.ticksLeased(20)
	if c.n[l].s.cmp.due {
		c.t.Fatalf("replica %d leads and still owes a marker past %d, its log's end %d, last compared at %d", l, c.n[l].s.cmp.owed, c.held(l), at)
	}
}

// tickHolding is a heartbeat in which the disks of the replicas held make no round durable, so each
// answers its leader's lease and fortification and takes no entry.
func (c *group) tickHolding(held ...int) {
	c.renewLeases()
	for range raftshard.HeartbeatTick {
		c.now += raftshard.TickInterval
		for i := range c.n {
			c.call(i, func(ctx *core.Context, out *Output) {
				c.n[i].s.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: 1}, out)
			})
		}
		for busy := true; busy; {
			c.deliver(nil)
			busy = false
			for i, r := range c.n {
				if !slices.Contains(held, i) && r.flush != 0 {
					c.durable(i)
					busy = true
				}
			}
		}
	}
}

// The marker waits for a voter that lacks what the leader's log held as it saw the restart.
func TestTheMarkerWaitsForAVoterBehind(t *testing.T) {
	c, l, f := restartable(t)
	for round := range uint64(2) {
		was := c.check(l).Index
		c.restart(f)
		c.txn(l, ops(Put(b("a"), b("2"))), 10+round)
		for range 5 {
			c.tickHolding(f)
		}
		at := c.n[l].s.State().Applied()
		if a := c.answer(l, 10+round); a.Err != nil {
			t.Fatalf("round %d: the Txn answered %+v", round, a)
		}
		if k := c.check(l); k.Index != was {
			t.Fatalf("round %d: the leader marked at %d with a voter behind", round, k.Index)
		}
		c.settle()
		c.ticksLeased(20)
		c.mustCompare(at)
	}
}

// Writes that never stop hold no marker back: it waits for what the log held at the restart, not for
// what came since, though each loop pass of the leader finds an entry no voter took yet.
func TestSteadyWritesHoldNoMarkerBack(t *testing.T) {
	c, l, f := restartable(t)
	at := c.held(l)
	c.restart(f)
	for i := range uint64(600) {
		if i%10 == 0 {
			c.renewLeases()
		}
		c.now += raftshard.TickInterval
		c.txn(l, ops(Put(b("a"), b("2"))), 100+i)
		for j := range c.n {
			c.call(j, func(ctx *core.Context, out *Output) {
				c.n[j].s.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: 1}, out)
			})
		}
		c.settle()
		if c.comparedPast(at) {
			return
		}
	}
	c.mustCompare(at)
}
