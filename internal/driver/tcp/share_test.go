package tcp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// shareOf bounds the clients' writes, 'W', to an eighth of the pool and the members' copies of them, 'R', to a quarter.
func shareOf(size int) func([]byte) int {
	return func(inline []byte) int {
		switch inline[0] {
		case 'W':
			return size / 8
		case 'R':
			return size / 4
		}
		return 0
	}
}

// A client's writes stop at their share of the pool and wait in the connection, so a read's buffer and a
// message of another kind still fit; none is lost, and the link stays up however long they go on so.
func TestWritesStopAtTheirShareOfThePool(t *testing.T) {
	const size, writes, data = 1 << 20, 64, 32 << 10
	r := newRig(t, 3, size)
	a, b, c := r.nodes[0], r.nodes[1], r.nodes[2]
	b.d.cfg.Share = shareOf(size)
	b.m.keep = true
	r.reach(a, b)
	sent := 0
	for low, taken := size, 0; taken < writes; {
		for ; sent < writes && a.pool.Available() > size/4; sent++ {
			a.send(b.id, "W", bytes.Repeat([]byte{byte(sent)}, data), true)
		}
		a.fire()
		r.step(20)
		if low = min(low, b.pool.Available()); low < size-size/8-data {
			t.Fatalf("writes left %d bytes of %d", low, size)
		}
		if taken == 0 {
			c.send(b.id, "T", bytes.Repeat([]byte{9}, data), true)
			c.fire()
			r.step(20)
			if n := len(b.m.recvs); n == 0 || string(b.m.recvs[n-1].Msg.Inline()) != "T" {
				t.Fatal("a message of another kind waits behind another link's writes")
			}
		}
		for _, ev := range b.m.recvs {
			if ev.Msg.Buf != core.NoBuf {
				b.pool.Free(ev.Msg.Buf)
				if string(ev.Msg.Inline()) == "W" {
					taken++
				}
			}
		}
		b.m.recvs = b.m.recvs[:0]
		// Each round takes a third of the longest a link that reads nothing is held.
		r.s.Advance(r.s.Time() + holdLimit/3)
		r.step(20)
	}
	if len(a.m.lost)+len(b.m.lost) != 0 || b.m.data[len(b.m.data)-1][0] != writes-1 {
		t.Fatalf("lost %v and %v, the last write's data is %d", a.m.lost, b.m.lost, b.m.data[len(b.m.data)-1][0])
	}
}

// Two storage loops take as many writes from their clients as their pools have room for, then copy each to the
// other, keeping its buffer until the copy is acknowledged: both go on, and every write is answered with no link lost.
func TestTwoLoopsFullOfWritesToEachOtherGoOn(t *testing.T) {
	const size, writes, data = 1 << 20, 400, 32 << 10
	r := newRig(t, 4, size)
	r.nodes[0].d.cfg.Share, r.nodes[1].d.cfg.Share = shareOf(size), shareOf(size)
	r.reach(r.nodes[0], r.nodes[1])
	full := false
	var held [2]map[uint32]core.IOBuf
	msg := func(to int, kind byte, n uint32, buf core.IOBuf, reply bool) core.Action {
		act := core.Action{Kind: core.ActNetSend, Peer: r.nodes[to].id, Reply: reply}
		_ = act.Msg.SetInline(binary.LittleEndian.AppendUint32([]byte{kind}, n))
		act.Msg.Buf = buf
		return act
	}
	for i, nd := range r.nodes {
		if i < 2 {
			held[i] = map[uint32]core.IOBuf{}
		}
		nd.m.hook = func(ctx *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
			if ev.Kind != core.EvNetRecv {
				return out, false
			}
			kind, n := ev.Msg.Inline()[0], binary.LittleEndian.Uint32(ev.Msg.Inline()[1:])
			switch kind {
			case 'W':
				held[i][n] = ev.Msg.Buf
				if full {
					out = append(out, msg(1-i, 'R', n, ev.Msg.Buf, false))
				}
			case 'R':
				ctx.Pool.Free(ev.Msg.Buf)
				out = append(out, msg(1-i, 'A', n, core.NoBuf, true))
			case 'A':
				ctx.Pool.Free(held[i][n])
				delete(held[i], n)
				out = append(out, msg(i+2, 'K', n, core.NoBuf, true))
			case 'K':
				nd.m.got++
			}
			return out, true
		}
	}
	var sent [2]int
	send := func() {
		for i := range sent {
			nd := r.nodes[i+2]
			for ; sent[i] < writes && nd.pool.Available() > size/4; sent[i]++ {
				nd.send(r.nodes[i].id, string(binary.LittleEndian.AppendUint32([]byte{'W'}, uint32(sent[i]))), make([]byte, data), true)
			}
			nd.fire()
		}
		r.retry()
	}
	for range 50 {
		send()
	}
	full = true
	for i := range held {
		for n := range uint32(writes) {
			if buf, ok := held[i][n]; ok {
				r.nodes[i].m.sends = append(r.nodes[i].m.sends, msg(1-i, 'R', n, buf, false))
			}
		}
		r.nodes[i].fire()
	}
	for start := r.s.Time(); r.nodes[2].m.got+r.nodes[3].m.got < 2*writes; send() {
		for _, nd := range r.nodes {
			if len(nd.m.lost) > 0 || r.s.Time()-start > 4*holdLimit {
				t.Fatalf("after %d s %d and %d of %d writes are answered, node %d lost %v and has %d bytes of its pool free",
					(r.s.Time()-start)/1_000_000, r.nodes[2].m.got, r.nodes[3].m.got, writes, nd.id.Node, nd.m.lost, nd.pool.Available())
			}
		}
	}
}

// Peers whose process is stopped in the middle of a frame, its kernel still answering, keep the buffer of
// that frame. The pool is 1 MiB for 64 MiB, so a frame of 64 KiB stands for a whole chunk of 4 MiB. A healthy
// peer's message of the same kind must still be taken in.
func TestPeersStoppedInTheMiddleOfAFrameDoNotShutOutTheOthers(t *testing.T) {
	const size, data = 1 << 20, 64 << 10
	for _, tc := range []struct {
		kind    string
		stopped int
		share   bool
	}{{"W", 1, true}, {"W", 2, true}, {"W", 2, false}, {"R", 4, true}, {"R", 4, false}} {
		t.Run(fmt.Sprintf("%s, %d stopped, share %v", tc.kind, tc.stopped, tc.share), func(t *testing.T) {
			r := newRig(t, tc.stopped+2, size)
			b, h := r.nodes[0], r.nodes[1]
			if tc.share {
				b.d.cfg.Share = shareOf(size)
			}
			for _, a := range r.nodes[1:] {
				r.reach(a, b)
			}
			frame := make([]byte, frameLen(1, data))
			putFrame(frame, kindMsg, []byte(tc.kind), bytes.Repeat([]byte{1}, data))
			for _, a := range r.nodes[2:] {
				i := slices.IndexFunc(a.d.conns, func(c conn) bool { return c.open && c.dialed })
				if n, err := unix.Write(a.d.conns[i].fd, frame[:len(frame)/2]); n <= headerLen {
					t.Fatal(n, err)
				}
			}
			for range 20 {
				b.l.Pass()
			}
			if used := b.pool.Used(); used < tc.stopped*data {
				t.Fatalf("the stopped peers' frames hold %d bytes", used)
			}
			h.send(b.id, tc.kind, bytes.Repeat([]byte{2}, data), true)
			h.fire()
			taken := 0
			b.m.data = nil
			start := r.s.Time()
			for r.s.Time()-start < 60_000_000 && taken == 0 {
				r.s.Advance(r.s.Time() + holdRetry)
				for range 4 {
					h.l.Pass()
					b.l.Pass()
				}
				for _, d := range b.m.data {
					if d[0] == 2 {
						taken++
					}
				}
				if len(h.m.lost) > 0 {
					// its machine sends it again, as the chunk client and a primary do
					h.m.lost = nil
					h.send(b.id, tc.kind, bytes.Repeat([]byte{2}, data), true)
					h.fire()
				}
			}
			n, _, _ := b.d.Starved()
			t.Logf("taken %d after %d ms, b used %d of %d, links closed for no_buffer %d", taken, (r.s.Time()-start)/1000, b.pool.Used(), size, n)
			if taken == 0 {
				t.Fatalf("a healthy peer's %s is never taken in, with %d bytes of the pool free", tc.kind, b.pool.Available())
			}
		})
	}
}

// Small writes read ahead in one go are taken in one at a time as the share frees: the link moves all along, so it
// must not close.
func TestALinkWhoseReadAheadIsTakenInSlowlyStaysUp(t *testing.T) {
	const size = 1 << 20
	r := newRigOn(t, 2, size, true)
	a, b := r.nodes[0], r.nodes[1]
	b.d.cfg.Share = func([]byte) int { return core.BlockSize }
	b.m.keep = true
	r.reach(a, b)
	for i := range 14 {
		a.send(b.id, "W", bytes.Repeat([]byte{byte(i)}, core.BlockSize), true)
	}
	a.fire()
	r.step(20)
	taken := 0
	for range 14 {
		for _, ev := range b.m.recvs {
			if ev.Msg.Buf != core.NoBuf {
				b.pool.Free(ev.Msg.Buf)
				taken++
			}
		}
		b.m.recvs = b.m.recvs[:0]
		for range 100 {
			r.retry()
		}
		if len(a.m.lost)+len(b.m.lost) > 0 {
			t.Fatalf("the link closed at %d s with a write taken in every second, %d of 14 so far", r.s.Time()/1_000_000, taken)
		}
	}
}

// Links that each always have a whole chunk's write to send get the share in turn.
func TestLinksThatWaitForTheShareTakeTurns(t *testing.T) {
	const size, data, links = 1 << 20, 64 << 10, 24
	r := newRig(t, links+1, size)
	b := r.nodes[0]
	b.d.cfg.Share = shareOf(size)
	b.m.keep = true
	got := map[core.NodeID]int{}
	for _, a := range r.nodes[1:] {
		r.reach(a, b)
	}
	lost, order := 0, []core.NodeID(nil)
	for _, a := range r.nodes[1:] {
		for range 3 {
			a.send(b.id, "W", make([]byte, data), true)
		}
		a.fire()
	}
	for range 400 {
		r.retry()
		freed := 0
		for i, ev := range b.m.recvs {
			if ev.Msg.Buf != core.NoBuf && freed == 0 {
				b.pool.Free(ev.Msg.Buf)
				b.m.recvs[i].Msg.Buf = core.NoBuf
				got[ev.Peer]++
				order = append(order, ev.Peer)
				freed++
				for _, a := range r.nodes[1:] {
					if a.id == ev.Peer {
						a.send(b.id, "W", make([]byte, data), true)
						a.fire()
					}
				}
			}
		}
		for _, a := range r.nodes[1:] {
			lost += len(a.m.lost)
			a.m.lost = nil
		}
	}
	lo, hi := 1<<30, 0
	for _, a := range r.nodes[1:] {
		lo, hi = min(lo, got[a.id]), max(hi, got[a.id])
	}
	t.Logf("%d frames taken, per link %d to %d, links lost %d, first %v", len(order), lo, hi, lost, order[:min(40, len(order))])
	if hi > 3*lo+3 {
		t.Fatalf("one link got %d of its writes in while another got %d", hi, lo)
	}
}

// Taking in a write with the share on allocates nothing on the heap.
func TestADecoderWithAShareAllocatesNothing(t *testing.T) {
	pool := core.NewPool([][]byte{make([]byte, 1<<20)}, 0)
	d := &decoder{share: shareOf(1 << 20)}
	b := make([]byte, frameLen(5, 32<<10))
	putFrame(b, kindMsg, []byte("Write"), make([]byte, 32<<10))
	var f frame
	if n := testing.AllocsPerRun(100, func() {
		in := b
		if ok, err := d.take(pool, &in, &f); !ok || err != nil {
			t.Fatal(ok, err)
		}
		pool.Free(f.data)
	}); n != 0 {
		t.Fatalf("%v allocations a frame", n)
	}
}

// Many clients with blocks to write, more than the share takes in: each link waits with what was read ahead of it, 64 KiB,
// on the heap, and none closes for that.
func TestManyLinksWaitingForTheShareStayUp(t *testing.T) {
	const size, links, writes = 32 << 20, 90, 40
	for _, share := range []bool{false, true} {
		t.Run(fmt.Sprintf("share %v", share), func(t *testing.T) {
			r := newRigOn(t, 1, size, true)
			b := r.nodes[0]
			c := newRigOn(t, links, 1<<20, true)
			if share {
				b.d.cfg.Share = shareOf(size)
			}
			b.m.keep = true
			for _, a := range c.nodes {
				a.id.Node += 100
				a.d.cfg.Self = a.id
				a.d.cfg.Dial = func(core.NodeID) (int, error) {
					return DialTCP(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(b.port)))
				}
				for range writes {
					a.send(b.id, "W", make([]byte, core.BlockSize), true)
				}
				a.fire()
			}
			for range 50 { // half a second
				r.s.Advance(r.s.Time() + holdRetry)
				c.s.Advance(c.s.Time() + holdRetry)
				for range 4 {
					c.step(1)
					r.step(1)
				}
			}
			n, _, _ := b.d.Starved()
			t.Logf("%d writes taken in, %d MiB of %d used, %d bytes on the heap, %d links closed for no_buffer", len(b.m.data), b.pool.Used()>>20, size>>20, b.d.heldBytes(), n)
			if n > 0 {
				t.Fatalf("%d of %d links closed within half a second", n, links)
			}
		})
	}
}

// A connection that waits for its share asks every 10 ms, and asking allocates nothing.
func TestAskingForAFullShareAllocatesNothing(t *testing.T) {
	pool := core.NewPool([][]byte{make([]byte, 1<<20)}, 0)
	if _, err := pool.AllocShare(core.BlockSize, 1); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(100, func() { _, _ = pool.AllocShare(core.BlockSize, 1) }); n != 0 {
		t.Fatalf("%v allocations each time", n)
	}
}
