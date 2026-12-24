package tcp

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A connection still being dialed, whose peer never answered, holds nothing the peer sent, so an owner
// must count the peer as silent. With the pool full its hello finds no buffer, and it reads as unread.
func TestReviewADialNobodyAnswersIsNotUnread(t *testing.T) {
	r := newRigOn(t, 2, 1<<20, true)
	b, a := r.nodes[0], r.nodes[1]
	held := fill(b.pool)
	defer release(b.pool, held)
	unread, passes := core.Tick(0), core.Tick(0)
	// a's listener takes the connection in the kernel, but its loop is never passed: a stopped process.
	for start := r.s.Time(); r.s.Time()-start < 60_000_000; passes++ {
		if passes%10 == 0 {
			b.send(a.id, "ask", nil, true)
			b.fire()
		}
		r.s.Advance(r.s.Time() + holdRetry)
		for range 3 {
			b.l.Pass()
		}
		if b.d.Unread(a.id) {
			unread += holdRetry
		}
	}
	t.Logf("of 60 s with a stopped peer that never said hello, %.1f s read as unread", float64(unread)/1e6)
	if unread > 0 {
		t.Errorf("a peer that sent nothing reads as unread for %d of 60000000 µs", unread)
	}
}

// A peer that keeps more writes under way than the pool takes in, as programs writing to a busy disk do, has its
// connection drained every few seconds: an answer it sent at any moment is read well within a 10 s lease. Its silence is
// proven, so an owner must be able to count a lease of it in a few leases. Small frames always find room, as KeepFree leaves
// it on a device loop. With no write let in at all the connection closes every 8 s, and nothing is asserted.
func TestReviewSilenceOnADrainedConnectionCounts(t *testing.T) {
	for _, c := range []struct {
		name string
		free int // the pool frees 32 KiB every so many retries, 0 for never
	}{{"never", 0}, {"each 1 s", 100}, {"each 100 ms", 10}, {"each 20 ms", 2}} {
		r := newRig(t, 2, 1<<20)
		a, b := r.nodes[0], r.nodes[1]
		r.reach(a, b)
		var held []core.IOBuf
		take := func() {
			held = append(held, fill(b.pool)...)
			release(b.pool, held[len(held)-2:])
			held = held[:len(held)-2]
		}
		take()
		const total = 240_000_000
		read, late, asked := core.Tick(0), core.Tick(0), core.Tick(0)
		sent, closes, seen := 0, 0, 0
		for i := 1; i <= total/int(holdRetry); i++ {
			now := r.s.Time()
			if len(a.m.lost) > 0 {
				a.m.lost, sent, asked = nil, len(b.m.data), 0
				closes++
			}
			for sent < len(b.m.data)+4 {
				a.send(b.id, "write", make([]byte, 28<<10), true)
				sent++
			}
			if asked == 0 {
				a.send(b.id, "answer", nil, true)
				asked = now
			}
			a.fire()
			if c.free > 0 && i%c.free == 0 {
				release(b.pool, held[:8])
				held = held[8:]
			}
			r.s.Advance(now + holdRetry)
			r.step(4)
			take()
			for _, ev := range b.m.recvs[seen:] {
				if string(ev.Msg.Inline()) == "answer" {
					late, asked = max(late, r.s.Time()-asked), 0
				}
			}
			seen = len(b.m.recvs)
			if !b.d.Unread(a.id) {
				read += holdRetry
			}
		}
		t.Logf("room %s: %d writes read, %d closes in 240 s; an answer was read at most %.2f s after it was sent; %.2f s counted as silence", c.name, len(b.m.data), closes, float64(late)/1e6, float64(read)/1e6)
		if c.free > 0 && closes == 0 && late < 5_000_000 && read < 24_000_000 {
			t.Errorf("room %s: under a tenth of the time counts, though every answer was read within %.2f s", c.name, float64(late)/1e6)
		}
		release(b.pool, held)
	}
}

// A peer that restarted dials in while its old connection is held: the new one takes its place, and what it says is read.
func TestReviewANewConnectionTakesTheHeldOnesPlace(t *testing.T) {
	r := newRigOn(t, 2, 1<<20, true)
	b, a := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	held := fill(b.pool)
	release(b.pool, held[len(held)-2:])
	held = held[:len(held)-2]
	defer release(b.pool, held)
	a.send(b.id, "write", make([]byte, 28<<10), true)
	a.fire()
	r.step(20)
	r.retry()
	if !b.d.Unread(a.id) {
		t.Fatal("the connection is not held")
	}
	fd := rawPeer(t, b.port, a.id, 0)
	defer func() { _ = unix.Close(fd) }()
	if _, err := unix.Write(fd, encode(kindMsg, []byte("answer"), nil)); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		b.l.Pass()
	}
	if names := b.names(); b.d.Unread(a.id) || names[len(names)-1] != "answer" {
		t.Fatalf("with a new connection up, unread %v, read %q", b.d.Unread(a.id), names)
	}
}
