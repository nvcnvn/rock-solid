package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

// handPeering is PG 0 in interval 2 with disk 1's own peering silenced, so that a test hands disk 2 each ask and list; acks are disk 2's
// answers to the lists, and early is set by one that claims an interval disk 2's store has not logged.
type handPeering struct {
	*rcluster
	ch    core.ChunkID
	acks  []Peering
	early bool
}

func newHandPeering(t *testing.T) *handPeering {
	c := &handPeering{rcluster: newRCluster(t, rtable(1, 2)), ch: chunkIn(pg0, 1, 0)}
	c.until(c.write(pg0, c.ch, 0, []byte{1}))
	c.settle()
	c.drop = func(n int, a *core.Action) bool {
		m := c.sentBy(n, a)
		if m.kind() == KindPersistAck && n == 1 {
			var p Peering
			if err := DecodePeering(m.frame, 0, &p); err != nil {
				t.Fatal(err)
			}
			p.Chunks, p.Missing, p.Images = nil, nil, nil
			c.acks = append(c.acks, p)
			c.early = c.early || p.Decided > c.decided()
		}
		return m.kind() == KindPeer || m.kind() == KindPersist
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	return c
}

func (c *handPeering) decided() uint32 { return c.reps[1].Store().Decided(testPool, 0, 1) }

func (c *handPeering) ask(from core.NodeID, id core.RequestID) {
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		arrives(c.t, ctx, r, from, sent{frame: AppendPeering(nil, &Peering{Kind: KindPeer, ID: id, PG: c.pgFields(pg0), Disk: 2})}, out)
	})
	c.runFor(50_000)
}

func (c *handPeering) list(id core.RequestID, run uint64, missing ...ChunkVersion) sent {
	return sent{frame: AppendPeering(nil, &Peering{Kind: KindPersist, ID: id, PG: c.pgFields(pg0), Disk: 2, Run: run, Missing: missing})}
}

func (c *handPeering) take(from core.NodeID, ms ...sent) {
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		for _, m := range ms {
			arrives(c.t, ctx, r, from, m, out)
		}
	})
}

// Copies that come while the first is on its way to the log are logged once, and no acknowledgment is ahead of the log.
func TestReviewACopyOfAListUnderWayIsAcknowledgedOnceItIsDurable(t *testing.T) {
	t.Parallel()
	c := newHandPeering(t)
	c.ask(c.loops[0], 900)
	m := c.list(900, c.reps[1].run)
	c.take(c.loops[0], m, m, m)
	if n := len(c.reps[1].persists); n != 1 || len(c.acks) != 0 {
		t.Fatalf("%d lists on their way and acknowledgments %+v, want one and none", n, c.acks)
	}
	c.runFor(50_000)
	c.take(c.loops[0], m)
	if c.early || len(c.acks) != 2 || c.acks[0].Decided != 2 || c.acks[1].Decided != 2 || len(c.reps[1].persists) != 0 {
		t.Fatalf("acknowledgments %+v, ahead of the log: %v", c.acks, c.early)
	}
}

// A list whose persist failed is refused, and its copy logged rather than only acknowledged.
func TestReviewACopyOfAListWhosePersistFailedIsLogged(t *testing.T) {
	t.Parallel()
	c := newHandPeering(t)
	c.ask(c.loops[0], 900)
	m := c.list(900, c.reps[1].run)
	c.take(c.loops[0], m)
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.persisted(ctx, Reply{ID: r.persists[0].id, Err: disklog.ErrNoSpace}, out)
	})
	c.take(c.loops[0], m)
	if n := len(c.reps[1].persists); n != 1 {
		t.Fatalf("%d lists on their way after the failed one's copy, want 1", n)
	}
	c.runFor(50_000)
	if n := len(c.acks); n != 2 || c.acks[0].Decided != 0 || c.acks[1].Decided != 2 {
		t.Fatalf("acknowledgments %+v, want a refusal and then interval 2", c.acks)
	}
}

// A store that rebuilt its index neither acknowledges nor logs a copy of a list of the run before, logged or still on its way, and asks for the next interval.
func TestReviewACopyOfAListOfTheRunBeforeARebuildIsRefused(t *testing.T) {
	t.Parallel()
	for _, underWay := range []bool{false, true} {
		c := newHandPeering(t)
		c.ask(c.loops[0], 900)
		m := c.list(900, c.reps[1].run)
		c.take(c.loops[0], m)
		if !underWay {
			c.runFor(50_000)
		}
		c.rebuildIndex(1)
		c.runFor(2 * RetryAfter)
		c.acks = nil
		c.take(c.loops[0], m)
		if r := c.reps[1]; len(c.acks) != 1 || c.acks[0].Decided != 0 || len(r.persists) != 0 || r.mayJoin(pg0, 2) || len(r.asks) != 1 {
			t.Fatalf("under way %v: acknowledgments %+v, %d on their way, joined %+v, asks %+v", underWay, c.acks, len(r.persists), r.joined, r.asks)
		}
	}
}

// The newer peering's list is logged though it is empty and the interval joined already; a copy of the older one is then not even acknowledged.
func TestReviewAnEmptyListOfTheNewerPeeringIsLogged(t *testing.T) {
	t.Parallel()
	c := newHandPeering(t)
	c.ask(c.loops[0], 900)
	run := c.reps[1].run
	older := c.list(900, run, ChunkVersion{Chunk: c.ch, Version: MakeVersion(1, 1)})
	c.take(c.loops[0], older)
	c.runFor(50_000)
	c.ask(c.loops[0], 901)
	c.take(c.loops[0], c.list(901, run))
	if n := len(c.reps[1].persists); n != 1 {
		t.Fatalf("%d lists on their way, want the newer peering's", n)
	}
	c.runFor(50_000)
	c.acks = nil
	c.take(c.loops[0], older)
	c.runFor(50_000)
	if j := c.reps[1].joined; len(c.acks) != 0 || len(j) != 1 || j[0].last.id != 901 {
		t.Fatalf("the older list was answered %+v, joined %+v", c.acks, j)
	}
}

// The primary's disk answers from another loop since its restart, as a restart may renumber a node's disks, and the last ask of its run before comes, first
// heard, behind the new run's: links to two loops have no order between them. The live peering's list must still be taken.
func TestReviewALateAskFromThePrimarysFormerLoopStopsNoPeering(t *testing.T) {
	t.Parallel()
	c := newHandPeering(t)
	former := core.NodeID{Node: c.loops[0].Node, Loop: c.loops[0].Loop + 1}
	c.ask(c.loops[0], 901)
	c.ask(former, 900)
	for range 30 {
		c.ask(c.loops[0], 901)
		c.take(c.loops[0], c.list(901, c.reps[1].run))
		c.runFor(RetryAfter)
	}
	if c.decided() != 2 {
		t.Fatalf("30 s of the live peering's lists: disk 2 logged interval %d's, acknowledgments %+v, asks %+v", c.decided(), c.acks, c.reps[1].asks)
	}
}

// Disk 2's table stands still while the PG's primary peers in one newer interval after another.
func TestReviewWhatAMemberHeardStaysSmallWhileItsTableStandsStill(t *testing.T) {
	t.Parallel()
	c := newHandPeering(t)
	f := c.pgFields(pg0)
	for i := range 1_000 {
		p := Peering{Kind: KindPeer, ID: core.RequestID(1_000 + i), PG: PGFields{Epoch: f.Epoch + 1 + uint64(i), PG: pg0, Interval: f.Interval + 1 + uint32(i)}, Disk: 2}
		c.take(c.loops[0], sent{frame: AppendPeering(nil, &p)})
	}
	if n := len(c.reps[1].heard); n > 2 {
		t.Fatalf("disk 2 remembers the peerings of %d intervals of one PG", n)
	}
}

// Disk 1 restarts onto an older table twice while its first run's list waits at disk 2: refusing that list costs the PG no time against taking it.
func TestReviewAPrimaryRestartedTwiceOnAnOlderTableActivatesAsSoonAsBefore(t *testing.T) {
	t.Parallel()
	took := func(plant bool) core.Tick {
		c := newRCluster(t, rtable(4, 2))
		plantAll(c, func(p *replicaPlants) { p.olderList = plant })
		loneWrite(c)
		h := c.holdLists(1)
		old := c.table
		c.publish(c.next(ledBy(1)), false)
		c.untilHeld(h, pg0)
		c.drop = nil
		newer := c.next(func(*Table) {})
		c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, newer, out) })
		for i := 0; !listWaitsAtDiskTwo(c); i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatal("no list waits for its table at disk 2")
			}
		}
		restartOnOlder(c, 0, old)
		c.runFor(RetryAfter)
		from := c.s.Time()
		restartOnOlder(c, 0, old)
		c.untilActive()
		return c.s.Time() - from
	}
	with, without := took(false), took(true)
	t.Logf("active %d µs after the second restart with the rule, %d without", with, without)
	if with > without+RetryAfter {
		t.Fatal("the rule holds the PG up")
	}
}
