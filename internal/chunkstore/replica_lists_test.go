package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A list the member logs in the interval between two pages of it changes what the member says: its number must say so, or a
// primary that peers in the interval again (models/peerpages' PrimaryRestart) puts together an answer the member never gave.
func TestAListLoggedBetweenTwoPagesNumbersTheAnswerAnew(t *testing.T) {
	c := newRCluster(t, rtable(1, 2))
	c.cut(twoAPage)
	plantAll(c, func(p *replicaPlants) { p.olderList = true })
	c.inv.Off(invWholePages)
	for i := range uint32(4) {
		c.until(c.write(pg0, chunkIn(pg0, 1, i), 0, []byte{1}))
	}
	c.settle()
	c.drop = func(_ int, a *core.Action) bool {
		if a.Kind != core.ActNetSend || a.Msg.Len < headSize {
			return false
		}
		k := Kind(a.Msg.Body[1])
		return k == KindPeer || k == KindPersist
	}
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	c.runFor(10_000)
	const member = 1
	primary := c.loops[0]
	var got []Peering
	send := func(p Peering) {
		c.call(member, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
			p.PG = PGFields{Epoch: r.table.Epoch, PG: pg0, Interval: 2}
			p.Disk = member + 1
			if p.Kind == KindPersist {
				p.Run = r.run
			}
			ev := core.Event{Kind: core.EvNetRecv, Peer: primary}
			b := AppendPeering(nil, &p)
			if err := Attach(ctx.Pool, &ev.Msg, b, core.NoBuf); err != nil {
				t.Fatal(err)
			}
			r.OnEvent(ctx, &ev, out)
			for i := range out.Actions {
				a := &out.Actions[i]
				if a.Kind == core.ActNetSend && Kind(a.Msg.Body[1]) == KindPeerReply {
					frame, data := Frame(ctx.Pool, &a.Msg)
					var q Peering
					if err := DecodePeering(frame, data, &q); err != nil {
						t.Fatal(err)
					}
					q.Chunks, q.Images = slices.Clone(q.Chunks), slices.Clone(q.Images)
					got = append(got, q)
				}
			}
		})
	}
	whole := func() ([]ChunkPeer, uint32) {
		cs, d, err := c.reps[member].st.PeerState(testPool, 0, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		return cs, d
	}
	before, decided := whole()
	send(Peering{Kind: KindPeer, ID: 900})
	c.runFor(5000)
	first := got[len(got)-1]
	if first.Last || len(first.Chunks) != 2 {
		t.Fatalf("first page %+v", first)
	}
	var all []ChunkVersion
	for i := range uint32(4) {
		all = append(all, ChunkVersion{Chunk: chunkIn(pg0, 1, i), Version: MakeVersion(1, 1)})
	}
	send(Peering{Kind: KindPersist, ID: 800, Missing: all, Last: true})
	c.runFor(50_000)
	if after, d := whole(); d == decided && slices.Equal(after, before) {
		t.Fatal("the list changed nothing")
	}
	send(Peering{Kind: KindPeer, ID: 900, Page: 1, After: first.Chunks[1].Chunk})
	c.runFor(5000)
	second := got[len(got)-1]
	if second.Page != 1 || !second.Last {
		t.Fatalf("second page %+v", second)
	}
	if first.Run == second.Run && first.Answer == second.Answer {
		t.Errorf("pages from before and after a list was logged both carry run %x, answer %d", first.Run, first.Answer)
	}
}

// A primary restarts and peers in the interval it led before, as its first table was an older one: only that first table has
// it ask for a new interval. Its earlier run's list, still in a member's socket, lands there once the member answered the
// first page, and the last page says that the member persisted the interval's decision. Put together, the member vouches for
// the older version it holds, and the acknowledged write is dropped. olderList is planted throughout: the member else ignores that list, and
// the number only stands behind that rule.
func TestAnAckedWriteSurvivesAListThatLandsBetweenTwoPages(t *testing.T) {
	for _, silent := range []bool{false, true} {
		if got, v := listBetweenPages(t, silent); (len(got) == 1 && got[0] == 2) == silent {
			t.Errorf("the answer's number left as it was %v: a read of the acknowledged write %#x of 2 gives %v", silent, v, got)
		}
	}
}

func listBetweenPages(t *testing.T, silent bool) (read []byte, acked uint64) {
	c := newRCluster(t, rtable(1, 2))
	plantAll(c, func(p *replicaPlants) { p.olderList, p.silentList = true, silent })
	c.inv.Off(invWholePages)
	var chs []core.ChunkID
	for i := range uint32(4) {
		chs = append(chs, chunkIn(pg0, 1, i))
	}
	slices.SortFunc(chs, compareKeys)
	for _, ch := range chs {
		c.until(c.write(pg0, ch, 0, []byte{1}))
	}
	ch := chs[0]
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) }), true)
	c.until(c.write(pg0, ch, 0, []byte{2}))
	c.settle()
	v := c.newest(0, ch)
	before := c.table

	var list []byte
	landed, crashed := false, false
	frameOf := func(d int, a *core.Action) []byte {
		b := slices.Clone(a.Msg.Inline())
		if a.Msg.Buf != core.NoBuf {
			b = append(b, c.s.Node(uint32(d)).Pool().Bytes(a.Msg.Buf)...)
		}
		return b
	}
	kindOf := func(d int, a *core.Action) Kind {
		if a.Kind != core.ActNetSend {
			return 0
		}
		if b := frameOf(d, a); len(b) >= headSize {
			return Kind(b[1])
		}
		return 0
	}
	pagesOfB := 0
	c.drop = func(d int, a *core.Action) bool {
		if d == 0 && !crashed && kindOf(d, a) == KindPersist {
			if a.Peer == c.loops[1] {
				list = frameOf(d, a)
			}
			return true
		}
		if d == 1 && crashed && kindOf(d, a) == KindPeerReply {
			pagesOfB++
		}
		return false
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp) }), false)
	now := c.table
	for i := 0; list == nil; i++ {
		if i == 1_000_000 || !c.step() {
			t.Fatal("no list for disk 2")
		}
	}
	crashed = true
	c.s.Crash(0, func(int, int, core.LBA) bool { return false })
	c.table = before
	c.s.Restart(0)
	c.table = now
	for i := 0; !c.reps[0].st.Serving() || c.reps[0].table.Epoch == 0; i++ {
		if i == 1_000_000 || !c.step() {
			t.Fatal("disk 1 does not serve")
		}
	}
	c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetTable(ctx, now, out) })
	for i := 0; !c.pgActive(&c.table.Pools[0], 0); i++ {
		if i == 2_000_000 || !c.step() {
			t.Fatalf("PG not active: %+v", c.reps[0].leads)
		}
		if pagesOfB >= 1 && !landed {
			landed = true
			c.call(1, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
				ev := core.Event{Kind: core.EvNetRecv, Peer: c.loops[0]}
				if err := Attach(ctx.Pool, &ev.Msg, list, core.NoBuf); err != nil {
					t.Fatal(err)
				}
				r.OnEvent(ctx, &ev, out)
			})
		}
	}
	if !landed {
		t.Fatal("the list never landed")
	}
	c.runFor(3_000_000)
	c.settle()
	return c.readNow(pg0, ch, 0, 1), v
}

// Over a link that loses messages either way, each PG's list, its images and their parts reach the member whole and once
// more only when asked for, with never more parts under way than the window; a lost last acknowledgment ends too.
func TestListsInPartsCrossALossyLink(t *testing.T) {
	const pgs = 6
	resent, images := 0, 0
	for seed := range uint64(300) {
		rnd := core.NewRand(seed + 1)
		sizes := peerSizes{page: 2, part: 3, window: 2, pgs: 1}
		tbl := rtable(8, 2)
		p := &Replica{cfg: ReplicaConfig{Disk: 1}, pager: pager{peerSizes: sizes}}
		m := &Replica{cfg: ReplicaConfig{Disk: 2}, table: tbl, run: 7, pager: pager{peerSizes: sizes}}
		p.SetAddr(2, ReplicaLoop(1))
		want := map[core.PGID][2][]ChunkVersion{}
		for i := range uint32(pgs) {
			pg := core.PGID{Pool: testPool, Index: i}
			tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}}
			list := func(n uint64, base uint64) (out []ChunkVersion) {
				for k := range rnd.Below(n) {
					out = append(out, ChunkVersion{Chunk: core.ChunkID{Volume: 1, Inode: core.InodeID(base + k + 1)}, Version: MakeVersion(1, 1)})
				}
				return out
			}
			rp := peerReply{disk: 2, run: 7, list: list(12, 0), imaged: list(12, 100)}
			if len(rp.imaged) > len(rp.list) {
				images++
			}
			want[pg] = [2][]ChunkVersion{rp.list, rp.imaged}
			p.leads = append(p.leads, lead{pg: pg, interval: 1, peer: &peering{id: core.RequestID(i + 1), decided: true, acked: []uint32{1}, replies: []peerReply{rp}}})
		}
		p.table = tbl
		persisted := map[core.PGID]int{}
		now, pool := core.Tick(1), &core.Context{}
		deliver := func(b []byte, q *Peering) {
			if err := DecodePeering(b, 0, q); err != nil {
				t.Fatal(err)
			}
		}
		for round := 0; ; round++ {
			if round == 400 {
				t.Fatalf("seed %d: lists still under way, persisted %v", seed, persisted)
			}
			var out ReplicaOutput
			p.pager.due = true
			p.peerSend(&core.Context{Now: now}, &out)
			under := 0
			for i := range p.leads {
				if p.leads[i].peer.replies[0].out {
					under++
				}
			}
			if under > sizes.window {
				t.Fatalf("seed %d: %d parts under way, window %d", seed, under, sizes.window)
			}
			for i := range out.Actions {
				if out.Actions[i].Kind != core.ActNetSend || rnd.Below(4) == 0 {
					continue
				}
				var q Peering
				deliver(out.Actions[i].Msg.Inline(), &q)
				var back ReplicaOutput
				pg := q.PG.PG
				missing, imaged, whole := m.takePart(pool, core.NodeID{Node: 1}, &q, &back)
				ack := &Peering{Kind: KindPersistAck, ID: q.ID, PG: q.PG, Disk: 2, Decided: 1}
				if whole {
					persisted[pg]++
					if !slices.Equal(missing, want[pg][0]) || !slices.Equal(imaged, want[pg][1]) {
						t.Fatalf("seed %d, PG %d: persists list %v, images %v; want %v and %v", seed, pg.Index, missing, imaged, want[pg][0], want[pg][1])
					}
				} else {
					ack = &Peering{}
					deliver(back.Actions[0].Msg.Inline(), ack)
				}
				if rnd.Below(4) != 0 {
					p.persistAck(ReplicaLoop(1), ack, &ReplicaOutput{})
				}
			}
			done := 0
			for i := range p.leads {
				if slices.Contains(p.leads[i].peer.acked, 2) {
					done++
				}
			}
			if done == pgs {
				break
			}
			now += RetryAfter / 2
		}
		for _, n := range persisted {
			resent += n - 1
		}
	}
	t.Logf("300 seeds of %d lists: %d persisted again after a lost last acknowledgment, %d with more images than chunks listed", pgs, resent, images)
}

// A list ends though its parts and their acknowledgments come late, twice and in any order, as over a connection opened again beside
// the old one; what is persisted is whole.
func TestListsInPartsCrossALinkThatReordersAndRepeats(t *testing.T) {
	type msg struct {
		toMember bool
		p        Peering
	}
	for seed := range uint64(2000) {
		rnd := core.NewRand(seed + 1)
		tbl := rtable(1, 2)
		tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
		sizes := peerSizes{page: 2, part: 2, window: 2, pgs: 1}
		p := &Replica{cfg: ReplicaConfig{Disk: 1}, table: tbl, pager: pager{peerSizes: sizes}}
		m := &Replica{cfg: ReplicaConfig{Disk: 2}, table: tbl, run: 7, pager: pager{peerSizes: sizes}}
		p.SetAddr(2, ReplicaLoop(1))
		var want []ChunkVersion
		for k := range 3 + rnd.Below(8) {
			want = append(want, ChunkVersion{Chunk: core.ChunkID{Volume: 1, Inode: core.InodeID(k + 1)}, Version: MakeVersion(1, 1)})
		}
		pr := &peering{id: 9, decided: true, acked: []uint32{1}, replies: []peerReply{{disk: 2, run: 7, list: want}}}
		p.leads = []lead{{pg: pg0, interval: 1, peer: pr}}
		var link []msg
		take := func(toMember bool, acts []core.Action) {
			for i := range acts {
				if acts[i].Kind != core.ActNetSend {
					continue
				}
				x := msg{toMember: toMember}
				if err := DecodePeering(acts[i].Msg.Inline(), 0, &x.p); err != nil {
					t.Fatal(err)
				}
				x.p.Missing, x.p.Images = slices.Clone(x.p.Missing), slices.Clone(x.p.Images)
				link = append(link, x)
			}
		}
		now := core.Tick(1)
		for round := 0; !slices.Contains(pr.acked, 2); round++ {
			if round == 2000 {
				t.Fatalf("seed %d: the primary is at part %d, the member wants %+v", seed, pr.replies[0].part, m.pager.parts)
			}
			var out ReplicaOutput
			p.pager.due = true
			p.peerSend(&core.Context{Now: now}, &out)
			take(true, out.Actions)
			now += RetryAfter / 2
			if len(link) == 0 || rnd.Below(3) == 0 {
				continue
			}
			i := int(rnd.Below(uint64(len(link))))
			x := link[i]
			if rnd.Below(4) != 0 {
				link = slices.Delete(link, i, i+1)
			}
			var back ReplicaOutput
			if !x.toMember {
				p.persistAck(ReplicaLoop(1), &x.p, &back)
				continue
			}
			missing, _, whole := m.takePart(&core.Context{}, core.NodeID{Node: 1}, &x.p, &back)
			take(false, back.Actions)
			if whole {
				if !slices.Equal(missing, want) {
					t.Fatalf("seed %d: persists %v, want %v", seed, missing, want)
				}
				link = append(link, msg{p: Peering{Kind: KindPersistAck, ID: 9, PG: x.p.PG, Disk: 2, Decided: 1}})
			}
		}
	}
}

// A member whose log has no room takes every part of its list and then refuses it: the parts acknowledged count for nothing, so the
// interval does not activate, and the list goes again from its start.
func TestPartsOfAListAFullLogRefusesActivateNothing(t *testing.T) {
	tbl := rtable(1, 2)
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
	p := &Replica{cfg: ReplicaConfig{Disk: 1}, table: tbl, pager: pager{peerSizes: peerSizes{page: 1, part: 1, window: 2, pgs: 1}}}
	p.SetAddr(2, ReplicaLoop(1))
	list := []ChunkVersion{{Chunk: core.ChunkID{Volume: 1, Inode: 1}, Version: MakeVersion(1, 1)}, {Chunk: core.ChunkID{Volume: 1, Inode: 2}, Version: MakeVersion(1, 1)}}
	pr := &peering{id: 9, decided: true, acked: []uint32{1}, replies: []peerReply{{disk: 1}, {disk: 2, run: 7, list: list}}}
	p.leads = []lead{{pg: pg0, interval: 1, peer: pr}}
	now := core.Tick(1)
	part := func() uint32 {
		var out ReplicaOutput
		p.pager.due = true
		p.peerSend(&core.Context{Now: now}, &out)
		for i := range out.Actions {
			var q Peering
			if out.Actions[i].Kind == core.ActNetSend {
				if err := DecodePeering(out.Actions[i].Msg.Inline(), 0, &q); err != nil {
					t.Fatal(err)
				}
				return q.Page
			}
		}
		t.Fatal("no part sent")
		return 0
	}
	answer := func(ack Peering) {
		ack.Kind, ack.ID, ack.PG, ack.Disk = KindPersistAck, 9, PGFields{Epoch: 1, PG: pg0, Interval: 1}, 2
		var out ReplicaOutput
		p.persistAck(ReplicaLoop(1), &ack, &out)
		p.tryActivate(&core.Context{Now: now}, 0, &out)
		if len(pr.acked) != 1 || p.leads[0].active || len(out.Activations) != 0 {
			t.Fatalf("after %+v disks %v count as having persisted, active %v", ack, pr.acked, p.leads[0].active)
		}
	}
	for _, x := range []struct {
		part uint32
		ack  Peering
	}{{0, Peering{More: true, Page: 1}}, {1, Peering{}}, {1, Peering{More: true}}, {0, Peering{More: true, Page: 1}}} {
		if got := part(); got != x.part {
			t.Fatalf("sent part %d, want %d", got, x.part)
		}
		answer(x.ack)
		now += RetryAfter
	}
}

// A primary keeps its lead into the next interval while its own recovery copy of a chunk waits for disk 3's acknowledgment, which comes
// between two pages of its own answer: the copy counts from then on, so the first page is of another answer than the second.
func TestACopyThatCountsBetweenTwoPagesNumbersTheAnswerAnew(t *testing.T) {
	t.Parallel()
	a, b := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	for i := uint32(2); compareKeys(a, b) > 0; i++ {
		b = chunkIn(pg0, 1, i)
	}
	for _, silent := range []bool{false, true} {
		c := newRCluster(t, rtable(1, 1))
		plantAll(c, func(p *replicaPlants) { p.silentAnswer = silent })
		if silent {
			c.inv.Off(invWholePages)
		}
		for _, r := range c.reps {
			r.pager.page = 1
		}
		reach := func(what string, f func() bool) {
			t.Helper()
			for i := 0; !f(); i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatalf("never reached %s", what)
				}
			}
		}
		c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkDown); mark(t, pg0, 3, MarkDown) }), true)
		for _, ch := range []core.ChunkID{a, b} {
			c.until(c.write(pg0, ch, 0, []byte{1}))
		}
		c.settle()
		var ack sent
		c.drop = func(d int, act *core.Action) bool {
			m := c.sentBy(d, act)
			if d != 2 || m.kind() != KindAck {
				return false
			}
			ack = m
			return true
		}
		c.publish(c.next(func(t *Table) { mark(t, pg0, 1, MarkUp); mark(t, pg0, 3, MarkUp) }), false)
		reach("disk 3's acknowledgment", func() bool { return ack.kind() != 0 })
		c.runFor(20_000)
		c.publish(c.next(func(t *Table) { _, e := t.entry(pg0); setInterval(t, pg0, e.Interval+1) }), false)
		var first ChunkPeer
		reach("disk 1's first page", func() bool {
			if pr := c.reps[0].leads[0].peer; pr != nil {
				if i := slices.IndexFunc(pr.gathers, func(g gather) bool { return g.disk == 1 && g.page == 1 }); i >= 0 {
					first = pr.gathers[i].chunks[0]
				}
			}
			return first.Listed
		})
		if first.Chunk != a {
			t.Fatalf("the first page names %v, and %v waits", first.Chunk, a)
		}
		c.drop = nil
		c.call(0, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { arrives(t, ctx, r, c.loops[2], ack, out) })
		if x, _ := c.reps[0].Store().Index().Chunk(testPool, a); x.ListedIn != 0 {
			t.Fatal("the copy does not count yet")
		}
		var got []ChunkPeer
		reach("disk 1's whole answer", func() bool {
			if pr := c.reps[0].leads[0].peer; pr != nil {
				if i := slices.IndexFunc(pr.replies, func(rp peerReply) bool { return rp.disk == 1 }); i >= 0 {
					got = pr.replies[i].chunks
				}
			}
			return got != nil
		})
		if got[0].Listed != silent {
			t.Errorf("the answer's number left as it was %v: the primary's own answer is %+v", silent, got)
		}
	}
}
