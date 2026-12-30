package tcp

import (
	"net/netip"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A client waits for its turn longer than its kernel keeps a connection whose peer's window stays shut (userTimeout), in real
// time on real sockets. The node ends each wait first, so the client sees a close and no timeout, and it is served in its old
// place, before those that came after it though they are back before it.
func TestAWaitPastTheKernelsTimeoutKeepsItsPlace(t *testing.T) {
	t.Parallel()
	const pool, data = 4 << 20, 1 << 20
	const turn = userTimeout + 3*time.Second
	r := newRigOn(t, 1, pool, true)
	b := r.nodes[0]
	keepRoom(b, pool)
	// The rest is held to the end, so there is room for one write at a time and they arrive in the order of their turns.
	var held core.IOBuf
	for _, n := range []int{pool / 4, pool / 2} {
		var err error
		if held, err = b.pool.AllocFor(n, core.UseWork); err != nil {
			t.Fatal(err)
		}
	}
	type sender struct {
		fd    int
		msg   []byte
		dials int
		again time.Duration
	}
	var senders [3]sender
	ask := func(i int) {
		fd, err := DialTCP(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(b.port)))
		if err != nil {
			t.Fatal(err)
		}
		msg := append(encode(kindHello, putHello(make([]byte, helloLen), clientID(uint32(i)), 1), nil), encode(kindMsg, []byte("W"), make([]byte, data))...)
		senders[i] = sender{fd: fd, msg: msg, dials: senders[i].dials + 1}
	}
	start, base, buf := time.Now(), r.s.Time(), make([]byte, 100)
	for len(b.m.recvs) < len(senders) {
		took := time.Since(start)
		for i := range senders {
			s := &senders[i]
			if s.dials == 0 && took <= time.Duration(i)*time.Second || took < s.again {
				continue
			}
			if s.dials == 0 || s.again != 0 {
				ask(i)
				continue
			}
			n, err := unix.Write(s.fd, s.msg)
			if err == nil {
				s.msg = s.msg[n:]
			}
			_, err2 := unix.Read(s.fd, buf)
			if err == unix.ETIMEDOUT || err2 == unix.ETIMEDOUT {
				t.Fatalf("after %v client %d's kernel gave up on its connection", took, i)
			}
			if err == unix.EPIPE || err == unix.ECONNRESET || err2 == unix.ECONNRESET {
				_ = unix.Close(s.fd)
				// The first is back a second after the last.
				if s.again = took; i == 0 {
					s.again += time.Duration(len(senders)) * time.Second
				}
			}
		}
		if held != core.NoBuf && took > turn {
			b.pool.Free(held)
			held = core.NoBuf
		}
		if took > turn+2*time.Second {
			t.Fatalf("after %v the node has %d writes", took, len(b.m.recvs))
		}
		r.s.Advance(max(r.s.Time(), base+core.Tick(took/time.Microsecond)))
		r.step(1)
		time.Sleep(time.Millisecond)
	}
	for i := range senders {
		_ = unix.Close(senders[i].fd)
		if got := b.m.recvs[i].Peer; got != clientID(uint32(i)) || senders[i].dials < 2 {
			t.Fatalf("write %d is client %v's; client %d dialed %d times", i, got, i, senders[i].dials)
		}
	}
}
