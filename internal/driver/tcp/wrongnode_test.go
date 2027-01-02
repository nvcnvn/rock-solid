package tcp

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A dial of a node at an address another node has since taken delivers nothing there and ends in the send's PeerLost; once the
// address is the node's own again, a send reaches it.
func TestADialThatReachesAnotherNodeDeliversNothing(t *testing.T) {
	r := newRig(t, 3, 1<<20)
	a, moved, other := r.nodes[0], r.nodes[1], r.nodes[2]
	at := other.path
	a.d.cfg.Dial = func(core.NodeID) (int, error) { return dialUnix(at) }
	a.send(moved.id, "for the moved node", []byte{1}, true)
	a.fire()
	r.step(10)
	if len(other.m.recvs) != 0 || len(a.m.lost) != 1 || a.m.lost[0] != moved.id || a.pool.Live() != 0 {
		t.Fatalf("the other node received %+v; lost %v, live buffers %d", other.m.recvs, a.m.lost, a.pool.Live())
	}
	at = moved.path
	r.s.Advance(r.s.Time() + maxBackoff)
	a.send(moved.id, "again", nil, true)
	a.fire()
	r.step(10)
	if len(moved.m.recvs) != 1 || string(moved.m.recvs[0].Msg.Inline()) != "again" {
		t.Fatalf("the moved node received %+v", moved.m.recvs)
	}
}
