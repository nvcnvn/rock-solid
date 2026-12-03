package tcp

import "testing"

// A held link whose peer hangs up closes at once, rather than wake the loop every pass until its
// hold ends. Linux reports a unix socket's hang-up to a poll that asks for nothing; macOS does not.
func TestAHeldLinkWhosePeerHangsUpCloses(t *testing.T) {
	r := newRig(t, 2, 1<<20)
	a, b := r.nodes[0], r.nodes[1]
	r.reach(a, b)
	held := fill(b.pool)
	a.send(b.id, "m", make([]byte, 100), true)
	a.fire()
	r.step(20)
	if b.links() != 1 || b.d.heldBytes() == 0 {
		t.Fatalf("b holds %d links and %d bytes", b.links(), b.d.heldBytes())
	}
	a.l.Close(a.d.peers[0].conn)
	r.step(5)
	if b.links() != 0 || len(b.m.lost) != 1 || b.d.heldBytes() != 0 {
		t.Fatalf("after a hung up b holds %d links and %d bytes, lost %v", b.links(), b.d.heldBytes(), b.m.lost)
	}
	release(b.pool, held)
}
