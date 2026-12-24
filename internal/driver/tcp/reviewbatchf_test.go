package tcp

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A loop whose pool is full for a moment as it dials: the message waits, as one on a link that is up does, and goes
// out once the pool has room 10 ms later. No link is lost.
func TestReviewADialWhilePoolIsFullForAMomentKeepsItsMessage(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	held := fill(a.pool)
	a.send(b.id, "one", nil, false)
	a.fire()
	r.step(3)
	release(a.pool, held)
	for range 5 {
		r.s.Advance(r.s.Time() + holdRetry)
		r.step(20)
	}
	if got := b.names(); len(got) != 1 || len(a.m.lost) != 0 {
		t.Fatalf("50 ms after the pool had room b got %q; a lost %v", got, a.m.lost)
	}
}

// A peer whose kernel takes the connection and whose loop never says its hello: the dial ends within a hold's 8 s,
// with one PeerLost, whether or not its frames fill the queue.
func TestReviewADialNeverHeardEndsWithOneSmallMessage(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	a.send(b.id, "one", nil, true)
	a.fire()
	for start := r.s.Time(); r.s.Time()-start < 10*core.PeerTimeout; {
		r.s.Advance(r.s.Time() + 10*holdRetry)
		a.l.Pass()
	}
	if len(a.m.lost) != 1 || a.links() != 0 {
		t.Fatalf("after %d s a lost %v and keeps %d links", 10*core.PeerTimeout/1_000_000, a.m.lost, a.links())
	}
}

// A pool full of writes that wait for the peer's recovery, but for its reserve, and no link to the peer: the recovery's
// image, sent again after each PeerLost for 20 s, goes out on a new dial, as it does on a link that is up.
func TestReviewARecoverysImageGoesOutOnADialWithThePoolFull(t *testing.T) {
	const reserve = 1 << 20
	r := newRig(t, 2, 2<<20+reserve)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	image := bytes.Repeat([]byte{7}, core.BlockSize)
	held := fill(a.pool)
	defer func() { release(a.pool, held) }()
	tries := 0
	for start := r.s.Time(); len(b.m.recvs) == 0 && r.s.Time()-start < 20_000_000; {
		if len(a.m.lost) == tries {
			tries++
			a.sendReserved(b.id, "image", image)
			a.m.sends[len(a.m.sends)-1].Reply = true
			a.fire()
		}
		r.retry()
	}
	if len(b.m.recvs) == 0 {
		t.Fatalf("the image was sent %d times in 20 s and never arrived; links %d", tries, a.links())
	}
}

// The same, but the peer sends a heartbeat every second, as a node back does: its dial is what lets the image out.
func TestReviewAPeersOwnDialLetsTheImageOutWithThePoolFull(t *testing.T) {
	const reserve = 1 << 20
	r := newRig(t, 2, 2<<20+reserve)
	a, b := r.nodes[0], r.nodes[1]
	a.pool.Reserve(reserve)
	image := bytes.Repeat([]byte{7}, core.BlockSize)
	held := fill(a.pool)
	defer func() { release(a.pool, held) }()
	lost, start := -1, r.s.Time()
	for i := 0; len(b.m.recvs) == 0 && r.s.Time()-start < 20_000_000; i++ {
		if i%100 == 50 {
			b.send(a.id, "beat", nil, true)
			b.fire()
		}
		if len(a.m.lost) != lost {
			lost = len(a.m.lost)
			a.sendReserved(b.id, "image", image)
			a.m.sends[len(a.m.sends)-1].Reply = true
			a.fire()
		}
		r.retry()
	}
	t.Logf("%d images after %d ms; a lost %d, b lost %d", len(b.m.recvs), (r.s.Time()-start)/1000, len(a.m.lost), len(b.m.lost))
	if len(b.m.recvs) == 0 {
		t.Fatal("the image never arrived")
	}
}
