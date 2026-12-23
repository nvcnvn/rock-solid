package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A member that crashes at any step while its missing list comes in parts holds, once it replayed, the whole list with its
// decision or none of it with the decision before, whichever writes of the crash landed; then it asks for the next
// interval, takes no part of the old list, and its PG ends active with every acknowledged write.
func TestReviewACrashAtEachStepOfAListInPartsLeavesItWholeOrAbsent(t *testing.T) {
	const chunks = 9
	whole, none, parts := 0, 0, 0
	for _, landed := range []bool{false, true} {
		for at := 0; ; at++ {
			c := newRCluster(t, rtable(1, 2))
			c.sizes = peerSizes{page: 4, part: 2, window: 3, pgs: 1}
			for _, r := range c.reps {
				r.pager.peerSizes = c.sizes
			}
			for i := range uint32(chunks) {
				c.until(c.write(pg0, chunkIn(pg0, 1, i), 0, []byte{1}))
			}
			c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkDown) }), true)
			for i := range uint32(chunks) {
				c.until(c.write(pg0, chunkIn(pg0, 1, i), 0, []byte{2}))
			}
			c.settle()
			c.reps[0].plant.noRecovery = true
			c.publish(c.next(func(t *Table) { mark(t, pg0, 2, MarkUp) }), false)
			for i := 0; len(c.reps[1].pager.parts) == 0; i++ {
				if i == 1_000_000 || !c.step() {
					t.Fatal("disk 2 never took a part")
				}
			}
			over := false
			for range at {
				if over = c.reps[0].leads[0].active; over || !c.step() {
					break
				}
			}
			if over {
				break
			}
			if p := c.reps[1].pager.parts; len(p) > 0 && len(p[0].missing) > 0 {
				parts++
			}
			c.s.Crash(1, func(int, int, core.LBA) bool { return landed })
			c.s.Restart(1)
			for i := 0; !c.reps[1].st.Serving(); i++ {
				if i == 1_000_000 || !c.step() {
					t.Fatal("disk 2 does not serve")
				}
			}
			listed := 0
			for i := range uint32(chunks) {
				if ch, _ := c.reps[1].st.ix.Chunk(testPool, chunkIn(pg0, 1, i)); ch.ListedIn == 3 {
					listed++
				}
			}
			switch d := c.reps[1].st.Decided(testPool, 0, 1); {
			case listed == 0 && d < 3:
				none++
			case listed == chunks && d == 3:
				whole++
			default:
				t.Fatalf("crash %d steps after the first part, landed %v: %d of %d chunks listed, decided %d", at, landed, listed, chunks, d)
			}
			if len(c.reps[1].pager.parts) != 0 {
				t.Fatalf("parts survived a restart: %+v", c.reps[1].pager.parts)
			}
			c.reps[0].plant.noRecovery = false
			c.runFor(1_500_000)
			_, e := c.table.entry(pg0)
			asked := false
			for _, a := range c.asks {
				asked = asked || a.PG == pg0 && a.Interval == e.Interval
			}
			if !asked {
				t.Fatalf("crash %d steps after the first part: disk 2 asked for no interval after %d", at, e.Interval)
			}
			c.publish(c.next(func(t *Table) { setInterval(t, pg0, 4) }), true)
			c.runFor(5_000_000)
			for i := range uint32(chunks) {
				if got := c.readNow(pg0, chunkIn(pg0, 1, i), 0, 1); got[0] != 2 {
					t.Fatalf("crash %d steps after the first part: chunk %d reads %v", at, i, got)
				}
			}
		}
	}
	t.Logf("crashed %d times: %d with some parts in memory, %d left the list whole, %d absent", whole+none, parts, whole, none)
	if whole == 0 || parts == 0 {
		t.Error("the crashes missed a case")
	}
}
