package tcp

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// keepRoom has nd's pool of size bytes keep a quarter free of clients' writes, 'W', and an eighth of members' copies, 'R'.
func keepRoom(nd *node, size int) {
	nd.pool.KeepFree(size/4, size/8)
	nd.d.cfg.Use = func(inline []byte) core.BufUse {
		switch inline[0] {
		case 'W':
			return core.UseWrite
		case 'R':
			return core.UseCopy
		}
		return core.UseAny
	}
}

// A client's writes stop where the pool keeps room from them and wait in the connection, so a read's buffer and a
// message of another kind still fit; none is lost, and the link stays up however long they go on so.
func TestWritesLeaveTheRoomThePoolKeepsFromThem(t *testing.T) {
	const size, writes, data = 1 << 20, 64, 32 << 10
	r := newRig(t, 3, size)
	a, b, c := r.nodes[0], r.nodes[1], r.nodes[2]
	keepRoom(b, size)
	b.m.keep = true
	r.reach(a, b)
	sent := 0
	for low, taken := size, 0; taken < writes; {
		for ; sent < writes && a.pool.Available() > size/4; sent++ {
			a.send(b.id, "W", bytes.Repeat([]byte{byte(sent)}, data), true)
		}
		a.fire()
		r.step(20)
		if low = min(low, b.pool.Available()); low < size/4 {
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

// Two storage loops take as many writes from their clients as their pools let them, then copy each to the
// other, keeping its buffer until the copy is acknowledged: both go on, and every write is answered with no link lost.
func TestTwoLoopsFullOfWritesToEachOtherGoOn(t *testing.T) {
	const size, writes, data = 1 << 20, 400, 32 << 10
	r := newRig(t, 4, size)
	keepRoom(r.nodes[0], size)
	keepRoom(r.nodes[1], size)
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

// Small writes read ahead in one go are taken in one at a time as room for them frees: the link moves all along, so it
// must not close.
func TestALinkWhoseReadAheadIsTakenInSlowlyStaysUp(t *testing.T) {
	const size = 1 << 20
	r := newRigOn(t, 2, size, true)
	a, b := r.nodes[0], r.nodes[1]
	keepRoom(b, size)
	b.pool.KeepFree(size-2*core.BlockSize, 0)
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

// A primary's copies on their way to a member that reads nothing take no room beside the writes they carry: their batches stop
// where the pool keeps room from writes, and go on in place, so reads find buffers. Each arrives whole and in order once the member reads.
func TestCopiesToAMemberThatReadsNothingLeaveRoomForReads(t *testing.T) {
	const size, data = 1 << 20, 32 << 10
	r := newRig(t, 2, size)
	a, b := r.nodes[0], r.nodes[1]
	keepRoom(a, size)
	r.reach(a, b)
	writes := 0
	var bufs []core.IOBuf
	for ; a.pool.Available() >= size/4+data; writes++ {
		buf, err := a.pool.AllocFor(data, core.UseWork)
		if err != nil {
			t.Fatal(err)
		}
		copy(a.pool.Bytes(buf), bytes.Repeat([]byte{byte(writes)}, data))
		bufs = append(bufs, buf)
	}
	for _, buf := range bufs {
		act := core.Action{Kind: core.ActNetSend, Peer: b.id, Reply: true}
		_ = act.Msg.SetInline([]byte("R"))
		act.Msg.Buf = buf
		a.m.sends = append(a.m.sends, act)
	}
	a.fire()
	if free := a.pool.Available(); free < size/8 {
		t.Fatalf("%d copies of %d bytes waiting for a member leave %d of the pool's %d", writes, data, free, size)
	}
	r.step(200)
	if len(b.m.data) != writes || len(a.m.lost) > 0 || a.pool.Used() != 0 {
		t.Fatalf("%d of %d copies arrived, links lost %v, %d bytes still held", len(b.m.data), writes, a.m.lost, a.pool.Used())
	}
	for i, d := range b.m.data {
		if !bytes.Equal(d, bytes.Repeat([]byte{byte(i)}, data)) {
			t.Fatalf("copy %d arrived as another's or damaged", i)
		}
	}
}
