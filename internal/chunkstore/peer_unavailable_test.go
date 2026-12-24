package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A primary's disk fails as it logs the primary's own missing list, so its store refuses the list from then on: the primary
// tries again each second, not at once and for ever in one pass of a loop that serves other disks' peers too, and the PG is
// active once the disk is marked down.
func TestAPrimaryWhoseDiskFailsAsItLogsItsListGoesOn(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	c.until(c.write(pg0, chunkIn(pg0, 1, 0), 0, []byte{1}))
	c.settle()
	c.publish(c.next(func(t *Table) { setInterval(t, pg0, 2) }), false)
	c.s.Node(0).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	r := c.reps[0]
	for i := 0; r.st.Err() == nil; i++ {
		if i == 10_000 || !c.step() {
			t.Fatal("the primary never logs its list")
		}
	}
	asks := r.peerID
	c.runFor(10 * RetryAfter)
	if n := r.peerID - asks; r.st.Err() == nil || n == 0 || n > 11 {
		t.Fatalf("store failed: %v, asked %d times in 10 s to log one list", r.st.Err(), n)
	}
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		t.Pools[0].PGs[0].Members[0].Mark = MarkDown
	}), true)
}
