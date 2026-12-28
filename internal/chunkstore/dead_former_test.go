package chunkstore

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Every member's copy of X rots. Two disks the PG left hold it whole; one of them is dead for good. The other can serve X,
// whichever of the two the table names first.
func TestADeadFormerDoesNotHideALiveOne(t *testing.T) {
	for _, dead := range []uint32{5, 4} {
		tbl := rtable(1, 2)
		e := &tbl.Pools[0].PGs[0]
		e.Members = append(e.Members, Member{Disk: 4, Leaving: true}, Member{Disk: 5, Leaving: true})
		c := newRCluster(t, tbl)
		ch := chunkIn(pg0, 1, 0)
		id := c.write(pg0, ch, 0, bytes.Repeat([]byte{7}, core.BlockSize))
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("the write answered %+v", rp)
		}
		c.settle()
		for d := range 3 {
			c.rotAt(d, ch, 0, sim.DamageRead)
			c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return false })
			c.s.Restart(uint32(d))
		}
		for d := range 3 {
			for i := 0; !c.s.Node(uint32(d)).Up() || c.reps[d].Store().phase != serving; i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatalf("disk %d never served again", d+1)
				}
			}
		}
		for d := range uint32(3) {
			c.s.Partition(d, dead-1, false)
		}
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 2)
			_, e := t.entry(pg0)
			e.Members = e.Members[:3]
		}), true)
		st, b := readBlock(c, ch)
		for i := 0; i < 40 && st != StatusOK; i++ {
			c.runFor(RetryAfter)
			grantAsked(c)
			st, b = readBlock(c, ch)
		}
		_, e2 := c.table.entry(pg0)
		if st != StatusOK || b[0] != 7 {
			t.Errorf("with disk %d dead, X on the other disk the PG left reads as status %v after 40 retries (left %v, past %v)", dead, st, e2.Left, e2.Past)
		}
	}
}

// Both disks the PG left are off, then the one the table names second comes back: X is found.
func TestAFormerThatReturnsIsAskedAgain(t *testing.T) {
	t.Parallel()
	for _, back := range []uint32{4, 5} {
		tbl := rtable(1, 2)
		e := &tbl.Pools[0].PGs[0]
		e.Members = append(e.Members, Member{Disk: 4, Leaving: true}, Member{Disk: 5, Leaving: true})
		c := newRCluster(t, tbl)
		ch := chunkIn(pg0, 1, 0)
		heldReplyWrite(c, ch, 7)
		for d := range 3 {
			c.rotAt(d, ch, 0, sim.DamageRead)
			c.s.Crash(uint32(d), func(int, int, core.LBA) bool { return false })
			c.s.Restart(uint32(d))
		}
		for d := range 3 {
			for i := 0; !c.s.Node(uint32(d)).Up() || c.reps[d].Store().phase != serving; i++ {
				if i > 1_000_000 || !c.step() {
					t.Fatalf("disk %d never served again", d+1)
				}
			}
		}
		for d := range uint32(3) {
			c.s.Partition(d, 3, false)
			c.s.Partition(d, 4, false)
		}
		c.publish(c.next(func(t *Table) {
			setInterval(t, pg0, 2)
			_, e := t.entry(pg0)
			e.Members = e.Members[:3]
		}), true)
		c.runFor(20 * RetryAfter)
		if st, _ := readBlock(c, ch); st == StatusOK {
			t.Fatal("X reads with no disk that holds it")
		}
		for d := range uint32(3) {
			c.s.Heal(d, back-1)
		}
		c.runFor(20 * RetryAfter)
		grantAsked(c)
		if st, b := readBlock(c, ch); st != StatusOK || b[0] != 7 {
			t.Errorf("disk %d back: X reads as %v", back, st)
		}
	}
}
