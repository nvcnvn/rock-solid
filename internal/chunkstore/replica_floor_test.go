package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A client write whose floor is above the store's session table is never ordered below it: it waits
// for a fetched table, one past maxSessionWaits is refused, and those that waited are refused when
// the table read since is still older; once the store holds the floor's version it is ordered.
func TestAWriteAboveTheStoresSessionTableIsNeverOrderedBelowItsFloor(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	above := func(u *Update) { u.Floor = 9 }
	var ws []core.RequestID
	for range maxSessionWaits + 1 {
		ws = append(ws, c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, above))
	}
	c.settle()
	for i, w := range ws {
		if rp, ok := c.cl.replies[w]; ok != (i == maxSessionWaits) || ok && rp.Status != StatusRefused {
			t.Fatalf("write %d with floor 9 at a store holding version 0: answered %v %+v", i, ok, rp)
		}
	}
	if c.sessionAsks[0] == 0 {
		t.Fatal("the store asked for no session table")
	}
	c.setSessions(SessionTable{Version: 8, Acked: 8, Next: 2, Live: []uint64{1}}, 0)
	c.settle()
	for i, w := range ws {
		if rp := c.reply(w); rp.Status != StatusRefused {
			t.Fatalf("write %d with floor 9 once the fetched table is version 8: %+v", i, rp)
		}
	}
	if v := c.reps[0].st.Newest(testPool, ch); v != 0 {
		t.Fatalf("the store ordered version %#x below its write's floor", v)
	}
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 2, Live: []uint64{1}}, 0, 1, 2)
	w := c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, above)
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		t.Fatalf("a write with floor 9 at a store holding version 9: %+v", rp)
	}
}
