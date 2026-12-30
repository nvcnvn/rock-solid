package tcp

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A machine sends one buffer to two peers and frees it at an event that ends neither link, before either took it, as a primary may whose
// member's disk moved to another loop. Another request takes its room. Both peers get the bytes sent, however the driver queued them.
func TestABufferSentToTwoPeersKeepsItsBytesOnceFreed(t *testing.T) {
	for name, c := range map[string]struct {
		size     int
		reserved bool
		full     bool
		passes   int
	}{
		"gathered in a batch": {size: 256 << 10},
		"queued in place":     {size: 256 << 10, reserved: true},
		"held for room":       {size: 256 << 10, full: true},
		"half written":        {size: 8 << 20, reserved: true, passes: 5},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, 3, 64<<20)
			a := r.nodes[0]
			a.pool.Reserve(2 * c.size)
			for _, b := range r.nodes[1:] {
				a.send(b.id, "hi", nil, true)
			}
			a.fire()
			r.step(20)
			data := bytes.Repeat([]byte{7}, c.size)
			if c.reserved {
				a.sendReserved(r.nodes[1].id, "w", data)
			} else {
				a.send(r.nodes[1].id, "w", data, false)
			}
			again := a.m.sends[0]
			again.Peer = r.nodes[2].id
			a.m.sends = append(a.m.sends, again)
			spare, err := a.pool.Alloc(c.size)
			if err != nil {
				t.Fatal(err)
			}
			var held []core.IOBuf
			if c.full {
				held = fill(a.pool)
			}
			other := core.NoBuf
			free := func() {
				a.pool.Free(spare)
				other = reuse(t, a, again.Msg.Buf)
			}
			a.m.hook = func(_ *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
				if c.passes == 0 && ev.Kind == core.EvTimer && len(a.m.sends) == 0 && other == core.NoBuf {
					free()
				}
				return out, false
			}
			a.fire()
			a.fire()
			for range c.passes {
				a.l.Pass()
			}
			if c.passes > 0 {
				for _, b := range r.nodes[1:] {
					if q := a.l.QueuedOn(a.d.peers[a.d.index[b.id]].conn); q == 0 || q >= c.size {
						t.Fatalf("%d of %d bytes wait, want the frame half written", q, c.size)
					}
				}
				free()
			}
			r.step(20)
			if other == core.NoBuf {
				t.Fatal("the buffer was not freed")
			}
			release(a.pool, held)
			r.retry()
			r.step(2000)
			for _, b := range r.nodes[1:] {
				if len(b.m.data) != 1 || !bytes.Equal(b.m.data[0], data) {
					t.Errorf("%v got %d buffers, not the one sent", b.id, len(b.m.data))
				}
			}
			a.pool.Free(other)
			if u := a.pool.Use(); u.Live != 0 {
				t.Errorf("a's pool at the end: %+v", u)
			}
		})
	}
}
