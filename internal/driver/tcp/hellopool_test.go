package tcp

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A loop whose pool is full for a moment as it dials: the message waits, as one on a link that is up does,
// and goes out once the pool has room. No link is lost.
func TestADialWithThePoolFullForAMomentKeepsItsMessage(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	held := fill(a.pool)
	a.send(b.id, "one", nil, false)
	a.fire()
	r.step(3)
	release(a.pool, held)
	r.arrive(a, b, []string{"one"}, 4*holdRetry)
}

// A pool full of writes that wait for the peer's recovery, but for its reserve, and no link to the peer: the
// recovery's image goes out on a new dial, as it does on a link that is up.
func TestARecoverysImageGoesOutOnADialWithThePoolFull(t *testing.T) {
	const reserve = 1 << 20
	r := newRig(t, 2, 2<<20+reserve)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	held := fill(a.pool)
	defer func() { release(a.pool, held) }()
	a.sendReserved(b.id, "image", bytes.Repeat([]byte{7}, core.BlockSize))
	a.m.sends[len(a.m.sends)-1].Reply = true
	a.fire()
	r.arrive(a, b, []string{"image"}, 4*holdRetry)
}

// A loop whose pool stays full is dialed: it says its hello, so the peer's message reaches it, and its own
// answer waits for room.
func TestALoopWithItsPoolFullAnswersADial(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	held := fill(b.pool)
	a.send(b.id, "one", nil, false)
	a.fire()
	r.arrive(a, b, []string{"one"}, 4*holdRetry)
	b.send(a.id, "back", nil, false)
	b.fire()
	r.retry()
	release(b.pool, held)
	r.retry()
	if got := a.names(); !slices.Equal(got, []string{"back"}) || len(a.m.lost)+len(b.m.lost) != 0 {
		t.Fatalf("a got %q; a lost %v, b lost %v", got, a.m.lost, b.m.lost)
	}
}

// A peer whose kernel takes the connection and whose loop stands still far longer than a hold lasts gets the
// message once it goes on, as on a link that is up: with no frame that waits for room, nothing ends the dial.
func TestADialNotAnsweredKeepsItsMessageForAStalledPeer(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	a.send(b.id, "one", nil, true)
	a.fire()
	for start := r.s.Time(); r.s.Time()-start < 10*core.PeerTimeout; {
		r.s.Advance(r.s.Time() + 10*holdRetry)
		a.l.Pass()
	}
	r.arrive(a, b, []string{"one"}, 4*holdRetry)
}
