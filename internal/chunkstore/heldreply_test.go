package chunkstore

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// heldReplyRun is a PG on disks 1, 2 and 3 at min_live 2. A block is written on all three, then again while disk 3 is
// down. Disk 3 leads interval 3 and takes disk 2's answer to its peering, which holds the second write whole, while
// disk 1's is cut off. Before disk 1's comes, disk 2 restarts past that write's record, whose header rotted. The interval
// disk 2 asks for as it restarts is not granted here.
func heldReplyRun(t *testing.T, last bool) (*rcluster, core.ChunkID) {
	t.Helper()
	tbl := rtable(1, 2)
	tbl.Pools[0].Replicas = 3
	tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
	c := newRCluster(t, tbl)
	ch, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
	heldReplyWrite(c, ch, 0, 7)
	heldReplyInterval(c, 2, Member{Disk: 1}, Member{Disk: 2}, Member{Disk: 3, Mark: MarkDown})
	heldReplyWrite(c, ch, 0, 8)
	if !last {
		heldReplyWrite(c, other, 0, 9)
	}
	c.s.Partition(0, 2, false)
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, 3)
		_, e := t.entry(pg0)
		e.Members = []Member{{Disk: 3}, {Disk: 2}, {Disk: 1}}
	}), false)
	heard := func() bool {
		i := c.reps[2].lead(pg0)
		return i >= 0 && c.reps[2].leads[i].peer != nil && slices.ContainsFunc(c.reps[2].leads[i].peer.replies, func(p peerReply) bool { return p.disk == 2 })
	}
	for !heard() {
		if !c.step() {
			t.Fatal("disk 3 never heard disk 2")
		}
	}
	e, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
	if !ok || e.Header == 0 {
		t.Fatal("disk 2 maps no record of the block")
	}
	held := c.listed(1, ch).Whole
	c.s.Node(1).Disk(0).FlipBit(e.Header, 24, 0x10)
	c.s.Crash(1, func(int, int, core.LBA) bool { return false })
	c.s.Restart(1)
	c.runFor(RetryAfter)
	if got := c.listed(1, ch).Whole; got >= held {
		t.Fatalf("disk 2 holds version %#x after its record rotted, as before", got)
	}
	c.s.Heal(0, 2)
	c.runFor(4 * RetryAfter)
	return c, ch
}

func heldReplyWrite(c *rcluster, ch core.ChunkID, block uint32, fill byte) {
	c.t.Helper()
	id := c.write(pg0, ch, block*core.BlockSize, slices.Repeat([]byte{fill}, core.BlockSize))
	c.until(id)
	if rp := c.reply(id); rp.Status != StatusOK {
		c.t.Fatalf("the write of %ds answered %+v", fill, rp)
	}
	c.settle()
}

func heldReplyInterval(c *rcluster, k uint32, members ...Member) {
	c.t.Helper()
	c.publish(c.next(func(t *Table) {
		setInterval(t, pg0, k)
		_, e := t.entry(pg0)
		e.Members = members
	}), true)
	if !c.active() {
		c.t.Fatalf("interval %d did not activate", k)
	}
	c.runFor(3 * RetryAfter)
}

// Disk 2's answer is no longer true when the primary decides on it: the acknowledged write must still read back in the
// next interval, which disk 3 leads too, and in the one after, which disk 2 leads.
func TestAMemberThatLostAWriteAfterItAnsweredPeeringIsNoSourceOfIt(t *testing.T) {
	for _, last := range []bool{false, true} {
		c, ch := heldReplyRun(t, last)
		for k, members := range [][]Member{{{Disk: 3}, {Disk: 2}, {Disk: 1}}, {{Disk: 2}, {Disk: 3}, {Disk: 1}}} {
			heldReplyInterval(c, uint32(4+k), members...)
			if st, b := readBlock(c, ch); st != StatusOK || b[0] != 8 {
				t.Errorf("last %v: disk %d leading interval %d, the block reads status %v byte %d; want the 8s acknowledged", last, members[0].Disk, 4+k, st, b[:min(1, len(b))])
			}
		}
		for d := range 3 {
			if b := c.diskBlock(d, ch, 0)[0]; b != 8 {
				t.Errorf("last %v: disk %d holds %#x whole with byte %d", last, d+1, c.listed(d, ch).Whole, b)
			}
		}
	}
}

// A member restarts past the record of an acknowledged write, and in the same interval, before its request for the next
// one is granted, takes the chunk's next write to another block. It then holds the newest version without the one under it.
func TestAMemberThatLostAWriteTakesNoLaterOneOfItsInterval(t *testing.T) {
	for _, last := range []bool{false, true} {
		tbl := rtable(1, 2)
		tbl.Pools[0].Replicas = 3
		tbl.Pools[0].PGs[0].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: 3}}
		c := newRCluster(t, tbl)
		ch, other := chunkIn(pg0, 1, 0), chunkIn(pg0, 1, 1)
		heldReplyWrite(c, ch, 0, 7)
		heldReplyWrite(c, ch, 0, 8)
		if !last {
			heldReplyWrite(c, other, 0, 9)
		}
		e, ok := c.reps[1].Store().Index().Lookup(testPool, ch, 0)
		if !ok || e.Header == 0 {
			t.Fatal("disk 2 maps no record of the block")
		}
		held := c.listed(1, ch).Whole
		c.s.Node(1).Disk(0).FlipBit(e.Header, 24, 0x10)
		c.s.Crash(1, func(int, int, core.LBA) bool { return false })
		c.s.Restart(1)
		c.runFor(RetryAfter)
		if got := c.listed(1, ch).Whole; got >= held {
			t.Fatalf("disk 2 holds version %#x after its record rotted, as before", got)
		}
		c.write(pg0, ch, core.BlockSize, slices.Repeat([]byte{5}, core.BlockSize))
		c.runFor(3 * RetryAfter)
		heldReplyInterval(c, 2, Member{Disk: 2}, Member{Disk: 1}, Member{Disk: 3})
		if st, b := readBlock(c, ch); st != StatusOK || b[0] != 8 {
			t.Errorf("last %v: disk 2 leading, the block reads status %v byte %d; want the 8s acknowledged", last, st, b[:min(1, len(b))])
		}
		for d := range 3 {
			t.Logf("last %v: disk %d holds %#x whole with byte %d", last, d+1, c.listed(d, ch).Whole, c.diskBlock(d, ch, 0)[0])
		}
	}
}
