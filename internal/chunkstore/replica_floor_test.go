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

// A client read whose floor is above the store's session table is never served below it, as a write
// is never ordered below its: it waits for a fetched table, one past maxSessionWaits is refused, and
// those that waited are refused when the table read since is still older; once the store holds the
// floor's version it is served.
func TestAReadAboveTheStoresSessionTableIsNeverServedBelowItsFloor(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	read := func() core.RequestID {
		c.nextID++
		rd := Read{ID: c.nextID, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Floor: 9}
		c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
			a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.primary(pg0))}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
			return append(acts, a)
		})
		return rd.ID
	}
	var rs []core.RequestID
	for range maxSessionWaits + 1 {
		rs = append(rs, read())
	}
	c.settle()
	for i, r := range rs {
		if rp, ok := c.cl.replies[r]; ok != (i == maxSessionWaits) || ok && rp.Status != StatusRefused {
			t.Fatalf("read %d with floor 9 at a store holding version 0: answered %v %+v", i, ok, rp)
		}
	}
	c.setSessions(SessionTable{Version: 8, Acked: 8, Next: 2, Live: []uint64{1}}, 0)
	c.settle()
	for i, r := range rs {
		if rp := c.reply(r); rp.Status != StatusRefused {
			t.Fatalf("read %d with floor 9 once the fetched table is version 8: %+v", i, rp)
		}
	}
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 2, Live: []uint64{1}}, 0, 1, 2)
	r := read()
	c.settle()
	if rp := c.reply(r); rp.Status == StatusRefused {
		t.Fatalf("a read with floor 9 at a store holding version 9: %+v", rp)
	}
}

// A read at its floor, through a primary that holds the fence, never misses a write of the fenced
// holder that is then acknowledged: here every member stored the write before the fence, their
// answers reach the primary only after it served the next holder's read, and the read returned
// the version before it (review readfloor, blocker B1; the sessions model's LockRead).
func TestNoFencedHoldersWriteCommitsAfterAReadAtItsFloorMissedIt(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	p := c.primary(pg0)
	for m := range c.reps {
		if m != p {
			c.s.Queue(uint32(m), uint32(p), 2_000_000)
		}
	}
	w := c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	if _, ok := c.cl.replies[w]; ok {
		t.Fatal("the write was answered while its members' answers are held")
	}
	for m := range c.reps {
		if c.newest(m, ch) != c.newest(p, ch) {
			t.Fatalf("disk %d holds %#x of the write ordered as %#x", m+1, c.newest(m, ch), c.newest(p, ch))
		}
	}
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 3, Live: []uint64{2}}, 0, 1, 2)
	c.nextID++
	rd := Read{ID: c.nextID, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Floor: 9}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(p)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
		return append(acts, a)
	})
	c.until(rd.ID)
	read := c.reply(rd.ID)
	if read.Status != StatusOK {
		t.Fatalf("the next holder's read at floor 9, its primary holding version 9: %+v", read)
	}
	for m := range c.reps {
		c.s.Queue(uint32(m), uint32(p), 0)
	}
	c.settle()
	if rp, ok := c.cl.replies[w]; ok && rp.Status == StatusOK && rp.Version > read.Version {
		t.Fatalf("the fenced holder's write was acknowledged as %#x after the next holder's read at its floor returned %#x, byte %d", rp.Version, read.Version, c.cl.data[rd.ID][0])
	}
}
