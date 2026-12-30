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
