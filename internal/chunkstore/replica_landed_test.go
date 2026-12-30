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
