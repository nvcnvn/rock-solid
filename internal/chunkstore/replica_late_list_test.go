package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// sent is a message as its receiver takes it: its frame and the data beside it.
type sent struct{ frame, data []byte }

func (m sent) kind() Kind {
	if len(m.frame) < headSize {
		return 0
	}
	return Kind(m.frame[1])
}

// sentBy is the message a sends from node d's loop, none for another action.
func (c *rcluster) sentBy(d int, a *core.Action) sent {
	if a.Kind != core.ActNetSend {
		return sent{}
	}
	pool := c.s.Node(uint32(d)).Pool()
	b, n := Frame(pool, &a.Msg)
	m := sent{frame: slices.Clone(b)}
	if n > 0 {
		m.data = slices.Clone(pool.Bytes(a.Msg.Buf)[:n])
	}
	return m
}

// arrives has r take m from peer as one event of the pass under way.
func arrives(t *testing.T, ctx *core.Context, r *Replica, peer core.NodeID, m sent, out *ReplicaOutput) {
	t.Helper()
	ev := core.Event{Kind: core.EvNetRecv, Peer: peer}
	data := core.NoBuf
	if len(m.data) > 0 {
		var err error
		if data, err = ctx.Pool.AllocZeroed(len(m.data)); err != nil {
			t.Fatal(err)
		}
		copy(ctx.Pool.Bytes(data), m.data)
	}
	if err := Attach(ctx.Pool, &ev.Msg, m.frame, data); err != nil {
		t.Fatal(err)
	}
	r.OnEvent(ctx, &ev, out)
}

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

// Disk 2 led PG 0 and alone logged Z, which the next interval drops: disk 2's list has an image entry for the chunk at X. The list went
// unanswered for a second, so its primary sent it twice, and the copy arrives with the first acknowledged write W of the interval behind it.
// Logged after W, the copy would have disk 2's next replay settle the chunk at X, and disk 2 would veto W though disks 1 and 3 hold it.
func TestAListThatComesTwiceIsNotLoggedBehindAWrite(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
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
		t.Fatal("the shape needs Z on disk 2 alone")
	}
	c.s.Heal(1, 0)
	c.s.Heal(1, 2)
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
	c.settle()
	c.s.Crash(1, func(int, int, core.LBA) bool { return true })
	c.s.Restart(1)
	c.runFor(1_000_000)
	c.publish(c.next(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) }), true)
	c.runFor(5_000_000)
	if got := c.readNow(pg0, ch, 0, 1); len(got) != 1 || got[0] != 0x33 {
		t.Fatalf("the acknowledged W reads %x", got)
	}
}
