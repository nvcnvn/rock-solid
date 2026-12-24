package chunkstore

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// mountClient is a Client on a cluster's client node, writing one block to each of its chunks, one
// write of a chunk at a time, each with a fill one above the chunk's last.
type mountClient struct {
	c    *rcluster
	cl   *Client
	out  ClientOutput
	want uint64
	// lose reports a send of a write of ch to lose, and sent sees each send that is not lost.
	lose func(ch core.ChunkID) bool
	sent func(ctx *core.Context, a *core.Action)
	// fill is each chunk's last write, busy the chunks of writes not completed, by token.
	fill map[core.ChunkID]byte
	busy map[uint64]core.ChunkID
	next uint64
	err  error
	// ends is how each write completed, by token.
	ends map[uint64]Status
}

// newMountClient starts incarnation inc of the cluster's session, its client taking every event of the client node.
func newMountClient(c *rcluster, inc uint64, plant clientPlants) *mountClient {
	m := &mountClient{c: c, cl: NewClient(ClientConfig{Session: 1, Incarnation: inc, IDBase: core.RequestID(inc) << 40}), fill: map[core.ChunkID]byte{}, busy: map[uint64]core.ChunkID{}, ends: map[uint64]Status{}}
	m.cl.plant = plant
	for k, d := range c.ids {
		m.cl.SetAddr(d, c.loops[k])
	}
	c.cl.route = func(ctx *core.Context, ev *core.Event, acts []core.Action) ([]core.Action, bool) {
		if ev.Kind == core.EvNetRecv && core.RequestID(le.Uint64(ev.Msg.Body[2:]))&^readIDs>>40 != core.RequestID(inc) {
			return acts, false
		}
		return m.on(ctx, acts, func(ctx *core.Context) { m.cl.OnEvent(ctx, ev, &m.out) }), true
	}
	c.cl.detach = func(core.IOBuf) {}
	m.table(c.table)
	return m
}

func (m *mountClient) call(f func(ctx *core.Context)) {
	m.c.s.Node(m.c.client.Node).Call(m.c.client, func(ctx *core.Context, acts []core.Action) []core.Action { return m.on(ctx, acts, f) })
}

func (m *mountClient) on(ctx *core.Context, acts []core.Action, f func(ctx *core.Context)) []core.Action {
	cctx := *ctx
	cctx.Pool = detachPool{BufPool: ctx.Pool, s: m.c.s, node: m.c.client.Node}
	m.out.Reset()
	f(&cctx)
	m.want = max(m.want, m.out.Fetch)
	for _, a := range m.out.Actions {
		if a.Kind == core.ActNetSend && Kind(a.Msg.Body[1]) == KindWrite {
			var u Update
			if err := DecodeUpdate(a.Msg.Inline(), dataLen(ctx.Pool, a.Msg.Buf), &u); err != nil {
				m.c.t.Fatal(err)
			}
			if m.lose != nil && m.lose(u.Chunk) {
				continue
			}
			if m.sent != nil {
				m.sent(ctx, &a)
			}
		}
		acts = append(acts, a)
	}
	for _, d := range m.out.Done {
		ch := m.busy[d.Token]
		delete(m.busy, d.Token)
		m.ends[d.Token] = d.Status
		if d.Status != StatusOK && m.err == nil {
			m.err = fmt.Errorf("the write of %d to %v, never answered before, completed %v", m.fill[ch], ch, d.Status)
		}
	}
	return acts
}

func (m *mountClient) table(t Table) {
	m.call(func(ctx *core.Context) { m.cl.SetTable(ctx, cloneTable(t), &m.out) })
}

func (m *mountClient) write(ch core.ChunkID) {
	m.next++
	m.fill[ch]++
	m.busy[m.next] = ch
	f := File{Pool: testPool, Volume: ch.Volume, Inode: ch.Inode}
	m.call(func(ctx *core.Context) {
		if err := m.cl.Write(ctx, m.next, f, uint64(ch.Index)*core.ChunkSize, bytes.Repeat([]byte{m.fill[ch]}, core.BlockSize), false, &m.out); err != nil {
			m.c.t.Fatal(err)
		}
	})
}

// idle reports whether no write of ch is under way.
func (m *mountClient) idle(ch core.ChunkID) bool {
	for _, b := range m.busy {
		if b == ch {
			return false
		}
	}
	return true
}

// writeN writes ch n times, each once the last completed.
func (m *mountClient) writeN(ch core.ChunkID, n int) {
	m.c.t.Helper()
	for range n {
		m.write(ch)
		m.finish(ch)
	}
}

func (m *mountClient) finish(ch core.ChunkID) {
	m.c.t.Helper()
	for end := m.c.s.Time() + 30_000_000; !m.idle(ch) && m.c.s.Time() < end; {
		m.c.runFor(10_000)
	}
	if !m.idle(ch) {
		m.c.t.Fatalf("the write of %d to %v did not complete", m.fill[ch], ch)
	}
}

// reads reports the first of chunks that does not read as its last write, none of it under way. It asks again when refused, as a
// client does: a primary refuses while it lacks a member's lease, as just after another disk was marked down.
func (m *mountClient) reads(chunks ...core.ChunkID) error {
	for _, ch := range chunks {
		pg := core.PGID{Pool: testPool, Index: core.PGIndexOf(ch.Hash(), uint32(len(m.c.table.Pools[0].PGs)))}
		id := m.c.read(pg, ch, 0, 1, m.c.primary(pg))
		m.c.until(id)
		for end := m.c.s.Time() + 30*sec; m.c.reply(id).Status == StatusRefused && m.c.s.Time() < end; m.c.until(id) {
			m.c.runFor(ClientRetryAfter)
			id = m.c.read(pg, ch, 0, 1, m.c.primary(pg))
		}
		if rp := m.c.reply(id); rp.Status != StatusOK {
			return fmt.Errorf("%v read after its last write completed: answered %+v", ch, rp)
		}
		if got := m.c.cl.data[id][0]; got != m.fill[ch] {
			return fmt.Errorf("%v reads %d, its last write, completed, was %d", ch, got, m.fill[ch])
		}
	}
	return cmp.Or(m.err, m.c.cl.stale, m.c.cl.once)
}

// halfRun has a mount's write to one half of a split PG wait, every send of it lost, while three
// writes to the other half complete, and then lets it through: it lands, and is what the block reads. The
// pool splits with the write waiting or, with before, ahead of the mount's start, writes of the
// session's earlier incarnation having left the PG that split in each disk's resend table.
func halfRun(t *testing.T, before bool, plant clientPlants) error {
	c := newRCluster(t, rtable(2, 2))
	a, b := chunkIn(pg0, 4, 0), chunkIn(pg1, 4, 0)
	doSplit := func() { c.publish(cloneTable(split(c.table)), true) }
	if before {
		newMountClient(c, 1, clientPlants{}).writeN(a, 2)
		doSplit()
	}
	m := newMountClient(c, 2, plant)
	lost := true
	m.lose = func(ch core.ChunkID) bool { return lost && ch == b }
	m.write(b)
	if !before {
		m.writeN(a, 2)
		doSplit()
		m.table(c.table)
	}
	m.writeN(a, 3)
	if m.idle(b) {
		t.Fatal("the write that waits completed")
	}
	lost = false
	m.finish(b)
	return m.reads(a, b)
}

func TestAWriteWaitingAcrossASplitLandsThoughTheOtherHalfWentOn(t *testing.T) {
	t.Parallel()
	if err := halfRun(t, false, clientPlants{}); err != nil {
		t.Fatal(err)
	}
	if err := halfRun(t, false, clientPlants{oldestInHalf: true}); err == nil {
		t.Fatal("with the oldest counted over each half, the write that waited landed")
	}
}

func TestAMountStartedAfterASplitLosesNoWriteThatWaits(t *testing.T) {
	t.Parallel()
	if err := halfRun(t, true, clientPlants{}); err != nil {
		t.Fatal(err)
	}
	if err := halfRun(t, true, clientPlants{madeAsFound: true}); err == nil {
		t.Fatal("with the split pool taken as made with the PGs it has, the write that waited landed")
	}
}

// lateSend is a copy of a write's send that reaches its primary at at, long after the send.
type lateSend struct {
	at   core.Tick
	a    core.Action
	data []byte
}

// splitRun is a mount writing to 8 chunks of a pool of 2 PGs that splits twice, once ahead of the
// mount's start in every other seed, while members go down and come back and primaries change, the
// mount learning each table, and one disk each split, up to a second late. Each chunk's sends are lost for seconds at a time,
// and copies of others arrive again up to 3 s late. Each write completes OK, and each chunk reads as
// its last write whenever the run looks.
func splitRun(t *testing.T, seed uint64, plant clientPlants) error {
	rng := core.NewRand(seed ^ 0x5b1175)
	c := newRClusterOn(t, rtable(2, 2), sim.New(seed, sim.DefaultSettings()))
	var chunks []core.ChunkID
	for pg := range uint32(8) {
		chunks = append(chunks, chunkIn(core.PGID{Pool: testPool, Index: pg}, 8, 0))
	}
	splits, fill := 2, map[core.ChunkID]byte{}
	if seed%2 == 1 {
		old := newMountClient(c, 1, clientPlants{})
		for _, ch := range chunks {
			old.writeN(ch, 1)
		}
		c.publish(cloneTable(split(c.table)), true)
		splits, fill = 1, old.fill
	}
	m := newMountClient(c, 2, plant)
	if seed%4 >= 2 {
		c.tighten()
		m.cl.room, m.cl.links = tightRoom, nil
	}
	m.fill = fill
	lostUntil := map[core.ChunkID]core.Tick{}
	var late []lateSend
	m.lose = func(ch core.ChunkID) bool { return c.s.Time() < lostUntil[ch] }
	m.sent = func(ctx *core.Context, a *core.Action) {
		if rng.Chance(1, 4) {
			late = append(late, lateSend{at: c.s.Time() + core.Tick(rng.Below(3_000_000)), a: *a, data: bytes.Clone(ctx.Pool.Bytes(a.Msg.Buf))})
		}
	}
	tableAt := core.Tick(0)
	behind, behindUntil := -1, core.Tick(0)
	catchUp := func() {
		if behind >= 0 {
			c.hand(c.table, behind)
			behind = -1
		}
	}
	resendLate := func(all bool) {
		late = slices.DeleteFunc(late, func(l lateSend) bool {
			if !all && c.s.Time() < l.at {
				return false
			}
			n := c.s.Node(c.client.Node)
			n.Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
				buf, err := ctx.Pool.AllocZeroed(len(l.data))
				if err != nil {
					t.Fatal(err)
				}
				copy(ctx.Pool.Bytes(buf), l.data)
				l.a.Msg.Buf = buf
				return append(acts, l.a)
			})
			detachPool{BufPool: n.Pool(), s: c.s, node: c.client.Node}.Free(l.a.Msg.Buf)
			return true
		})
	}
	settle := func() error {
		clear(lostUntil)
		catchUp()
		m.table(c.table)
		for _, ch := range chunks {
			m.finish(ch)
		}
		resendLate(true)
		c.runFor(200_000)
		c.untilActive()
		return m.reads(chunks...)
	}
	for step := range 400 {
		switch k := rng.Below(40); {
		case k < 24:
			if ch := chunks[rng.Below(8)]; m.idle(ch) {
				m.write(ch)
			}
		case k < 28:
			lostUntil[chunks[rng.Below(8)]] = c.s.Time() + core.Tick(rng.Below(4_000_000))
		case k < 30 && behind < 0 && c.active():
			d := uint32(rng.Below(3) + 1)
			c.publish(c.next(func(t *Table) {
				down := slices.ContainsFunc(t.Pools[0].PGs[0].Members, func(m Member) bool { return m.Mark == MarkDown })
				for i := range t.Pools[0].PGs {
					pg := core.PGID{Pool: testPool, Index: uint32(i)}
					if down {
						for x := uint32(1); x <= 3; x++ {
							mark(t, pg, x, MarkUp)
						}
					} else {
						mark(t, pg, d, MarkDown)
					}
				}
			}), false)
			tableAt = c.s.Time() + core.Tick(rng.Below(1_000_000))
		case k == 30 && splits > 0 && step > 80 && c.active():
			splits--
			behind = int(rng.Below(3))
			c.hand(cloneTable(split(c.table)), (behind+1)%3, (behind+2)%3)
			tableAt = c.s.Time() + core.Tick(rng.Below(1_000_000))
			behindUntil = c.s.Time() + core.Tick(rng.Below(1_000_000))
		case k == 31 && step%4 == 0:
			if err := settle(); err != nil {
				return err
			}
		}
		if c.s.Time() >= tableAt && m.cl.Epoch() < c.table.Epoch {
			m.table(c.table)
		}
		if c.s.Time() >= behindUntil {
			catchUp()
		}
		resendLate(false)
		c.runFor(core.Tick(rng.Below(60_000)))
		if m.err != nil {
			return m.err
		}
	}
	return settle()
}

func TestAMountsWritesLandOnceAcrossSplits(t *testing.T) {
	t.Parallel()
	seeds.Run(t, 0, 20, func(seed uint64) {
		if err := splitRun(t, seed, clientPlants{}); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// Each way a mount can count its oldest write over less than the PG as its pool was made loses a write
// of the run within a few seeds.
func TestPlantedOldestsLoseAWriteAcrossSplits(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		name  string
		plant clientPlants
	}{{"counted over a half", clientPlants{oldestInHalf: true}}, {"a split pool taken as made so", clientPlants{madeAsFound: true}}} {
		var err error
		for seed := uint64(0); seed < 20 && err == nil; seed++ {
			err = splitRun(t, seed, p.plant)
		}
		if err == nil {
			t.Errorf("%s: 20 seeds lost no write", p.name)
		}
		t.Logf("%s: %v", p.name, err)
	}
}
