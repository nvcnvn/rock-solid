package tcp

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// reuse frees b, as its machine may, and hands its room out again full of other bytes, as another request's.
func reuse(t *testing.T, nd *node, b core.IOBuf) core.IOBuf {
	n := len(nd.pool.Bytes(b))
	nd.pool.Free(b)
	o, err := nd.pool.Alloc(n)
	if err != nil {
		t.Fatal(err)
	}
	for i := range nd.pool.Bytes(o) {
		nd.pool.Bytes(o)[i] = 0xee
	}
	return o
}

// A machine sends a peer two messages in one pass. The first is more than a link carries, which
// closes the link, so the second goes on a new one; then the first link's PeerLost comes, at which
// the machine frees what it sent that peer, the second's buffer too, and another request takes its
// room. The peer gets the second's own bytes, however the driver queued them (issue #653).
func TestASendOnANewLinkKeepsItsBytesOnceTheOldLinksPeerLostFreesThem(t *testing.T) {
	const size, reserve = 256 << 10, 512 << 10
	for name, c := range map[string]struct{ reserved, full bool }{
		"gathered in a batch": {},
		"queued in place":     {reserved: true},
		"held for room":       {full: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, 2, 64<<20)
			a, b := r.nodes[0], r.nodes[1]
			a.pool.Reserve(reserve)
			r.reach(a, b)
			data := bytes.Repeat([]byte{7}, size)
			a.send(b.id, "too big", make([]byte, MaxData+core.BlockSize), false)
			var sent core.IOBuf
			if c.reserved {
				sent = a.sendReserved(b.id, "w", data)
			} else {
				a.send(b.id, "w", data, false)
				sent = a.m.sends[1].Msg.Buf
			}
			big := a.m.sends[0].Msg.Buf
			var held []core.IOBuf
			if c.full {
				held = fill(a.pool)
			}
			lost, other := 0, core.NoBuf
			a.m.hook = func(_ *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
				if ev.Kind == core.EvPeerLost {
					if lost++; lost == 1 {
						a.pool.Free(big)
						other = reuse(t, a, sent)
					}
				}
				return out, false
			}
			dials := a.dials
			a.fire()
			r.step(20)
			release(a.pool, held)
			r.retry()
			r.step(200)
			if lost != 1 || a.dials != dials+1 {
				t.Fatalf("a lost %d links and dialed %d, want one new link", lost, a.dials-dials)
			}
			if len(b.m.data) != 1 || !bytes.Equal(b.m.data[0], data) {
				t.Fatalf("b got %d buffers, not the one sent; a's link to b: %+v", len(b.m.data), link(a.d, b.id.Node))
			}
			a.pool.Free(other)
			if u := a.pool.Use(); u.Live != 0 {
				t.Fatalf("a's pool at the end: %+v", u)
			}
		})
	}
}

// The same with the send half written when its machine frees it.
func TestAHalfWrittenSendKeepsItsBytesOnceFreed(t *testing.T) {
	const size = 8 << 20
	r := newRig(t, 2, 32<<20)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(size)
	r.reach(a, b)
	data := bytes.Repeat([]byte{7}, size)
	sent := a.sendReserved(b.id, "w", data)
	a.fire()
	for range 5 {
		a.l.Pass()
	}
	c := a.d.peers[a.d.index[b.id]].conn
	if q := a.l.QueuedOn(c); q == 0 || q >= size {
		t.Fatalf("%d of %d bytes wait, want the frame half written", q, size)
	}
	other := reuse(t, a, sent)
	r.step(2000)
	if len(b.m.data) != 1 || !bytes.Equal(b.m.data[0], data) {
		t.Fatalf("b got %d buffers, not the one sent; a's link to b: %+v", len(b.m.data), link(a.d, b.id.Node))
	}
	a.pool.Free(other)
}
