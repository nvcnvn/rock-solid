package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// heldPeering is what holdLists kept from a disk: its missing lists, one short part each, and copies of the asks for its first pages, by PG.
type heldPeering struct{ lists, asks map[core.PGID]sent }

// holdLists keeps from node n's disk the missing lists it is sent from here on.
func (c *rcluster) holdLists(n int) heldPeering {
	h := heldPeering{lists: map[core.PGID]sent{}, asks: map[core.PGID]sent{}}
	c.drop = func(d int, a *core.Action) bool {
		m := c.sentBy(d, a)
		if m.kind() != KindPersist && m.kind() != KindPeer || a.Peer != c.loops[n] {
			return false
		}
		var p Peering
		if err := DecodePeering(m.frame, 0, &p); err != nil {
			c.t.Fatal(err)
		}
		if p.Kind == KindPeer {
			if p.Page == 0 {
				h.asks[p.PG.PG] = m
			}
			return false
		}
		if !p.Last {
			c.t.Fatalf("PG %v has a list of more than one part: the shape needs short ones", p.PG.PG)
		}
		h.lists[p.PG.PG] = m
		return true
	}
	return h
}

// untilHeld steps until h has a list and an ask of each of pgs.
func (c *rcluster) untilHeld(h heldPeering, pgs ...core.PGID) {
	c.t.Helper()
	for range 1_000_000 {
		if !slices.ContainsFunc(pgs, func(pg core.PGID) bool { return h.lists[pg].kind() == 0 || h.asks[pg].kind() == 0 }) {
			return
		}
		c.step()
	}
	c.t.Fatalf("held lists of %d PGs, want %v", len(h.lists), pgs)
}

// loneWrite writes X to a chunk of PG 0, which disk 2 leads, and then Z, which only disk 2 logs, so that the list the next interval
// gives disk 2 has an image entry for the chunk at X. It returns the chunk.
func loneWrite(c *rcluster) core.ChunkID {
	c.t.Helper()
	c.publish(c.next(ledBy(2)), true)
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, bytes.Repeat([]byte{0x11}, core.BlockSize)))
	c.settle()
	x := c.newest(1, ch)
	c.s.Partition(1, 0, true)
	c.s.Partition(1, 2, true)
	c.write(pg0, ch, 0, bytes.Repeat([]byte{0x22}, core.BlockSize))
	c.runFor(5_000)
	if c.newest(1, ch) == x || c.newest(0, ch) != x || c.newest(2, ch) != x {
		c.t.Fatal("the shape needs Z on disk 2 alone")
	}
	c.s.Heal(1, 0)
	c.s.Heal(1, 2)
	return ch
}

// survivesReplayAndPeering restarts disk 2, whose replay settles what its last list in the log says, has PG 0 peer again, and reports whether ch
// still reads the acknowledged W, all of byte w.
func survivesReplayAndPeering(c *rcluster, ch core.ChunkID, w byte) bool {
	c.t.Helper()
	c.settle()
	c.s.Crash(1, func(int, int, core.LBA) bool { return true })
	c.s.Restart(1)
	c.runFor(1_000_000)
	c.publish(c.next(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) }), true)
	c.runFor(5_000_000)
	return c.readNow(pg0, ch, 0, 1)[0] == w
}

// listWaitsAtDiskTwo reports whether disk 2 keeps a missing list until it has the table it was sent under.
func listWaitsAtDiskTwo(c *rcluster) bool {
	return slices.ContainsFunc(c.reps[1].parked, func(p parkedMsg) bool { return p.kind == KindPersist })
}

// restartOnOlder restarts disk n+1's node with table old as its first, which then learns the table of now: only a first table has
// it ask for a new interval, so it peers again in the interval it led.
func restartOnOlder(c *rcluster, n int, old Table) {
	c.t.Helper()
	now := c.table
	c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
	c.table = old
	c.s.Restart(uint32(n))
	c.table = now
	for i := 0; !c.reps[n].st.Serving() || c.reps[n].table.Epoch == 0; i++ {
		if i == 1_000_000 || !c.step() {
			c.t.Fatalf("disk %d does not serve", n+1)
		}
	}
	c.call(n, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, now, out) })
}

// Disk 2's acknowledgment of its list takes over a second on a congested link, and disk 1 has adopted a table that leaves the PG as it is
// meanwhile. So disk 1 sends the list again under that table, which disk 2 lacks, and the copy waits there. The acknowledgment comes, disk 1
// activates and acknowledges W, and then the table reaches disk 2. Every link delivers in order and no process restarts before W. Logged behind W,
// the copy would have disk 2's next replay settle the chunk below W, and disk 2 would veto W though disks 1 and 3 hold it.
func TestACopyOfAListThatWaitedForATableIsNotLoggedBehindAWrite(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		if kept := copyBehindWriteRun(t, plant); kept == plant {
			t.Errorf("listTwice %v: the acknowledged W survives: %v", plant, kept)
		}
	}
}

func copyBehindWriteRun(t *testing.T, plant bool) bool {
	c := newRCluster(t, rtable(4, 2))
	plantAll(c, func(p *replicaPlants) { p.listTwice = plant })
	ch := loneWrite(c)
	acked := false
	c.drop = func(d int, a *core.Action) bool {
		if m := c.sentBy(d, a); d == 1 && m.kind() == KindPersistAck && !acked {
			acked = true
			c.s.Queue(1, 0, 1_300_000)
		}
		return false
	}
	c.publish(c.next(ledBy(1)), false)
	reach := func(what string, f func() bool) {
		t.Helper()
		for i := 0; !f(); i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatalf("never reached %s", what)
			}
		}
	}
	reach("disk 2's first acknowledgment", func() bool { return acked })
	c.runFor(10_000)
	c.s.Queue(1, 0, 0)
	newer := c.next(func(*Table) {})
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, newer, out) })
	reach("a copy of the list that waits for its table at disk 2", func() bool { return listWaitsAtDiskTwo(c) })
	c.untilActive()
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize))
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK || !listWaitsAtDiskTwo(c) {
		t.Fatalf("W answered %+v, the copy still waits: %v", rp, listWaitsAtDiskTwo(c))
	}
	c.publish(newer, true)
	return survivesReplayAndPeering(c, ch, 0x33)
}

// Disk 1 decides interval k, adopts a table that leaves the PG as it is, and tags its list for disk 2 with it, so the list waits at disk 2
// for that table (park). Disk 1 restarts onto a table before k's, learns k's, peers in k again, activates it and acknowledges W. Then the
// newer table reaches disk 2, which takes the first run's list behind W. Each link delivers in order. It is no copy of the last list disk 2
// logged, so it is logged, and disk 2's next replay settles the chunk below W and vetoes W.
func TestAListOfAnEarlierDecisionIsNotLoggedBehindAWrite(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		if kept := olderListRun(t, plant); kept == plant {
			t.Errorf("olderList %v: the acknowledged W survives: %v", plant, kept)
		}
	}
}

func olderListRun(t *testing.T, plant bool) bool {
	c := newRCluster(t, rtable(4, 2))
	plantAll(c, func(p *replicaPlants) { p.olderList = plant })
	ch := loneWrite(c)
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
	c.untilActive()
	_, e := c.table.entry(pg0)
	k := e.Interval
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize))
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK || intervalOf(c.newest(0, ch)) != k {
		t.Fatalf("W answered %+v, newest %#x, interval %d", rp, c.newest(0, ch), k)
	}
	c.publish(newer, true)
	return survivesReplayAndPeering(c, ch, 0x33)
}

// Disk 2 hears peering 900 of an interval and then 901. From then on it answers and takes the list of 901 alone, a late copy of 900's ask
// changes that no more than its list does, and what it heard ends with the interval.
func TestAMemberTakesTheListOfTheNewestPeeringItHeard(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	c.drop = func(n int, a *core.Action) bool {
		k := c.sentBy(n, a).kind()
		return k == KindPeer || k == KindPersist
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	gets := func(p Peering) {
		p.PG, p.Disk = c.pgFields(pg0), 2
		c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			p.Run = 0
			if p.Kind == KindPersist {
				p.Run = r.run
			}
			arrives(t, ctx, r, c.loops[0], sent{frame: AppendPeering(nil, &p)}, out)
		})
		c.runFor(50_000)
	}
	ask := func(id core.RequestID) { gets(Peering{Kind: KindPeer, ID: id}) }
	list := func(id core.RequestID) {
		gets(Peering{Kind: KindPersist, ID: id, Missing: []ChunkVersion{{Chunk: ch, Version: MakeVersion(1, 1)}}, Last: true})
	}
	decided := func() uint32 { return c.reps[1].Store().Decided(testPool, 0, 1) }
	ask(900)
	ask(901)
	ask(900)
	list(900)
	if decided() == 2 {
		t.Fatal("disk 2 logged the list of a peering older than the newest it heard")
	}
	list(901)
	if decided() != 2 {
		t.Fatalf("disk 2 logged interval %d's list, want 2's", decided())
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 3) }), false)
	if h := c.reps[1].heard; len(h) != 0 {
		t.Fatalf("disk 2 remembers %+v past the interval's end", h)
	}
}
