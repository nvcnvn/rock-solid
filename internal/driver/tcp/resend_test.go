package tcp

import (
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// clientRig is a mount's chunk client on one loop and a storage node's loop, joined by loopback TCP. The
// storage loop answers each write OK once answering is set, and until then takes it and says nothing, as a primary whose PG
// is stopped. It answers a read with its bytes, and refuses one of no pool, as a chunk replica does.
type clientRig struct {
	*rig
	mount, store *node
	cl           *chunkstore.Client
	out          chunkstore.ClientOutput
	answering    bool
	taken, done  int
	// stall, when set, is a node whose loop does not run.
	stall *node
}

func (r *clientRig) step(n int) {
	for range n {
		for _, nd := range r.nodes {
			if nd != r.stall {
				nd.l.Pass()
			}
		}
	}
}

func newClientRig(t *testing.T, mountPool int) *clientRig {
	r := &clientRig{rig: newRigOn(t, 2, mountPool, true)}
	r.mount, r.store = r.nodes[0], r.nodes[1]
	r.mount.m.hook = func(ctx *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
		if ev.Kind == core.EvTimer && ev.Timer == goTimer {
			return out, false
		}
		return r.call(out, func() { r.cl.OnEvent(ctx, ev, &r.out) }), true
	}
	r.store.m.hook = func(ctx *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
		if ev.Kind != core.EvNetRecv {
			return out, true
		}
		frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
		var u chunkstore.Update
		write := chunkstore.Kind(frame[1]) == chunkstore.KindWrite
		if write {
			if err := chunkstore.DecodeUpdate(frame, data, &u); err != nil {
				t.Fatal(err)
			}
			r.taken++
		}
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
		if chunkstore.Kind(frame[1]) == chunkstore.KindRead {
			var rd chunkstore.Read
			if err := chunkstore.DecodeRead(frame, 0, &rd); err != nil {
				t.Fatal(err)
			}
			rp := chunkstore.Response{Kind: chunkstore.KindReadReply, ID: rd.ID, Status: chunkstore.StatusRefused, Interval: 1}
			a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
			if a.Msg.Buf = core.NoBuf; rd.PG.PG.Pool != 0 {
				var err error
				if a.Msg.Buf, err = ctx.Pool.Alloc(int(rd.Len)); err != nil {
					t.Fatal(err)
				}
				rp.Status, rp.Version = chunkstore.StatusOK, chunkstore.MakeVersion(1, 1)
			}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendResponse(nil, &rp)))
			out = append(out, a)
		}
		if write && r.answering {
			a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendResponse(nil, &chunkstore.Response{Kind: chunkstore.KindReply, ID: u.ID, Version: chunkstore.MakeVersion(1, 1)})))
			out = append(out, a)
		}
		return out, true
	}
	r.start(1)
	return r
}

// start gives the mount a client of session, in place of the one it has.
func (r *clientRig) start(session uint64) {
	base := core.RequestID(0)
	if r.cl != nil {
		base = r.cl.LastID()
		r.now(func(ctx *core.Context) { r.cl.Abandon(ctx, &r.out) })
		r.done = 0
	}
	r.cl = chunkstore.NewClient(chunkstore.ClientConfig{Session: session, Incarnation: 1, IDBase: base})
	r.cl.SetAddr(1, r.store.id)
	r.now(func(ctx *core.Context) {
		r.cl.SetTable(ctx, chunkstore.Table{Epoch: 1, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1,
			PGs: []chunkstore.PGEntry{{Interval: 1, Members: []chunkstore.Member{{Disk: 1}}}}}}}, &r.out)
	})
}

// write has the client make n writes of 1 MiB.
func (r *clientRig) write(n int) {
	r.t.Helper()
	data := make([]byte, 1<<20)
	for i := range n {
		r.now(func(ctx *core.Context) {
			if err := r.cl.Write(ctx, uint64(i+1), chunkstore.File{Pool: 1, Volume: 1, Inode: 1}, uint64(i)<<20, data, false, &r.out); err != nil {
				r.t.Fatal(err)
			}
		})
	}
}

// lose breaks the storage loop's connection.
func (r *clientRig) lose() {
	for _, cs := range r.store.d.conns {
		if cs.open && !cs.listen {
			r.store.d.fail(cs.id, trace.CloseError)
		}
	}
}

// finish waits up to 3 s for every request to be done, and reports the milliseconds that took. The clock goes no faster than the
// links, a millisecond each.
func (r *clientRig) finish() core.Tick {
	from := r.s.Time()
	for r.cl.Pending() > 0 && r.s.Time() < from+3_000_000 {
		r.s.Advance(r.s.Time() + 1_000)
		for end := time.Now().Add(time.Millisecond); time.Now().Before(end); {
			r.step(1)
		}
	}
	return (r.s.Time() - from) / 1000
}

// overLimit is the links either side closed with more to send than one holds.
func (r *clientRig) overLimit() (n uint32) {
	for _, nd := range r.nodes {
		nd.d.Links(func(l Link) { n += l.OverLimit })
	}
	return n
}

func (r *clientRig) call(out []core.Action, f func()) []core.Action {
	r.out.Reset()
	f()
	r.done += len(r.out.Done)
	return append(out, r.out.Actions...)
}

// now has the mount's loop make the actions f's client calls ask for in its next pass.
func (r *clientRig) now(f func(ctx *core.Context)) {
	r.mount.m.sends = r.call(r.mount.m.sends, func() { f(r.mount.l.Context()) })
	r.mount.fire()
	r.step(20)
}

// A mount has writes of n MiB to one storage node out, each sent and unanswered, when their link breaks
// once. Every machine is well from then on, so every write is answered in the end.
func TestAMountsUnansweredWritesAllGetThroughAfterALinkBreaks(t *testing.T) {
	for _, n := range []int{31, 40, 100} {
		r := newClientRig(t, 512<<20)
		r.write(n)
		if r.taken != n || r.done != 0 {
			t.Fatalf("%d of %d writes reached the storage node, %d done", r.taken, n, r.done)
		}
		r.answering = true
		r.lose()
		took := r.finish()
		t.Logf("%d MiB: %d of %d writes done %d ms after the break, the storage node having taken %d again in %d dials", n, r.done, n, took, r.taken-n, r.mount.dials-1)
		if r.done != n {
			t.Errorf("%d MiB out when the link broke: %d of %d writes done after 3 s", n, r.done, n)
		}
	}
}

// A mount reads 40 MiB of one storage node at once, which finds every byte in the pass that reads the requests. The answers never fill
// the link, whose close would lose them all, and the reads that ask for them again the same way.
func TestAMountsReadsAreAllAnsweredThoughTheyPassALinksQueue(t *testing.T) {
	const n = 40
	r := newClientRig(t, 512<<20)
	r.now(func(ctx *core.Context) {
		for i := range uint64(n) {
			if err := r.cl.Read(ctx, i+1, chunkstore.File{Pool: 1, Volume: 1, Inode: 1}, i<<20, 1<<20, &r.out); err != nil {
				t.Fatal(err)
			}
		}
	})
	if took := r.finish(); r.done != n || r.overLimit() > 0 {
		t.Errorf("%d of %d reads done in %d ms, %d links closed for a full queue", r.done, n, took, r.overLimit())
	}
}

// A mount's session is fenced while its storage node reads nothing, and the client of its next session writes on the same link: what
// the last one's left there and its own fit beside each other.
func TestANewSessionsWritesFitBesideTheLastOnesOnTheirLink(t *testing.T) {
	const n = 40
	r := newClientRig(t, 512<<20)
	r.write(1)
	r.stall = r.store
	r.write(n)
	r.start(2)
	r.write(n)
	r.stall, r.answering = nil, true
	if took := r.finish(); r.done != n || r.overLimit() > 0 {
		t.Errorf("%d of %d writes of the new session done in %d ms, %d links closed for a full queue", r.done, n, took, r.overLimit())
	}
}
