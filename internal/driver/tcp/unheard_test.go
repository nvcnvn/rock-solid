package tcp

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// dialFull is a rig whose first loop dialed the second and has more frames to send than a connection
// queues (the loop's maxIOV), so that the last ones, of those named, wait in the driver.
func dialFull(t *testing.T) (r *rig, a, b *node, names []string) {
	const reserve = 1 << 20
	r = newRig(t, 2, 2<<20+reserve)
	a, b = r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	block := bytes.Repeat([]byte{7}, core.BlockSize)
	for i := range 40 {
		names = append(names, fmt.Sprint("image", i))
		a.sendReserved(b.id, names[i], block)
		a.m.sends[len(a.m.sends)-1].Reply = true
	}
	a.fire()
	return r, a, b, names
}

// arrive retries for up to limit until b got the messages named, in order, with no link lost.
func (r *rig) arrive(a, b *node, names []string, limit core.Tick) {
	r.t.Helper()
	r.step(20)
	start := r.s.Time()
	for len(b.m.recvs) < len(names) && len(a.m.lost)+len(b.m.lost) == 0 && r.s.Time()-start <= limit {
		r.retry()
	}
	if !slices.Equal(b.names(), names) || len(a.m.lost)+len(b.m.lost) != 0 {
		r.t.Fatalf("after %d ms b got %q, want %q; a lost %v, b lost %v; a's link: %+v", (r.s.Time()-start)/1000, b.names(), names, a.m.lost, b.m.lost, link(a.d, b.id.Node))
	}
}

// A dial whose peer answers at once, but whose sender has more frames than its connection queues: the
// messages go out in order once the peer's hello is read.
func TestADialWithAFullQueueStillHearsItsPeersHello(t *testing.T) {
	r, a, b, names := dialFull(t)
	r.arrive(a, b, names, 4*holdRetry)
}

// A peer stalled for nearly as long as a hold lasts says its hello, and only then do the frames that waited
// for it have to find room: they do not lose the link for the time the hello took.
func TestADialHeardLateHasAWholeHoldForItsFrames(t *testing.T) {
	r, a, b, names := dialFull(t)
	a.l.Pass()
	a.l.Pass()
	for start := r.s.Time(); r.s.Time()-start < holdLimit-holdRetry; {
		r.s.Advance(r.s.Time() + holdRetry)
		a.l.Pass()
	}
	r.step(3)
	r.s.Advance(r.s.Time() + holdRetry)
	r.arrive(a, b, names, 4*holdRetry)
}

// A peer that takes the connection and never says its hello ends the dial with one PeerLost once its frames
// were held for as long as a hold lasts.
func TestADialNeverHeardWithFramesHeldEnds(t *testing.T) {
	r, a, _, _ := dialFull(t)
	for start := r.s.Time(); r.s.Time()-start < holdLimit+2*holdRetry; {
		r.s.Advance(r.s.Time() + holdRetry)
		a.l.Pass()
	}
	a.l.Pass()
	if len(a.m.lost) != 1 || a.links() != 0 || a.pool.Live() != 0 || a.d.heldBytes() != 0 {
		t.Fatalf("a lost %v and keeps %d links, %d buffers and %d held bytes", a.m.lost, a.links(), a.pool.Live(), a.d.heldBytes())
	}
}

// What a peer sends right behind its hello waits, as on any held link, until the dial's own frames are
// queued: a dial whose frames wait reads the hello and takes no more of the pool.
func TestADialWithFramesHeldTakesItsPeersHelloAlone(t *testing.T) {
	r, a, b, names := dialFull(t)
	waited := -1
	a.m.hook = func(_ *core.Context, ev *core.Event, out []core.Action) ([]core.Action, bool) {
		if ev.Kind == core.EvNetRecv && waited < 0 {
			waited = a.d.conns[len(a.d.conns)-1].waiting()
		}
		return out, false
	}
	for range 10 {
		b.l.Pass()
		if len(b.d.peers) > 0 && b.d.peers[0].up {
			break
		}
		if a.links() == 0 {
			a.l.Pass()
		}
	}
	b.send(a.id, "back", nil, true)
	b.send(a.id, "block", bytes.Repeat([]byte{3}, core.BlockSize), true)
	b.fire()
	b.l.Pass()
	r.arrive(a, b, names, 4*holdRetry)
	if got := a.names(); waited != 0 || !slices.Equal(got, []string{"back", "block"}) {
		t.Fatalf("a took %q, the first with %d bytes of its own waiting", got, waited)
	}
}

// A sender whose pool is full but for three blocks dials: one goes to the hello, two to the first message,
// and the second message waits for room, which only the first message's buffer has. Nothing else in the
// pool is freed, as when all of it is writes that wait for this peer's answers.
func TestADialFromAFullPoolStillHearsItsPeersHello(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	data := bytes.Repeat([]byte{1}, core.BlockSize)
	a.send(b.id, "one", data, false)
	a.send(b.id, "two", data, false)
	held := fill(a.pool)
	defer func() { release(a.pool, held) }()
	release(a.pool, held[len(held)-3:])
	held = held[:len(held)-3]
	a.fire()
	a.l.Pass()
	// Another user of the pool takes the block the hello leaves.
	if x, err := a.pool.Alloc(core.BlockSize); err == nil {
		held = append(held, x)
	}
	r.arrive(a, b, []string{"one", "two"}, 4*holdRetry)
}
