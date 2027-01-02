package tcp

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// dial is Dial with the loops passing meanwhile, as one of them answers its hello.
func (r *rig) dial(at netip.AddrPort, node uint32, self core.NodeID, pool core.BufPool) (*Conn, error) {
	var c *Conn
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err = Dial(at, node, self, pool, time.Now().Add(5*time.Second))
	}()
	for {
		select {
		case <-done:
			return c, err
		default:
			r.step(1)
			time.Sleep(100 * time.Microsecond)
		}
	}
}

// A blocking Conn names itself with a hello and trades messages, inline bytes and data, with a
// loop's driver both ways, a recovery's image among them.
func TestAConnTradesMessagesWithALoop(t *testing.T) {
	r := newRigOn(t, 1, 1<<20, true)
	a := r.nodes[0]
	x := core.NodeID{Node: 9}
	c, err := r.dial(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(a.port)), a.id.Node, x, a.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	data := bytes.Repeat([]byte{7}, core.BlockSize)
	var m core.Msg
	if err := m.SetInline([]byte("ask")); err != nil {
		t.Fatal(err)
	}
	if m.Buf, err = a.pool.Alloc(len(data)); err != nil {
		t.Fatal(err)
	}
	copy(a.pool.Bytes(m.Buf), data)
	if err := c.Send(&m); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && len(a.m.recvs) == 0; i++ {
		r.step(1)
		time.Sleep(time.Millisecond)
	}
	if len(a.m.recvs) != 1 || a.m.recvs[0].Peer != x || string(a.m.recvs[0].Msg.Inline()) != "ask" || !bytes.Equal(a.m.data[0], data) {
		t.Fatalf("the loop got %+v", a.m.recvs)
	}
	a.send(x, "answer", []byte{1, 2, 3}, true)
	a.fire()
	r.step(3)
	if err := c.Recv(time.Now().Add(5*time.Second), &m); err != nil {
		t.Fatal(err)
	}
	if string(m.Inline()) != "answer" || m.Buf == core.NoBuf || !bytes.Equal(a.pool.Bytes(m.Buf)[:3], []byte{1, 2, 3}) {
		t.Fatalf("the Conn got %q", m.Inline())
	}
	a.pool.Free(m.Buf)
	a.sendReserved(x, "image", data)
	a.m.sends[len(a.m.sends)-1].Reply = true
	a.fire()
	r.step(3)
	if err := c.Recv(time.Now().Add(5*time.Second), &m); err != nil {
		t.Fatal(err)
	}
	if string(m.Inline()) != "image" || m.Buf == core.NoBuf || !bytes.Equal(a.pool.Bytes(m.Buf)[:len(data)], data) {
		t.Fatalf("the Conn got %q", m.Inline())
	}
	a.pool.Free(m.Buf)
}

// A Conn is to the node asked for or to none, as when another has since taken the address.
func TestAConnIsOnlyToTheNodeItAsksFor(t *testing.T) {
	r := newRigOn(t, 1, 1<<20, true)
	a := r.nodes[0]
	at := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(a.port))
	if c, err := r.dial(at, a.id.Node+1, core.NodeID{Node: 9}, a.pool); err == nil {
		_ = c.Close()
		t.Fatalf("node %d answered for node %d", a.id.Node, a.id.Node+1)
	}
}

// A loop forgets a peer that dialed in once its connection closes, if the loop never dialed it:
// each run of the operator's command line connects under a fresh node ID. A peer the loop dialed
// is kept, and its connection still names it after it moves into the forgotten peer's place.
func TestAPeerThatDialedInIsForgottenOnceItCloses(t *testing.T) {
	r := newRigOn(t, 2, 1<<20, true)
	a, b := r.nodes[0], r.nodes[1]
	x := core.NodeID{Node: 9}
	c, err := r.dial(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(a.port)), a.id.Node, x, a.pool)
	if err != nil {
		t.Fatal(err)
	}
	var m core.Msg
	if err := m.SetInline([]byte("ask")); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(&m); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && len(a.m.recvs) == 0; i++ {
		r.step(1)
		time.Sleep(time.Millisecond)
	}
	a.send(b.id, "one", nil, true)
	a.fire()
	r.step(20)
	if len(a.d.peers) != 2 || a.d.peers[0].id != x {
		t.Fatalf("peers %+v", a.d.peers)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && len(a.m.lost) == 0; i++ {
		r.step(1)
		time.Sleep(time.Millisecond)
	}
	if len(a.d.peers) != 1 || len(a.d.index) != 1 || len(a.m.lost) != 1 || a.m.lost[0] != x {
		t.Fatalf("after %v closed: peers %+v, lost %v", x, a.d.peers, a.m.lost)
	}
	b.send(a.id, "back", nil, true)
	b.fire()
	r.step(20)
	if got := a.m.recvs[len(a.m.recvs)-1]; got.Peer != b.id || string(got.Msg.Inline()) != "back" {
		t.Fatalf("the loop got %q from %v", got.Msg.Inline(), got.Peer)
	}
	a.send(b.id, "two", nil, true)
	a.fire()
	r.step(20)
	if got := b.m.recvs[len(b.m.recvs)-1]; string(got.Msg.Inline()) != "two" || a.dials != 1 {
		t.Fatalf("the dialed peer got %q after %d dials", got.Msg.Inline(), a.dials)
	}
}

// A send that ends a dialed-in peer's connection, as one too large does, queues its PeerLost for
// the pass's end, and the peer is forgotten with it.
func TestAPeerThatDialedInIsForgottenWhenASendToItFails(t *testing.T) {
	r := newRigOn(t, 1, 32<<20, true)
	a := r.nodes[0]
	x := core.NodeID{Node: 9}
	c, err := r.dial(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(a.port)), a.id.Node, x, a.pool)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	var m core.Msg
	if err := m.SetInline([]byte("ask")); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(&m); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100 && len(a.m.recvs) == 0; i++ {
		r.step(1)
		time.Sleep(time.Millisecond)
	}
	if len(a.d.peers) != 1 {
		t.Fatalf("peers %+v", a.d.peers)
	}
	a.send(x, "big", make([]byte, MaxData+1), true)
	a.fire()
	r.step(3)
	if len(a.m.lost) != 1 || a.m.lost[0] != x || len(a.d.peers) != 0 || len(a.d.index) != 0 {
		t.Fatalf("after the failed send: lost %v, peers %+v", a.m.lost, a.d.peers)
	}
}

// A dialed-in peer whose link the loop closes for no_buffer, its answer held for holdLimit, is told to the
// machine as one PeerLost and not kept.
func TestAPeerThatDialedInIsForgottenOnceItsHoldEnds(t *testing.T) {
	r := newRigOn(t, 1, 1<<20, true)
	a := r.nodes[0]
	held := fill(a.pool)
	defer release(a.pool, held)
	x := core.NodeID{Node: 9}
	fd := rawPeer(t, a.port, x, 0)
	defer func() { _ = unix.Close(fd) }()
	for i := 0; i < 100 && len(a.d.peers) == 0; i++ {
		r.step(1)
		time.Sleep(time.Millisecond)
	}
	a.send(x, "answer", nil, true)
	a.fire()
	r.step(1)
	if a.links() != 1 || len(a.m.lost) != 0 {
		t.Fatalf("with its answer held: links %d, lost %v", a.links(), a.m.lost)
	}
	for range holdLimit/holdRetry + 2 {
		r.retry()
	}
	if a.links() != 0 || len(a.d.peers) != 0 || len(a.d.index) != 0 || !slices.Equal(a.m.lost, []core.NodeID{x}) {
		t.Fatalf("links %d, peers %+v, lost %v", a.links(), a.d.peers, a.m.lost)
	}
}

// A server that says anything before its hello gets no request: Dial refuses the connection.
func TestDialRefusesAServerWhoseFirstFrameIsNoHello(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		if c, err := l.Accept(); err == nil {
			_, _ = c.Write(encode(kindMsg, []byte("early"), nil))
			_, _ = c.Read(make([]byte, 1))
			_ = c.Close()
		}
	}()
	c, err := Dial(netip.MustParseAddrPort(l.Addr().String()), 1, core.NodeID{Node: 9}, sim.NewPool(1<<20, 1<<12), time.Now().Add(5*time.Second))
	if !errors.Is(err, ErrFrame) {
		t.Fatalf("dialed %v, %v, want ErrFrame", c, err)
	}
}
