package tcp

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// stallRig is node b, whose writes have a share of its pool, and peers with a link to it each, on one clock.
type stallRig struct {
	*rig
	b     *node
	frame []byte
}

func newStallRig(t *testing.T, peers int) *stallRig {
	const size, data = 1 << 20, 64 << 10
	s := &stallRig{rig: newRig(t, peers+1, size), frame: make([]byte, frameLen(1, data))}
	s.b = s.nodes[0]
	s.b.d.cfg.Share = shareOf(size)
	s.b.m.keep = true
	for _, a := range s.nodes[1:] {
		s.reach(a, s.b)
	}
	putFrame(s.frame, kindMsg, []byte("W"), make([]byte, data))
	return s
}

// raw writes bytes from to to of a frame on peer i's link.
func (s *stallRig) raw(i, from, to int) {
	s.t.Helper()
	d := s.nodes[i].d
	c := slices.IndexFunc(d.conns, func(c conn) bool { return c.open && c.dialed })
	for from < to {
		n, err := unix.Write(d.conns[c].fd, s.frame[from:to])
		if n <= 0 {
			s.t.Fatal(n, err)
		}
		from += n
		s.step(5)
	}
}

// pass lets d go by, b asking for its waiting links all along.
func (s *stallRig) pass(d core.Tick) {
	for end := s.s.Time() + d; s.s.Time() < end; {
		s.s.Advance(s.s.Time() + 5*holdRetry)
		s.step(2)
	}
}

// up reports whether b still holds the link peer i first dialed.
func (s *stallRig) up(i int) bool {
	return slices.ContainsFunc(s.b.d.conns, func(c conn) bool {
		return c.open && !c.listen && c.peer >= 0 && s.b.d.peers[c.peer].id == s.nodes[i].id
	})
}

const second = core.Tick(1_000_000)

// A frame whose bytes come 5 s apart, on a link that loses many, keeps its link and is taken in.
func TestAFrameThatComesSlowlyIsTakenIn(t *testing.T) {
	s := newStallRig(t, 1)
	const parts = 6
	for i := range parts {
		s.raw(1, len(s.frame)*i/parts, len(s.frame)*(i+1)/parts)
		s.pass(5 * second)
	}
	if !s.up(1) || len(s.b.m.recvs) != 2 {
		t.Fatalf("link up %v, %d messages", s.up(1), len(s.b.m.recvs))
	}
}

// Two peers stop inside a frame 4 s apart: each link ends 8 s after its peer stopped, the later one too.
func TestEachStoppedPeersLinkEndsInItsTime(t *testing.T) {
	s := newStallRig(t, 2)
	s.raw(1, 0, len(s.frame)/2)
	s.pass(4 * second)
	s.raw(2, 0, len(s.frame)/2)
	s.pass(3 * second)
	if !s.up(1) || !s.up(2) {
		t.Fatalf("7 and 3 s after the peers stopped their links are up: %v, %v", s.up(1), s.up(2))
	}
	s.pass(3 * second)
	if s.up(1) || !s.up(2) {
		t.Fatalf("10 and 6 s after the peers stopped their links are up: %v, %v", s.up(1), s.up(2))
	}
	s.pass(4 * second)
	if s.up(2) || s.b.pool.Used() != 0 {
		t.Fatalf("the second link is up: %v, with %d bytes of the pool", s.up(2), s.b.pool.Used())
	}
}

// A frame waits 7 s for room, and the rest of it comes 3 s after it got some: the time it waited is not the peer's.
func TestTheWaitForRoomIsNotAPeersSilence(t *testing.T) {
	s := newStallRig(t, 2)
	b := s.b
	s.raw(2, 0, len(s.frame)/2) // has the driver look at 8 s
	full, err := b.pool.AllocShare(128<<10, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	s.raw(1, 0, 1000)
	s.pass(7 * second)
	b.pool.Free(full)
	s.pass(3 * second)
	s.raw(1, 1000, len(s.frame))
	if !s.up(1) || len(b.m.recvs) != 3 {
		t.Fatalf("link up %v, %d messages", s.up(1), len(b.m.recvs))
	}
}

// A link inside a frame waits for room to send: it is not read, so its peer's silence is no stall, and it ends for no_buffer.
func TestALinkThatWaitsToSendIsNotStalled(t *testing.T) {
	s := newStallRig(t, 1)
	b := s.b
	s.raw(1, 0, len(s.frame)/2)
	s.pass(5 * second)
	fill(b.pool)
	b.send(s.nodes[1].id, "m", nil, true)
	b.fire()
	s.step(5)
	s.pass(5 * second)
	if !s.up(1) {
		t.Fatal("the link ended 5 s after it began to wait for room to send")
	}
	s.pass(4 * second)
	if n, _, _ := b.d.Starved(); s.up(1) || n != 1 {
		t.Fatalf("the link is up: %v, %d ended for no_buffer", s.up(1), n)
	}
}

// A link waits 5 s for room to send, then reads the start of a frame that has none and waits again: it moved, so it has its 8 s anew.
func TestBytesReadStartAHoldAnew(t *testing.T) {
	s := newStallRig(t, 1)
	b := s.b
	held := fill(b.pool)
	b.send(s.nodes[1].id, "m", nil, true)
	b.fire()
	s.step(5)
	s.raw(1, 0, 1000)
	s.pass(5 * second)
	if _, err := b.pool.AllocShare(core.BlockSize, 1); err == nil {
		t.Fatal("room beside a full pool")
	}
	release(b.pool, held)
	full, err := b.pool.AllocShare(128<<10, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	s.pass(6 * second)
	if !s.up(1) {
		t.Fatal("the link ended 6 s after it last read")
	}
	s.pass(3 * second)
	if s.up(1) {
		t.Fatal("the link is up 9 s after it last read")
	}
	b.pool.Free(full)
}
