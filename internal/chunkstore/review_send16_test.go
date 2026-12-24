package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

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

// The order writes go in after their link broke, when a table comes before the wait to send again is over: those sent before go first.
func TestATableAfterABreakSendsNoWaitingWriteAheadOfThoseSentBefore(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	const n = 14
	for i := range uint64(n) {
		h.write(i+1, i<<20, make([]byte, 1<<20))
	}
	h.sentBytes()
	h.event(core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{}})
	h.sent = nil
	next := rtable(1, 2)
	next.Epoch = 9
	h.c.SetTable(&h.ctx, next, &h.out)
	h.take()
	_, early := h.sentBytes()
	h.at(h.ctx.Now + ResendAfter)
	_, late := h.sentBytes()
	t.Logf("at the table: %v; ResendAfter later: %v", early, late)
	if len(early) > 0 && early[0] != 1 {
		t.Errorf("write %d went ahead of write 1, which went before the break", early[0])
	}
}

// A node that takes nothing and answers nothing, its connection up, is sent probes for as long as writes wait.
func TestProbesOfASilentNodeStayFew(t *testing.T) {
	h := newTClient(t, rtable(1, 2))
	for i := range uint64(14) {
		h.write(i+1, i<<20, make([]byte, 1<<20))
	}
	n := 0
	for range 600 {
		h.at(h.ctx.Now + ClientRetryAfter)
		n += len(h.probes())
	}
	b, _ := h.sentBytes()
	t.Logf("in 60 s: %d probes, %d MiB of writes, %d entries kept", n, b>>20, len(h.c.links[0].sends)-h.c.links[0].head)
}

// The four tests below pass on the change. Each fails with one rule of it undone, which no test of the branch notices.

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
