package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// tightRoom is a link's room in the seeded runs whose writes would never fill a real one: two blocks.
const tightRoom = 2 * core.BlockSize

// tighten has every replica, and each one the run starts, send its members at most tightRoom bytes at once.
func (c *rcluster) tighten() {
	c.tight = true
	for _, r := range c.reps {
		r.room, r.links = tightRoom, nil
	}
}

// probes takes the client's probes among the sends and leaves the rest.
func (h *tclient) probes() (ps []core.Action) {
	kept := h.sent[:0]
	for _, a := range h.sent {
		if Kind(a.Msg.Body[1]) == KindRead {
			var rd Read
			if err := DecodeRead(a.Msg.Inline(), 0, &rd); err != nil {
				h.t.Fatal(err)
			}
			if rd.PG.PG.Pool == 0 {
				ps = append(ps, a)
				continue
			}
		}
		kept = append(kept, a)
	}
	h.sent = kept
	return ps
}

func readRefused() Response { return Response{Kind: KindReadReply, Status: StatusRefused, Interval: 1} }

// sentBytes is the bytes of the writes among the sends, which it takes, and their request IDs.
func (h *tclient) sentBytes() (n int, ids []core.RequestID) {
	us, as := h.updates()
	for i, u := range us {
		n += dataLen(h.ctx.Pool, as[i].Msg.Buf)
		ids = append(ids, u.ID)
	}
	return n, ids
}

// Forty writes of 1 MiB to one node, none answered, go out LinkRoom bytes at a time, in the order they were made, each batch once
// the node answered the probe behind the last; a small write behind those waits its turn. The link breaks with all of them out:
// they go again the same way.
func TestAClientHasNoMoreWritesOnTheirWayToANodeThanItsLinkHasRoomFor(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	const n = 40
	for i := range n {
		h.write(uint64(i+1), uint64(i)<<20, bytes.Repeat([]byte{1}, 1<<20))
	}
	h.write(n+1, n<<20, []byte("small"))
	drain := func(what string) {
		t.Helper()
		var ids []core.RequestID
		for len(ids) < n+1 {
			ps := h.probes()
			b, sent := h.sentBytes()
			if ids = append(ids, sent...); b == 0 || b > LinkRoom {
				t.Fatalf("%s: %d bytes of writes went at once after %d writes, want some and %d at most", what, b, len(ids)-len(sent), LinkRoom)
			}
			if len(ids) == n+1 {
				break
			}
			if len(ps) != 1 {
				t.Fatalf("%s: %d probes behind %d writes, want 1", what, len(ps), len(ids))
			}
			h.answer(ps[0], readRefused())
		}
		for i, id := range ids {
			if id != core.RequestID(i+1) {
				t.Fatalf("%s: write %d went as number %d", what, id, i+1)
			}
		}
	}
	drain("at first")
	h.event(core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{}})
	h.at(h.ctx.Now + ResendAfter)
	drain("after the link broke")
}

// After a break the reads go again at once and one write behind them, however long it waits at the node: what is behind a second
// is lost at each turn of a node whose clients wait in line. The rest go once the node answers the probe behind that write, which
// itself may never be answered, as one to a stopped PG is not.
func TestAfterABreakOneWriteGoesUntilItArrived(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	for i := range uint64(3) {
		h.write(i+1, i<<20, []byte("w"))
	}
	if err := h.c.Read(&h.ctx, 9, testFile, 0, core.BlockSize, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	h.sent = nil
	h.event(core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{}})
	h.at(h.ctx.Now + ResendAfter)
	var kinds []Kind
	for _, a := range h.sent {
		kinds = append(kinds, Kind(a.Msg.Body[1]))
	}
	if want := []Kind{KindHello, KindRead, KindWrite, KindRead}; !slices.Equal(kinds, want) {
		t.Fatalf("after the break went %v, want %v: a hello, the read, a write and a probe", kinds, want)
	}
	ps := h.probes()
	_, first := h.sentBytes()
	if err := h.c.Read(&h.ctx, 10, testFile, 0, core.BlockSize, &h.out); err != nil {
		t.Fatal(err)
	}
	h.take()
	h.answer(h.sent[0], Response{Kind: KindReadReply, Status: StatusMissing})
	for end := h.ctx.Now + 2*ClientResendAfter; h.ctx.Now < end; {
		h.at(h.ctx.Now + ClientRetryAfter)
		ps = append(ps, h.probes()...)
		if _, ids := h.sentBytes(); len(ids) != 0 {
			t.Fatalf("writes %d went before write %d arrived", ids, first)
		}
	}
	h.answer(ps[0], readRefused())
	if _, ids := h.sentBytes(); !slices.Contains(ids, 2) || !slices.Contains(ids, 3) {
		t.Fatalf("writes %d went once write %d arrived, want 2 and 3 among them", ids, first)
	}
}

// An answer to a write sent before the break and again since may be to the first copy, which the node had taken: the second may
// still wait there, so nothing goes behind it yet.
func TestAnAnswerToACopySentBeforeABreakLetsNothingGo(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	for i := range uint64(3) {
		h.write(i+1, i<<20, []byte("w"))
	}
	_, as := h.updates()
	h.event(core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{}})
	h.at(h.ctx.Now + ResendAfter)
	ps := h.probes()
	h.sentBytes()
	h.answer(as[0], Response{Kind: KindReply, Version: MakeVersion(1, 1)})
	if _, ids := h.sentBytes(); len(ids) != 0 || len(h.done) != 1 {
		t.Fatalf("writes %d went and %d were done, want none and 1", ids, len(h.done))
	}
	h.answer(ps[0], readRefused())
	if _, ids := h.sentBytes(); !slices.Equal(ids, []core.RequestID{2, 3}) {
		t.Fatalf("writes %d went once the probe was answered, want 2 and 3", ids)
	}
}

// The answer to a write first sent since the break shows that it arrived, like a probe's.
func TestTheFirstAnswerToAWriteAfterABreakLetsTheRestGo(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	h.write(1, 0, []byte("w"))
	_, as := h.updates()
	h.answer(as[0], Response{Kind: KindReply, Version: MakeVersion(1, 1)})
	h.event(core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{}})
	for i := range uint64(3) {
		h.write(i+2, i<<20, []byte("w"))
	}
	us, as := h.updates()
	if len(us) != 1 {
		t.Fatalf("%d writes went on the new connection, want 1", len(us))
	}
	h.answer(as[0], Response{Kind: KindReply, Version: MakeVersion(1, 1)})
	if us, _ := h.updates(); len(us) != 2 {
		t.Fatalf("%d writes went once the first was answered, want 2", len(us))
	}
}

// A probe that is lost in the node, as one is that comes before its disk runs, goes again.
func TestAProbeWithNoAnswerGoesAgain(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	for i := range LinkRoom>>20 + 1 {
		h.write(uint64(i+1), uint64(i)<<20, bytes.Repeat([]byte{1}, 1<<20))
	}
	if n := len(h.probes()); n != 1 {
		t.Fatalf("%d probes, want 1", n)
	}
	h.at(h.ctx.Now + ClientRetryAfter)
	ps := h.probes()
	if len(ps) != 1 {
		t.Fatalf("%d probes %d ms later, want 1", len(ps), ClientRetryAfter/1000)
	}
	h.sentBytes()
	h.answer(ps[0], readRefused())
	if b, _ := h.sentBytes(); b != 1<<20 {
		t.Fatalf("%d bytes of writes went once the probe was answered, want the one that waited", b)
	}
}

// A client asks a node for LinkRoom bytes of reads at a time, whose answers come back over one link: the next go as answers come, or
// refusals, and all again after the link broke.
func TestAClientAsksANodeForNoMoreThanItsLinkHasRoomFor(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	const n, most = 40, LinkRoom >> 20
	for i := range n {
		if err := h.c.Read(&h.ctx, uint64(i+1), testFile, uint64(i)<<20, 1<<20, &h.out); err != nil {
			t.Fatal(err)
		}
		h.take()
	}
	if asked := len(h.sent) - 1; asked != most { // a hello goes first
		t.Fatalf("%d reads of 1 MiB went at once, want %d", asked, most)
	}
	h.event(core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{}})
	h.sent = nil
	h.at(h.ctx.Now + ResendAfter)
	open := h.sent[1:]
	h.sent = nil
	if len(open) != most {
		t.Fatalf("%d reads went again after the link broke, want %d", len(open), most)
	}
	for first := true; len(open) > 0; first = false {
		rp := Response{Kind: KindReadReply, Version: MakeVersion(1, 1)}
		if first {
			rp = readRefused()
		}
		h.answer(open[0], rp)
		if len(open) == 1 {
			h.at(h.ctx.Now + ClientRetryAfter)
		}
		open, h.sent = append(open[1:], h.sent...), nil
		if len(open) > most {
			t.Fatalf("%d reads are out, want %d at most", len(open), most)
		}
	}
	if len(h.done) != n {
		t.Fatalf("%d of %d reads done", len(h.done), n)
	}
	for _, d := range h.done {
		freeBuf(&h.ctx, d.Buf)
	}
}

// Writes to a PG that stays stopped, as a member it must hear does not answer, wait at its primary, more of them than a link has
// room for. They have left the link, so the writes to another PG of the same primary go on.
func TestAStoppedPGsWritesHoldNoRoomOfAnothersOnTheirLink(t *testing.T) {
	tbl := rtable(2, 1)
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 1}, {Disk: 3}}
	set := sim.DefaultSettings()
	set.PoolBytes = storageLoopPool
	c := newRClusterOn(t, tbl, sim.New(1, set))
	m := newMountClient(c, 1, clientPlants{})
	c.s.Partition(0, 1, false)
	next := c.next(func(t *Table) { setInterval(t, pg0, 2) })
	c.publish(next, false)
	m.table(next)
	c.runFor(100_000)
	stopped, well := chunkIn(pg0, 2, 0), chunkIn(core.PGID{Pool: testPool, Index: 1}, 2, 0)
	data := bytes.Repeat([]byte{9}, 1<<20)
	for i := range uint64(14) {
		f := File{Pool: testPool, Volume: stopped.Volume, Inode: stopped.Inode}
		m.busy[1<<32+i] = stopped
		m.call(func(ctx *core.Context) {
			if err := m.cl.Write(ctx, 1<<32+i, f, uint64(stopped.Index)*core.ChunkSize+i%4<<20, data, false, &m.out); err != nil {
				t.Fatal(err)
			}
		})
	}
	for range 3 {
		from := c.s.Time()
		m.write(well)
		m.finish(well)
		if d := c.s.Time() - from; d > sec {
			t.Errorf("a write beside those of a stopped PG took %d ms", d/1000)
		}
		c.runFor(3 * sec)
	}
	if m.idle(stopped) {
		t.Error("the case shows nothing: the PG was not stopped")
	}
}

// Reads of a chunk whose newest write waits for a member that answers nothing wait at its primary with it. Reads of another PG of the
// same primary, whose members are all well, go on beside them.
func TestReadsThatWaitForAWriteHoldNoRoomOfAnotherPGsReads(t *testing.T) {
	t.Run("the member is cut off", func(t *testing.T) { readsBesideWaiting(t, func(c *rcluster) { c.s.Queue(0, 1, 60*sec) }) })
	t.Run("its disk hangs", func(t *testing.T) { readsBesideWaiting(t, func(c *rcluster) { c.s.Node(1).Disk(0).Hang(true) }) })
}

func readsBesideWaiting(t *testing.T, stop func(c *rcluster)) {
	tbl := rtable(2, 1)
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}}
	tbl.Pools[0].PGs[1].Members = []Member{{Disk: 1}, {Disk: 3}}
	set := sim.DefaultSettings()
	set.PoolBytes = 256 << 20
	c := newRClusterOn(t, tbl, sim.New(1, set))
	m := newMountClient(c, 1, clientPlants{})
	stopped, well := chunkIn(pg0, 2, 0), chunkIn(core.PGID{Pool: testPool, Index: 1}, 2, 0)
	m.write(stopped)
	m.finish(stopped)
	m.write(well)
	m.finish(well)
	c.runFor(sec)
	read := func(token uint64, ch core.ChunkID, off uint64, n uint32) {
		f := File{Pool: testPool, Volume: ch.Volume, Inode: ch.Inode}
		m.busy[token] = ch
		m.call(func(ctx *core.Context) {
			if err := m.cl.Read(ctx, token, f, uint64(ch.Index)*core.ChunkSize+off, n, &m.out); err != nil {
				t.Fatal(err)
			}
		})
	}
	stop(c)
	m.write(stopped)
	c.runFor(1_000)
	// Another session ends: the mount learns the newer session table, as each disk does, and names it as its floor.
	c.sessions.Version++
	for d := range c.reps {
		c.call(d, func(ctx *core.Context, r *Replica, out *ReplicaOutput) { r.SetSessions(ctx, c.sessions, 0, out) })
	}
	m.cl.SetFloor(c.sessions.Version)
	for i := range uint64(14) {
		read(1<<32+i, stopped, 0, 1<<20)
	}
	c.runFor(1_000)
	for i := range uint64(5) {
		from := c.s.Time()
		read(1<<33+i, well, 0, core.BlockSize)
		for !m.idle(well) && c.s.Time() < from+20*sec {
			c.runFor(1_000)
		}
		d := c.s.Time() - from
		t.Logf("read %d of the PG that is well: %d ms; %d parts of requests open", i, d/1000, m.cl.Pending())
		if d > sec/10 {
			t.Errorf("read %d of 4 KiB beside those that wait took %d ms", i, d/1000)
		}
		c.runFor(200_000)
	}
}

// An answer that comes after a break may be to the send before it, so it says nothing of what is on the new link.
func TestAnAnswerToAWriteSentAgainFreesNoRoom(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	for i := range uint64(14) {
		h.write(i+1, i<<20, make([]byte, 1<<20))
	}
	_, first := h.updates()
	h.event(core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{}})
	h.at(h.ctx.Now + ResendAfter)
	h.updates()
	h.answer(first[11], Response{Kind: KindReply, Version: MakeVersion(1, 1)})
	if b, ids := h.sentBytes(); b > 0 {
		t.Errorf("writes %v, %d bytes, went on a link with %d on their way and no answer to a send of its own", ids, b, LinkRoom)
	}
}

func TestASmallWriteGoesBehindOneThatWaits(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	for i := range uint64(11) {
		h.write(i+1, i<<20, make([]byte, 1<<20))
	}
	h.write(12, 12<<20, make([]byte, 2<<20))
	h.write(13, 14<<20, make([]byte, core.BlockSize))
	if _, ids := h.sentBytes(); len(ids) != 11 {
		t.Errorf("writes %v went, want 1 to 11: the last is behind one of 2 MiB with 1 MiB of room", ids)
	}
}

func TestAProbesTimerIsArmed(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	at := core.Tick(0)
	for i := range uint64(13) {
		if err := h.c.Write(&h.ctx, i+1, testFile, i<<20, make([]byte, 1<<20), false, &h.out); err != nil {
			t.Fatal(err)
		}
		for _, a := range h.out.Actions {
			if a.Kind == core.ActSetTimer {
				at = a.At
			}
		}
		h.take()
	}
	if at > h.ctx.Now+ClientRetryAfter {
		t.Errorf("the client's timer is due in %d ms, want the probe's %d", (at-h.ctx.Now)/1000, ClientRetryAfter/1000)
	}
}

func TestARefusedReadHoldsNoRoom(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	for i := range uint64(13) {
		if err := h.c.Read(&h.ctx, i+1, testFile, i<<20, 1<<20, &h.out); err != nil {
			t.Fatal(err)
		}
		h.take()
	}
	open := h.sent[1:]
	h.sent = nil
	h.answer(open[0], readRefused())
	if len(h.sent) != 1 {
		t.Errorf("%d reads went once one was refused, want the one that waited", len(h.sent))
	}
}
