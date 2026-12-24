package chunkstore

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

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

// Disk 1 decides interval k, adopts a table that leaves the PG as it is, and tags its list for disk 2 with it, so the list waits at disk 2
// for that table (park). Disk 1 restarts onto a table before k's, learns k's, peers in k again, activates it and acknowledges W. Then the
// newer table reaches disk 2, which takes the first run's list behind W. Each link delivers in order. It is no copy of the last list disk 2
// logged, so it is logged, and disk 2's next replay settles the chunk below W and vetoes W.
func TestAListOfAPrimarysEarlierRunIsNotLoggedBehindAWrite(t *testing.T) {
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
	old := c.table
	c.publish(c.next(ledBy(1)), false)
	c.untilHeld(h, pg0)
	c.drop = nil
	newer := c.next(func(*Table) {})
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, newer, out) })
	waits := func() bool {
		return slices.ContainsFunc(c.reps[1].parked, func(p parkedMsg) bool { return p.kind == KindPersist })
	}
	for i := 0; !waits(); i++ {
		if i > 1_000_000 || !c.step() {
			t.Fatal("no list waits for its table at disk 2")
		}
	}
	now := func() (t core.Tick) {
		c.call(1, func(ctx *core.Context, _ *Replica, _ *ReplicaOutput) { t = ctx.Now })
		return t
	}
	from := now()
	restartOnOlder(c, 0, old)
	c.untilActive()
	_, e := c.table.entry(pg0)
	k := e.Interval
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{0x33}, core.BlockSize))
	c.until(w)
	if rp := c.reply(w); rp.Status != StatusOK || intervalOf(c.newest(0, ch)) != k {
		t.Fatalf("W answered %+v, newest %#x, interval %d", rp, c.newest(0, ch), k)
	}
	t.Logf("the list waits %v, %d us on, while disk 1 restarted and W was acknowledged", waits(), now()-from)
	c.publish(newer, true)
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

// Disk 1 decides interval k and its list for disk 2, which names chunk a, one disk 2 has nothing of, stays in the network. Disk 1
// restarts onto an older table and peers in k again, two chunks a page. Disk 2 gives its first page, b and d, and the list lands. The
// ask behind d is answered twice, as the first answer took over a second, and the copy comes last, over the link opened before. The
// first has the primary start the answer again: its first page is now a and b. The copy bears the same run, number and place, but
// goes on behind d: taken, d, which disk 2 holds, is in no page.
func TestAPageBehindAnotherChunkIsNotPutTogether(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	c.inv.Off(invWholePages)
	var chs []core.ChunkID
	for i := range uint32(6) {
		chs = append(chs, chunkIn(pg0, 1, i))
	}
	slices.SortFunc(chs, compareKeys)
	a, d := chs[0], chs[2]
	for _, ch := range chs[1:] {
		c.until(c.write(pg0, ch, 0, []byte{1}))
	}
	c.settle()
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) }), true)
	c.until(c.write(pg0, a, 0, []byte{2}))
	c.settle()
	old := c.table
	h := c.holdLists(1)
	toTwo := c.drop
	c.drop = func(n int, act *core.Action) bool {
		m := c.sentBy(n, act)
		return m.kind() == KindPersist && act.Peer == c.loops[2] || toTwo(n, act)
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp) }), false)
	c.untilHeld(h, pg0)
	list := h.lists[pg0]

	// Disk 2's pages in the second peering, by the order they are sent in: none arrives by itself.
	var sentPages []sent
	hold := true
	c.drop = func(n int, act *core.Action) bool {
		m := c.sentBy(n, act)
		if n == 0 && m.kind() == KindPersist && act.Peer == c.loops[1] && hold {
			return true
		}
		if n != 1 || m.kind() != KindPeerReply || !hold {
			return false
		}
		sentPages = append(sentPages, m)
		return true
	}
	restartOnOlder(c, 0, old)
	upTo := func(n int) {
		t.Helper()
		for i := 0; len(sentPages) < n; i++ {
			if i > 1_000_000 || !c.step() {
				t.Fatalf("disk 2 sent %d pages, want %d", len(sentPages), n)
			}
		}
	}
	take := func(m sent) {
		c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { arrives(t, ctx, r, c.loops[1], m, out) })
	}
	show := func(m sent) (p Peering) {
		if err := DecodePeering(append(slices.Clone(m.frame), m.data...), 0, &p); err != nil {
			t.Fatal(err)
		}
		t.Logf("page %d of run %x answer %d, %d chunks, last %v", p.Page, p.Run, p.Answer, len(p.Chunks), p.Last)
		return p
	}
	upTo(1)
	if p := show(sentPages[0]); p.Page != 0 || len(p.Chunks) != 2 || p.Chunks[1].Chunk != d {
		t.Fatalf("first page %+v", p)
	}
	c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { arrives(t, ctx, r, c.loops[0], list, out) })
	c.runFor(100_000)
	n := len(sentPages)
	take(sentPages[0])
	upTo(n + 2) // the page behind d, and the same again a second later
	behindD, copied := sentPages[n], sentPages[n+1]
	if p, q := show(behindD), show(copied); p.Page != 1 || q.Page != 1 || p.Answer != q.Answer {
		t.Fatal("want the page behind d twice")
	}
	n = len(sentPages)
	take(behindD)
	upTo(n + 1)
	if p := show(sentPages[n]); p.Page != 0 || p.Chunks[0].Chunk != a {
		t.Fatalf("first page of the answer started again %+v", p)
	}
	hold = false
	take(sentPages[n])
	take(copied)
	named := false
	for i := 0; !c.pgActive(&c.table.Pools[0], 0); i++ {
		if i > 2_000_000 || !c.step() {
			t.Fatal("PG not active")
		}
		if pr := c.reps[0].leads[0].peer; pr != nil && !named {
			for _, rp := range pr.replies {
				if rp.disk == 2 {
					named = slices.ContainsFunc(rp.chunks, func(p ChunkPeer) bool { return p.Chunk == d })
				}
			}
		}
	}
	if !named {
		t.Errorf("the primary counted an answer of disk 2 that does not name %v, which disk 2 holds", d)
	}
	c.settle()
	for _, ch := range chs[1:] {
		if got := c.readNow(pg0, ch, 0, 1); len(got) != 1 || got[0] != 1 {
			t.Errorf("the acknowledged write to %v reads %x", ch, got)
		}
	}
}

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

// Taking a list into the index costs what its chunks do: with 500 writes of the PG still in the resend table, as the clients had them
// outstanding, a list of 4,000 chunks takes about as long as with none. Index.forget reads the PG's whole resend table for each chunk of
// the list, all in the pass that takes the end of the log's round, and the disk's heartbeat waits for that pass.
func TestAListsCostDoesNotGrowWithTheWritesOutstanding(t *testing.T) {
	const chunks = 4000
	take := func(outstanding uint64) time.Duration {
		c := newRCluster(t, rtable(1, 1))
		c.untilActive()
		var last core.RequestID
		for i := range uint32(600) {
			last = c.update(c.pgFields(pg0), chunkIn(pg0, 1, i), 0, []byte{1}, 0, func(u *Update) { u.Oldest = uint64(u.ID) - min(uint64(u.ID)-1, outstanding) })
			c.until(last)
		}
		c.settle()
		best := time.Hour
		x := c.reps[0].st.ix
		for k := range uint32(3) {
			// Kept at the versions the disk holds, so the list removes nothing from the table.
			ev := disklog.Event{Kind: disklog.Durable, LSN: 1 << 40}
			for i := range uint32(chunks) {
				ev.Entries = append(ev.Entries, disklog.MissingEntry(testPool, core.ChunkID{Volume: 1, Inode: 7, Index: i}, MakeVersion(1, 1), k+2))
			}
			ev.Entries = append(ev.Entries, disklog.DecisionEntry(testPool, 0, 1, k+2))
			from := time.Now()
			if err := x.Apply(&ev); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(from))
		}
		return best
	}
	none, some := take(0), take(500)
	t.Logf("a list of %d chunks takes %v with no write outstanding and %v with 500", chunks, none, some)
	if some > 3*none {
		t.Errorf("a list of %d chunks takes %v with no write outstanding and %v with 500, %d times as long", chunks, none, some, some/none)
	}
}
