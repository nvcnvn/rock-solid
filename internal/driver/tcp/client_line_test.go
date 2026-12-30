package tcp

import (
	"encoding/binary"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// slowDisk is a storage loop whose disk ends one client's write each 200 ms, in the order they came, and mounts' loops, each with
// the chunk client a mount has, that keep depth writes unanswered. The storage loop owns a shard too: each mount sends it a small
// metadata request a second, again a second after its connection is lost, as meta.Router does, and answers what it asks every
// 100 ms until that arrives, as a new owner asks for the open files.
type slowDisk struct {
	*rig
	store  *node
	mounts []*slowMount
	queue  []core.Event
	seen   map[core.NodeID]map[core.RequestID]bool
	// reads and metas are the waits of the chunk reads and metadata requests, those not taken by the end included.
	reads, metas waits
	writes       int
	repeats      int
	// longWrite is the longest wait of a write, silence the longest an owner counted a mount silent over one of its asks, and asks
	// the asks answered.
	longWrite, silence, longAsk core.Tick
	asks                        int
	quiet, ticks                int
}

type waits struct {
	sent, taken int
	worst       core.Tick
}

func (w *waits) add(d core.Tick) { w.taken, w.worst = w.taken+1, max(w.worst, d) }

type slowMount struct {
	*node
	cl    *chunkstore.Client
	out   chunkstore.ClientOutput
	next  uint64
	since map[uint64]core.Tick
	metas map[uint32]*metaCall
	// asked is when the owner's ask under way began, 0 for none, and silent how much of it counted.
	asked, silent core.Tick
}

type metaCall struct{ at, again core.Tick }

const (
	slowWrite = 64 << 10
	readToken = 1 << 40
)

func newSlowDisk(t *testing.T, mounts, depth int) *slowDisk {
	const size, spare = 1 << 20, 3 << 20
	r := &slowDisk{rig: newRig(t, mounts+1, size+spare), seen: map[core.NodeID]map[core.RequestID]bool{}}
	r.store = r.nodes[0]
	r.store.pool.Reserve(spare)
	r.store.pool.KeepFree(chunkstore.PoolKeeps(size))
	r.store.d.cfg.Use = func(inline []byte) core.BufUse {
		if inline[0] == 'M' || inline[0] == 'A' {
			return core.UseAny
		}
		return chunkstore.MsgUse(inline)
	}
	r.store.m.hook = r.serve
	for i, nd := range r.nodes[1:] {
		m := &slowMount{node: nd, since: map[uint64]core.Tick{}, metas: map[uint32]*metaCall{}}
		m.cl = chunkstore.NewClient(chunkstore.ClientConfig{Session: uint64(i + 1), Incarnation: 1})
		m.cl.SetAddr(1, r.store.id)
		r.mounts = append(r.mounts, m)
		r.seen[nd.id] = map[core.RequestID]bool{}
		nd.m.hook = func(ctx *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
			switch {
			case ev.Kind == core.EvTimer && ev.Timer == goTimer:
				return out, false
			case ev.Kind == core.EvNetRecv && ev.Msg.Inline()[0] == 'Q':
				return append(out, small(ev.Peer, 'A', 0)), true
			case ev.Kind == core.EvPeerLost:
				for _, q := range m.metas {
					q.again = ctx.Now + 1_000_000
				}
			}
			return r.call(m, ctx.Now, out, func() { m.cl.OnEvent(ctx, ev, &m.out) }), true
		}
		r.now(m, func(ctx *core.Context) {
			m.cl.SetTable(ctx, chunkstore.Table{Epoch: 1, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1,
				PGs: []chunkstore.PGEntry{{Interval: 1, Members: []chunkstore.Member{{Disk: 1}}}}}}}, &m.out)
		})
		for range depth {
			r.write(m)
		}
	}
	return r
}

func small(to core.NodeID, kind byte, n uint32) core.Action {
	a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: kind == 'Q'}
	_ = a.Msg.SetInline(binary.LittleEndian.AppendUint32([]byte{kind}, n))
	a.Msg.Buf = core.NoBuf
	return a
}

func respond(to core.NodeID, rp chunkstore.Response) core.Action {
	a := core.Action{Kind: core.ActNetSend, Peer: to, Reply: true}
	a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendResponse(nil, &rp)))
	a.Msg.Buf = core.NoBuf
	return a
}

func (r *slowDisk) mount(id core.NodeID) *slowMount {
	return r.mounts[slices.IndexFunc(r.mounts, func(m *slowMount) bool { return m.id == id })]
}

// serve is the storage loop: a write joins the disk's queue unless it is there or done, and a read, a probe or a small request is
// answered at once.
func (r *slowDisk) serve(ctx *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
	if ev.Kind != core.EvNetRecv {
		return out, ev.Kind != core.EvTimer
	}
	m := r.mount(ev.Peer)
	frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
	switch frame[0] {
	case 'M':
		n := binary.LittleEndian.Uint32(frame[1:])
		if q := m.metas[n]; q != nil {
			r.metas.add(ctx.Now - q.at)
			delete(m.metas, n)
		}
		return out, true
	case 'A':
		if m.asked != 0 {
			r.asks, r.longAsk, m.asked = r.asks+1, max(r.longAsk, ctx.Now-m.asked), 0
		}
		return out, true
	}
	switch chunkstore.Kind(frame[1]) {
	case chunkstore.KindWrite:
		var u chunkstore.Update
		if err := chunkstore.DecodeUpdate(frame, data, &u); err != nil {
			r.t.Fatal(err)
		}
		done, known := r.seen[ev.Peer][u.ID]
		if !known {
			r.seen[ev.Peer][u.ID] = false
			r.queue = append(r.queue, *ev)
			return out, true
		}
		r.repeats++
		ctx.Pool.Free(ev.Msg.Buf)
		if done {
			out = append(out, respond(ev.Peer, chunkstore.Response{Kind: chunkstore.KindReply, ID: u.ID, Version: chunkstore.MakeVersion(1, 1)}))
		}
	case chunkstore.KindRead:
		var rd chunkstore.Read
		if err := chunkstore.DecodeRead(frame, 0, &rd); err != nil {
			r.t.Fatal(err)
		}
		rp := chunkstore.Response{Kind: chunkstore.KindReadReply, ID: rd.ID, Status: chunkstore.StatusRefused, Interval: 1}
		if rd.PG.PG.Pool != 0 {
			rp.Status = chunkstore.StatusMissing
		}
		out = append(out, respond(ev.Peer, rp))
	}
	return out, true
}

// freeOne ends the disk's oldest write.
func (r *slowDisk) freeOne() {
	if len(r.queue) == 0 {
		return
	}
	ev := r.queue[0]
	r.queue = r.queue[1:]
	var u chunkstore.Update
	frame, data := chunkstore.Frame(r.store.pool, &ev.Msg)
	if err := chunkstore.DecodeUpdate(frame, data, &u); err != nil {
		r.t.Fatal(err)
	}
	r.store.pool.Free(ev.Msg.Buf)
	r.seen[ev.Peer][u.ID] = true
	r.store.m.sends = append(r.store.m.sends, respond(ev.Peer, chunkstore.Response{Kind: chunkstore.KindReply, ID: u.ID, Version: chunkstore.MakeVersion(1, 1)}))
	r.store.fire()
}

func (r *slowDisk) call(m *slowMount, now core.Tick, out []core.Action, f func()) []core.Action {
	m.out.Reset()
	f()
	out = append(out, m.out.Actions...)
	ended := 0
	for _, d := range m.out.Done {
		if d.Token >= readToken {
			r.reads.add(now - m.since[d.Token])
		} else {
			r.longWrite = max(r.longWrite, now-m.since[d.Token])
			r.writes++
			ended++
		}
		delete(m.since, d.Token)
	}
	for range ended {
		r.write(m)
	}
	return out
}

// now has m's loop make the actions f's client calls ask for in its next pass.
func (r *slowDisk) now(m *slowMount, f func(ctx *core.Context)) {
	ctx := m.l.Context()
	m.m.sends = r.call(m, r.s.Time(), m.m.sends, func() { f(ctx) })
	m.fire()
}

var slowFile = chunkstore.File{Pool: 1, Volume: 1, Inode: 1}

func (r *slowDisk) write(m *slowMount) {
	m.next++
	n := m.next
	m.since[n] = r.s.Time()
	r.now(m, func(ctx *core.Context) {
		if err := m.cl.Write(ctx, n, slowFile, n*slowWrite, make([]byte, slowWrite), false, &m.out); err != nil {
			r.t.Fatal(err)
		}
	})
}

// run goes on for d. Each mount sends a metadata request and a chunk read a second.
func (r *slowDisk) run(d core.Tick) {
	for i, end := 0, r.s.Time()+d; r.s.Time() < end; i++ {
		now := r.s.Time() + holdRetry
		r.s.Advance(now)
		r.step(2)
		if i%20 == 0 {
			r.freeOne()
		}
		for j, m := range r.mounts {
			for n, q := range m.metas {
				if q.again != 0 && now >= q.again {
					q.again = 0
					m.m.sends = append(m.m.sends, small(r.store.id, 'M', n))
					m.fire()
				}
			}
			if i%100 == j%100 {
				r.metas.sent++
				n := uint32(r.metas.sent)
				m.metas[n] = &metaCall{at: now}
				m.m.sends = append(m.m.sends, small(r.store.id, 'M', n))
				m.fire()
				r.reads.sent++
				token := readToken + uint64(r.reads.sent)
				m.since[token] = now
				r.now(m, func(ctx *core.Context) {
					if err := m.cl.Read(ctx, token, slowFile, 0, core.BlockSize, &m.out); err != nil {
						r.t.Fatal(err)
					}
				})
			}
			r.ticks++
			if !r.store.d.Unread(m.id) {
				r.quiet++
			}
			if m.asked == 0 {
				m.asked, m.silent = now, 0
			} else if !r.store.d.Unread(m.id) {
				m.silent += holdRetry
				r.silence = max(r.silence, m.silent)
			}
			if i%10 == j%10 {
				r.store.m.sends = append(r.store.m.sends, small(m.id, 'Q', 0))
				r.store.fire()
			}
		}
	}
	for _, m := range r.mounts {
		for _, q := range m.metas {
			r.metas.worst = max(r.metas.worst, r.s.Time()-q.at)
		}
		for token, at := range m.since {
			if token >= readToken {
				r.reads.worst = max(r.reads.worst, r.s.Time()-at)
			} else {
				r.longWrite = max(r.longWrite, r.s.Time()-at)
			}
		}
		r.longAsk = max(r.longAsk, r.s.Time()-m.asked)
	}
}

// Mounts with more writes than a disk takes within a connection's wait have their small requests to it taken all the same: chunk
// reads, and the metadata requests of a shard whose owner is there. None is silent for as long as an owner waits before it has a
// mount evicted.
func TestMountsSmallRequestsAreTakenWhileTheirWritesWaitInLine(t *testing.T) {
	for _, c := range []struct{ mounts, depth int }{{48, 2}, {80, 2}, {80, 6}, {160, 2}} {
		t.Run(fmt.Sprintf("%d mounts, %d writes each", c.mounts, c.depth), func(t *testing.T) {
			t.Parallel()
			r := newSlowDisk(t, c.mounts, c.depth)
			mins, _ := strconv.Atoi(os.Getenv("SLOW_MINUTES"))
			r.run(core.Tick(max(mins, 2)) * 60_000_000)
			t.Logf("reads %d of %d, longest %d ms; metadata %d of %d, longest %d ms; %d writes, longest %d ms, %d taken twice; %d asks, longest %d ms, silent %d ms at most; counted %.2f%% of the time",
				r.reads.taken, r.reads.sent, r.reads.worst/1000, r.metas.taken, r.metas.sent, r.metas.worst/1000, r.writes, r.longWrite/1000, r.repeats, r.asks, r.longAsk/1000, r.silence/1000, 100*float64(r.quiet)/float64(r.ticks))
			if r.reads.taken < r.reads.sent/2 || r.metas.taken < r.metas.sent/2 {
				t.Errorf("%d of %d chunk reads and %d of %d metadata requests were taken in two minutes", r.reads.taken, r.reads.sent, r.metas.taken, r.metas.sent)
			}
		})
	}
}
