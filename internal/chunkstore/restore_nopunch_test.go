package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// No purge at all. Nodes ran or stood still through a restore, and the PG went on in its interval, taking and acknowledging
// writes for long. Then one node of three fails for good, and min_live is 2: the PG must serve on, as with no restore.
func TestAPGWithNoPunchInDoubtServesAfterALaterNodeFailure(t *testing.T) {
	for _, o := range []struct {
		name  string
		stood []int
		fails int
	}{
		{"none stood still, the primary fails", nil, 0},
		{"all stood still, the primary fails", []int{0, 1, 2}, 0},
		{"all stood still, a member fails", []int{0, 1, 2}, 2},
		{"one member stood still, another fails", []int{1}, 2},
		{"one member stood still, the primary fails", []int{1}, 0},
	} {
		t.Run(o.name, func(t *testing.T) {
			t.Parallel()
			c := clusterOf(t, 3, 2)
			ch := chunkIn(pg0, 1, 0)
			c.handUp(func(t *Table) { setInterval(t, pg0, 2) })
			c.writeWhole(pg0, ch, 0, 1, 0x11)
			c.setSessions(SessionTable{Version: 5, Next: 2, Live: []uint64{1}, Purgers: 3}, 0, 1, 2)
			if len(o.stood) > 0 {
				c.setSessions(SessionTable{Version: 6, Next: 2, Live: []uint64{1}, Purgers: 4}, o.stood...)
			}
			c.runFor(1_000_000)
			for i := range 20 {
				c.writeWhole(pg0, ch, 0, 1, byte(0x30+i))
				c.runFor(30_000_000)
			}
			c.s.CrashFor(uint32(o.fails), core.Tick(1)<<40)
			c.handOver(func(t *Table) {
				_, e := t.entry(pg0)
				setInterval(t, pg0, e.Interval+1)
				mark(t, pg0, uint32(o.fails+1), MarkDown)
			})
			c.runFor(60_000_000)
			if !c.active() {
				_, e := c.table.entry(pg0)
				t.Errorf("the PG does not serve a minute after the failure; held for %v", c.reps[c.primary(pg0)].PeeringHeld(pg0, e.Interval))
			}
		})
	}
}
