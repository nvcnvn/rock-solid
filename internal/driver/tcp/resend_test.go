package tcp

import (
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// clientRig is a mount's chunk client on one loop and a storage node's loop, joined by loopback TCP. The
// storage loop answers each write OK once answering is set, and until then takes it and says nothing.
type clientRig struct {
	*rig
	mount, store *node
	cl           *chunkstore.Client
	out          chunkstore.ClientOutput
	answering    bool
	taken, done  int
}

func newClientRig(t *testing.T, mountPool int) *clientRig {
	r := &clientRig{rig: newRigOn(t, 2, mountPool, true), cl: chunkstore.NewClient(chunkstore.ClientConfig{Session: 1, Incarnation: 1})}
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
		if write && r.answering {
			a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendResponse(nil, &chunkstore.Response{Kind: chunkstore.KindReply, ID: u.ID, Version: chunkstore.MakeVersion(1, 1)})))
			out = append(out, a)
		}
		return out, true
	}
	r.cl.SetAddr(1, r.store.id)
	r.now(func(ctx *core.Context) {
		r.cl.SetTable(ctx, chunkstore.Table{Epoch: 1, Pools: []chunkstore.PoolTable{{ID: 1, Replicas: 1, MinLive: 1,
			PGs: []chunkstore.PGEntry{{Interval: 1, Members: []chunkstore.Member{{Disk: 1}}}}}}}, &r.out)
	})
	return r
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
// once. Every machine is well from then on, so every write is answered in the end. The clock goes no faster
// than the links, a millisecond each.
func TestAMountsUnansweredWritesAllGetThroughAfterALinkBreaks(t *testing.T) {
	for _, n := range []int{31, 40} {
		r := newClientRig(t, 512<<20)
		data := make([]byte, 1<<20)
		for i := range n {
			r.now(func(ctx *core.Context) {
				if err := r.cl.Write(ctx, uint64(i+1), chunkstore.File{Pool: 1, Volume: 1, Inode: 1}, uint64(i)<<20, data, false, &r.out); err != nil {
					t.Fatal(err)
				}
			})
		}
		if r.taken != n || r.done != 0 {
			t.Fatalf("%d of %d writes reached the storage node, %d done", r.taken, n, r.done)
		}
		r.answering = true
		for _, cs := range r.store.d.conns {
			if cs.open && !cs.listen {
				r.store.d.fail(cs.id, trace.CloseError)
			}
		}
		from := r.s.Time()
		for r.cl.Pending() > 0 && r.s.Time() < from+3_000_000 {
			r.s.Advance(r.s.Time() + 1_000)
			for end := time.Now().Add(time.Millisecond); time.Now().Before(end); {
				r.step(1)
			}
		}
		t.Logf("%d MiB: %d of %d writes done %d ms after the break, the storage node having taken %d again in %d dials", n, r.done, n, (r.s.Time()-from)/1000, r.taken-n, r.mount.dials-1)
		if r.done != n {
			t.Errorf("%d MiB out when the link broke: %d of %d writes done after 3 s", n, r.done, n)
		}
	}
}
