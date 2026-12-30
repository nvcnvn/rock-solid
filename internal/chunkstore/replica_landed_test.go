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
