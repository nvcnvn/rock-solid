package tcp

import (
	"bytes"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// sendOne is a loop sending one message of a block to a raw loopback peer per call, which drains it.
func sendOne(tb testing.TB) func() {
	r := newRigOn(tb, 1, 4<<20, true)
	nd := r.nodes[0]
	x := core.NodeID{Node: 9, Loop: 1}
	fd := rawPeer(tb, nd.port, x, 0)
	tb.Cleanup(func() { _ = unix.Close(fd) })
	if err := unix.SetNonblock(fd, true); err != nil {
		tb.Fatal(err)
	}
	r.step(5)
	block := bytes.Repeat([]byte{7}, core.BlockSize)
	drain := make([]byte, 256<<10)
	return func() {
		nd.send(x, "write", block, true)
		nd.fire()
		nd.l.Pass()
		for {
			if n, err := unix.Read(fd, drain); n <= 0 || err != nil {
				break
			}
		}
		if len(nd.m.lost) != 0 {
			tb.Fatalf("lost %v", nd.m.lost)
		}
	}
}

// receiveOne is a loop receiving one message of a block from a raw loopback peer per call.
func receiveOne(tb testing.TB) func() { return receive(tb, false) }

// receiveWrite is receiveOne of a client's write, which looks at the line of those that wait.
func receiveWrite(tb testing.TB) func() { return receive(tb, true) }

func receive(tb testing.TB, write bool) func() {
	r := newRigOn(tb, 1, 4<<20, true)
	nd := r.nodes[0]
	if write {
		keepRoom(nd, 4<<20)
	}
	nd.m.discard = true
	fd := rawPeer(tb, nd.port, core.NodeID{Node: 9, Loop: 1}, 0)
	tb.Cleanup(func() { _ = unix.Close(fd) })
	r.step(5)
	msg := encode(kindMsg, []byte("Write"), bytes.Repeat([]byte{7}, core.BlockSize))
	return func() {
		want := nd.m.got + 1
		if _, err := unix.Write(fd, msg); err != nil {
			tb.Fatal(err)
		}
		for range 10 {
			if nd.l.Pass(); nd.m.got == want {
				return
			}
		}
		tb.Fatalf("received %d, want %d", nd.m.got, want)
	}
}

// sendReserveOne is sendOne with the block in the pool's reserve, as a recovery image is.
func sendReserveOne(tb testing.TB) func() {
	const reserve = 256 << 10
	r := newRigOn(tb, 1, 4<<20+reserve, true)
	nd := r.nodes[0]
	nd.pool.Reserve(reserve)
	x := core.NodeID{Node: 9, Loop: 1}
	fd := rawPeer(tb, nd.port, x, 0)
	tb.Cleanup(func() { _ = unix.Close(fd) })
	if err := unix.SetNonblock(fd, true); err != nil {
		tb.Fatal(err)
	}
	r.step(5)
	block := bytes.Repeat([]byte{7}, core.BlockSize)
	drain := make([]byte, 256<<10)
	return func() {
		nd.sendReserved(x, "image", block)
		nd.m.sends[len(nd.m.sends)-1].Reply = true
		nd.fire()
		nd.l.Pass()
		for {
			if n, err := unix.Read(fd, drain); n <= 0 || err != nil {
				break
			}
		}
		if len(nd.m.lost) != 0 || nd.pool.Use().ReserveUsed > core.BlockSize {
			tb.Fatalf("lost %v, pool %+v", nd.m.lost, nd.pool.Use())
		}
	}
}

// receiveReserveOne is receiveOne of a reserve frame.
func receiveReserveOne(tb testing.TB) func() {
	const reserve = 256 << 10
	r := newRigOn(tb, 1, 4<<20+reserve, true)
	nd := r.nodes[0]
	nd.pool.Reserve(reserve)
	nd.m.discard = true
	fd := rawPeer(tb, nd.port, core.NodeID{Node: 9, Loop: 1}, 0)
	tb.Cleanup(func() { _ = unix.Close(fd) })
	r.step(5)
	msg := encode(kindReserve, []byte("image"), bytes.Repeat([]byte{7}, core.BlockSize))
	return func() {
		want := nd.m.got + 1
		if _, err := unix.Write(fd, msg); err != nil {
			tb.Fatal(err)
		}
		for range 10 {
			if nd.l.Pass(); nd.m.got == want {
				return
			}
		}
		tb.Fatalf("received %d, want %d", nd.m.got, want)
	}
}

func TestSendingAndReceivingAllocateNothing(t *testing.T) {
	for name, op := range map[string]func(testing.TB) func(){"send": sendOne, "receive": receiveOne, "receive a write": receiveWrite, "send an image": sendReserveOne, "receive an image": receiveReserveOne} {
		if n := testing.AllocsPerRun(200, op(t)); n != 0 {
			t.Errorf("%s: %v allocations a message", name, n)
		}
	}
}

func BenchmarkSend(b *testing.B) {
	op := sendOne(b)
	b.ReportAllocs()
	b.SetBytes(core.BlockSize)
	for b.Loop() {
		op()
	}
}

func BenchmarkReceive(b *testing.B) {
	op := receiveOne(b)
	b.ReportAllocs()
	b.SetBytes(core.BlockSize)
	for b.Loop() {
		op()
	}
}

func BenchmarkReceiveWrite(b *testing.B) {
	op := receiveWrite(b)
	b.ReportAllocs()
	b.SetBytes(core.BlockSize)
	for b.Loop() {
		op()
	}
}
