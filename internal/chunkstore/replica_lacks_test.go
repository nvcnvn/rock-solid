package chunkstore

import (
	"slices"
	"testing"
)

// A member that missed writes to two chunks while down is counted lacking two chunk copies by its
// primary, not one: the count is how far the copy is behind, which the short bitmask already says
// only as lacking some.
func TestThePrimaryCountsEachChunkAMemberMissed(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	a, b, d := chunkIn(pg0, 4, 0), chunkIn(pg0, 4, 1), chunkIn(pg0, 4, 2)
	c.writeWhole(pg0, b, 0, 1, 7)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.writeWhole(pg0, a, 0, 2, 5)
	c.writeWhole(pg0, d, 0, 2, 6)
	c.reps[0].plant.noRecovery = true
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkUp) }), true)
	c.settle()
	if got := c.reps[0].Lacks(pg0, 3, nil); !slices.Equal(got, []uint32{0, 0, 2}) {
		t.Fatalf("disk 3 missed writes to two chunks; the primary counts each member lacking %v", got)
	}
}
