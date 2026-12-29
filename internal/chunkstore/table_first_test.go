package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A primary whose interval no table records yet answers nobody. It reports the interval again every RetryAfter, as its report or the table may be lost, and at once
// to a new leader. The table that records it has it answer what waited, and the same table once more changes nothing.
func TestAPrimaryReportsItsIntervalUntilATableRecordsIt(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	c.unrecorded = true
	c.publish(c.next(func(tbl *Table) { setInterval(tbl, pg0, 2) }), false)
	reported := func() bool {
		return slices.ContainsFunc(c.activations, func(a PGReport) bool { return a.PG == pg0 && a.Interval == 2 })
	}
	for i := 0; !reported(); i++ {
		if i > 1_000_000 || !c.step() {
			t.Fatal("interval 2 never reported")
		}
	}
	id := c.write(pg0, chunkIn(pg0, 1, 0), 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.activations = nil
	c.runFor(RetryAfter + 100_000)
	if !reported() {
		t.Error("the report, lost, is not sent again")
	}
	c.activations = nil
	c.call(c.primary(pg0), func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		r.SetAuthority(ctx, core.NodeID{Node: 9}, out)
	})
	if !reported() {
		t.Error("a new leader hears of the interval only with the next retry")
	}
	if _, ok := c.cl.replies[id]; ok || c.active() {
		t.Fatal("interval 2 serves before a table records it")
	}
	next := cloneTable(c.table)
	next.Epoch++
	next.Entry(pg0).Activated = 2
	c.publish(next, true)
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		t.Fatalf("the write that waited is answered %+v", rp)
	}
	c.activations = nil
	c.publish(next, false)
	c.runFor(3 * RetryAfter)
	if !c.active() || reported() {
		t.Errorf("after the same table again: active %v, reported again %v", c.active(), reported())
	}
}
