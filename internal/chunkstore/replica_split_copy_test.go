package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Disk 1's recovery copy of chunk a waits for disk 3's acknowledgment when the pool splits. a is in new PG 2, a half of old PG 1, and
// new PG 1, a half of old PG 0, starts the interval old PG 1 was in. The acknowledgment comes between two pages of disk 1's own answer
// for new PG 2, and the copy counts from then on: its number must say so, though the PG and interval the copy names have not ended by number.
func TestACopyThatCountsAcrossASplitNumbersTheAnswerAnew(t *testing.T) {
	t.Parallel()
	tbl := rtable(4, 1)
	tbl.Pools[0].PGs[1].Members = slices.Clone(tbl.Pools[0].PGs[0].Members)
	c := newRCluster(t, tbl)
	for _, r := range c.reps {
		r.pager.page = 1
	}
	c.untilActive()
	both := func(m Mark) func(*Table) {
		return func(t *Table) { mark(t, pg1, 1, m); mark(t, pg1, 3, m) }
	}
	a, b := chunkIn(pg2, 8, 0), chunkIn(pg2, 8, 1)
	if compareKeys(a, b) > 0 {
		a, b = b, a
	}
	c.publish(c.next(both(MarkDown)), true)
	for _, ch := range []core.ChunkID{a, b} {
		c.until(c.write(pg1, ch, 0, []byte{1}))
	}
	c.settle()
	_, e := c.table.entry(pg1)
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, e.Interval+1) }), true)
	c.settle()
	var acks []sent
	c.drop = func(d int, act *core.Action) bool {
		m := c.sentBy(d, act)
		if d != 2 || m.kind() != KindAck {
			return false
		}
		acks = append(acks, m)
		return true
	}
	c.publish(c.next(both(MarkUp)), false)
	reach := func(what string, f func() bool) {
		t.Helper()
		for i := 0; !f(); i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatalf("never reached %s", what)
			}
		}
	}
	reach("disk 3's acknowledgments", func() bool { return len(acks) > 0 })
	c.runFor(20_000)
	next := split(cloneTable(c.table))
	if was, now := c.table.Pools[0].PGs[1].Interval, next.Pools[0].PGs[1].Interval; was != now {
		t.Fatalf("old PG 1 is in interval %d and new PG 1 in %d: the shape needs one number", was, now)
	}
	c.publish(next, false)
	var first ChunkPeer
	reach("disk 1's first page for new PG 2", func() bool {
		if i := c.reps[0].lead(pg2); i >= 0 && c.reps[0].leads[i].peer != nil {
			gs := c.reps[0].leads[i].peer.gathers
			if j := slices.IndexFunc(gs, func(g gather) bool { return g.disk == 1 && g.page == 1 }); j >= 0 {
				first = gs[j].chunks[0]
				return true
			}
		}
		return false
	})
	if first.Chunk != a || !first.Listed {
		t.Fatalf("the first page has %+v, want %v listed", first, a)
	}
	c.drop = nil
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		before := r.answerOf(pg2)
		for _, m := range acks {
			arrives(t, ctx, r, c.loops[2], m, out)
		}
		x, _ := r.st.Index().Chunk(testPool, a)
		t.Logf("listed in %d, answer %d then %d", x.ListedIn, before, r.answerOf(pg2))
		if x.ListedIn == 0 && r.answerOf(pg2) == before {
			t.Errorf("the copy of %v counts since, and disk 1's answer for new PG 2 has number %d as before", a, before)
		}
	})
	c.settle()
}
