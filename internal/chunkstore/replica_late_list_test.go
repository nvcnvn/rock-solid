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

// Disk 3 comes back in PG 0, where it missed the acknowledged W, and in PG 1, which gives it an empty list for interval 4. PG 1's list
// waits for the next pass, as this one reads a page PG 0's primary asked for again, when a table that splits the pool arrives: new PG 1, the half of PG 0 that holds W, starts
// interval 4 too. Persisted as new PG 1's, the empty list would have disk 3 vouch that nothing was kept, and W would be dropped.
func TestAListThatWaitsAcrossASplitIsNoHalfs(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 2)
	tbl.Pools[0].PGs[1].Members = slices.Clone(tbl.Pools[0].PGs[0].Members)
	c := newRCluster(t, tbl)
	c.untilActive()
	c.publish(c.next(func(t *Table) { setInterval(t, pg1, 2) }), true)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown); mark(t, pg1, 3, MarkDown) }), true)
	ch := chunkIn(pg1, 8, 0)
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{0xAA}, core.BlockSize))
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("W answered %+v", rp)
	}
	c.settle()
	h := c.holdLists(2)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp); mark(t, pg1, 3, MarkUp) }), false)
	c.untilHeld(h, pg0, pg1)
	next := split(cloneTable(c.table))
	if a, b := c.table.Pools[0].PGs[1].Interval, next.Pools[0].PGs[1].Interval; a != b {
		t.Fatalf("old PG 1 is in interval %d and new PG 1 in %d: the shape needs one number", a, b)
	}
	c.table = next
	c.noteTable(&next)
	c.call(2, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		arrives(t, ctx, r, c.loops[0], h.asks[pg0], out)
		arrives(t, ctx, r, c.loops[0], h.lists[pg1], out)
		r.SetTable(ctx, next, out)
	})
	c.drop = nil
	c.runFor(20_000)
	if d := c.reps[2].Store().Decided(testPool, 1, 8); d == next.Pools[0].PGs[1].Interval && c.primary(pg1) != 2 {
		t.Errorf("disk 3 vouches for a decision of new PG 1's interval %d, which nobody made", d)
	}
	for d := range 2 {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, next, out) })
	}
	c.untilActive()
	if got := c.readNow(pg1, ch, 0, 1); len(got) != 1 || got[0] != 0xAA {
		t.Fatalf("the acknowledged W reads %x", got)
	}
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

// activatesUnheard has disk 1 activate what it leads in a table after newer, which records it active and which no other disk has.
func activatesUnheard(c *rcluster, newer Table) {
	c.t.Helper()
	for i := 0; !c.reported(); i++ {
		if i > 1_000_000 || !c.step() {
			c.t.Fatal("disk 1 never reports what it leads")
		}
	}
	c.hand(c.next(func(t *Table) { t.Epoch = newer.Epoch + 1 }), 0)
	c.untilActive()
	c.unrecorded = false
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
	c.unrecorded = true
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
	activatesUnheard(c, newer)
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
	c.unrecorded = true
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
	_, e := c.table.entry(pg0)
	k := e.Interval
	activatesUnheard(c, newer)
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

// Disk 2 led PG 0 and alone logged Z, which the next interval drops: disk 2's list has an image entry for the chunk at X. The list went
// unanswered for a second, so its primary sent it twice, and the copy arrives with the first acknowledged write W of the interval behind it.
// Logged after W, the copy would have disk 2's next replay settle the chunk at X, and disk 2 would veto W though disks 1 and 3 hold it.
func TestAListThatComesTwiceIsNotLoggedBehindAWrite(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := loneWrite(c)
	h := c.holdLists(1)
	c.publish(c.next(ledBy(1)), false)
	c.untilHeld(h, pg0)
	c.drop = nil
	list, ask := h.lists[pg0], h.asks[pg0]
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { arrives(t, ctx, r, c.loops[0], list, out) })
	c.untilActive()

	var write sent
	c.drop = func(d int, a *core.Action) bool {
		if m := c.sentBy(d, a); m.kind() == KindReplicaWrite && a.Peer == c.loops[1] && write.kind() == 0 {
			write = m
			return true
		}
		return false
	}
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize))
	for write.kind() == 0 {
		c.step()
	}
	c.drop = nil
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		for _, f := range []sent{ask, list, write} {
			arrives(t, ctx, r, c.loops[0], f, out)
		}
	})
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("W answered %+v", rp)
	}
	if !survivesReplayAndPeering(c, ch, 0x33) {
		t.Fatal("the acknowledged W is lost")
	}
}

// Only a copy of the very list a member logged is acknowledged unlogged: the list of another decision in the interval, of the same primary
// started again or of another sender under the same number, is logged, as its primary activates on the acknowledgment.
func TestAListOfAnotherDecisionIsLogged(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	ch := chunkIn(pg0, 1, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	for _, tc := range []struct {
		name string
		from int
		id   core.RequestID
		log  bool
	}{{"a copy", 0, 900, false}, {"another number", 0, 901, true}, {"another sender", 2, 900, true}} {
		c.drop = func(_ int, a *core.Action) bool {
			return a.Kind == core.ActNetSend && a.Msg.Len >= headSize && Kind(a.Msg.Body[1]) == KindPeer
		}
		c.publish(c.next(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) }), false)
		_, e := c.table.entry(pg0)
		list := func(from int, id core.RequestID, missing ...ChunkVersion) {
			c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
				p := Peering{Kind: KindPersist, ID: id, PG: c.pgFields(pg0), Disk: 2, Run: r.run, Missing: missing, Last: true}
				arrives(t, ctx, r, c.loops[from], sent{frame: AppendPeering(nil, &p)}, out)
			})
			c.runFor(50_000)
		}
		list(0, 900)
		if d := c.reps[1].Store().Decided(testPool, 0, 1); d != e.Interval {
			t.Fatalf("%s: disk 2 logged interval %d's list, want %d's", tc.name, d, e.Interval)
		}
		list(tc.from, tc.id, ChunkVersion{Chunk: ch, Version: MakeVersion(1, 1)})
		if x, _ := c.reps[1].Store().Index().Chunk(testPool, ch); (x.ListedIn == e.Interval) != tc.log {
			t.Errorf("%s: the chunk is listed in interval %d of %d, want the second list logged: %v", tc.name, x.ListedIn, e.Interval, tc.log)
		}
	}
}

// A copy of a list that waits for its pass, and one of a list on its way to the log, add no list of their own.
func TestACopyOfAListUnderWayIsNotTaken(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	c.settle()
	h := c.holdLists(1)
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	c.untilHeld(h, pg0)
	r := c.reps[1]
	takes := func(waiting, persisting int, ms ...sent) {
		t.Helper()
		c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			for _, m := range ms {
				arrives(t, ctx, r, c.loops[0], m, out)
			}
			if len(r.pager.lists) != waiting || len(r.persists) != persisting {
				t.Fatalf("%d lists wait and %d are on their way to the log, want %d and %d", len(r.pager.lists), len(r.persists), waiting, persisting)
			}
		})
	}
	list := h.lists[pg0]
	takes(1, 0, h.asks[pg0], list, list)
	for len(r.persists) == 0 {
		c.step()
	}
	takes(0, 1, list)
	c.drop = nil
	c.untilActive()
	if n := r.joined[0].lists; n != 1 {
		t.Fatalf("disk 2 logged %d lists, want the one", n)
	}
}
