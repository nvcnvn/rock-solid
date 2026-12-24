package chunkstore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Regression (#337): a member's disk is formatted again under a new log ID while its PG peers, before it answers. No
// disk answers under the old ID any more, and no replica asks for a table: the heartbeat naming the new log is all that
// tells the control plane. It gives the PG an interval without the old disk, which activates.
func TestAMemberFormattedWhileItsPGPeersIsReplaced(t *testing.T) {
	t.Parallel()
	for _, real := range []bool{false, true} {
		t.Run(fmt.Sprintf("real control plane %v", real), func(t *testing.T) {
			sr := newSoleRunOn(t, 3, 2, 4, real)
			c, a := sr.c, sr.a
			r := &primaryRun{c: c, a: a, tainted: map[uint32]bool{}, errs: map[string]error{}, ops: map[core.RequestID]faultOp{}, kept: map[uint32][]keptChunk{}}
			c.onFormat = r.formatted
			r.settled()
			e := c.table.Entry(pg0)
			was, m := e.Interval, e.Members[2].Disk
			a.asks = append(a.asks, PGInterval{pg0, was})
			for r.publish(); c.table.Entry(pg0).Interval == was; r.tend() {
				c.step()
			}
			n := c.node(m)
			c.logs[n], c.reformat[n] = 0xf0f0, true
			c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
			c.s.Restart(uint32(n))
			if c.active() {
				t.Fatal("the PG activated before its member was formatted: the shape needs it peering")
			}
			r.settled()
			if e := c.table.Entry(pg0); slices.ContainsFunc(e.Members, func(x Member) bool { return x.Disk == m && x.Mark == MarkUp }) || !c.active() {
				t.Fatalf("disk %d was formatted again, and the PG is active %v with members %v", m, c.active(), e.Members)
			}
		})
	}
}
