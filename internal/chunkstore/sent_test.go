package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// sent is a message as its receiver takes it: its frame and the data beside it.
type sent struct{ frame, data []byte }

func (m sent) kind() Kind {
	if len(m.frame) < headSize {
		return 0
	}
	return Kind(m.frame[1])
}

// sentBy is the message a sends from node d's loop, none for another action.
func (c *rcluster) sentBy(d int, a *core.Action) sent {
	if a.Kind != core.ActNetSend {
		return sent{}
	}
	pool := c.s.Node(uint32(d)).Pool()
	b, n := Frame(pool, &a.Msg)
	m := sent{frame: slices.Clone(b)}
	if n > 0 {
		m.data = slices.Clone(pool.Bytes(a.Msg.Buf)[:n])
	}
	return m
}

// arrives has r take m from peer as one event of the pass under way.
func arrives(t *testing.T, ctx *core.Context, r *Replica, peer core.NodeID, m sent, out *ReplicaOutput) {
	t.Helper()
	ev := core.Event{Kind: core.EvNetRecv, Peer: peer}
	data := core.NoBuf
	if len(m.data) > 0 {
		var err error
		if data, err = ctx.Pool.AllocZeroed(len(m.data)); err != nil {
			t.Fatal(err)
		}
		copy(ctx.Pool.Bytes(data), m.data)
	}
	if err := Attach(ctx.Pool, &ev.Msg, m.frame, data); err != nil {
		t.Fatal(err)
	}
	r.OnEvent(ctx, &ev, out)
}
