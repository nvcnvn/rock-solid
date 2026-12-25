package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Disk 1 decides interval k and its list for disk 2, which names chunk a, one disk 2 has nothing of, stays in the network. Disk 1
// restarts onto an older table and peers in k again, two chunks a page. Disk 2 gives its first page, b and d, and the list lands. The
// ask behind d is answered twice, as the first answer took over a second, and the copy comes last, over the link opened before. The
// first has the primary start the answer again: its first page is now a and b. The copy bears the same run, number and place, but
// goes on behind d: taken, d, which disk 2 holds, is in no page.
func TestAPageBehindAnotherChunkIsNotPutTogether(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	c.cut(twoAPage)
	// The list that has the answer start again is an older peering's, which a member ignores.
	plantAll(c, func(p *replicaPlants) { p.olderList = true })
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
