package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// A member whose index is rebuilt while it runs maps the writes it acknowledged once the cluster
// settles, as one restarted does: its replay gates them until the PG's next decision.
func TestARebuiltMemberMapsItsAcknowledgedWrites(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	m := (c.primary(pg0) + 1) % 3
	v := c.newest(m, ch)
	c.call(m, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.st.indexBroken(ctx, lsm.ErrCheck, &r.sout)
		r.st.pump(ctx, &r.sout)
		r.drain(ctx, out)
	})
	c.settle()
	for _, a := range c.asks {
		if a.PG == pg0 && a.Interval == c.table.Entry(pg0).Interval {
			c.publish(c.next(func(t *Table) { setInterval(t, pg0, a.Interval+1) }), true)
			break
		}
	}
	c.settle()
	st := c.reps[m].Store()
	if x, _ := st.Index().Chunk(testPool, ch); !st.Serving() || x.Whole != v {
		t.Fatalf("disk %d, serving %v, maps %+v of a chunk acknowledged at %#x and keeps %#x gated; asks %+v", m+1, st.Serving(), x, v, gatedWhole(st, PoolChunk{testPool, ch}), c.asks)
	}
}
