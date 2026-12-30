package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Disk 3's copy of a write is never answered, though its link holds, and the PG's next interval goes on without disk 3. The primary's
// pool has room for one such write at a time. The PG's next write is answered.
func TestACopyAMemberNeverAnswersDoesNotKeepItsRoom(t *testing.T) {
	t.Parallel()
	const sec, blocks = core.Tick(1_000_000), 64
	for name, unanswered := range map[string]func(c *rcluster){
		"it came while the member's replica had yet to start": func(c *rcluster) {
			started := c.s.Time() + 7*sec/2
			c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
				if d != 2 || ev.Kind != core.EvNetRecv || c.s.Time() >= started {
					return false
				}
				freeBuf(ctx, ev.Msg.Buf)
				return true
			}
		},
		"the member's disk hangs": func(c *rcluster) {
			c.s.Node(2).Disk(0).Hang(true)
		},
		"it is on its way for seconds": func(c *rcluster) { c.s.Queue(0, 2, 3*sec) },
	} {
		t.Run(name, func(t *testing.T) {
			set := sim.DefaultSettings()
			set.Use = MsgUse
			c := newRClusterOn(t, rtable(1, 2), sim.New(1, set))
			c.settle()
			pool := c.s.Node(0).Pool()
			pool.KeepFree(pool.Size()-2*blocks*core.BlockSize, 0)
			ch, data := chunkIn(pg0, 1, 0), bytes.Repeat([]byte{7}, blocks*core.BlockSize)
			c.writeWhole(pg0, chunkIn(pg0, 1, 1), 0, 1, 1)
			unanswered(c)
			c.update(c.pgFields(pg0), chunkIn(pg0, 1, 1), 0, nil, core.BlockSize, nil)
			w1 := c.write(pg0, ch, 0, data)
			c.runFor(sec)
			if rp, ok := c.cl.replies[w1]; ok {
				t.Fatalf("the write is answered %+v without disk 3", rp)
			}
			c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
			c.runFor(sec / 10)
			c.publish(c.next(func(*Table) {}), true)
			c.runFor(5 * sec)
			if n := len(c.reps[0].vers); n != 0 {
				t.Errorf("the primary still keeps %d writes and punches of the last interval", n)
			}
			w2 := c.write(pg0, ch, 0, data)
			c.runFor(2 * sec)
			if rp, ok := c.cl.replies[w2]; !ok || rp.Status != StatusOK {
				t.Errorf("the next write is answered %v %+v", ok, rp)
			}
			if err := c.s.DriverContract(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Disk 3 moves to another loop while a copy to its old one is unanswered. The old link's loss frees the copy.
func TestACopyToALoopADiskLeftIsFreedWithItsLink(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	c := newRCluster(t, rtable(1, 2))
	c.settle()
	c.s.Node(2).Disk(0).Hang(true)
	c.write(pg0, chunkIn(pg0, 1, 0), 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.runFor(sec / 10)
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.call(0, func(_ *core.Context, r *Replica, _ *ReplicaOutput) { r.SetAddr(3, core.NodeID{Node: 9}) })
	c.s.Node(0).Feed(c.loops[0], core.Event{Kind: core.EvPeerLost, Peer: c.loops[2]})
	c.runFor(sec / 2)
	if n := len(c.reps[0].vers); n != 0 {
		t.Errorf("the primary still keeps %d writes", n)
	}
}

// Disk 3's loop moves while a copy to its old one is on its way, and the same version is sent to the new one too. The version ends. The
// buffer is freed only once neither copy is on its way.
func TestACopySentToADisksOldAndNewLoopIsFreedAfterBoth(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	for name, d := range map[string][2]core.Tick{"the old loop's comes first": {sec, 6 * sec}, "the new loop's comes first": {6 * sec, sec}} {
		t.Run(name, func(t *testing.T) {
			tbl := rtable(2, 2)
			tbl.Pools[0].PGs[1].Members = []Member{{Disk: 2}, {Disk: 3}, {Disk: 4}}
			c := newRClusterOn(t, tbl, sim.New(1, sim.DefaultSettings()))
			c.settle()
			c.s.Queue(0, 2, d[0])
			c.s.Queue(0, 3, d[1])
			c.write(pg0, chunkIn(pg0, 2, 0), 0, bytes.Repeat([]byte{7}, 64*core.BlockSize))
			c.runFor(sec / 10)
			c.call(0, func(_ *core.Context, r *Replica, _ *ReplicaOutput) { r.SetAddr(3, c.loops[3]) })
			c.s.Node(0).Feed(c.loops[0], core.Event{Kind: core.EvPeerLost, Peer: c.loops[3]})
			c.runFor(sec / 10)
			if n := c.reps[0].vers[0].sends[1]; n != 2 {
				t.Fatalf("disk 3 was sent %d copies", n)
			}
			c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
			c.runFor(3 * sec)
			if err := c.s.DriverContract(); err != nil {
				t.Error(err)
			}
			c.runFor(6 * sec)
			if n := len(c.reps[0].vers); n != 0 {
				t.Errorf("the primary still keeps %d writes", n)
			}
		})
	}
}

// The PG goes to another primary while disk 3 leaves a copy of the last one's unanswered. The last primary, which asks for nothing more, frees it.
func TestACopyAPrimaryLeftUnansweredIsFreedOnceItLeadsNoMore(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	c := newRCluster(t, rtable(1, 2))
	c.runFor(5 * sec)
	c.s.Node(2).Disk(0).Hang(true)
	c.write(pg0, chunkIn(pg0, 1, 0), 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.runFor(sec / 10)
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		e.Members[0], e.Members[1] = e.Members[1], e.Members[0]
		mark(t, pg0, 3, MarkDown)
	}), true)
	if c.reps[0].retryAt != 0 && !c.reps[0].kept {
		t.Fatal("the last primary asks for something else too")
	}
	c.runFor(5 * sec)
	if n := len(c.reps[0].vers); n != 0 {
		t.Errorf("the last primary still keeps %d writes", n)
	}
}

// A lease request and a write bear the same number. The request's answer comes while the write's copy is on its way, and frees nothing.
func TestALeaseRequestNumberedAsAWriteFreesNoCopy(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	c := newRCluster(t, rtable(1, 2))
	c.settle()
	c.s.Queue(0, 2, 3*sec)
	r := c.reps[0]
	c.call(0, func(_ *core.Context, r *Replica, out *ReplicaOutput) {
		r.leaseID = r.nextID + 1
		r.frame = AppendLeaseRequest(r.frame[:0], &LeaseRequest{ID: core.RequestID(r.leaseID)})
		r.sendFrame(c.loops[2], out)
		r.linkTo(c.loops[2]).add(linkSend{id: core.RequestID(r.leaseID)})
	})
	id := r.leaseID
	c.runFor(sec / 10)
	c.write(pg0, chunkIn(pg0, 1, 0), 0, bytes.Repeat([]byte{7}, core.BlockSize))
	c.runFor(sec / 10)
	if n := len(r.vers); n != 1 || r.vers[0].req != id {
		t.Fatalf("%d writes, none numbered as the lease request", n)
	}
	c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
	c.runFor(5 * sec)
	if err := c.s.DriverContract(); err != nil {
		t.Error(err)
	}
	if n := len(r.vers); n != 0 {
		t.Errorf("the primary still keeps %d writes", n)
	}
}

// The primary's copy of a block is bad, and disk 2, asked for the block, does not answer though its link holds. In the PG's next
// interval, without disk 2 or with it well again, the read that found it is answered with the block, and the block is good again.
func TestAMemberThatNeverAnswersForABadBlockDoesNotHoldItUp(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	for name, mark2 := range map[string]Mark{"the member is down": MarkDown, "the member restarted": MarkUp} {
		t.Run(name, func(t *testing.T) {
			c := newRCluster(t, rtable(1, 2))
			ch := chunkIn(pg0, 1, 0)
			c.writeWhole(pg0, ch, 0, 1, 7)
			if mark2 == MarkUp {
				c.publish(c.next(func(t *Table) { mark(t, pg0, 3, MarkDown) }), true)
			}
			c.rotAt(0, ch, 0, 0)
			asked, deaf := false, true
			c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
				if !deaf || d != 1 || ev.Kind != core.EvNetRecv || Kind(ev.Msg.Body[1]) != KindRead {
					return false
				}
				asked = true
				freeBuf(ctx, ev.Msg.Buf)
				return true
			}
			r := c.read(pg0, ch, 0, core.BlockSize, 0)
			c.runFor(sec)
			if !asked {
				t.Fatal("the primary asks disk 2 for no block")
			}
			deaf = mark2 != MarkUp
			c.publish(c.next(func(t *Table) { mark(t, pg0, 2, mark2) }), true)
			c.runFor(3 * sec)
			want := bytes.Repeat([]byte{7}, core.BlockSize)
			if rp, ok := c.cl.replies[r]; !ok || rp.Status != StatusOK || !bytes.Equal(c.cl.data[r], want) {
				t.Errorf("the read is answered %v %+v", ok, rp)
			}
			if !bytes.Equal(c.diskBlock(0, ch, 0), want) {
				t.Error("the block is still bad")
			}
		})
	}
}

// Disk 3's scrub finds a bad block and asks disk 1, which restarts and drops the ask. Disk 3 leads no PG. The block is repaired in the PG's next interval.
func TestAScrubsAskThatARestartDroppedIsMadeAgain(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	c := newRClusterWith(t, rtable(1, 2), sim.New(1, sim.DefaultSettings()), scrubbing(sec))
	ch := chunkIn(pg0, 1, 0)
	c.writeWhole(pg0, ch, 0, 1, 7)
	c.rotAt(2, ch, 0, 0)
	asked := false
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if d != 0 || ev.Kind != core.EvNetRecv || ev.Peer != c.loops[2] || Kind(ev.Msg.Body[1]) != KindRead {
			return false
		}
		asked = true
		return true
	}
	c.runFor(5 * sec)
	if !asked {
		t.Fatal("disk 3 asks disk 1 for no block")
	}
	c.intake = nil
	c.nextInterval()
	c.runFor(3 * sec)
	if !bytes.Equal(c.diskBlock(2, ch, 0), bytes.Repeat([]byte{7}, core.BlockSize)) {
		t.Error("the block is still bad")
	}
}

// Every copy of a block is bad, and disk 2 restarts and drops the ask for it. A fetch that a new interval interrupts proves no block
// lost: the read fails, and the block is not listed until the next read finds it.
func TestAFetchANewIntervalInterruptsListsNoLostBlock(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	c := newRCluster(t, rtable(1, 2))
	ch := chunkIn(pg0, 1, 0)
	c.writeWhole(pg0, ch, 0, 1, 7)
	for d := range 3 {
		c.rotAt(d, ch, 0, 0)
	}
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		return d == 1 && ev.Kind == core.EvNetRecv && Kind(ev.Msg.Body[1]) == KindRead
	}
	r := c.read(pg0, ch, 0, core.BlockSize, 0)
	c.runFor(sec)
	c.intake = nil
	c.nextInterval()
	c.runFor(3 * sec)
	if rp, ok := c.cl.replies[r]; !ok || rp.Status == StatusOK {
		t.Errorf("the read of a block with no good copy is answered %v %+v", ok, rp)
	}
	if lost := c.reps[0].Store().Unrepaired(); len(lost) != 0 {
		t.Errorf("the block is listed as lost: %+v", lost)
	}
	c.read(pg0, ch, 0, core.BlockSize, 0)
	c.runFor(sec)
	if lost := c.reps[0].Store().Unrepaired(); len(lost) != 1 {
		t.Errorf("after a read with every member up, %d blocks are listed as lost", len(lost))
	}
}

// Disk 3's scrub asks disk 1 for a block, disk 1 drops the ask, and the pool leaves the table. Disk 3 stops waiting for the block.
func TestAnAskForABlockOfAPoolThatLeftTheTableEnds(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	c := newRClusterWith(t, rtable(1, 2), sim.New(1, sim.DefaultSettings()), scrubbing(sec))
	ch := chunkIn(pg0, 1, 0)
	c.writeWhole(pg0, ch, 0, 1, 7)
	c.rotAt(2, ch, 0, 0)
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		return d == 0 && ev.Kind == core.EvNetRecv && ev.Peer == c.loops[2] && Kind(ev.Msg.Body[1]) == KindRead
	}
	c.runFor(5 * sec)
	if len(c.reps[2].bases) != 1 {
		t.Fatal("disk 3 asks for no block")
	}
	c.publish(c.next(func(t *Table) { t.Pools = nil }), false)
	c.runFor(3 * sec)
	if n := len(c.reps[2].bases); n != 0 {
		t.Errorf("disk 3 still waits for %d blocks", n)
	}
}

// Disk 2 answers no ask for a block, and no new interval comes: it is asked once, not every second.
func TestAMemberIsAskedForABlockOnceInAnInterval(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	c := newRCluster(t, rtable(1, 2))
	ch := chunkIn(pg0, 1, 0)
	c.writeWhole(pg0, ch, 0, 1, 7)
	c.rotAt(0, ch, 0, 0)
	asks := 0
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if d == 0 || ev.Kind != core.EvNetRecv || Kind(ev.Msg.Body[1]) != KindRead {
			return false
		}
		asks++
		return true
	}
	c.read(pg0, ch, 0, core.BlockSize, 0)
	c.runFor(5 * sec)
	if asks != 1 {
		t.Errorf("%d asks for one block", asks)
	}
}

// Disks 1 and 2 hold a block bad. Disk 3's good answer is on its way as a new interval comes, in which disk 1 asks disk 2 again, which now
// answers nothing. The block is repaired from disk 3's answer.
func TestALateGoodAnswerCountsThoughAnotherMemberWasAskedSince(t *testing.T) {
	t.Parallel()
	const sec = core.Tick(1_000_000)
	c := newRCluster(t, rtable(1, 2))
	ch := chunkIn(pg0, 1, 0)
	c.writeWhole(pg0, ch, 0, 1, 7)
	c.rotAt(0, ch, 0, 0)
	c.rotAt(1, ch, 0, 0)
	asked3, deaf := 0, false
	c.intake = func(ctx *core.Context, d int, ev *core.Event) bool {
		if ev.Kind != core.EvNetRecv || Kind(ev.Msg.Body[1]) != KindRead {
			return false
		}
		if d == 2 {
			asked3++
		}
		return d == 1 && deaf
	}
	c.s.Queue(2, 0, 3*sec)
	c.read(pg0, ch, 0, core.BlockSize, 0)
	c.runFor(sec / 2)
	if asked3 != 1 || len(c.reps[0].bases) != 1 {
		t.Fatalf("disk 3 is asked %d times, %d blocks waited for", asked3, len(c.reps[0].bases))
	}
	deaf = true
	c.publish(c.next(func(t *Table) {
		_, e := t.entry(pg0)
		setInterval(t, pg0, e.Interval+1)
	}), false)
	c.runFor(10 * sec)
	if !bytes.Equal(c.diskBlock(0, ch, 0), bytes.Repeat([]byte{7}, core.BlockSize)) {
		t.Errorf("the block is still bad, %d still waited for", len(c.reps[0].bases))
	}
}
