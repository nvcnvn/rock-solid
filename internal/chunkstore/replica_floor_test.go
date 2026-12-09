package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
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
	if err := readAroundAHeldWrite(t, false); err != nil {
		t.Fatal(err)
	}
}

// Planted, a primary that serves a read while a version of its chunk ordered below the read's floor
// waits to commit (the sessions model's neg-read-settle-skipped) lets the next holder's read miss the
// fenced holder's write that is then acknowledged.
func TestPlantedReadUnsettledBreaksTheLockRead(t *testing.T) {
	t.Parallel()
	if err := readAroundAHeldWrite(t, true); err == nil {
		t.Fatal("the planted primary served the read at the floor while a write ordered below it waited")
	}
}

func readAroundAHeldWrite(t *testing.T, readUnsettled bool) error {
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	p := c.primary(pg0)
	c.reps[p].plant.readUnsettled = readUnsettled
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
	read, b := c.floorRead(ch, 9, p)
	if read.Status != StatusOK {
		t.Fatalf("the next holder's read at floor 9, its primary holding version 9: %+v", read)
	}
	for m := range c.reps {
		c.s.Queue(uint32(m), uint32(p), 0)
	}
	c.settle()
	if rp, ok := c.cl.replies[w]; ok && rp.Status == StatusOK && rp.Version > read.Version {
		return fmt.Errorf("the fenced holder's write was acknowledged as %#x after the next holder's read at its floor returned %#x, byte %d", rp.Version, read.Version, b)
	}
	return nil
}

// The fenced holder's write 1.2 is ordered, and stored by disks 1 and 2, before the fence; disk 3's
// disk fails it, so the primary fails the version and its interval ends. A read of the next holder
// at its floor answered then would return 1.1; interval 2 marks disk 3 down and peering keeps 1.2,
// which every member it reached holds, so the next holder, which wrote nothing, would then read the
// fenced holder's bytes: its data changed under its lock (check readfloor, blocker B2; the sessions
// model's neg-read-after-fail). The primary refuses the read while its interval ends.
func TestNoFencedHoldersFailedWriteAppearsAfterAReadAtItsFloorMissedIt(t *testing.T) {
	t.Parallel()
	if err := readAroundAFailedWrite(t, false); err != nil {
		t.Fatal(err)
	}
}

// Planted, a primary that serves a read naming a floor while its interval ends over a failed
// version (the sessions model's neg-read-after-fail) lets the next holder's data change under it.
func TestPlantedReadAfterFailBreaksTheLockRead(t *testing.T) {
	t.Parallel()
	if err := readAroundAFailedWrite(t, true); err == nil {
		t.Fatal("the planted primary served the read at the floor while its interval ended")
	}
}

func readAroundAFailedWrite(t *testing.T, readAfterFail bool) error {
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	p := c.primary(pg0)
	c.reps[p].plant.readAfterFail = readAfterFail
	c.s.Queue(1, uint32(p), 2_000_000)
	c.s.Node(2).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	w := c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	if rp := c.reply(w); rp.Status != StatusRefused || c.newest(p, ch) != MakeVersion(1, 2) || c.newest(1, ch) != MakeVersion(1, 2) {
		t.Fatalf("the fenced holder's write answered %+v, the primary holding %#x and disk 2 %#x", rp, c.newest(p, ch), c.newest(1, ch))
	}
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 3, Live: []uint64{2}}, 0, 1, 2)
	read := func() (Response, byte) {
		c.nextID++
		rd := Read{ID: c.nextID, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Floor: 9}
		c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
			a := core.Action{Kind: core.ActNetSend, Peer: c.at(p)}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
			return append(acts, a)
		})
		c.until(rd.ID)
		rp := c.reply(rd.ID)
		if rp.Status != StatusOK {
			return rp, 0
		}
		return rp, c.cl.data[rd.ID][0]
	}
	first, b1 := read()
	c.s.Queue(1, uint32(p), 0)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.settle()
	second, b2 := read()
	if first.Status == StatusOK && second.Status == StatusOK && b1 != b2 {
		return fmt.Errorf("the next holder read %#x (byte %d) at its floor, then %#x (byte %d) with no write of its own", first.Version, b1, second.Version, b2)
	}
	return nil
}

// A read at its floor does not wait behind a write ordered at that floor, the lock holder's own:
// only a version ordered on an older session table may be a fenced holder's.
func TestAReadAtItsFloorDoesNotWaitForAWriteOrderedAtIt(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 2, Live: []uint64{1}}, 0, 1, 2)
	atFloor := func(u *Update) { u.Floor = 9 }
	c.until(c.update(c.pgFields(pg0), ch, 0, []byte{1}, 0, atFloor))
	c.settle()
	p := c.primary(pg0)
	for m := range c.reps {
		if m != p {
			c.s.Queue(uint32(m), uint32(p), 2_000_000)
		}
	}
	w := c.update(c.pgFields(pg0), ch, 0, []byte{2}, 0, atFloor)
	c.runFor(100_000)
	c.nextID++
	rd := Read{ID: c.nextID, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Floor: 9}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(p)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
		return append(acts, a)
	})
	c.runFor(100_000)
	_, written := c.cl.replies[w]
	if rp, ok := c.cl.replies[rd.ID]; written || !ok || rp.Status != StatusOK {
		t.Fatalf("a read at floor 9 beside a write ordered at 9 and held: write answered %v, read answered %v %+v", written, ok, rp)
	}
}

// As readAroundAFailedWrite, but the next holder reads while interval 2, which keeps the primary,
// peers: the primary is no longer asking, and keeps serving across the interval change, though
// peering has yet to decide 1.2 (readfloor check 2).
func TestNoFailedWriteAppearsAfterAReadAtItsFloorWhileTheNextIntervalPeers(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	p := c.primary(pg0)
	c.s.Queue(1, uint32(p), 2_000_000)
	c.s.Node(2).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	w := c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	if rp := c.reply(w); rp.Status != StatusRefused || c.newest(p, ch) != MakeVersion(1, 2) || c.newest(1, ch) != MakeVersion(1, 2) {
		t.Fatalf("the fenced holder's write answered %+v, the primary holding %#x and disk 2 %#x", rp, c.newest(p, ch), c.newest(1, ch))
	}
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 3, Live: []uint64{2}}, 0, 1, 2)
	read := func() (Response, byte) {
		c.nextID++
		rd := Read{ID: c.nextID, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Floor: 9}
		c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
			a := core.Action{Kind: core.ActNetSend, Peer: c.at(p)}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
			return append(acts, a)
		})
		c.until(rd.ID)
		rp := c.reply(rd.ID)
		if rp.Status != StatusOK {
			return rp, 0
		}
		return rp, c.cl.data[rd.ID][0]
	}
	c.s.Queue(1, uint32(p), 5_000_000)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), false)
	c.runFor(100_000)
	l := c.reps[p].leads[c.reps[p].lead(pg0)]
	t.Logf("primary %d in interval %d: active %v serving %v asking %v", p, l.interval, l.active, l.serving, l.asking)
	first, b1 := read()
	c.s.Queue(1, uint32(p), 0)
	c.untilActive()
	c.settle()
	second, b2 := read()
	t.Logf("first %+v byte %d, second %+v byte %d", first, b1, second, b2)
	if first.Status == StatusOK && second.Status == StatusOK && b1 != b2 {
		t.Fatalf("the next holder read %#x (byte %d) at its floor while interval 2 peered, then %#x (byte %d) with no write of its own", first.Version, b1, second.Version, b2)
	}
}

// floorRead reads the first block of chunk ch of pg0 through disk to's replica, naming session-table
// floor, and returns the answer and, when it is OK, the block's first byte.
func (c *rcluster) floorRead(ch core.ChunkID, floor uint64, to int) (Response, byte) {
	c.t.Helper()
	c.nextID++
	rd := Read{ID: c.nextID, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Floor: floor}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(to)}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
		return append(acts, a)
	})
	c.until(rd.ID)
	rp := c.reply(rd.ID)
	if rp.Status != StatusOK {
		return rp, 0
	}
	return rp, c.cl.data[rd.ID][0]
}

// Liveness of the floor-read refusal (readfloor check 2, item 2): a primary whose interval ended over
// a failed version refuses a floor read for as long as no next interval comes, keeps asking for one
// meanwhile, and answers the read once the next interval activates.
func TestAFloorReadRefusedWhileAskingIsAnsweredInTheNextInterval(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	p := c.primary(pg0)
	c.s.Node(2).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	w := c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	if rp := c.reply(w); rp.Status != StatusRefused {
		t.Fatalf("write answered %+v", rp)
	}
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 3, Live: []uint64{2}}, 0, 1, 2)
	read := func() Response {
		c.nextID++
		rd := Read{ID: c.nextID, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Floor: 9}
		c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
			a := core.Action{Kind: core.ActNetSend, Peer: c.at(p)}
			a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
			return append(acts, a)
		})
		c.until(rd.ID)
		return c.reply(rd.ID)
	}
	c.asks = nil
	for range 30 {
		if rp := read(); rp.Status != StatusRefused {
			t.Fatalf("a floor read while the primary asks: %+v", rp)
		}
		c.runFor(1_000_000)
	}
	asks := 0
	for _, a := range c.asks {
		if a.PG == pg0 && a.Interval == 1 {
			asks++
		}
	}
	if asks < 2 {
		t.Fatalf("the primary asked for interval 1's successor %d times in 30 s", asks)
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.settle()
	if rp := read(); rp.Status != StatusOK {
		t.Fatalf("a floor read in the next interval: %+v", rp)
	}
}
