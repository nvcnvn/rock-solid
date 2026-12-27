package chunkstore

import (
	"bytes"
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

// Planted, a primary that orders a write, or serves a read, whose floor is above its store's session table (the sessions
// model's neg-floor-skipped and neg-read-floor-skipped) does so before the store holds the fence that the floor names, so beside
// the fenced holder's writes. Few seeds of the client runs show it.
func TestPlantedBelowFloorOrdersAWriteAndServesARead(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		c := newRCluster(t, rtable(4, 2))
		ch := chunkIn(pg0, 4, 0)
		c.until(c.write(pg0, ch, 0, []byte{1}))
		p := c.reps[c.primary(pg0)]
		p.plant.belowFloor, p.plant.readBelowFloor = plant, plant
		w := c.update(c.pgFields(pg0), ch, 0, []byte{2}, 0, func(u *Update) { u.Floor = 9 })
		r := c.readAtFloor(ch, 9)
		c.settle()
		wrote, written := c.cl.replies[w]
		read, served := c.cl.replies[r]
		if ordered := written && wrote.Status == StatusOK; ordered != plant {
			t.Errorf("planted %v: a write with floor 9 at a store holding version 0 is ordered: %v", plant, ordered)
		}
		if ok := served && read.Status == StatusOK; ok != plant {
			t.Errorf("planted %v: a read with floor 9 at a store holding version 0 is served: %v", plant, ok)
		}
	}
}

// readAtFloor has the client read a block of ch at floor.
func (c *rcluster) readAtFloor(ch core.ChunkID, floor uint64) core.RequestID {
	c.nextID++
	rd := Read{ID: c.nextID, PG: c.pgFields(pg0), Chunk: ch, Len: core.BlockSize, Floor: floor}
	c.s.Node(c.client.Node).Call(c.client, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: c.at(c.primary(pg0))}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], AppendRead(nil, &rd)))
		return append(acts, a)
	})
	return rd.ID
}

// A lock holder's session is fenced while disks are marked down, which acknowledges the fence with
// their stores not holding it, and the lock moves to session 2. Both holders' writes then reach a
// primary without the fence, the fenced one's under the placement table it held when its lease ended:
// every disk returned, up in a later interval; or every disk heard of none of it, a rack cut off from
// the control plane that still reaches both clients, the next holder's node on the same old table; or
// two returned and one of them leads after disk 1, which held the fence and ordered the next holder's
// first writes. Every write of the fenced holder that completes is ordered before every write of the next.
func TestAFenceAcknowledgedByDownMarksKeepsTheLockOrder(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"all return", "all cut off", "two return and one leads"} {
		t.Run(how, func(t *testing.T) {
			c := newRCluster(t, rtable(4, 2))
			r := &readRun{d: &dcluster{rcluster: c}, rng: core.NewRand(1), writes: map[core.RequestID]incWrite{}}
			c.sessions = SessionTable{Next: 3, Live: []uint64{1, 2}}
			for n := range c.reps {
				c.reps[n].Store().SetSessions(c.sessions)
			}
			writes := func(session uint64, dur core.Tick) {
				now := c.s.Time()
				c.addClient(&incWriter{r: r, rng: r.rng.Fork(), session: session, inc: session, start: now, stop: now + dur, at: map[core.RequestID]core.Tick{}, ops: map[core.RequestID]faultOp{}})
			}
			marks := func(m Mark, activate bool, disks ...uint32) {
				c.publish(c.next(func(t *Table) {
					for i := range uint32(4) {
						for _, d := range disks {
							mark(t, core.PGID{Pool: testPool, Index: i}, d, m)
						}
					}
				}), activate)
			}

			writes(1, 100_000)
			c.settle()
			r.fenceFirst()
			switch how {
			case "all return":
				marks(MarkDown, false, 1, 2, 3)
				marks(MarkUp, true, 1, 2, 3)
			case "two return and one leads":
				marks(MarkDown, false, 2, 3)
				c.setSessions(c.sessions, 0)
				marks(MarkUp, true, 2, 3)
			}
			writes(2, 500_000)
			c.runFor(100_000)
			if how == "two return and one leads" {
				marks(MarkDown, true, 1)
			}
			writes(1, 200_000)
			c.runFor(100_000)
			c.setSessions(c.sessions, 0, 1, 2)
			c.settle()

			var done [3]int
			for id, w := range r.writes {
				if rp, ok := c.cl.replies[id]; ok && rp.Status == StatusOK {
					done[w.inc]++
				}
			}
			if done[1] == 0 || done[2] == 0 {
				t.Fatalf("%d writes of the fenced holder and %d of the next completed, want some of each", done[1], done[2])
			}
			if err := c.incarnations(r.writes, invLockOrder); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Session 7's write was still on its way when it was fenced at version 2, with this store counted
// through a down mark, and session 9 holds the file's lock now, whose floor is 2. Naming it, 9's
// write is ordered once the store holds version 2, which refuses 7's. A write that names 9's node's
// older version instead (#454) is acknowledged, and then 7's lands over it: the store cannot tell,
// so a daemon must know the floor of every lock its processes hold (frontend/fuse's hidesLocks).
func TestAWriteBelowItsLocksFloorIsOverwrittenByTheFencedHolders(t *testing.T) {
	t.Parallel()
	for floor, want := range map[uint64]byte{1: 7, 2: 9} {
		c := newRCluster(t, rtable(4, 2))
		ch := chunkIn(pg0, 4, 0)
		c.setSessions(SessionTable{Version: 1, Acked: 1, Next: 10, Live: []uint64{7, 8, 9}}, 0, 1, 2)
		write := func(session, floor uint64) core.RequestID {
			return c.update(c.pgFields(pg0), ch, 0, bytes.Repeat([]byte{byte(session)}, core.BlockSize), 0, func(u *Update) { u.Session, u.Floor = session, floor })
		}
		w9 := write(9, floor)
		c.settle()
		if _, ok := c.cl.replies[w9]; ok != (floor == 1) {
			t.Fatalf("floor %d: session 9's write at a store holding version 1: answered %v", floor, ok)
		} else if !ok {
			c.setSessions(SessionTable{Version: 2, Acked: 2, Next: 10, Live: []uint64{8, 9}}, 0, 1, 2)
			c.settle()
		}
		if rp := c.reply(w9); rp.Status != StatusOK {
			t.Fatalf("floor %d: session 9's write: %+v", floor, rp)
		}
		write(7, 0)
		c.settle()
		if got := c.diskBlock(0, ch, 0)[0]; got != want {
			t.Fatalf("floor %d: the chunk holds session %d's bytes, want %d's", floor, got, want)
		}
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
	read := func() core.RequestID { return c.readAtFloor(ch, 9) }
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

// heldWrites is where a fenced holder's write waits while the next holder reads around it: at its
// members, which stored it before the fence and whose answers are held, or on its way to them, held
// before they stored it and before they take the fence themselves, as in a rack whose disks were
// marked down, which acknowledges the fence for them, and whose primary alone fetched it.
var heldWrites = map[string]bool{"answers held": false, "sends held": true}

// A read at its floor, through a primary that holds the fence, never misses a write of the fenced
// holder that is then acknowledged: the write was ordered before the fence and commits only after
// the primary took the next holder's read, wherever it waits meanwhile (the sessions model's
// LockRead).
func TestNoFencedHoldersWriteCommitsAfterAReadAtItsFloorMissedIt(t *testing.T) {
	t.Parallel()
	for name, sends := range heldWrites {
		t.Run(name, func(t *testing.T) {
			if err := readAroundAHeldWrite(t, sends, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Planted, a primary that serves a read while a version of its chunk ordered below the read's floor
// waits to commit (the sessions model's neg-read-settle-skipped) lets the next holder's read miss the
// fenced holder's write that is then acknowledged, whose stale read 1 in 50 seeds of the old-table client run show.
func TestPlantedReadUnsettledBreaksTheLockRead(t *testing.T) {
	t.Parallel()
	for name, sends := range heldWrites {
		if err := readAroundAHeldWrite(t, sends, true); err == nil {
			t.Fatalf("%s: the planted primary served the read at the floor while a write ordered below it waited", name)
		}
	}
}

func readAroundAHeldWrite(t *testing.T, sends, readUnsettled bool) error {
	c := newRCluster(t, rtable(4, 2))
	ch := chunkIn(pg0, 4, 0)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	p := c.primary(pg0)
	c.reps[p].plant.readUnsettled = readUnsettled
	hold := func(d core.Tick) {
		for m := range c.reps {
			switch {
			case m != p && sends:
				c.s.Queue(uint32(p), uint32(m), d)
			case m != p:
				c.s.Queue(uint32(m), uint32(p), d)
			}
		}
	}
	hold(2_000_000)
	w := c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	if _, ok := c.cl.replies[w]; ok {
		t.Fatal("the write was answered while it is held")
	}
	for m := range c.reps {
		if stored := c.newest(m, ch) == c.newest(p, ch); m != p && stored == sends {
			t.Fatalf("disk %d holds %#x of the write ordered as %#x", m+1, c.newest(m, ch), c.newest(p, ch))
		}
	}
	fenced := []int{0, 1, 2}
	if sends {
		fenced = []int{p}
	}
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 3, Live: []uint64{2}}, fenced...)
	read, b := c.floorRead(ch, 9, p)
	for n := 0; n < 100 && read.Status == StatusRefused; n++ {
		if _, ok := c.cl.replies[w]; ok {
			hold(0) // the delay outlasts the read lease
		}
		c.runFor(ClientRetryAfter)
		read, b = c.floorRead(ch, 9, p)
	}
	if read.Status != StatusOK {
		t.Fatalf("the next holder's read at floor 9, its primary holding version 9: %+v", read)
	}
	hold(0)
	c.settle()
	if rp := c.reply(w); rp.Status == StatusOK && rp.Version > read.Version {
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
	for _, peering := range []bool{false, true} {
		if err := readAroundAFailedWrite(t, false, peering); err != nil {
			t.Fatalf("read while the next interval peers %v: %v", peering, err)
		}
	}
}

// Planted, a primary that serves a read naming a floor while its interval ends over a failed version, or while
// the next one peers (the sessions model's neg-read-after-fail), lets the next holder's data change under it.
func TestPlantedReadAfterFailBreaksTheLockRead(t *testing.T) {
	t.Parallel()
	for _, peering := range []bool{false, true} {
		if err := readAroundAFailedWrite(t, true, peering); err == nil {
			t.Fatalf("the planted primary served the read at the floor and nothing changed; read while the next interval peers: %v", peering)
		}
	}
}

// readAroundAFailedWrite has the next holder read at its floor, first while the interval ends over the fenced holder's failed
// write or, with peering, while its primary waits for an answer to peering in the next one, then once peering kept the write.
func readAroundAFailedWrite(t *testing.T, readAfterFail, peering bool) error {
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
	ended := c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) })
	if peering {
		c.publish(ended, false)
	}
	first, b1 := c.floorRead(ch, 9, p)
	if l := c.reps[p].leads[c.reps[p].lead(pg0)]; l.active && !l.asking {
		t.Fatal("the read was answered after the interval's end")
	}
	c.s.Queue(1, uint32(p), 0)
	if !peering {
		c.publish(ended, false)
	}
	c.untilActive()
	c.settle()
	second, b2 := c.floorRead(ch, 9, p)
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
	c.s.Queue(1, uint32(p), 5_000_000)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), false)
	c.runFor(100_000)
	l := c.reps[p].leads[c.reps[p].lead(pg0)]
	t.Logf("primary %d in interval %d: active %v serving %v asking %v", p, l.interval, l.active, l.serving, l.asking)
	first, b1 := c.floorRead(ch, 9, p)
	c.s.Queue(1, uint32(p), 0)
	c.untilActive()
	c.settle()
	second, b2 := c.floorRead(ch, 9, p)
	t.Logf("first %+v byte %d, second %+v byte %d", first, b1, second, b2)
	if first.Status == StatusOK && second.Status == StatusOK && b1 != b2 {
		t.Fatalf("the next holder read %#x (byte %d) at its floor while interval 2 peered, then %#x (byte %d) with no write of its own", first.Version, b1, second.Version, b2)
	}
}

// A primary refuses a read naming a floor from the moment a version fails, before it asks for the
// next interval, which waits here for another chunk's version still pending at disk 2, and serves a
// read naming no floor meanwhile.
func TestAFloorReadIsRefusedFromTheFailureNotFromTheAsk(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(4, 2))
	ch, other := chunkIn(pg0, 4, 0), chunkIn(pg0, 4, 1)
	c.until(c.write(pg0, ch, 0, []byte{1}))
	c.settle()
	p := c.primary(pg0)
	c.s.Queue(1, uint32(p), 2_000_000)
	c.write(pg0, other, 0, []byte{1})
	c.runFor(100_000)
	c.s.Node(2).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.OnKind(core.ActDiskWrite)})
	w := c.write(pg0, ch, 0, []byte{2})
	c.runFor(100_000)
	l := c.reps[p].leads[c.reps[p].lead(pg0)]
	if rp := c.reply(w); rp.Status != StatusRefused || !l.asking || l.asked {
		t.Fatalf("the write answered %+v; the primary asking %v, asked %v", rp, l.asking, l.asked)
	}
	c.setSessions(SessionTable{Version: 9, Acked: 9, Next: 3, Live: []uint64{2}}, 0, 1, 2)
	if rp, _ := c.floorRead(ch, 9, p); rp.Status != StatusRefused {
		t.Fatalf("a floor read after the failure, before the ask: %+v", rp)
	}
	if rp, _ := c.floorRead(ch, 0, p); rp.Status != StatusOK {
		t.Fatalf("a read naming no floor after the failure: %+v", rp)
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
	c.asks = nil
	for range 30 {
		if rp, _ := c.floorRead(ch, 9, p); rp.Status != StatusRefused {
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
	if rp, _ := c.floorRead(ch, 9, p); rp.Status != StatusOK {
		t.Fatalf("a floor read in the next interval: %+v", rp)
	}
}
